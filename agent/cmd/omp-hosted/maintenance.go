package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"github.com/fsnotify/fsnotify"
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

	// placeExitNotCompactable and placeExitConflict are session-archive place's exit statuses for its non-placed
	// outcomes (0 is placed; anything else is a failure).
	//
	// Example: exit status 3 means the original was kept.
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
	// PlaceFailed is a placement that failed; the original is in place.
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

// PlaceReport is the JSON line `session-archive place` prints.
//
// Example: {"outcome":"placed","path":"/h/p/x.jsonl","backup":"/b/hosted-sessions/p/x.jsonl","size":4194304}.
type PlaceReport struct {
	Path      string `json:"path"`
	Backup    string `json:"backup"`
	Size      int64  `json:"size"`
	Preferred bool   `json:"preferred"`
	Reason    string `json:"reason"`
}

// ParsePlaceResult reads a placement's outcome from its exit status and stdout: the status decides the outcome,
// and the report is required for every outcome but a failure.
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
		return PlaceFailed, PlaceReport{}, nil
	}
	var report PlaceReport
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &report); err != nil {
		return PlaceFailed, PlaceReport{}, PlaceReportError{ExitCode: exitCode, Err: err}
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
	// Overlay is the enrolled generations' stock config overlay (mode control for the goal fence).
	Overlay string
	// UnmetDir holds the unmet-bound records.
	UnmetDir string
}

// session is the maintainer's state about the current generation.
//
// Example: session{gen: g, journal: "/h/p/x.jsonl"}.
type session struct {
	gen *Generation
	// journal and id are what the generation's extension last reported it writes.
	journal string
	id      string
	// oversize reports a journal above maintenanceSize in this episode.
	oversize bool
	trigger  SizeTrigger
	size     int64
	// seq is the sequence number of the status request whose answer is awaited; 0 for none.
	seq int
	// unmet marks a journal whose bound this run cannot meet (irreducible or a failed placement): it is reported
	// once and not retried, so maintenance never loops.
	unmet bool
	// record is the unmet-bound record of a deferred session, or of a cut that has not proven the bound.
	record *UnmetBound
	// closing is a quiet cut whose native shutdown the generation committed to; its exit continues the handoff.
	closing *committedCut
}

// committedCut is a quiet cut after stock accepted the shutdown request: the cut and the sample taken under seal.
//
// Example: s.closing = &committedCut{Cut: SealNormal, Sealed: sealed}.
type committedCut struct {
	Cut    SealDecision
	Sealed ControlMessage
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
	g, err := m.start(ctx, 1, m.Host.Args)
	if err != nil {
		return 1, err
	}
	m.Term.Open(g.PTY)
	s := &session{gen: g}
	for {
		select {
		case <-s.gen.Exited():
			m.Term.Seal()
			err := s.gen.Settle(ctx, settleGrace)
			if s.closing != nil && err == nil {
				if err := m.finishHandoff(ctx, s, watcher, *s.closing); err != nil {
					return m.abandon(ctx, s, err)
				}
				continue
			}
			m.placeAfterExit(ctx, s, err)
			return s.gen.ExitCode(), joinClose(err, s.gen)
		case msg := <-m.Control.Events():
			if err := m.onMessage(ctx, s, watcher, msg); err != nil {
				return m.abandon(ctx, s, err)
			}
		case ev := <-watcher.Events:
			if ev.Name == s.journal {
				m.evaluate(ctx, s)
			}
		case err := <-watcher.Errors:
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				logger.Warnf(ctx, "omp-hosted: journal watch: %v", err)
			}
			m.evaluate(ctx, s)
		case <-ctx.Done():
			return 1, ctx.Err()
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
	if msg.Generation != s.gen.Number {
		return nil
	}
	switch msg.Op {
	case OpHello:
		m.attach(ctx, s, watcher, msg)
		m.evaluate(ctx, s)
		return nil
	case OpChanged:
		if s.oversize && s.closing == nil {
			m.requestStatus(ctx, s)
		}
		return nil
	case OpStatus:
		if msg.Seq != s.seq || !s.oversize || s.closing != nil {
			return nil
		}
		s.seq = 0
		return m.decide(ctx, s, watcher, msg)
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
	if hello.SessionFile == s.journal {
		s.id = hello.SessionID
		return
	}
	if s.journal != "" {
		_ = watcher.Remove(filepath.Dir(s.journal))
	}
	if s.record != nil {
		if err := s.record.Retire(m.UnmetDir, "session switched to "+hello.SessionFile); err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
		}
	}
	*s = session{gen: s.gen, journal: hello.SessionFile, id: hello.SessionID}
	if s.journal == "" {
		return
	}
	if err := watcher.Add(filepath.Dir(s.journal)); err != nil {
		logger.Warnf(ctx, "omp-hosted: watching %q: %v", s.journal, err)
	}
}

// evaluate reads the journal's size and starts or ends an oversize episode; it asks for a sample whenever the
// journal is oversized and no answer is awaited.
//
// Example: m.evaluate(ctx, s) after a write event.
func (m Maintainer) evaluate(
	ctx context.Context,
	s *session,
) {
	if s.journal == "" || s.unmet || s.closing != nil {
		return
	}
	info, err := os.Stat(s.journal)
	if err != nil {
		return
	}
	s.size = info.Size()
	s.trigger = TriggerFor(s.size)
	if s.record != nil && s.record.CurrentSize != s.size {
		if _, err := s.record.Grow(m.UnmetDir, s.size); err != nil {
			logger.Warnf(ctx, "omp-hosted: unmet-bound record: %v", err)
		}
	}
	s.oversize = s.trigger != TriggerNone
	if s.oversize && s.seq == 0 {
		m.requestStatus(ctx, s)
	}
}

// requestStatus asks the generation for a fresh sample.
//
// Example: m.requestStatus(ctx, s).
func (m Maintainer) requestStatus(
	ctx context.Context,
	s *session,
) {
	s.seq++
	if err := m.Control.Send(ControlMessage{Op: OpStatus, Seq: s.seq}); err != nil {
		logger.Warnf(ctx, "omp-hosted: status request: %v", err)
	}
}

// decide acts on a fresh sample: wait, defer a busy session with its unmet-bound record, or cut.
//
// Example: err := m.decide(ctx, s, watcher, status).
func (m Maintainer) decide(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	status ControlMessage,
) error {
	decision := DecideSeal(readinessOf(status), s.trigger)
	switch decision {
	case SealNotNeeded, SealWait:
		return nil
	case SealDefer:
		m.deferBusy(ctx, s, status)
		return nil
	case SealNormal, SealQuiet:
		m.quietCut(ctx, s, decision, status)
		return nil
	default:
		return m.forcedCut(ctx, s, watcher, decision, status)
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
	m.Term.Seal()
	sealed, err := m.sample(ctx, s)
	if err != nil || !sameCut(cut, before, sealed, s) {
		m.Term.Open(s.gen.PTY)
		return ControlMessage{}, false
	}
	return sealed, true
}

// quietCut takes a cut at a quiet point: under seal it confirms the quiet sample, fences an active goal, and asks
// the extension for stock's own settled shutdown, which makes the final admission check. A refusal before stock
// committed reopens ingress and the session goes on. Once stock committed, ingress reopens too, so a genuine close
// prompt stays answerable through stock's own UI, and the generation's actual exit continues the handoff
// (finishHandoff); nothing signals the still-live generation, however long its exit takes.
//
// Example: m.quietCut(ctx, s, SealNormal, status).
func (m Maintainer) quietCut(
	ctx context.Context,
	s *session,
	cut SealDecision,
	before ControlMessage,
) {
	ctx, cancel := context.WithTimeout(ctx, handoffBudget)
	defer cancel()
	sealed, ok := m.sealAndConfirm(ctx, s, cut, before)
	if !ok {
		return
	}
	if cut == SealQuiet && !m.fence(ctx, s, sealed.GoalID) {
		m.Term.Open(s.gen.PTY)
		return
	}
	committed, err := m.quietShutdown(ctx, s)
	if err != nil || !committed {
		if cut == SealQuiet {
			_ = m.Control.Send(ControlMessage{Op: OpUnfence})
		}
		m.Term.Open(s.gen.PTY)
		return
	}
	s.closing = &committedCut{Cut: cut, Sealed: sealed}
	m.Term.Open(s.gen.PTY)
	m.Term.Notice("omp-hosted: closing this session at a quiet point to archive its journal; it reopens here")
}

// quietShutdown asks the extension to recheck quiet and request stock's settled shutdown, and waits for its answer:
// committed means stock accepted the request; false is a refusal before that point.
//
// Example: committed, err := m.quietShutdown(ctx, s).
func (m Maintainer) quietShutdown(
	ctx context.Context,
	s *session,
) (bool, error) {
	s.seq++
	seq := s.seq
	if err := m.Control.Send(ControlMessage{Op: OpQuietShutdown, Seq: seq}); err != nil {
		return false, err
	}
	for {
		select {
		case msg := <-m.Control.Events():
			if msg.Generation == s.gen.Number && msg.Op == OpShutdownAnswer && msg.Seq == seq {
				s.seq = 0
				return msg.OK, nil
			}
		case <-s.gen.Exited():
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// forcedCut takes the ceiling's busy cut: under seal it confirms the fresh known target, warns, stops the
// generation (SIGTERM, then SIGKILL of the family: the only cut that may signal live work) and finishes the
// handoff.
//
// Example: err := m.forcedCut(ctx, s, watcher, SealForced, status).
func (m Maintainer) forcedCut(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	cut SealDecision,
	before ControlMessage,
) error {
	ctx, cancel := context.WithTimeout(ctx, handoffBudget)
	defer cancel()
	sealed, ok := m.sealAndConfirm(ctx, s, cut, before)
	if !ok {
		return nil
	}
	switch cut {
	case SealForced:
		m.Term.Notice(forcedSealWarning)
	case SealForcedGoal:
		m.Term.Notice(forcedGoalWarning)
	}
	if err := m.Control.Send(ControlMessage{Op: OpShutdown}); err != nil {
		logger.Warnf(ctx, "omp-hosted: shutdown request: %v", err)
	}
	if err := s.gen.Settle(ctx, retireGrace); err != nil {
		return HandoffError{Journal: s.journal, Step: "stopping the generation", Err: err}
	}
	return m.finishHandoff(ctx, s, watcher, committedCut{Cut: cut, Sealed: sealed})
}

// finishHandoff continues a cut whose generation stopped and settled: it places the journal and restores the
// session in the cut's successor, recording the outcomes, all within handoffBudget.
//
// Example: err := m.finishHandoff(ctx, s, watcher, *s.closing).
func (m Maintainer) finishHandoff(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	c committedCut,
) error {
	ctx, cancel := context.WithTimeout(ctx, handoffBudget)
	defer cancel()
	s.closing = nil
	if err := s.gen.Close(); err != nil {
		logger.Warnf(ctx, "omp-hosted: closing the pty: %v", err)
	}
	outcome, report, err := m.place(ctx, s.journal)
	notice := ""
	switch outcome {
	case PlacePlaced:
	case PlaceConflict:
		return HandoffError{Journal: s.journal, Step: "placing the journal", Err: PlaceConflictError{Reason: report.Reason}}
	default:
		s.unmet = true
		notice = "omp-hosted: the journal could not be bounded (" + placeFailureText(report, err) + "); the original " +
			"is kept and backed up, the bound stays unmet"
	}
	switch c.Cut {
	case SealForced:
		notice = joinNotice(notice, forcedSealNotice)
	case SealForcedGoal:
		notice = joinNotice(notice, "omp-hosted: the goal was cut mid-step at 200 MiB and continues from the journal; "+
			"the original is at "+report.Backup)
	}
	continuation, err := m.restore(ctx, s, watcher, c.Cut, c.Sealed, notice)
	if err != nil {
		return err
	}
	m.recordOutcome(ctx, s, c.Cut, c.Sealed, Resolution{Archive: outcome, Size: report.Size, Continuation: continuation})
	return nil
}

// sameCut reports whether the sample taken after the seal still supports cut as decided from before: the same
// journal and session, and for a goal cut the same active goal (quiet again for a quiet cut); a non-goal cut needs
// a goal that is not active or unknown.
//
// Example: if !sameCut(cut, before, sealed, s) { reopen ingress }.
func sameCut(
	cut SealDecision,
	before ControlMessage,
	sealed ControlMessage,
	s *session,
) bool {
	if sealed.SessionFile != s.journal || sealed.SessionID != s.id {
		return false
	}
	goal := ParseGoalStatus(sealed.Goal)
	switch cut {
	case SealQuiet:
		return goal == GoalActive && sealed.GoalID != "" && sealed.GoalID == before.GoalID && readinessOf(sealed).quiet()
	case SealForcedGoal:
		return goal == GoalActive && sealed.GoalID != "" && sealed.GoalID == before.GoalID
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
	m.requestStatus(ctx, s)
	for {
		select {
		case msg := <-m.Control.Events():
			if msg.Generation == s.gen.Number && msg.Op == OpStatus && msg.Seq == s.seq {
				s.seq = 0
				return msg, nil
			}
		case <-s.gen.Exited():
			return ControlMessage{}, GenerationExitedError{Number: s.gen.Number}
		case <-ctx.Done():
			return ControlMessage{}, ctx.Err()
		}
	}
}

// place runs `session-archive place` on the stopped journal with the stock binary for verification.
//
// Example: outcome, report, err := m.place(ctx, journal).
func (m Maintainer) place(
	ctx context.Context,
	journal string,
) (PlaceOutcome, PlaceReport, error) {
	wait := handoffBudget / 4
	if deadline, ok := ctx.Deadline(); ok {
		wait = time.Until(deadline) / 4
	}
	cmd := exec.CommandContext(ctx, m.Host.Archive, "place", "-path", journal, "-omp", m.Host.Stock,
		"-lock-wait", wait.String())
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return ParsePlaceResult(stdout.Bytes(), 0)
	case errors.As(err, &exitErr):
		outcome, report, parseErr := ParsePlaceResult(stdout.Bytes(), exitErr.ExitCode())
		if outcome == PlaceFailed && parseErr == nil {
			parseErr = err
		}
		return outcome, report, parseErr
	default:
		return PlaceFailed, PlaceReport{}, err
	}
}

// restore starts the cut's successor on the journal with the predecessor's runtime options, waits until its
// extension reports the same journal and session, continues the goal after a goal cut (continueGoal), and only then
// reopens ingress; a successor writing another journal is reported as a fork and never armed. The predecessor's
// draft and the notice reach the successor's composer and UI (after a goal cut, the draft waits for the first
// continuation). It returns the goal's continuation outcome.
//
// Example: continuation, err := m.restore(ctx, s, watcher, SealNormal, sealed, notice).
func (m Maintainer) restore(
	ctx context.Context,
	s *session,
	watcher *fsnotify.Watcher,
	cut SealDecision,
	sealed ControlMessage,
	notice string,
) (ContinuationOutcome, error) {
	successor := SuccessorFor(cut)
	info, err := os.Stat(s.journal)
	if err != nil {
		return ContinuationNone, HandoffError{Journal: s.journal, Step: "reading the placed journal", Err: err}
	}
	g, err := m.start(ctx, s.gen.Number+1, successor.Args(m.Host.CLI.SuccessorArgs(m.Host.Args), s.journal))
	if err != nil {
		return ContinuationNone, HandoffError{Journal: s.journal, Step: "starting the successor", Err: err}
	}
	predecessor, journal, id, unmet, record := s.gen.Number, s.journal, s.id, s.unmet, s.record
	s.gen = g
	hello, err := m.awaitHello(ctx, g)
	if err != nil {
		m.Term.Open(g.PTY)
		m.Term.Notice("omp-hosted: the restored session did not report back (" + err.Error() + "); journal " + journal)
		return ContinuationFailed, nil
	}
	s.record = nil
	m.attach(ctx, s, watcher, hello)
	s.unmet, s.record = unmet && hello.SessionFile == journal, record
	continuation := ContinuationNone
	switch {
	case hello.SessionFile != journal || hello.SessionID != id:
		notice = joinNotice(notice, "omp-hosted: the restored session writes "+strconv.Quote(hello.SessionFile)+
			" instead of "+strconv.Quote(journal)+"; another omp may hold the session")
		continuation = ContinuationFailed
	case successor == SuccessorGoalRestore:
		continuation = m.continueGoal(ctx, s, watcher, predecessor, cut, sealed.GoalID, info.Size())
	}
	m.Term.Open(g.PTY)
	if sealed.Draft != "" || notice != "" {
		draft := ControlMessage{Op: OpDraft, Text: sealed.Draft, Notice: notice,
			AfterContinuation: continuation == ContinuationAdmitted}
		if err := m.Control.Send(draft); err != nil {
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
		select {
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

// abandon ends the run after a handoff failure that leaves no generation to continue: it reopens nothing, prints
// where the journal and its backup are, and returns a failure status.
//
// Example: return m.abandon(ctx, s, err).
func (m Maintainer) abandon(
	ctx context.Context,
	s *session,
	err error,
) (int, error) {
	m.Term.Seal()
	settleErr := s.gen.Settle(ctx, retireGrace)
	return 1, errors.Join(err, settleErr, s.gen.Close())
}

// start starts generation number with args in the hosted store, with the extension and the control socket.
//
// Example: g, err := m.start(ctx, 2, []string{"--restore", path}).
func (m Maintainer) start(
	ctx context.Context,
	number int,
	args []string,
) (*Generation, error) {
	return StartGeneration(ctx, GenerationSpec{
		Number: number,
		Binary: m.Host.Stock,
		Args:   m.Host.generationArgs(m.Extension, m.Overlay, args),
		Env:    append(os.Environ(), controlEnv+"="+m.Control.Path),
		Size:   m.Term.Size(),
	}, m.Term.Output())
}

// joinClose closes g and returns err, or the close failure when err is nil.
//
// Example: return code, joinClose(err, g).
func joinClose(
	err error,
	g *Generation,
) error {
	if closeErr := g.Close(); err == nil {
		return closeErr
	}
	return err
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
	Number int
}

// Error names the generation.
//
// Example: "generation 2 exited".
func (e GenerationExitedError) Error() string {
	return "generation " + strconv.Itoa(e.Number) + " exited"
}
