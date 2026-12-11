package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/fsnotify/fsnotify"
	"omp.local/archivepolicy"
	"omp.local/stockbuild"
	"omp.local/unmetrecord"
)

// Maintenance of one hosted session, as one state machine on one goroutine: the current generation runs with
// ingress open; its extension reports the journal it writes, and a watch on that journal's directory reports every
// write, create and rename. Once the journal exceeds maintenanceSize, every readiness change prompts a fresh
// generation-bound sample until DecideSeal seals. A handoff then closes ingress, samples again, stops the generation
// through stock's shutdown, waits until its family settled, has `session-archive place` bound the journal, and
// restores the same journal in a successor on the same terminal, all within handoffBudget.

const (
	// handoffBudget bounds a sealed handoff from the seal to the successor's readiness.
	//
	// Example: a placement still running after 120 s is abandoned and the terminal is not stranded.
	handoffBudget = 120 * time.Second

	// restoreFlag is stock omp's flag resuming a session and continuing its interrupted work.
	//
	// Example: --restore /h/p/x.jsonl.
	restoreFlag = "--restore"

	// placeExitNotCompactable is the exit status of a placement that found no verified candidate and kept the
	// original (0 is placed, 4 a conflict, anything else a failure).
	//
	// Example: exit status 3.
	placeExitNotCompactable = 3
	// placeExitConflict is the exit status of a placement that found the journal held, open or changed.
	//
	// Example: exit status 4.
	placeExitConflict = 4

	// forcedSealNotice tells the user what a forced seal did not carry over.
	//
	// Example: shown in the successor after a seal at the ceiling.
	forcedSealNotice = "omp-hosted restarted this session mid-turn at 200 MiB to bound its journal; queued input " +
		"was not replayed and may need to be entered again"
)

// PlaceOutcome is how `session-archive place` ended.
//
// Example: PlacePlaced.
type PlaceOutcome int

const (
	// PlaceFailed is a placement that failed; whether the original is unchanged is not known.
	//
	// Example: the verifier could not start omp.
	PlaceFailed PlaceOutcome = iota
	// PlacePlaced is a bounded journal at the same path.
	//
	// Example: {"outcome":"placed"}.
	PlacePlaced
	// PlaceNotCompactable is an original kept in place, its bound unmet.
	//
	// Example: {"outcome":"not_compactable"}.
	PlaceNotCompactable
	// PlaceConflict is a journal someone else holds or changed.
	//
	// Example: {"outcome":"conflict"}.
	PlaceConflict
)

// placeOutcomeNames are the outcomes' wire names, as session-archive names them.
//
// Example: placeOutcomeNames[PlacePlaced] is "placed".
var placeOutcomeNames = map[PlaceOutcome]string{
	PlaceFailed: "failed", PlacePlaced: "placed", PlaceNotCompactable: "not_compactable", PlaceConflict: "conflict",
}

// String returns o's wire name.
//
// Example: PlacePlaced.String() is "placed".
func (o PlaceOutcome) String() string {
	return placeOutcomeNames[o]
}

// Refusal is why a completed placement kept the original: a closed set, written as its wire name; the zero Refusal
// is none (every outcome but not_compactable).
//
// Example: RefusalRejected.
type Refusal uint8

const (
	// RefusalNone is no refusal.
	//
	// Example: a placed outcome.
	RefusalNone Refusal = iota
	// RefusalIrreducible is a structural refusal: no candidate smaller than the original exists.
	//
	// Example: {"outcome":"not_compactable","refusal":"irreducible"}.
	RefusalIrreducible
	// RefusalRejected is a completed verifier refusal: a candidate existed but did not resume as the same state.
	//
	// Example: {"outcome":"not_compactable","refusal":"rejected"}.
	RefusalRejected
)

// refusalNames are the refusals' wire names, as session-archive names them.
//
// Example: refusalNames[RefusalRejected] is "rejected".
var refusalNames = map[Refusal]string{RefusalNone: "", RefusalIrreducible: "irreducible", RefusalRejected: "rejected"}

// String returns r's wire name.
//
// Example: RefusalIrreducible.String() is "irreducible".
func (r Refusal) String() string {
	return refusalNames[r]
}

// UnmarshalText reads a refusal's wire name; any other is a RefusalTextError.
//
// Example: json.Unmarshal([]byte(`"rejected"`), &r) sets RefusalRejected.
func (r *Refusal) UnmarshalText(text []byte) error {
	for refusal, name := range refusalNames {
		if name == string(text) {
			*r = refusal
			return nil
		}
	}
	return RefusalTextError{Text: string(text)}
}

// RefusalTextError is a receipt refusal outside the closed set.
//
// Example: RefusalTextError{Text: "bogus"}.
type RefusalTextError struct {
	Text string
}

// Error quotes the text.
//
// Example: `unknown placement refusal "bogus"`.
func (e RefusalTextError) Error() string {
	return "unknown placement refusal " + strconv.Quote(e.Text)
}

// PlaceReport is the JSON line `session-archive place` prints.
//
// Example: {"outcome":"placed","path":"/h/p/x.jsonl","backup":"/b/hosted-sessions/p/x.jsonl","size":4194304}.
type PlaceReport struct {
	Path      string `json:"path"`
	Backup    string `json:"backup"`
	Size      int64  `json:"size"`
	Preferred bool   `json:"preferred"`
	Reason    string `json:"reason"`
	// Published says the original was already replaced; Outcome reports a failure then only if durability was not
	// confirmed.
	Published bool `json:"published"`
	// Session is the session the placement acted for.
	Session string `json:"session"`
	// Unchanged is the archiver's positive receipt that an unpublished placement left the stopped version as is.
	Unchanged bool `json:"unchanged"`
	// Result is the placed journal's dev:ino:size:mtime-ns.
	Result string `json:"result"`
	// Checked is the stopped version the archiver checked, dev:ino:size:mtime-ns; it must be the one asked about.
	Checked string `json:"checked"`
	// Outcome is the outcome the report body claims; it must agree with the exit status.
	Outcome string `json:"outcome"`
	// Refusal says why a completed refusal kept the original; set only on not_compactable.
	Refusal Refusal `json:"refusal"`
	// Blocker says what the archiver's liveness check found holding the journal; set only on a conflict for that.
	Blocker archivepolicy.Blocker `json:"blocker"`
	// Known says the body claims the outcome the exit status reports: without that it is no receipt, though what it
	// observed (a backup, a publication) is still shown.
	Known bool `json:"-"`
}

// ParsePlaceResult reads a placement's outcome from its exit status and stdout: the status decides the outcome,
// and the report is required for every outcome but a failure, whose report, when present, says whether the
// original was already replaced. A body claiming another outcome than the status makes the result a failure,
// with what the body observed kept.
//
// Example: outcome, report, err := ParsePlaceResult(out, code).
func ParsePlaceResult(
	stdout []byte,
	exitCode int,
) (PlaceOutcome, PlaceReport, error) {
	var outcome PlaceOutcome
	switch exitCode {
	case 0:
		outcome = PlacePlaced
	case placeExitNotCompactable:
		outcome = PlaceNotCompactable
	case placeExitConflict:
		outcome = PlaceConflict
	default:
		outcome = PlaceFailed
	}
	var report PlaceReport
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &report); err != nil {
		if outcome == PlaceFailed {
			return PlaceFailed, PlaceReport{}, nil
		}
		return PlaceFailed, PlaceReport{}, PlaceReportError{ExitCode: exitCode, Err: err}
	}
	// A body that claims another outcome than the exit status is no receipt; what it observed is still shown.
	report.Known = report.Outcome == outcome.String()
	if !report.Known {
		return PlaceFailed, report, nil
	}
	return outcome, report, nil
}

// Maintainer is the one owner of a hosted session's lifecycle: which generation runs, whether terminal ingress is
// open, and every maintenance step from oversize detection to the successor.
//
// Example: code, err := Maintainer{Host: h, Term: t, Control: c, Extension: ext}.Run(ctx).
type Maintainer struct {
	Host      Host
	Term      *Terminal
	Control   *Control
	Extension string
	// UnmetDir holds the unmet-bound records.
	UnmetDir string
	// Budget bounds one sealed handoff; zero is handoffBudget.
	Budget time.Duration
	// HelloTimeout bounds the first generation's first report; zero is firstHelloTimeout.
	HelloTimeout time.Duration
	childState   <-chan os.Signal
	launchCwd    string
	lifecycleCtx context.Context
}

// budget returns the sealed-handoff budget.
//
// Example: ctx, cancel := context.WithTimeout(ctx, m.budget()).
func (m Maintainer) budget() time.Duration {
	if m.Budget == 0 {
		return handoffBudget
	}
	return m.Budget
}

// session is the maintainer's state about the current generation.
//
// Example: session{gen: g, journal: "/h/p/x.jsonl"}.
type session struct {
	gen *Generation
	// journal and id are what the generation's extension last reported it writes.
	journal string
	id      SessionID
	// version is the journal's version when its size was last read; a cut needs the same file at decision time,
	// and an unmet-bound record carries it for the cold owner.
	version unmetrecord.Version
	// oversize reports a journal above maintenanceSize in this episode.
	oversize bool
	trigger  SizeTrigger
	size     int64
	// seq is the sequence number of the status request whose answer is awaited; 0 for none.
	seq RequestSeq
	// refusals are the guarded refusals of this host run, one per journal and session: no automatic cut of that
	// same file until it grew by maintenanceSize past its refused stopped version. They outlive switches.
	refusals refusalEpisodes
	// record is the unmet-bound record of a deferred session, or of a cut that has not proven the bound.
	record *UnmetBound
	// switched is a hello of the current generation that arrived while a cut waited for another answer; Run
	// applies it as soon as the wait ends.
	switched *ControlMessage
	// conn is the control connection epoch the generation's extension reported on; only it is sent to or heard.
	conn StreamEpoch
	// lastSeq numbers requests monotonically, so a late answer never matches a later request.
	lastSeq RequestSeq
	// dirty is a readiness change seen while a status request was pending; its answer is followed by a fresh one.
	dirty bool
	// foreign marks a journal outside this project's hosted store (stock's session picker can open one): stock keeps
	// its lifecycle and maintenance is off until the session returns to the store.
	foreign bool
	// conflicted marks a replaced journal whose writer is not proven; it is reported once.
	conflicted bool
	// decidedSize bounds where the entries after the current cut's first sample lie: the journal size when that
	// sample was asked for, or when it was decided on if that is smaller.
	decidedSize int64
	// askedSize is the journal size when the pending status request was sent; its answer's leaf was read later.
	askedSize int64
	// unbound marks an oversized file at the journal path that is not the bound writer's: it only asks for a fresh
	// sample, which can bind it.
	unbound bool
	// seqDeadline is when the pending status request s.seq is given up.
	seqDeadline time.Time
	// stock is the pinned executable the current generation was started from; the mode-control query of an
	// active goal runs it.
	stock *stockbuild.Binding
}

// newSeq returns the next request number.
//
// Example: target.Seq = s.newSeq().
func (s *session) newSeq() RequestSeq {
	s.lastSeq++
	return s.lastSeq
}

// releaseStock closes the current generation's binding.
//
// Example: defer s.releaseStock(ctx).
func (s *session) releaseStock(ctx context.Context) {
	if err := s.stock.Close(); err != nil {
		logger.Warnf(ctx, "omp-hosted: closing the generation's stock binding: %v", err)
	}
	s.stock = nil
}

// fileIdentity is a file's device and inode.
//
// Example: fileIdentity{Dev: 2049, Ino: 1234}.
type fileIdentity struct {
	Dev uint64
	Ino uint64
}

// identityOf returns info's file identity.
//
// Example: id := identityOf(info).
func identityOf(info os.FileInfo) fileIdentity {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}
	}
	return fileIdentity{Dev: st.Dev, Ino: st.Ino}
}

// Run starts the first generation with the user's arguments and keeps its journal bounded; it returns the exit
// status of the generation that exits on its own.
//
// Example: code, err := m.Run(ctx).
func (m Maintainer) Run(ctx context.Context) (int, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return 1, err
	}
	defer watcher.Close()
	childState := make(chan os.Signal, 1)
	signal.Notify(childState, syscall.SIGCHLD)
	defer signal.Stop(childState)
	m.childState = childState
	m.lifecycleCtx = ctx
	if hostedCandidate {
		m.launchCwd, err = os.Getwd()
		if err != nil {
			return 1, err
		}
	}

	first, err := m.selectStock()
	if err != nil {
		return 1, err
	}
	g, err := m.start(ctx, 1, m.initialArgs(), first)
	if err != nil {
		return 1, errors.Join(err, first.Close())
	}
	m.Term.Open(g.PTY)
	s := &session{gen: g, stock: first}
	defer func() { s.releaseStock(ctx) }()
	// One owned first-Hello deadline: without a report the session runs on, visibly unbounded; nothing is signalled.
	helloTimeout := m.HelloTimeout
	if helloTimeout == 0 {
		helloTimeout = firstHelloTimeout
	}
	helloTimer := time.NewTimer(helloTimeout)
	defer helloTimer.Stop()
	helloDue := helloTimer.C
	for {
		if ctx.Err() != nil {
			return 1, m.terminated(ctx, s)
		}
		stopped, err := s.gen.takeStop()
		if err != nil {
			return 1, errors.Join(err, m.terminated(ctx, s))
		}
		if stopped {
			if err := m.Term.suspend(ctx, s.gen, true); err != nil && ctx.Err() == nil {
				return 1, errors.Join(err, m.terminated(ctx, s))
			}
			if ctx.Err() != nil {
				return 1, m.terminated(ctx, s)
			}
		}
		if s.conn != 0 {
			helloDue = nil
		}
		if hello := s.switched; hello != nil {
			s.switched = nil
			m.attach(ctx, s, watcher, *hello)
			m.evaluate(ctx, s)
		}
		select {
		case <-s.gen.Exited():
			m.sealOrLog(ctx)
			ended := m.drainAfterExit(ctx, s, watcher)
			err := s.gen.Settle(ctx, settleGrace)
			if ended {
				m.placeAfterExit(ctx, s, err)
			} else {
				logger.Warnf(ctx, "omp-hosted: the session's stream did not end in order; nothing is placed after exit")
			}
			return s.gen.ExitCode(), joinClose(err, s.gen)
		case <-childState:
			// A wake carries no child identity, and several child changes can coalesce.
		case msg := <-m.Control.Events():
			if err := m.onMessage(ctx, s, watcher, msg); err != nil {
				return m.abandon(ctx, s, err)
			}
		case <-helloDue:
			helloDue = nil
			m.Term.Notice("omp-hosted: the session's bridge did not report; its journal is not kept bounded")
		case <-statusDeadline(s):
			m.statusExpired(ctx, s)
		case ev := <-watcher.Events:
			m.onWatchEvent(ctx, s, ev)
		case err := <-watcher.Errors:
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				logger.Warnf(ctx, "omp-hosted: journal watch: %v", err)
			}
			m.evaluate(ctx, s)
		case <-ctx.Done():
			return 1, m.terminated(ctx, s)
		}
	}
}

// onMessage applies one extension message of the current generation; others are stale and ignored.
//
// Example: err := m.onMessage(ctx, s, watcher, msg).
func (m Maintainer) onMessage(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	msg ControlMessage,
) error {
	if msg.Op == OpClosed {
		if msg.Conn == s.conn {
			s.seq, s.dirty = 0, false
			m.bridgeUnavailable(ctx, s, "the bridge disconnected")
		}
		return nil
	}
	// Epochs only grow: a frame of a stream older than the adopted one is stale, a Hello included.
	if msg.Generation != s.gen.Number || msg.Conn < s.conn || (msg.Conn != s.conn && msg.Op != OpHello) {
		return nil
	}
	switch msg.Op {
	case OpHello:
		m.attach(ctx, s, watcher, msg)
		m.evaluate(ctx, s)
		return nil
	case OpChanged:
		// A readiness change re-reads the path too: a changed file there may need the sample that can bind it.
		pending := s.seq != 0
		m.evaluate(ctx, s)
		if pending && s.wantsSample() {
			m.requestStatus(ctx, s)
		}
		return nil
	case OpStatus:
		if s.seq == 0 || msg.Seq != s.seq {
			return nil
		}
		s.seq = 0
		dirty := s.dirty
		s.dirty = false
		if err := m.decide(ctx, s, watcher, msg); err != nil {
			return err
		}
		// A change seen while this sample was pending, or during the decision's own waits, may postdate it: sample
		// again, once, rather than lose that wake.
		if (dirty || s.dirty) && s.wantsSample() && s.seq == 0 {
			s.dirty = false
			m.requestStatus(ctx, s)
		}
		return nil
	default:
		return nil
	}
}

// attach records the journal the generation reports and watches its directory; a session switch moves the watch.
//
// Example: m.attach(ctx, s, watcher, hello).
func (m Maintainer) attach(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	hello ControlMessage,
) {
	sameJournal := hello.SessionFile == s.journal
	if sameJournal && hello.SessionID == s.id {
		// The same attachment on a new connection (a successor, or a reconnect) is a new stream: adopt it and drop
		// what was asked on the old one.
		if hello.Conn != s.conn {
			s.conn, s.seq, s.dirty = hello.Conn, 0, false
		}
		// A reconnect can fill an identity the attachment lacks, never replace an established one: only a proved
		// writer rebinds.
		if s.version.Ino == 0 {
			s.version = liveIdentity(hello)
		}
		return
	}
	// Another journal, or another session at the same path, is a new attachment: nothing asked, sampled or
	// recorded for the old one carries over.
	if s.journal != "" && !sameJournal {
		// A directory that is gone, or a watch that is no longer there, is the normal end of the old watch.
		if err := watcher.Remove(filepath.Dir(s.journal)); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) &&
			!errors.Is(err, os.ErrNotExist) {
			logger.Warnf(ctx, "omp-hosted: unwatching %q: %v", s.journal, err)
		}
	}
	if s.record != nil {
		// A refused episode's outstanding record waits for the session's return; any other wait ends here.
		if episode := s.refusals[refusalKey{Journal: s.journal, Session: s.id}]; episode != nil {
			episode.Record = s.record
		} else if err := s.record.Retire(m.UnmetDir, "session switched to "+string(hello.SessionID)+" at "+
			hello.SessionFile); err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
		}
	}
	*s = session{gen: s.gen, journal: hello.SessionFile, id: hello.SessionID, stock: s.stock, conn: hello.Conn,
		lastSeq: s.lastSeq, refusals: s.refusals}
	if s.journal == "" {
		return
	}
	s.version = liveIdentity(hello)
	m.resumeRefusal(ctx, s)
	s.foreign = !m.inHostedStore(s.journal)
	if s.foreign {
		m.Term.Notice("omp-hosted: this session is outside the hosted store; its journal is not bounded while it is open")
	}
	if sameJournal {
		return
	}
	if err := watcher.Add(filepath.Dir(s.journal)); err != nil {
		logger.Warnf(ctx, "omp-hosted: watching %q: %v", s.journal, err)
	}
}

// evaluate reads the journal path. The bound writer's file is observed with its full stat (observeWriter); any other
// file there proves nothing and, when oversized, only asks for the fresh sample that can bind it. A sample is asked
// for whenever one is wanted and none is awaited.
//
// Example: m.evaluate(ctx, s) after a write event.
func (m Maintainer) evaluate(
	ctx context.Context,
	s *session,
) {
	if s.journal == "" || s.foreign {
		return
	}
	info, err := os.Lstat(s.journal)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	v := unmetrecord.VersionOf(info)
	s.unbound = !sameFile(v, s.version) && TriggerFor(v.Size) != TriggerNone
	if sameFile(v, s.version) {
		m.observeWriter(ctx, s, v)
	}
	if s.wantsSample() && s.seq == 0 {
		m.requestStatus(ctx, s)
	}
}

// observeWriter is the one transition for a proved full stat v of the writer's file (the bound file, or one a fresh
// sample just proved): it settles the episode before any growth, busy or cut outcome uses it. Another inode, or the
// same file back at the bound, ends the old episode, retiring the exact unsettled row with its old facts.
// A storage error keeps a parked handle and its checkpoint blocked until a later observation succeeds.
// Otherwise the locked edit refreshes the parked row and reactivates it only if still outstanding and not cold-settled.
//
// Example: m.observeWriter(ctx, s, unmetrecord.VersionOf(info)).
func (m Maintainer) observeWriter(
	ctx context.Context,
	s *session,
	v unmetrecord.Version,
) {
	s.version, s.unbound = v, false
	s.size, s.trigger = v.Size, TriggerFor(v.Size)
	s.oversize = s.trigger != TriggerNone
	if rv := s.recordVersion(); s.record != nil && ((rv.Ino != 0 && !sameFile(rv, v)) || !s.oversize) {
		m.retire(ctx, s.record, "the journal's oversize episode ended")
		s.record = nil
	}
	key := refusalKey{Journal: s.journal, Session: s.id}
	if episode := s.refusals[key]; episode != nil {
		switch {
		case !sameFile(v, episode.Stopped) || !s.oversize:
			if episode.Record == nil || m.retire(ctx, episode.Record, "the refused journal's oversize episode ended") {
				delete(s.refusals, key)
			}
		case episode.Record != nil:
			m.reactivate(ctx, s, key, episode)
		}
	}
	if s.record == nil || s.record.Identity.Version == v {
		return
	}
	err := s.record.Grow(m.UnmetDir, v)
	switch {
	case errors.As(err, &StaleEpisodeError{}):
		// Another episode replaced this one: the handle is no longer this journal's.
		s.record = nil
	case err != nil:
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
	case settled(&s.record.Record):
		// A settled row (resolved or cold) is never the next attempt's.
		s.record = nil
	}
}

// retire reports whether the caller can drop the watch: retired, already settled/retired, or proven stale.
// A non-stale storage failure is logged and returns false so a parked watch can be retained.
//
// Example: m.retire(ctx, s.record, "the journal's oversize episode ended").
func (m Maintainer) retire(
	ctx context.Context,
	record *UnmetBound,
	reason string,
) bool {
	if err := record.Retire(m.UnmetDir, reason); err != nil && !errors.As(err, &StaleEpisodeError{}) {
		logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
		return false
	}
	return true
}

// reactivate refreshes a returning attachment's parked refused row under the record lock: a still-outstanding row
// that no cold archival settled becomes the active handle again; a superseded or settled row ends the refusal, its
// checkpoint and handle dropped. A storage failure leaves the row parked, which keeps every cut of this attachment
// blocked until a later observation refreshes it.
//
// Example: m.reactivate(ctx, s, key, episode).
func (m Maintainer) reactivate(
	ctx context.Context,
	s *session,
	key refusalKey,
	episode *refusalEpisode,
) {
	err := episode.Record.Grow(m.UnmetDir, s.version)
	switch {
	case errors.As(err, &StaleEpisodeError{}):
		delete(s.refusals, key)
	case err != nil:
		logger.Warnf(ctx, "omp-hosted: refreshing the parked unmet-bound record: %v", err)
	case episode.Record.State != UnmetOutstanding || settled(&episode.Record.Record):
		delete(s.refusals, key)
	default:
		s.record, episode.Record = episode.Record, nil
	}
}

// recordVersion returns the version the held record names; zero without one.
//
// Example: if rv := s.recordVersion(); rv != s.version { the record is behind }.
func (s *session) recordVersion() unmetrecord.Version {
	if s.record == nil {
		return unmetrecord.Version{}
	}
	return s.record.Identity.Version
}

// onWatchEvent applies one watch event of the journal's directory: an event naming the current journal is
// evaluated; others are about other files.
//
// Example: case ev := <-watcher.Events: m.onWatchEvent(ctx, s, ev).
func (m Maintainer) onWatchEvent(
	ctx context.Context,
	s *session,
	ev fsnotify.Event,
) {
	if ev.Name == s.journal {
		m.evaluate(ctx, s)
	}
}

// resumeRefusal settles a returning attachment's refused episode against the identity its Hello observed live:
// another file retires the old watch with its facts intact (including a cold result), unless storage fails and
// the guard must stay parked. The same file or no identity leaves reactivation to a matching full stat.
//
// Example: s.version = liveIdentity(hello); m.resumeRefusal(ctx, s).
func (m Maintainer) resumeRefusal(
	ctx context.Context,
	s *session,
) {
	key := refusalKey{Journal: s.journal, Session: s.id}
	episode := s.refusals[key]
	if episode == nil || s.version.Ino == 0 || sameFile(s.version, episode.Stopped) {
		return
	}
	if episode.Record == nil || m.retire(ctx, episode.Record, "the journal was replaced while its session was away") {
		delete(s.refusals, key)
	}
}

// refusalKey names the attachment a guarded refusal belongs to: its journal and session.
//
// Example: refusalKey{Journal: "/h/p/x.jsonl", Session: "S"}.
type refusalKey struct {
	Journal string
	Session SessionID
}

// refusalEpisode is one attachment's guarded refusal (a receipt proving the original unchanged, with its backup):
// the refused stopped version, the unmet-bound episode its outstanding record carries, and that record while
// another attachment is current.
//
// Example: &refusalEpisode{Stopped: stopped}.
type refusalEpisode struct {
	Stopped unmetrecord.Version
	Episode string
	Record  *UnmetBound
}

// refusalEpisodes are a host run's refused episodes by attachment.
//
// Example: s.refusals.blocks(s.journal, s.id, s.version, s.size).
type refusalEpisodes map[refusalKey]*refusalEpisode

// blocks reports whether a refusal forbids an automatic cut of file v, at size, for journal and session id: while
// its row is parked unrefreshed, or for the refused file itself grown by less than maintenanceSize past its refused
// stopped version.
//
// Example: if s.refusals.blocks(s.journal, s.id, s.version, size) { no cut }.
func (e refusalEpisodes) blocks(
	journal string,
	id SessionID,
	v unmetrecord.Version,
	size int64,
) bool {
	episode := e[refusalKey{Journal: journal, Session: id}]
	return episode != nil && (episode.Record != nil ||
		(sameFile(v, episode.Stopped) && size < episode.Stopped.Size+maintenanceSize))
}

// refuse records a guarded refusal of the current attachment at stopped; a further refusal resets the checkpoint
// and keeps the episode's record link.
//
// Example: s.refuse(stopped).
func (s *session) refuse(stopped unmetrecord.Version) {
	if s.refusals == nil {
		s.refusals = refusalEpisodes{}
	}
	key := refusalKey{Journal: s.journal, Session: s.id}
	episode := &refusalEpisode{Stopped: stopped}
	if prior := s.refusals[key]; prior != nil {
		episode.Episode = prior.Episode
	}
	s.refusals[key] = episode
}

// cuttable reports whether the proved writer is oversized and no guarded refusal blocks its cut.
//
// Example: if s.cuttable() { consider a cut }.
func (s *session) cuttable() bool {
	return s.oversize && !s.refusals.blocks(s.journal, s.id, s.version, s.size)
}

// wantsSample reports whether a fresh sample is wanted: the bound journal is eligible for a cut, or an oversized
// unbound file at its path needs the sample that can bind it.
//
// Example: if s.wantsSample() { m.requestStatus(ctx, s) }.
func (s *session) wantsSample() bool {
	return s.cuttable() || s.unbound
}

// requestStatus asks the generation for a fresh sample.
//
// Example: m.requestStatus(ctx, s).
func (m Maintainer) requestStatus(
	ctx context.Context,
	s *session,
) {
	if s.seq != 0 {
		s.dirty = true
		return
	}
	s.seq = s.newSeq()
	s.seqDeadline = time.Now().Add(controlAnswerTimeout)
	s.askedSize = s.size
	if err := m.Control.Send(ctx, s.conn, ControlMessage{Op: OpStatus, Seq: s.seq}); err != nil {
		s.seq = 0
		logger.Warnf(ctx, "omp-hosted: status request: %v", err)
		m.bridgeUnavailable(ctx, s, "the bridge cannot be reached: "+err.Error())
	}
}

// statusExpired gives up a status request that got no answer by its deadline: the bridge is reported unavailable.
// A real change heard while it was pending is kept once and sampled anew; the timer alone never resends.
//
// Example: case <-statusTimer: m.statusExpired(ctx, s).
func (m Maintainer) statusExpired(
	ctx context.Context,
	s *session,
) {
	if s.seq == 0 {
		return
	}
	dirty := s.dirty
	s.seq, s.dirty = 0, false
	m.bridgeUnavailable(ctx, s, "the bridge did not answer a status request")
	if dirty && s.wantsSample() {
		m.requestStatus(ctx, s)
	}
}

// bridgeUnavailable reports a lost or unresponsive bridge: an oversize journal is recorded as an unmet bound with the
// reason, since nothing can cut it; nothing is signaled and no target is guessed.
//
// Example: m.bridgeUnavailable(ctx, s, "the bridge disconnected").
func (m Maintainer) bridgeUnavailable(
	ctx context.Context,
	s *session,
	reason string,
) {
	logger.Warnf(ctx, "omp-hosted: %s", reason)
	// A parked refused row whose refresh failed is not overwritten by this report.
	if episode := s.refusals[refusalKey{Journal: s.journal, Session: s.id}]; episode != nil && episode.Record != nil {
		return
	}
	if s.oversize && s.journal != "" {
		m.deferBusy(ctx, s, ControlMessage{}, unmetReasonBridge+": "+reason)
	}
}

// decide acts on a fresh sample: wait, defer a busy session with its unmet-bound record, or cut. A sample that does
// not name the current attachment, or a journal file whose writer is not proven, authorizes nothing. An unknown goal
// mode never cuts; above the bound it is recorded as unmet with that reason.
//
// Example: err := m.decide(ctx, s, watcher, status).
func (m Maintainer) decide(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	status ControlMessage,
) error {
	if !namesAttachment(status, s) {
		return nil
	}
	v, ok := m.proveWriterVersionAndReportConflict(ctx, s, status.LeafID)
	if !ok {
		return nil
	}
	// The proved full stat settles the episode first; eligibility is checked only after that reconciliation.
	m.observeWriter(ctx, s, v)
	if !s.cuttable() {
		return nil
	}
	s.decidedSize = s.size
	if s.askedSize != 0 && s.askedSize < s.size {
		s.decidedSize = s.askedSize
	}
	decision := DecideSeal(readinessOf(status), s.trigger)
	if decision == SealQuiet || decision == SealForcedGoal {
		if reason := m.goalRouteBlocked(ctx, s.stock); reason != "" {
			m.deferBusy(ctx, s, status, reason)
			return nil
		}
	}
	switch decision {
	case SealNotNeeded:
		return nil
	case SealWait:
		m.deferBusy(ctx, s, status, unmetReasonUnknownMode)
		return nil
	case SealDefer:
		m.deferBusy(ctx, s, status, "")
		return nil
	default:
		return m.cut(ctx, s, watcher, decision, status)
	}
}

// readinessOf reads a status message; a sample without a job count counts as unknown work.
//
// Example: r := readinessOf(msg).
func readinessOf(m ControlMessage) Readiness {
	jobs := -1
	if m.Jobs != nil {
		jobs = *m.Jobs
	}
	return Readiness{Pending: m.Pending, Compacting: m.Compacting, Idle: m.Idle, Jobs: jobs, Goal: ParseGoalStatus(m.Goal)}
}

// sealAndConfirm seals ingress and samples again, so a cut binds to that same settled work; a changed identity,
// goal or readiness reopens ingress and the cut is not taken.
//
// Example: sealed, ok := m.sealAndConfirm(ctx, s, cut, before).
func (m Maintainer) sealAndConfirm(
	ctx context.Context,
	s *session,
	cut SealDecision,
	before ControlMessage,
) (ControlMessage, bool) {
	if err := m.Term.Seal(); err != nil {
		logger.Warnf(ctx, "omp-hosted: %v; no cut", err)
		m.Term.Open(s.gen.PTY)
		return ControlMessage{}, false
	}
	sealed, err := m.sample(ctx, s)
	if err != nil || !sameCut(cut, before, sealed, s) || !m.leafAdvanced(s, before, sealed) {
		if !errors.Is(err, errGenerationStopped) {
			m.Term.Open(s.gen.PTY)
		}
		return ControlMessage{}, false
	}
	return sealed, true
}

// leafAdvanced reports whether sealed's branch leaf is before's or grows from it: a busy session appends to its
// branch, but a sibling or reset branch is another history and no cut of the sampled one. The new entries lie after
// the size the journal had when before was decided on.
//
// Example: if !m.leafAdvanced(s, before, sealed) { no cut }.
func (m Maintainer) leafAdvanced(
	s *session,
	before ControlMessage,
	sealed ControlMessage,
) bool {
	if sealed.LeafID == before.LeafID {
		return sealed.LeafID != ""
	}
	if before.LeafID == "" {
		return false
	}
	branch := map[EntryID]struct{}{before.LeafID: {}}
	found, err := scanAfter(s.journal, s.decidedSize, func(e journalEntry) bool {
		if _, ok := branch[e.ParentID]; ok {
			branch[e.ID] = struct{}{}
		}
		return e.ID == sealed.LeafID
	})
	if err != nil || !found {
		return false
	}
	_, ok := branch[sealed.LeafID]
	return ok
}

// await waits for the current generation's message matching match; a hello from that generation (a session
// switch) ends the wait as a SessionSwitchedError and is kept for Run.
//
// Example: msg, err := m.await(ctx, s, true, func(msg ControlMessage) bool { return msg.Op == OpStatus }).
func (m Maintainer) await(
	ctx context.Context,
	s *session,
	reversible bool,
	match func(ControlMessage) bool,
) (ControlMessage, error) {
	for {
		if err := m.handleWaitStop(s.gen, reversible); err != nil {
			return ControlMessage{}, err
		}
		select {
		case <-m.childState:
		case msg := <-m.Control.Events():
			switch {
			case msg.Op == OpClosed && msg.Conn == s.conn:
				return ControlMessage{}, NotConnectedError{Op: OpClosed}
			case msg.Generation != s.gen.Number, msg.Conn < s.conn:
			case msg.Op == OpHello:
				if match(msg) {
					return msg, nil
				}
				s.switched = &msg
				return ControlMessage{}, SessionSwitchedError{Journal: msg.SessionFile}
			case msg.Conn != s.conn:
			case match(msg):
				return msg, nil
			case msg.Op == OpChanged:
				// A readiness change during the wait is kept for one more sample afterwards.
				s.dirty = true
			}
		case <-s.gen.Exited():
			return ControlMessage{}, GenerationExitedError{Number: s.gen.Number}
		case <-ctx.Done():
			return ControlMessage{}, ctx.Err()
		}
	}
}

// handleWaitStop unwinds reversible cuts, but suspends a successor without opening its sealed ingress.
//
// Example: m.handleWaitStop(g, false) while awaiting the successor's hello.
func (m Maintainer) handleWaitStop(g *Generation, reversible bool) error {
	if m.childState == nil {
		return nil
	}
	stopped, err := g.takeStop()
	if err != nil || !stopped {
		return err
	}
	if reversible {
		return errGenerationStopped
	}
	return m.Term.suspend(m.lifecycleCtx, g, false)
}

// journalHolds re-reads the journal at the moment of a cut: it must still be the canonical regular file in this
// project's store that the decision saw, above the bound for a settled cut and at or above ceilingSize for a busy
// one. An alias of the same inode is not that file.
//
// Example: if !m.journalHolds(s, SealNormal) { reopen ingress }.
func (m Maintainer) journalHolds(
	s *session,
	cut SealDecision,
) bool {
	info, err := os.Lstat(s.journal)
	if err != nil || !info.Mode().IsRegular() || !m.inHostedStore(s.journal) {
		return false
	}
	// The same eligibility rule as scheduling, on this last read: a refused file that did not grow enough is no cut.
	if s.refusals.blocks(s.journal, s.id, unmetrecord.VersionOf(info), info.Size()) {
		return false
	}
	now := identityOf(info)
	if now.Dev != s.version.Dev || now.Ino != s.version.Ino {
		return false
	}
	switch cut {
	case SealNormal, SealQuiet:
		return TriggerFor(info.Size()) != TriggerNone
	default:
		return TriggerFor(info.Size()) == TriggerCeiling
	}
}

// cut is the one maintenance cut: a settled session above the bound (SealNormal, SealQuiet) or a busy one at the
// ceiling (SealForced, SealForcedGoal). Under seal it confirms the fresh known target, selects stock and warns;
// then a final sample must still support the same cut (a settled cut still settled, a busy one still on the sealed
// branch), the journal, read last with nothing blocking before the signal, must still satisfy the cut's own size,
// and the selected stock must still be its pinned file. A lost predicate reopens the
// same generation and reclassifies; nothing is ever promoted to a busy cut. Stock is asked for nothing: the
// generation is retired by signal (SIGTERM, then its leaf only) and the handoff finishes within the same budget.
// A generation already gone before the signal takes the ordinary-exit route in Run: no successor.
//
// Example: err := m.cut(ctx, s, watcher, SealNormal, status).
func (m Maintainer) cut(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	cut SealDecision,
	before ControlMessage,
) error {
	ctx, cancel := context.WithTimeout(ctx, m.budget())
	defer cancel()
	sealed, ok := m.sealAndConfirm(ctx, s, cut, before)
	if !ok {
		return nil
	}
	sel, ok := m.selectForCut(ctx, s, cut, sealed)
	if !ok {
		return nil
	}
	switch cut {
	case SealNormal, SealQuiet:
		m.Term.Notice(settledCutWarning)
	case SealForced:
		m.Term.Notice(forcedSealWarning)
	case SealForcedGoal:
		m.Term.Notice(forcedGoalWarning)
	}
	final, err := m.sample(ctx, s)
	if errors.Is(err, errGenerationStopped) {
		m.closeBinding(ctx, sel)
		return nil
	}
	holds := err == nil && sameCut(cut, before, final, s) && sameCut(cut, sealed, final, s) &&
		m.leafAdvanced(s, sealed, final) && m.journalHolds(s, cut)
	if holds {
		// The build the successor would run is checked last, right before the signal.
		if err := sel.Check(); err != nil {
			logger.Warnf(ctx, "omp-hosted: the selected stock changed before the cut: %v", err)
			holds = false
		}
	}
	if !holds {
		m.closeBinding(ctx, sel)
		m.Term.Open(s.gen.PTY)
		m.Term.Notice(forcedCutDroppedNotice)
		m.evaluate(ctx, s)
		return nil
	}
	signaled, err := s.gen.terminate(ctx, m.childState, true)
	if errors.Is(err, errGenerationStopped) {
		m.closeBinding(ctx, sel)
		return nil
	}
	if !signaled && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		m.closeBinding(ctx, sel)
		if errors.Is(err, context.Canceled) {
			return nil // Run retires the still-current generation without reopening ingress.
		}
		m.Term.Open(s.gen.PTY)
		m.Term.Notice(forcedCutDroppedNotice)
		return nil
	}
	if err != nil || !signaled {
		// Unsignaled, the generation exited on its own: Run takes the ordinary-exit route, with no successor.
		m.closeBinding(ctx, sel)
		if err != nil {
			return HandoffError{Journal: s.journal, Step: "stopping the generation", Err: err}
		}
		return nil
	}
	return m.finishHandoff(ctx, s, watcher, cut, final, sel)
}

// finishHandoff continues a cut whose generation stopped and settled, within ctx's budget: it places the stopped
// version of the journal with the cut's pinned stock build sel, restores the session in the cut's successor from
// that same build and records the archive and continuation outcomes, also when a step fails. The retired
// generation's binding is released; sel becomes the successor's, or is closed when no successor runs.
//
// Example: err := m.finishHandoff(ctx, s, watcher, SealNormal, sealed, sel).
func (m Maintainer) finishHandoff(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	cut SealDecision,
	sealed ControlMessage,
	sel *stockbuild.Binding,
) error {
	// The settled predecessor's number is taken first; the generation is then detached and closed here, once, and
	// is not touched again: until a successor starts the session owns no generation, and only that number carries
	// on, to the record and the successor.
	predecessor := s.gen.Number
	if err := s.gen.Close(); err != nil {
		logger.Warnf(ctx, "omp-hosted: closing the retired generation: %v", err)
	}
	s.gen = nil
	s.releaseStock(ctx)
	id := JournalIdentity{Generation: predecessor, Journal: s.journal, SessionID: s.id, GoalID: sealed.GoalID,
		Version: s.version}
	stopped, err := stoppedTarget(s)
	if err != nil {
		m.closeBinding(ctx, sel)
		m.recordOutcome(ctx, s, id, cut, Resolution{Archive: PlaceConflict, Continuation: ContinuationNone})
		return HandoffError{Journal: s.journal, Step: "checking the stopped journal", Err: err}
	}
	id.Version = stopped
	outcome, report, err := m.place(ctx, s.journal, stopped, s.id, sel)
	if unsettled := (FamilyNotSettledError{}); errors.As(err, &unsettled) {
		// Without custody nothing is proven; what the archiver did report (a backup, a publication) is kept.
		m.closeBinding(ctx, sel)
		m.recordOutcome(ctx, s, id, cut, Resolution{Archive: PlaceFailed, Continuation: ContinuationNone,
			Location: report.Backup})
		m.Term.Notice(manualRecoveryNotice(s.journal, report, recoveryUnproven))
		return HandoffError{Journal: s.journal, Step: "settling the placement attempt", Err: err}
	}
	anchor, proven := placementReceipt(outcome, report, s.journal, s.id, stopped)
	if !proven {
		// Nothing positively says where the journal stands: no automatic start on it, and no placed claim. Only a
		// settled conflict for exactly this journal, session and stopped version is a conflict, in the record, the
		// error and the notice alike; anything else is an unproven failure.
		m.closeBinding(ctx, sel)
		kind := recoveryOf(outcome, report, s.journal, s.id, stopped)
		archive := PlaceFailed
		if kind != recoveryUnproven {
			archive = PlaceConflict
		}
		m.recordOutcome(ctx, s, id, cut, Resolution{Archive: archive, Continuation: ContinuationNone,
			Location: report.Backup})
		m.Term.Notice(manualRecoveryNotice(s.journal, report, kind))
		if kind != recoveryUnproven {
			return HandoffError{Journal: s.journal, Step: "placing the journal", Err: PlaceConflictError{Reason: report.Reason}}
		}
		return HandoffError{Journal: s.journal, Step: "placing the journal", Err: PlaceUnprovenError{
			Journal: s.journal, Backup: report.Backup, Cause: placeFailureText(report, err)}}
	}
	// A proven receipt is a durable placement or a positively guarded original.
	notice := ""
	if outcome == PlaceNotCompactable {
		// A guarded refusal (its receipt names the backup): no automatic cut of this file again until it grew by
		// maintenanceSize.
		s.refuse(stopped)
		notice = "omp-hosted: " + refusalText(report.Refusal) + " (" + placeFailureText(report, err) + "); the " +
			"original is kept, backed up at " + report.Backup + ", and the bound stays unmet; it is retried once it " +
			"reaches " + strconv.FormatInt(stopped.Size+maintenanceSize, 10) + " bytes"
	}
	switch cut {
	case SealForced:
		notice = joinNotice(notice, forcedSealNotice)
	case SealForcedGoal:
		notice = joinNotice(notice, "omp-hosted: the goal was cut mid-step at 200 MiB and continues from the journal")
	}
	continuation, err := m.restore(ctx, s, watcher, cut, predecessor, sealed, notice, sel, anchor)
	if err != nil && continuation == ContinuationNone {
		// A successor that did not take over is no restored session, whatever the archive did.
		continuation = ContinuationFailed
	}
	m.recordOutcome(ctx, s, id, cut, Resolution{Archive: outcome, Size: anchor.Size, Continuation: continuation,
		Location: report.Backup})
	return err
}

// refusalText describes a guarded refusal by its kind: a journal with no smaller form, or a candidate the verifier
// rejected.
//
// Example: refusalText(RefusalRejected) is "the verifier rejected the compacted journal".
func refusalText(r Refusal) string {
	switch r {
	case RefusalRejected:
		return "the verifier rejected the compacted journal"
	default:
		return "the journal is not compactable"
	}
}

// closeBinding closes a cut's binding that no successor took.
//
// Example: m.closeBinding(ctx, sel).
func (m Maintainer) closeBinding(
	ctx context.Context,
	b *stockbuild.Binding,
) {
	if err := b.Close(); err != nil {
		logger.Warnf(ctx, "omp-hosted: closing a cut's stock binding: %v", err)
	}
}

// namesAttachment reports whether sample names the current attachment: its journal, session and stream.
//
// Example: if !namesAttachment(status, s) { the sample is stale }.
func namesAttachment(
	sample ControlMessage,
	s *session,
) bool {
	return sample.SessionFile == s.journal && sample.SessionID == s.id && sample.Conn == s.conn
}

// sameCut reports whether the sample taken after the seal still supports cut as decided from before: the same
// attachment, and for a goal cut the same active goal (quiet again for a quiet cut); a non-goal cut needs a goal
// that is not active or unknown.
//
// Example: if !sameCut(cut, before, sealed, s) { reopen ingress }.
func sameCut(
	cut SealDecision,
	before ControlMessage,
	sealed ControlMessage,
	s *session,
) bool {
	if !namesAttachment(before, s) || !namesAttachment(sealed, s) || sealed.Goal != before.Goal {
		return false
	}
	// A settled session writes nothing: its branch leaf must not have moved. A busy one moves it all the time.
	if (cut == SealNormal || cut == SealQuiet) && (sealed.LeafID == "" || sealed.LeafID != before.LeafID) {
		return false
	}
	goal := ParseGoalStatus(sealed.Goal)
	switch cut {
	case SealQuiet:
		return goal == GoalActive && sealed.GoalID != "" && sealed.GoalID == before.GoalID && readinessOf(sealed).quiet()
	case SealForcedGoal:
		return goal == GoalActive && sealed.GoalID != "" && sealed.GoalID == before.GoalID
	case SealNormal:
		return (goal == GoalInactive || goal == GoalPaused) && readinessOf(sealed).quiet()
	default:
		return goal == GoalInactive || goal == GoalPaused
	}
}

// placeFailureText describes a placement that left the original in place.
//
// Example: placeFailureText(report, err) is "not compactable: no summarized compaction".
func placeFailureText(
	report PlaceReport,
	err error,
) string {
	switch {
	case err != nil:
		return err.Error()
	case report.Reason != "":
		return report.Reason
	default:
		return "placement failed"
	}
}

// joinNotice joins two notices.
//
// Example: joinNotice("", b) is b.
func joinNotice(
	a string,
	b string,
) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// sample sends a status request and waits for its answer from the current generation, ignoring other messages.
//
// Example: msg, err := m.sample(ctx, s).
func (m Maintainer) sample(
	ctx context.Context,
	s *session,
) (ControlMessage, error) {
	// A sample owns a fresh request: an earlier pending one, if any, is superseded. Its answer is bounded like any
	// status request's, inside the caller's own deadline.
	seq := s.newSeq()
	s.seq = seq
	answerCtx, cancel := context.WithTimeout(ctx, controlAnswerTimeout)
	defer cancel()
	err := m.Control.Send(answerCtx, s.conn, ControlMessage{Op: OpStatus, Seq: seq})
	var msg ControlMessage
	if err == nil {
		msg, err = m.await(answerCtx, s, true,
			// The callback accepts only the answer to this sample's own request.
			//
			// Example: a status answer carrying seq.
			func(msg ControlMessage) bool { return msg.Op == OpStatus && msg.Seq == seq })
	}
	s.seq = 0
	// The bridge's health has one owner: a lost stream, a failed send or an unanswered request is reported here too.
	if err != nil && ctx.Err() == nil && !errors.As(err, &SessionSwitchedError{}) &&
		!errors.As(err, &GenerationExitedError{}) && !errors.Is(err, errGenerationStopped) {
		m.bridgeUnavailable(ctx, s, "the bridge did not answer a sample: "+err.Error())
	}
	return msg, err
}

// place runs `session-archive place` on the stopped version of journal, read now that its writer is gone, with
// the stock binary for verification.
//
// Example: outcome, report, err := m.place(ctx, journal, stopped, s.id, sel).
func (m Maintainer) place(
	ctx context.Context,
	journal string,
	stopped unmetrecord.Version,
	sessionID SessionID,
	sel *stockbuild.Binding,
) (PlaceOutcome, PlaceReport, error) {
	expect := strconv.FormatUint(stopped.Dev, 10) + ":" + strconv.FormatUint(stopped.Ino, 10) + ":" +
		strconv.FormatInt(stopped.Size, 10) + ":" + strconv.FormatInt(stopped.ModNs, 10)
	var err error
	wait := m.budget() / 4
	if deadline, ok := ctx.Deadline(); ok {
		wait = time.Until(deadline) / 4
	}
	cmd := exec.CommandContext(ctx, m.Host.Archive, "place", "-path", journal, "-expect", expect, "-session", string(sessionID),
		"-omp", sel.Path,
		"-omp-fd", strconv.Itoa(stockbuild.AnchoredFD), "-omp-witness", sel.Witness(), "-lock-wait", wait.String())
	cmd.ExtraFiles = []*os.File{sel.File()}
	leaf, err := m.Host.Scope.Leaf("place")
	if err != nil {
		return PlaceFailed, PlaceReport{}, err
	}
	cmd.SysProcAttr = leaf.Attach(&syscall.SysProcAttr{})
	// Parent-owned capture: Wait reaps the archiver without waiting for a descendant that inherited its output to
	// close it; the leaf's settlement, not the streams' EOF, ends the attempt.
	stdout, stdoutW, err := startCapture(ctx, placeStdoutLimit)
	if err != nil {
		return PlaceFailed, PlaceReport{}, errors.Join(err, leaf.Close())
	}
	stderr, stderrW, err := startCapture(ctx, placeStderrLimit)
	if err != nil {
		return PlaceFailed, PlaceReport{}, errors.Join(err, stdout.finish(), stdoutW.Close(), leaf.Close())
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	err = cmd.Start()
	if closeErr := errors.Join(stdoutW.Close(), stderrW.Close()); closeErr != nil {
		logger.Warnf(ctx, "omp-hosted: closing the placement capture's write ends: %v", closeErr)
	}
	if err == nil {
		err = cmd.Wait()
	}
	settleErr := settleLeaf(ctx, leaf)
	if captureErr := errors.Join(stdout.finish(), stderr.finish()); captureErr != nil {
		logger.Warnf(ctx, "omp-hosted: placement capture: %v", captureErr)
	}
	code := 0
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
	default:
		return PlaceFailed, PlaceReport{}, errors.Join(err, settleErr)
	}
	outcome, report, parseErr := ParsePlaceResult(stdout.Report(), code)
	if settleErr != nil {
		// An unsettled family proves nothing, but what the report observed (a backup, a publication) is kept.
		return PlaceFailed, report, settleErr
	}
	if code != 0 && outcome == PlaceFailed && parseErr == nil {
		parseErr = PlaceCommandError{Err: err, Stderr: stderr.Text()}
	}
	return outcome, report, parseErr
}

// restore starts the cut's successor on the journal with the predecessor's runtime options, waits until its
// extension reports the same journal and session, continues the goal after a goal cut (continueGoal), and only then
// reopens ingress. A successor that does not report back, writes another journal or whose goal continuation was not
// confirmed is retired without ever receiving ingress, and the handoff fails with the journal's path; nothing is
// armed again. The predecessor's draft and the notice reach the successor's composer and UI (after a goal cut, the
// draft waits for the first continuation). It returns the goal's continuation outcome.
//
// The successor execs the cut's binding sel, which becomes the session's binding once it started.
//
// Example: continuation, err := m.restore(ctx, s, watcher, SealNormal, 1, sealed, notice, sel, anchor).
func (m Maintainer) restore(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	cut SealDecision,
	predecessor GenerationNumber,
	sealed ControlMessage,
	notice string,
	sel *stockbuild.Binding,
	anchor unmetrecord.Version,
) (ContinuationOutcome, error) {
	successor := SuccessorFor(cut)
	// The full receipted version, checked right before launch; afterwards only the file identity carries on, since
	// the successor appends.
	info, err := os.Stat(s.journal)
	if err == nil && unmetrecord.VersionOf(info) != anchor {
		err = JournalReplacedError{Journal: s.journal}
	}
	if err != nil {
		m.closeBinding(ctx, sel)
		return ContinuationNone, HandoffError{Journal: s.journal, Step: "reading the placed journal", Err: err}
	}
	// The goal's stopped branch and accounting come from the checked stopped journal before any successor runs.
	var stopped StoppedGoal
	if successor == SuccessorGoalRestore {
		if stopped, err = StoppedBranch(s.journal, identityOf(info), info.Size(), s.id, sealed.LeafID, sealed.GoalID); err != nil {
			m.closeBinding(ctx, sel)
			return ContinuationNone, HandoffError{Journal: s.journal, Step: "reading the stopped goal branch", Err: err}
		}
	}
	g, err := m.start(ctx, predecessor+1, successor.Args(m.Host.Runtime, s.journal), sel)
	if err != nil {
		m.closeBinding(ctx, sel)
		return ContinuationNone, HandoffError{Journal: s.journal, Step: "starting the successor", Err: err}
	}
	s.stock = sel
	journal, id, record := s.journal, s.id, s.record
	s.gen = g
	fail := func(step string, cause error) (ContinuationOutcome, error) {
		// The budget may be spent by now; retirement has its own bound.
		retireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*retireGrace)
		defer cancel()
		_, err := g.terminate(retireCtx, m.childState, false)
		return ContinuationFailed, errors.Join(HandoffError{Journal: journal, Step: step, Err: cause}, err)
	}
	hello, err := m.awaitHello(ctx, g)
	switch {
	case err != nil:
		return fail("waiting for the restored session", err)
	case hello.SessionFile != journal || hello.SessionID != id:
		return fail("restoring the session", ForkError{Journal: hello.SessionFile})
	}
	// The successor must report the receipted file itself: its own appends change the size, never the inode.
	if live := liveIdentity(hello); live.Dev != anchor.Dev || live.Ino != anchor.Ino {
		return fail("restoring the session", JournalReplacedError{Journal: journal})
	}
	s.record = nil
	m.attach(ctx, s, watcher, hello)
	s.record = record
	continuation := ContinuationNone
	if successor == SuccessorGoalRestore {
		continuation = m.continueGoal(ctx, s, watcher, predecessor, cut, sealed.GoalID, stopped, identityOf(info), info.Size())
		if continuation == ContinuationFailed {
			return fail("continuing the goal", GoalRestoreError{GoalID: string(sealed.GoalID), Reason: "no confirmed resume"})
		}
	}
	if err := sel.Check(); err != nil {
		return fail("opening the restored session", err)
	}
	m.Term.Open(g.PTY)
	// The staged draft goes back to an empty editor only after an admitted continuation (or with no goal to
	// continue); after a gate it is only shown, so stock's own continuation and composer stay untouched.
	text := sealed.Draft
	if continuation == ContinuationGated && text != "" {
		notice = joinNotice(notice, "omp-hosted: the goal is paused by stock's own gate; your unsent draft was: "+text)
		text = ""
	}
	if text != "" || notice != "" {
		draft := ControlMessage{Op: OpDraft, Text: text, Notice: notice}
		if err := m.Control.Send(ctx, s.conn, draft); err != nil {
			m.Term.Notice(notice)
		}
	}
	return continuation, nil
}

// awaitHello waits for generation g's first report.
//
// Example: hello, err := m.awaitHello(ctx, g).
func (m Maintainer) awaitHello(
	ctx context.Context,
	g *Generation,
) (ControlMessage, error) {
	for {
		if err := m.handleWaitStop(g, false); err != nil {
			return ControlMessage{}, err
		}
		select {
		case <-m.childState:
		case msg := <-m.Control.Events():
			if msg.Generation == g.Number && msg.Op == OpHello {
				return msg, nil
			}
		case <-g.Exited():
			return ControlMessage{}, GenerationExitedError{Number: g.Number}
		case <-ctx.Done():
			return ControlMessage{}, ctx.Err()
		}
	}
}

// abandon ends the run after a handoff failure that leaves no generation to continue: it reopens nothing and
// returns a failure status with the handoff error. A generation the session still owns (a failed successor, or a
// predecessor a handoff never detached) is settled and closed, and its cleanup failures are reported; a detached
// predecessor was closed by its handoff and is no longer the session's.
//
// Example: return m.abandon(ctx, s, err).
func (m Maintainer) abandon(
	ctx context.Context,
	s *session,
	err error,
) (int, error) {
	m.sealOrLog(ctx)
	if s.gen == nil {
		return 1, err
	}
	settleErr := s.gen.Settle(ctx, retireGrace)
	return 1, errors.Join(err, settleErr, s.gen.Close())
}

// initialArgs adds the storage-only intent exclusively to the paired candidate's bare startup.
//
// Example: m.initialArgs() leaves an explicit --continue untouched.
func (m Maintainer) initialArgs() []string {
	if hostedCandidate && len(m.Host.Args) == 0 {
		return []string{"--hosted-auto-resume"}
	}
	return m.Host.Args
}

// start starts generation number with args in the hosted store, with the extension and the control socket.
//
// Example: g, err := m.start(ctx, 2, []string{"--restore", path}).
func (m Maintainer) start(
	ctx context.Context,
	number GenerationNumber,
	args []string,
	stock *stockbuild.Binding,
) (*Generation, error) {
	leaf, err := m.Host.Scope.Leaf("gen-" + strconv.Itoa(int(number)))
	if err != nil {
		return nil, err
	}
	env := append(os.Environ(), controlEnv+"="+m.Control.Path)
	if hostedCandidate {
		env = append(env, "OMP_HOSTED_LAUNCH_CWD="+m.launchCwd, "OMP_HOSTED_SESSION_DIR="+m.Host.SessionDir)
	}
	g, err := StartGeneration(ctx, GenerationSpec{
		Number: number,
		Stock:  stock,
		Args:   m.Host.generationArgs(m.Extension, args),
		Env:    env,
		Size:   m.Term.Size(),
		Leaf:   leaf,
	}, m.Term.Output())
	if err != nil {
		return nil, errors.Join(err, leaf.Close())
	}
	return g, nil
}

// settleLeaf ends a placement attempt's family: once the archiver exited, its leaf, the verifier's resumes
// included, must empty; at the budget's deadline or after settleGrace it is killed, and a family still alive
// settleGrace later, or a kill that fails, is a FamilyNotSettledError. A settled leaf is removed; a removal failure
// is only logged.
//
// Example: if err := settleLeaf(ctx, leaf); err != nil { no successor }.
func settleLeaf(
	ctx context.Context,
	leaf *Leaf,
) error {
	wait, cancel := context.WithTimeout(ctx, settleGrace)
	err := leaf.WaitEmpty(wait)
	cancel()
	if err != nil {
		if err := leaf.Kill(); err != nil {
			return FamilyNotSettledError{Leaf: leaf.Path, Err: err}
		}
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleGrace)
		defer cancel()
		if err := leaf.WaitEmpty(wait); err != nil {
			return FamilyNotSettledError{Leaf: leaf.Path, Err: err}
		}
	}
	// The family is gone: failing to remove its empty leaf is cleanup, not custody.
	if err := leaf.Close(); err != nil {
		logger.Warnf(ctx, "omp-hosted: removing the settled placement leaf: %v", err)
	}
	return nil
}

// stoppedTarget reads the stopped journal once, after the family settled, through one descriptor: it must still be
// the regular file the generation was last seen writing (same device and inode) and carry this session's header;
// anything else at the path is a StoppedTargetError, found before any I/O that could block. The version it
// returns, read from that descriptor, is the one placement acts on and the record reports.
//
// Example: stopped, err := stoppedTarget(s).
func stoppedTarget(s *session) (_ unmetrecord.Version, _err error) {
	info, err := os.Lstat(s.journal)
	if err != nil {
		return unmetrecord.Version{}, err
	}
	if !info.Mode().IsRegular() || !sameFile(unmetrecord.VersionOf(info), s.version) {
		return unmetrecord.Version{}, StoppedTargetError{Journal: s.journal}
	}
	f, err := os.OpenFile(s.journal, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return unmetrecord.Version{}, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()
	info, err = f.Stat()
	if err != nil {
		return unmetrecord.Version{}, err
	}
	v := unmetrecord.VersionOf(info)
	if !info.Mode().IsRegular() || !sameFile(v, s.version) {
		return unmetrecord.Version{}, StoppedTargetError{Journal: s.journal}
	}
	id, err := sessionHeader(f)
	if err != nil {
		return unmetrecord.Version{}, err
	}
	if SessionID(id) != s.id {
		return unmetrecord.Version{}, StoppedTargetError{Journal: s.journal}
	}
	return v, nil
}

// sameFile reports whether a and b are versions of one file: the same device and inode.
//
// Example: if sameFile(v, s.version) { the writer's journal }.
func sameFile(
	a unmetrecord.Version,
	b unmetrecord.Version,
) bool {
	return a.Ino != 0 && a.Dev == b.Dev && a.Ino == b.Ino
}

// StoppedTargetError is a stopped journal path that now holds another file than the one its generation wrote.
//
// Example: StoppedTargetError{Journal: "/h/p/x.jsonl"}.
type StoppedTargetError struct {
	Journal string
}

// Error names the journal.
//
// Example: `"/h/p/x.jsonl" is no longer the file its session wrote`.
func (e StoppedTargetError) Error() string {
	return strconv.Quote(e.Journal) + " is no longer the file its session wrote"
}

// joinClose closes g and returns err joined with the close failure, so neither is lost.
//
// Example: return code, joinClose(err, g).
func joinClose(
	err error,
	g *Generation,
) error {
	return errors.Join(err, g.Close())
}

// HandoffError is a handoff step that failed with the journal in a known place.
//
// Example: HandoffError{Journal: "/h/p/x.jsonl", Step: "placing the journal", Err: err}.
type HandoffError struct {
	Journal string
	Step    string
	Err     error
}

// Error names the step, the journal and the cause.
//
// Example: `placing the journal "/h/p/x.jsonl": conflict: lease held`.
func (e HandoffError) Error() string {
	return e.Step + " " + strconv.Quote(e.Journal) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &PlaceConflictError{}).
func (e HandoffError) Unwrap() error {
	return e.Err
}

// SessionSwitchedError is a wait that ended because the generation switched to another session.
//
// Example: SessionSwitchedError{Journal: "/h/p/y.jsonl"}.
type SessionSwitchedError struct {
	Journal string
}

// Error names the new journal.
//
// Example: `session switched to "/h/p/y.jsonl"`.
func (e SessionSwitchedError) Error() string {
	return "session switched to " + strconv.Quote(e.Journal)
}

// ForkError is a successor that writes another journal than the one it was started on.
//
// Example: ForkError{Journal: "/h/p/y.jsonl"}.
type ForkError struct {
	Journal string
}

// Error names the journal the successor writes.
//
// Example: `the successor writes "/h/p/y.jsonl"; another omp may hold the session`.
func (e ForkError) Error() string {
	return "the successor writes " + strconv.Quote(e.Journal) + "; another omp may hold the session"
}

// PlaceCommandError is a `session-archive place` run that failed without a report, with its stderr.
//
// Example: PlaceCommandError{Err: exitErr, Stderr: "run lock held"}.
type PlaceCommandError struct {
	Err    error
	Stderr string
}

// Error names the failure and what the archiver printed.
//
// Example: "exit status 1: run lock held".
func (e PlaceCommandError) Error() string {
	if e.Stderr == "" {
		return e.Err.Error()
	}
	return e.Err.Error() + ": " + e.Stderr
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &exitErr).
func (e PlaceCommandError) Unwrap() error {
	return e.Err
}

// PlaceConflictError is a placement that found the stopped journal held or changed by someone else.
//
// Example: PlaceConflictError{Reason: "live: lease held"}.
type PlaceConflictError struct {
	Reason string
}

// Error names the reason.
//
// Example: "conflict: live: lease held".
func (e PlaceConflictError) Error() string {
	return "conflict: " + e.Reason
}

// PlaceReportError is a placement whose exit status promised a report that does not parse.
//
// Example: PlaceReportError{ExitCode: 0, Err: err}.
type PlaceReportError struct {
	ExitCode int
	Err      error
}

// Error names the status and the cause.
//
// Example: "place report (exit 0): unexpected end of JSON input".
func (e PlaceReportError) Error() string {
	return "place report (exit " + strconv.Itoa(e.ExitCode) + "): " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &syntaxErr).
func (e PlaceReportError) Unwrap() error {
	return e.Err
}

// GenerationExitedError is a generation that exited while the handoff waited on it.
//
// Example: GenerationExitedError{Number: 2}.
type GenerationExitedError struct {
	Number GenerationNumber
}

// Error names the generation.
//
// Example: "generation 2 exited".
func (e GenerationExitedError) Error() string {
	return "generation " + strconv.Itoa(int(e.Number)) + " exited"
}

// statusDeadline fires when the pending status request s.seq is due; nil, which never fires, when none is pending.
//
// Example: case <-statusDeadline(s).
func statusDeadline(s *session) <-chan time.Time {
	if s.seq == 0 {
		return nil
	}
	return time.After(time.Until(s.seqDeadline))
}

// terminated ends hosting after an external termination: the generation is retired once, by its own bounded
// retirement on a context the termination does not cancel, and nothing is placed or restarted.
//
// Example: return 1, m.terminated(ctx, s).
func (m Maintainer) terminated(
	ctx context.Context,
	s *session,
) error {
	m.sealOrLog(ctx)
	retireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retireGrace+2*settleGrace)
	defer cancel()
	_, err := s.gen.terminate(retireCtx, m.childState, false)
	return errors.Join(ctx.Err(), err, s.gen.Close())
}

// recoveryKind is what a placement that starts no successor proved about the journal: the one classification the
// record, the returned error and the operator's notice all follow.
//
// Example: recoveryHeld.
type recoveryKind uint8

const (
	// recoveryUnproven is a placement that proved nothing: a failure, a malformed or mismatched receipt, or an
	// archiver family whose custody could not be settled.
	//
	// Example: a conflict body checking another stopped version.
	recoveryUnproven recoveryKind = iota
	// recoveryConflict is a settled conflict for exactly this journal, session and stopped version, for another
	// reason than something in use.
	//
	// Example: "not the stopped session".
	recoveryConflict
	// recoveryUnknownLease is a settled exact conflict on a lease omp could not attribute: nothing is known to hold
	// the journal, and nothing is ruled out.
	//
	// Example: "live: lease held [] unknown [S]".
	recoveryUnknownLease
	// recoveryHeld is a settled exact conflict because the journal's own session is held: its lease, or its files
	// open.
	//
	// Example: `live: "/h/p/x.jsonl" is open`.
	recoveryHeld
	// recoveryDescendantHeld is a settled exact conflict because a session continuing the journal is held.
	//
	// Example: `ancestor of a live session: live: "/h/p/child.jsonl" is open`.
	recoveryDescendantHeld
)

// recoveryOf classifies a placement that started no successor: only a settled conflict naming exactly the journal,
// session and stopped version asked about is a conflict, classified further by the archiver's typed blocker.
//
// Example: kind := recoveryOf(outcome, report, s.journal, s.id, stopped).
func recoveryOf(
	outcome PlaceOutcome,
	report PlaceReport,
	journal string,
	sessionID SessionID,
	stopped unmetrecord.Version,
) recoveryKind {
	if outcome != PlaceConflict || !receiptNames(report, journal, sessionID, stopped) {
		return recoveryUnproven
	}
	switch report.Blocker {
	case archivepolicy.BlockerTarget:
		return recoveryHeld
	case archivepolicy.BlockerDescendant:
		return recoveryDescendantHeld
	case archivepolicy.BlockerUnknown:
		return recoveryUnknownLease
	default:
		return recoveryConflict
	}
}

// manualRecoveryNotice tells the user how to recover a journal whose placement started no successor, by what it
// proved: a held journal, or a held session continuing it, is to be released first; a lease omp could not attribute
// claims no holder; a settled conflict says nothing was placed; an unproven placement says only that its state is
// unproven. A publication and a backup (and restoring from it) appear only when the archiver reported them.
//
// Example: m.Term.Notice(manualRecoveryNotice(s.journal, report, kind)).
func manualRecoveryNotice(
	journal string,
	report PlaceReport,
	kind recoveryKind,
) string {
	var text, release string
	switch kind {
	case recoveryHeld:
		text = "omp-hosted: archiving " + journal + " found it held by another process (" + report.Reason + "), so " +
			"nothing was replaced and the session is not restarted"
		release = "Release whatever still holds the journal, then "
	case recoveryDescendantHeld:
		text = "omp-hosted: archiving " + journal + " found a session that continues it still in use (" +
			report.Reason + "), so nothing was replaced and the session is not restarted"
		release = "Release whatever still holds that session, then "
	case recoveryUnknownLease:
		text = "omp-hosted: archiving " + journal + " could not tell whether its session is still in use (" +
			report.Reason + "), so nothing was replaced and the session is not restarted"
	case recoveryConflict:
		text = "omp-hosted: archiving " + journal + " was refused (" + report.Reason + "), so nothing was placed and " +
			"the session is not restarted"
	default:
		text = "omp-hosted: archiving " + journal + " ended without proof of its state, so the session is not restarted"
	}
	if report.Published {
		text += "; the archiver reported the original replaced at the path"
	}
	if report.Backup != "" {
		text += "; the original is backed up at " + report.Backup
	}
	text += ". " + release + "check the journal"
	if report.Backup != "" {
		text += ", restore it from the backup if needed,"
	}
	return text + " and reopen it with `command omp --resume " + journal + "`"
}

// PlaceUnprovenError is a placement that failed after it may have replaced the journal, or without any report.
//
// Example: PlaceUnprovenError{Journal: "/h/p/x.jsonl", Backup: "/b/x.jsonl", Cause: "sync: input/output error"}.
type PlaceUnprovenError struct {
	Journal string
	Backup  string
	Cause   string
}

// Error names the journal, the cause and the backup when one was reported.
//
// Example: `placement of "/h/p/x.jsonl" is unproven (sync failed); original at "/b/x.jsonl"`.
func (e PlaceUnprovenError) Error() string {
	text := "placement of " + strconv.Quote(e.Journal) + " is unproven (" + e.Cause + ")"
	if e.Backup == "" {
		return text
	}
	return text + "; original at " + strconv.Quote(e.Backup)
}

// drainAfterExit reads what the exited generation's stream still holds, in order, up to its end, within
// settleGrace: a queued Hello (a first report or a final switch) names the journal the generation last wrote, for
// placement only; nothing restarts from it. A newer accepted stream replaces the current one, so the old stream's
// end is then no end; a Hello of that newer stream adopts it. It reports whether the current accepted stream
// reached its own clean EOF; without that (an abnormal end, or none by the deadline) nothing is placed.
//
// Example: if m.drainAfterExit(ctx, s, watcher) { m.placeAfterExit(ctx, s, err) }.
func (m Maintainer) drainAfterExit(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
) bool {
	ctx, cancel := context.WithTimeout(ctx, settleGrace)
	defer cancel()
	// A switch already taken off the stream comes before what the stream still holds.
	if hello := s.switched; hello != nil {
		s.switched = nil
		m.attach(ctx, s, watcher, *hello)
	}
	for {
		select {
		case msg := <-m.Control.Events():
			switch {
			case msg.Op == OpClosed && s.conn != 0 && msg.Conn == s.conn && m.Control.Accepted() == s.conn:
				return msg.CleanEOF
			case msg.Op == OpHello && msg.Generation == s.gen.Number && msg.Conn >= s.conn:
				m.attach(ctx, s, watcher, msg)
			}
		case <-ctx.Done():
			return false
		}
	}
}

// inHostedStore reports whether journal lies directly in this project's hosted session store: its directory, read
// with symlinks resolved, is the store, and the name itself is a regular file there, not an alias of another file
// (a name not yet materialized stays pending; acting on it needs the file). An unreadable path is outside.
//
// Example: if !m.inHostedStore(hello.SessionFile) { leave it to stock }.
func (m Maintainer) inHostedStore(journal string) bool {
	dir, err := filepath.EvalSymlinks(filepath.Dir(journal))
	if err != nil {
		return false
	}
	store, err := filepath.EvalSymlinks(m.Host.SessionDir)
	if err != nil || dir != store {
		return false
	}
	info, err := os.Lstat(journal)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true
	case err != nil:
		return false
	default:
		return info.Mode().IsRegular()
	}
}

// sealOrLog seals terminal input where nothing more is authorized by the seal (an exit or the end of hosting); a
// fence failure is only logged.
//
// Example: m.sealOrLog(ctx).
func (m Maintainer) sealOrLog(ctx context.Context) {
	if err := m.Term.Seal(); err != nil {
		logger.Warnf(ctx, "omp-hosted: %v", err)
	}
}

// placementReceipt checks the archiver's report for the journal, session and stopped version it was asked about:
// a placed outcome needs publication, no unchanged claim and the placed file's full identity, which the successor
// is anchored to; a not_compactable outcome needs the positive guarded receipt of a completed refusal (unchanged,
// unpublished, an independent backup, no contradicting result), whose anchor is the stopped version. Every other
// outcome, a failure included, proves nothing.
//
// Example: anchor, proven := placementReceipt(outcome, report, s.journal, s.id, stopped).
func placementReceipt(
	outcome PlaceOutcome,
	report PlaceReport,
	journal string,
	sessionID SessionID,
	stopped unmetrecord.Version,
) (unmetrecord.Version, bool) {
	if !receiptNames(report, journal, sessionID, stopped) {
		return unmetrecord.Version{}, false
	}
	switch outcome {
	case PlacePlaced:
		// The receipted result must be the file at the path now, exactly.
		result, err := unmetrecord.ParseVersion(report.Result)
		if err != nil || !report.Published || report.Unchanged {
			return unmetrecord.Version{}, false
		}
		info, err := os.Stat(journal)
		return result, err == nil && unmetrecord.VersionOf(info) == result
	case PlaceNotCompactable:
		guarded := report.Unchanged && !report.Published && report.Backup != "" && report.Refusal != RefusalNone &&
			(report.Result == "" || report.Result == report.Checked)
		return stopped, guarded
	default:
		return unmetrecord.Version{}, false
	}
}

// receiptNames reports whether report is a body agreeing with its exit status about exactly the journal, session
// and stopped version the placement was asked about.
//
// Example: if receiptNames(report, s.journal, s.id, stopped) { the conflict is this journal's }.
func receiptNames(
	report PlaceReport,
	journal string,
	sessionID SessionID,
	stopped unmetrecord.Version,
) bool {
	if !report.Known || report.Path != journal || report.Session != string(sessionID) {
		return false
	}
	checked, err := unmetrecord.ParseVersion(report.Checked)
	return err == nil && checked == stopped
}
