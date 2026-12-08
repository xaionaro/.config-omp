package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"omp.local/unmetrecord"
)

// The unmet-bound record is the host's durable report that a hosted journal is above 100 MiB without being
// archived: written once when the wait begins (with one visible warning), updated as the journal grows, and closed
// only by what actually happened. A record resolves only on a proven outcome: a placed journal within the bound and,
// after a goal cut, the goal's continuation disposition; every other result is recorded beside the still-outstanding
// bound, and a session switch retires the record without claiming the old bound was met. The record's file, schema
// and locking are unmetrecord's, which session-archive shares to reconcile an episode its cold archival bounded.

const (
	// unmetGoalWarning is the one visible terminal warning when an active goal's wait begins (residual i).
	//
	// Example: printed once per wait.
	unmetGoalWarning = "This journal is over 100 MiB and has not been archived. Waiting for the active goal to reach " +
		"a quiet point, the journal to reach 200 MiB, or you to restart."

	// unmetBaseWarning is the one visible terminal warning when a non-goal session's wait begins (residual i-base).
	//
	// Example: printed once per wait.
	unmetBaseWarning = "This journal is over 100 MiB and has not been archived. Waiting for the session to reach a " +
		"quiet point, the journal to reach 200 MiB, or you to restart."
)

// JournalIdentity binds a record to one generation's canonical journal, session, native goal and the journal
// version its latest evidence saw.
//
// Example: JournalIdentity{Generation: 2, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"}.
type JournalIdentity = unmetrecord.Identity

// ResolutionKind names how a wait ended.
//
// Example: ResolvedQuiet.
type ResolutionKind = unmetrecord.Kind

const (
	// UnmetOutstanding is a bound not met yet.
	//
	// Example: a busy active goal at 150 MiB.
	UnmetOutstanding = unmetrecord.Outstanding
	// UnmetResolved is a bound met by a proven outcome.
	//
	// Example: placed at 4 MiB.
	UnmetResolved = unmetrecord.Resolved
	// UnmetRetired is a watch that ended without a claim about the bound (a session switch).
	//
	// Example: the user switched to another session.
	UnmetRetired = unmetrecord.Retired
	// ResolvedQuiet is a cut at a quiet point.
	//
	// Example: "resolved:quiet".
	ResolvedQuiet = unmetrecord.KindQuiet
	// ResolvedCeiling is the forced cut at the ceiling.
	//
	// Example: "resolved:ceiling".
	ResolvedCeiling = unmetrecord.KindCeiling
	// ResolvedRestart is a generation that exited on its own, after which the stopped journal was placed.
	//
	// Example: "resolved:restart".
	ResolvedRestart = unmetrecord.KindRestart
	// ResolvedGoalLeft is a goal that left, after which the base route bounded the journal.
	//
	// Example: "resolved:goal-left".
	ResolvedGoalLeft = unmetrecord.KindGoalLeft
)

// unmetWarning returns the terminal warning for a wait on id: for a busy wait (no reason) the goal or session
// wording; for any other wait the actual reason no cut can be taken.
//
// Example: t.Notice(unmetWarning(id, unmetReasonModeControlDisabled)).
func unmetWarning(
	id JournalIdentity,
	reason string,
) string {
	switch {
	case reason != "":
		return "This journal is over 100 MiB and has not been archived: " + reason + "."
	case id.GoalID != "":
		return unmetGoalWarning
	default:
		return unmetBaseWarning
	}
}

// waitReason returns the recorded reason of a busy wait on id.
//
// Example: "active goal busy between 100 MiB and 200 MiB".
func waitReason(id JournalIdentity) string {
	if id.GoalID != "" {
		return "active goal busy between 100 MiB and 200 MiB"
	}
	return "session busy between 100 MiB and 200 MiB (i-base)"
}

// canonicalJournal returns journal with every symlink resolved, the form both record writers key by; a path that
// does not resolve stays as given.
//
// Example: canonicalJournal("/home/u/.omp/agent/hosted-sessions/p/x.jsonl").
func canonicalJournal(journal string) string {
	if resolved, err := filepath.EvalSymlinks(journal); err == nil {
		return resolved
	}
	return journal
}

// ContinuationOutcome is what became of the goal after a goal cut: the record's own closed set.
//
// Example: ContinuationAdmitted.
type ContinuationOutcome = unmetrecord.Continuation

const (
	// ContinuationNone is no goal continuation attempted.
	//
	// Example: a restart resolution.
	ContinuationNone = unmetrecord.ContinuationNone
	// ContinuationAdmitted is the same goal's first native continuation turn started on the resumed branch.
	//
	// Example: the successor journaled goal-continuation after its resume entry and started that run.
	ContinuationAdmitted = unmetrecord.ContinuationAdmitted
	// ContinuationGated is the same goal resumed into stock's budget gate, with no run claimed.
	//
	// Example: a spent token budget.
	ContinuationGated = unmetrecord.ContinuationGated
	// ContinuationFailed is an activation that failed or stayed ambiguous; it is never retried.
	//
	// Example: no durable resume record.
	ContinuationFailed = unmetrecord.ContinuationFailed
)

// Resolution is the observed result of an attempt to end a wait.
//
// Example: Resolution{Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true, Continuation: ContinuationGated}.
type Resolution struct {
	Kind    ResolutionKind
	Archive PlaceOutcome
	// Size is the placed result's receipted size, checked on disk; meaningful only for a placed archive.
	Size int64
	// Goal marks a cut that continued a native goal, whose continuation must be proven too.
	Goal         bool
	Continuation ContinuationOutcome
	// Location is where the archiver kept the original, when it reported one.
	Location string
	// Checked is the stopped journal version the attempt acted on; zero when none was checked.
	Checked unmetrecord.Version
}

// proves reports whether r establishes the bound: a placed journal within it and, after a goal cut, the goal's
// continuation admitted on its first native turn or positively gated by stock; a resume record alone proves no run.
//
// Example: if r.proves() { record resolved }.
func (r Resolution) proves() bool {
	if r.Archive != PlacePlaced || r.Size > maintenanceSize {
		return false
	}
	if r.Goal {
		return r.Continuation == ContinuationAdmitted || r.Continuation == ContinuationGated
	}
	return r.Continuation != ContinuationFailed
}

// UnmetBound is the host's handle on one journal's unmet-bound episode.
//
// Example: u, err := EnterUnmetBound(dir, id, time.Now().UTC(), size, reason).
type UnmetBound struct {
	unmetrecord.Record
}

// UnmetDir returns the records' directory, shared with session-archive.
//
// Example: dir, err := UnmetDir().
func UnmetDir() (string, error) {
	return unmetrecord.Dir()
}

// EnterUnmetBound starts a wait for id's journal at size bytes for reason and writes its record; the identity's
// journal is keyed in canonical form.
//
// Example: u, err := EnterUnmetBound(dir, id, time.Now().UTC(), 150<<20, waitReason(id)).
func EnterUnmetBound(
	dir string,
	id JournalIdentity,
	since time.Time,
	size int64,
	reason string,
) (*UnmetBound, error) {
	id.Journal = canonicalJournal(id.Journal)
	u := &UnmetBound{Record: unmetrecord.Record{
		Identity: id, State: UnmetOutstanding, Since: since, EntrySize: size, CurrentSize: size,
		Episode: unmetrecord.NewEpisode(),
		Reason:  reason, Archive: PlaceFailed.String(),
	}}
	return u, u.begin(dir)
}

// begin writes u as a new episode: it replaces a finished (retired or resolved) one, or none, but never an
// outstanding episode that began later.
//
// Example: err := u.begin(dir).
func (u *UnmetBound) begin(dir string) error {
	return unmetrecord.Update(dir, u.Identity.Journal, func(cur *unmetrecord.Record) *unmetrecord.Record {
		if cur != nil && cur.State == UnmetOutstanding && cur.Since.After(u.Since) {
			return nil
		}
		next := u.Record
		return &next
	})
}

// matches reports whether u is the episode of id: the same predecessor generation, canonical journal and session,
// and, when goal is set (a goal cut), the same goal. A goal-left non-goal cut still matches its original episode.
//
// Example: if !s.record.matches(id, r.Goal) { drop the handle }.
func (u *UnmetBound) matches(
	id JournalIdentity,
	goal bool,
) bool {
	return u.Identity.Generation == id.Generation && u.Identity.Journal == canonicalJournal(id.Journal) &&
		u.Identity.SessionID == id.SessionID && (!goal || u.Identity.GoalID == id.GoalID)
}

// Path returns the record's file in dir.
//
// Example: path := u.Path(dir).
func (u *UnmetBound) Path(dir string) string {
	return unmetrecord.Path(dir, u.Identity.Journal)
}

// Grow records the journal's new size and version, the version a cold archival must match to reconcile it; a
// settled record (resolved, or holding a cold result) keeps its own.
//
// Example: err := u.Grow(dir, unmetrecord.VersionOf(info)).
func (u *UnmetBound) Grow(
	dir string,
	v unmetrecord.Version,
) error {
	edit := growRecord{Version: v}
	return u.edit(dir, edit.apply)
}

// Resolve records an attempt's own facts: a newly observed continuation always, and on an unsettled record its
// archive outcome, the location and placed size it observed and the checked version it acted on. The record
// resolves only when the attempt, with the continuation the record holds, proves the bound; otherwise it stays
// outstanding with the facts beside it. A settled record's cold or resolved facts are never rewritten.
//
// Example: err := u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: outcome, Size: size, Continuation: c}).
func (u *UnmetBound) Resolve(
	dir string,
	r Resolution,
) error {
	return u.edit(dir,
		// The change writes this attempt's facts and any newly observed continuation.
		//
		// Example: run by edit on the freshly loaded record.
		func(rec *unmetrecord.Record) bool {
			// An absent observation is no evidence: a continuation already recorded stands.
			observed := r.Continuation != ContinuationNone && r.Continuation != rec.Continuation
			if observed {
				rec.Continuation = r.Continuation
			}
			if settled(rec) {
				return observed
			}
			rec.Archive = r.Archive.String()
			if r.Location != "" {
				rec.Location = r.Location
			}
			if r.Checked != (unmetrecord.Version{}) {
				rec.Identity.Version, rec.CurrentSize = r.Checked, r.Checked.Size
			}
			if r.Archive == PlacePlaced {
				rec.CurrentSize = r.Size
			}
			rec.State, rec.Kind = UnmetOutstanding, unmetrecord.KindNone
			// A resolution kind is a claim: only proof earns it; the archive and continuation facts stay beside it.
			r.Continuation = rec.Continuation
			if r.proves() {
				rec.State, rec.Kind = UnmetResolved, r.Kind
			}
			return true
		})
}

// SetReason records a changed reason on the same unresolved episode and reports whether the authoritative record
// changed: a reason it already holds, or a record resolved meanwhile, writes nothing and reports no change.
//
// Example: changed, err := u.SetReason(dir, unmetReasonBridge).
func (u *UnmetBound) SetReason(
	dir string,
	reason string,
) (bool, error) {
	changed := false
	err := u.edit(dir,
		// The change sets the reason of an unresolved record that holds another one.
		//
		// Example: run by edit on the freshly loaded record.
		func(r *unmetrecord.Record) bool {
			if r.State == UnmetResolved || r.Reason == reason {
				return false
			}
			r.Reason, changed = reason, true
			return true
		})
	return changed, err
}

// Retire ends the watch without a claim about the bound; a settled record keeps its state and facts, since a cold
// result already says what became of the journal.
//
// Example: err := u.Retire(dir, "session switched").
func (u *UnmetBound) Retire(
	dir string,
	reason string,
) error {
	return u.edit(dir,
		// The change retires an unsettled record.
		//
		// Example: run by edit on the freshly loaded record.
		func(r *unmetrecord.Record) bool {
			if settled(r) || r.State == UnmetRetired {
				return false
			}
			r.State, r.Reason = UnmetRetired, reason
			return true
		})
}

// growRecord updates the observed version of an outstanding, unsettled row.
//
// Example: edit := growRecord{Version: version}.
type growRecord struct {
	Version unmetrecord.Version
}

// apply updates a changed version without rewriting settled or unchanged rows.
//
// Example: u.edit(dir, growRecord{Version: v}.apply).
func (g growRecord) apply(r *unmetrecord.Record) bool {
	if r.State != UnmetOutstanding || settled(r) || r.Identity.Version == g.Version {
		return false
	}
	r.CurrentSize, r.Identity.Version = g.Version.Size, g.Version
	return true
}

// settled reports whether r holds facts no host operation may rewrite: it is resolved, or a committed cold
// archival recorded its result (also while that result leaves the bound outstanding).
//
// Example: if settled(r) { keep the cold tuple }.
func settled(r *unmetrecord.Record) bool {
	return r.State == UnmetResolved || strings.HasPrefix(r.Archive, unmetrecord.ColdArchivePrefix)
}

// edit applies change to the freshly loaded record of this exact episode under the shared lock and writes it when
// change reports a write, refreshing the handle from it. The episode is exact only when the record names the
// handle's episode nonce, predecessor generation, session and goal; anything else is a StaleEpisodeError and
// writes nothing.
//
// Example: err := u.edit(dir, func(r *unmetrecord.Record) bool { r.Reason = reason; return true }).
func (u *UnmetBound) edit(
	dir string,
	change func(*unmetrecord.Record) bool,
) error {
	txn := episodeEdit{Handle: u, Change: change}
	if err := unmetrecord.Update(dir, u.Identity.Journal, txn.apply); err != nil {
		return err
	}
	if txn.Stale {
		return StaleEpisodeError{Journal: u.Identity.Journal, Episode: u.Episode}
	}
	u.Record = txn.Observed
	return nil
}

// episodeEdit carries an exact-episode mutation and its observed record across the locked store operation.
//
// Example: unmetrecord.Update(dir, journal, txn.apply).
type episodeEdit struct {
	Handle   *UnmetBound
	Change   func(*unmetrecord.Record) bool
	Observed unmetrecord.Record
	Stale    bool
}

// apply proposes a write only when the exact current episode matches and the edit changes it.
//
// Example: a superseded nonce sets Stale and proposes no write.
func (e *episodeEdit) apply(cur *unmetrecord.Record) *unmetrecord.Record {
	u := e.Handle
	if cur == nil || cur.Episode != u.Episode || cur.Identity.Generation != u.Identity.Generation ||
		cur.Identity.SessionID != u.Identity.SessionID || cur.Identity.GoalID != u.Identity.GoalID {
		e.Stale = true
		return nil
	}
	next := *cur
	if !e.Change(&next) {
		e.Observed = *cur
		return nil
	}
	e.Observed = next
	return &next
}

// StaleEpisodeError is an update for an unmet-bound episode that no longer is the journal's record.
//
// Example: StaleEpisodeError{Journal: "/h/p/x.jsonl", Episode: "ab12"}.
type StaleEpisodeError struct {
	Journal string
	Episode string
}

// Error names the journal and episode.
//
// Example: `unmet-bound episode ab12 of "/h/p/x.jsonl" is no longer current`.
func (e StaleEpisodeError) Error() string {
	return "unmet-bound episode " + e.Episode + " of " + strconv.Quote(e.Journal) + " is no longer current"
}
