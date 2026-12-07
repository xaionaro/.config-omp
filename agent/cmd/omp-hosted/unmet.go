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

// unmetWarning returns the terminal warning for a wait on id: the goal wording when a native goal is involved.
//
// Example: t.Notice(unmetWarning(id)).
func unmetWarning(id JournalIdentity) string {
	if id.GoalID != "" {
		return unmetGoalWarning
	}
	return unmetBaseWarning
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

// ContinuationOutcome is what became of the goal after a goal cut.
//
// Example: ContinuationAdmitted.
type ContinuationOutcome uint8

const (
	// ContinuationNone is no goal continuation attempted.
	//
	// Example: a restart resolution.
	ContinuationNone ContinuationOutcome = iota
	// ContinuationAdmitted is the same goal's first native continuation turn started on the resumed branch: the
	// tagged goal-continuation message journaled and its run started. It claims no provider success.
	//
	// Example: the successor journaled goal-continuation after its resume entry and started that run.
	ContinuationAdmitted
	// ContinuationGated is the same goal resumed into stock's budget gate, with no run claimed.
	//
	// Example: a spent token budget.
	ContinuationGated
	// ContinuationFailed is an activation that failed or stayed ambiguous; it is never retried.
	//
	// Example: no durable resume record.
	ContinuationFailed
)

// continuationNames are the outcomes' record spellings; ContinuationNone is written as nothing.
//
// Example: continuationNames[ContinuationGated] is "gated".
var continuationNames = map[ContinuationOutcome]string{
	ContinuationNone: "", ContinuationAdmitted: "admitted", ContinuationGated: "gated", ContinuationFailed: "failed",
}

// String returns c's record spelling.
//
// Example: ContinuationAdmitted.String() is "admitted".
func (c ContinuationOutcome) String() string {
	return continuationNames[c]
}

// Resolution is the observed result of an attempt to end a wait.
//
// Example: Resolution{Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true, Continuation: ContinuationGated}.
type Resolution struct {
	Kind    ResolutionKind
	Archive PlaceOutcome
	Size    int64
	// Goal marks a cut that continued a native goal, whose continuation must be proven too.
	Goal         bool
	Continuation ContinuationOutcome
	// Location is where the archiver kept the original, when it reported one.
	Location string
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

// Path returns the record's file in dir.
//
// Example: path := u.Path(dir).
func (u *UnmetBound) Path(dir string) string {
	return unmetrecord.Path(dir, u.Identity.Journal)
}

// Grow records the journal's new size and version, the version a cold archival must match to reconcile it.
//
// Example: err := u.Grow(dir, unmetrecord.VersionOf(info)).
func (u *UnmetBound) Grow(
	dir string,
	v unmetrecord.Version,
) error {
	return u.edit(dir, func(r *unmetrecord.Record) {
		// A committed cold result is its own fact about the file; the host's growth never overwrites it.
		if strings.HasPrefix(r.Archive, unmetrecord.ColdArchivePrefix) {
			return
		}
		r.CurrentSize, r.Identity.Version = v.Size, v
	})
}

// Resolve records an attempt's outcomes; the record resolves only when r proves the bound, and otherwise stays
// outstanding with the outcomes beside it.
//
// Example: err := u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: outcome, Size: size, Continuation: c}).
func (u *UnmetBound) Resolve(
	dir string,
	r Resolution,
) error {
	return u.edit(dir, func(rec *unmetrecord.Record) {
		// Only this attempt's own facts: its archive and continuation results, and a location or size it observed.
		rec.Archive, rec.Continuation = r.Archive.String(), r.Continuation.String()
		if r.Location != "" {
			rec.Location = r.Location
		}
		if r.Archive == PlacePlaced {
			rec.CurrentSize = r.Size
		}
		rec.State, rec.Kind = UnmetOutstanding, unmetrecord.KindNone
		// A resolution kind is a claim: only proof earns it; the archive and continuation facts stay beside it.
		if r.proves() {
			rec.State, rec.Kind = UnmetResolved, r.Kind
		}
	})
}

// SetReason records a changed reason on the same episode; an unchanged one writes nothing.
//
// Example: changed, err := u.SetReason(dir, unmetReasonBridge).
func (u *UnmetBound) SetReason(
	dir string,
	reason string,
) (bool, error) {
	if u.Reason == reason {
		return false, nil
	}
	return true, u.edit(dir, func(r *unmetrecord.Record) { r.Reason = reason })
}

// Retire ends the watch without a claim about the bound.
//
// Example: err := u.Retire(dir, "session switched").
func (u *UnmetBound) Retire(
	dir string,
	reason string,
) error {
	return u.edit(dir, func(r *unmetrecord.Record) { r.State, r.Reason = UnmetRetired, reason })
}

// edit applies change to the freshly loaded record of this exact episode under the shared lock, and refreshes the
// handle from it: an operation writes only its own fields, so facts others recorded (a cold result, a location)
// survive. A replaced or vanished episode is a StaleEpisodeError; a resolved record is never rewritten.
//
// Example: err := u.edit(dir, func(r *unmetrecord.Record) { r.Reason = reason }).
func (u *UnmetBound) edit(
	dir string,
	change func(*unmetrecord.Record),
) error {
	stale := false
	err := unmetrecord.Update(dir, u.Identity.Journal, func(cur *unmetrecord.Record) *unmetrecord.Record {
		switch {
		case cur == nil, cur.Episode != u.Episode:
			// This episode is gone or was replaced by a later one: the update is stale.
			stale = true
			return nil
		case cur.State == UnmetResolved:
			// Resolved, by the host or by a committed cold archival: never reopened or rewritten.
			return nil
		}
		next := *cur
		change(&next)
		u.Record = next
		return &next
	})
	if err == nil && stale {
		return StaleEpisodeError{Journal: u.Identity.Journal, Episode: u.Episode}
	}
	return err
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
