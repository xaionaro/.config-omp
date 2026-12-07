package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The unmet-bound record is the host's durable report that a hosted journal is above 100 MiB without being
// archived: written once when the wait begins (with one visible warning), updated as the journal grows, and closed
// only by what actually happened. A record resolves only on a proven outcome: a placed journal within the bound and,
// after a goal cut, the goal's continuation disposition; every other result is recorded beside the still-outstanding
// bound, and a session switch retires the record without claiming the old bound was met.

const (
	// unmetRecordSuffix ends a record's file name; the journal's base name comes first.
	//
	// Example: "2026-12-07T10-00-00-000Z_01a2.jsonl.unmet.json".
	unmetRecordSuffix = ".unmet.json"

	// unmetDirInState is the records' directory below the user's state directory.
	//
	// Example: ~/.local/state/omp-hosted/unmet.
	unmetDirInState = "omp-hosted/unmet"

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

// Warning returns the terminal warning for a wait on id: the goal wording when a native goal is involved.
//
// Example: t.Notice(id.Warning()).
func (id JournalIdentity) Warning() string {
	if id.GoalID != "" {
		return unmetGoalWarning
	}
	return unmetBaseWarning
}

// waitReason returns the recorded reason of a wait on id.
//
// Example: "active goal busy between 100 MiB and 200 MiB".
func (id JournalIdentity) waitReason() string {
	if id.GoalID != "" {
		return "active goal busy between 100 MiB and 200 MiB"
	}
	return "session busy between 100 MiB and 200 MiB (i-base)"
}

// UnmetState is where an unmet-bound record stands.
//
// Example: UnmetOutstanding.
type UnmetState string

const (
	// UnmetOutstanding is a bound not met yet.
	//
	// Example: a busy active goal at 150 MiB.
	UnmetOutstanding UnmetState = "outstanding"
	// UnmetResolved is a bound met by a proven outcome.
	//
	// Example: placed at 4 MiB, the goal's continuation admitted.
	UnmetResolved UnmetState = "resolved"
	// UnmetRetired is a watch that ended without a claim about the bound (a session switch).
	//
	// Example: the user switched to another session.
	UnmetRetired UnmetState = "retired"
)

// ResolutionKind names how a wait ended.
//
// Example: ResolvedQuiet.
type ResolutionKind string

const (
	// ResolvedQuiet is a cut at a quiet point.
	//
	// Example: "resolved:quiet".
	ResolvedQuiet ResolutionKind = "resolved:quiet"
	// ResolvedCeiling is the forced cut at the ceiling.
	//
	// Example: "resolved:ceiling".
	ResolvedCeiling ResolutionKind = "resolved:ceiling"
	// ResolvedRestart is a generation that exited on its own, after which the stopped journal was placed.
	//
	// Example: "resolved:restart".
	ResolvedRestart ResolutionKind = "resolved:restart"
	// ResolvedGoalLeft is a goal that paused, completed or was dropped, after which the base route bounded it.
	//
	// Example: "resolved:goal-left".
	ResolvedGoalLeft ResolutionKind = "resolved:goal-left"
)

// ContinuationOutcome is what became of the goal after a goal cut.
//
// Example: ContinuationResumed.
type ContinuationOutcome string

const (
	// ContinuationNone is no goal continuation attempted.
	//
	// Example: a restart resolution.
	ContinuationNone ContinuationOutcome = ""
	// ContinuationResumed is the same goal resumed, its active record durable in the journal; that a continuation
	// run was admitted is not observed, so this does not prove the bound.
	//
	// Example: the successor's active-goal record confirmed.
	ContinuationResumed ContinuationOutcome = "resumed-unconfirmed"
	// ContinuationGated is the same goal resumed into stock's budget gate, with no run claimed.
	//
	// Example: a spent token budget.
	ContinuationGated ContinuationOutcome = "gated"
	// ContinuationFailed is an activation that failed or stayed ambiguous; it is never retried.
	//
	// Example: no durable resume record.
	ContinuationFailed ContinuationOutcome = "failed"
)

// JournalIdentity binds a record to one generation's journal, session and native goal.
//
// Example: JournalIdentity{Generation: 2, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"}.
type JournalIdentity struct {
	Generation int    `json:"generation"`
	Journal    string `json:"journal"`
	SessionID  string `json:"sessionId"`
	GoalID     string `json:"goalId"`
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
}

// proves reports whether r establishes the bound: a placed journal within it and, after a goal cut, the goal's
// continuation positively disposed by stock (gated); a resume record alone proves no admitted run.
//
// Example: if r.proves() { record resolved }.
func (r Resolution) proves() bool {
	if r.Archive != PlacePlaced || r.Size > maintenanceSize {
		return false
	}
	if r.Goal {
		return r.Continuation == ContinuationGated
	}
	return true
}

// UnmetBound is one journal's unmet-bound record.
//
// Example: u, err := EnterUnmetBound(dir, id, time.Now().UTC(), size, reason).
type UnmetBound struct {
	Identity     JournalIdentity     `json:"identity"`
	State        UnmetState          `json:"state"`
	Since        time.Time           `json:"sinceUTC"`
	EntrySize    int64               `json:"entrySize"`
	CurrentSize  int64               `json:"currentSize"`
	Reason       string              `json:"reason"`
	Kind         ResolutionKind      `json:"kind,omitempty"`
	Archive      PlaceOutcome        `json:"archive"`
	Continuation ContinuationOutcome `json:"continuation,omitempty"`
}

// UnmetDir returns the records' directory: $XDG_STATE_HOME/omp-hosted/unmet, else ~/.local/state/omp-hosted/unmet.
//
// Example: dir, err := UnmetDir().
func UnmetDir() (string, error) {
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		return filepath.Join(state, unmetDirInState), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", unmetDirInState), nil
}

// EnterUnmetBound starts a wait for id's journal at size bytes for reason and writes its record.
//
// Example: u, err := EnterUnmetBound(dir, id, time.Now().UTC(), 150<<20, id.waitReason()).
func EnterUnmetBound(
	dir string,
	id JournalIdentity,
	since time.Time,
	size int64,
	reason string,
) (*UnmetBound, error) {
	u := &UnmetBound{
		Identity: id, State: UnmetOutstanding, Since: since, EntrySize: size, CurrentSize: size,
		Reason: reason, Archive: PlaceFailed,
	}
	return u, u.write(dir)
}

// Path returns the record's file in dir, named after the journal's whole path, so equal base names in different
// project stores never share a record.
//
// Example: path := u.Path(dir).
func (u *UnmetBound) Path(dir string) string {
	return filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(u.Identity.Journal, "/"), "/", "%")+unmetRecordSuffix)
}

// Grow records the journal's new size.
//
// Example: err := u.Grow(dir, size).
func (u *UnmetBound) Grow(
	dir string,
	size int64,
) error {
	u.CurrentSize = size
	return u.write(dir)
}

// Resolve records an attempt's outcomes; the record resolves only when r proves the bound, and otherwise stays
// outstanding with the outcomes beside it.
//
// Example: err := u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: outcome, Size: size, Continuation: c}).
func (u *UnmetBound) Resolve(
	dir string,
	r Resolution,
) error {
	u.Kind, u.Archive, u.Continuation = r.Kind, r.Archive, r.Continuation
	if r.Archive == PlacePlaced {
		u.CurrentSize = r.Size
	}
	u.State = UnmetOutstanding
	if r.proves() {
		u.State = UnmetResolved
	}
	return u.write(dir)
}

// Retire ends the watch without a claim about the bound.
//
// Example: err := u.Retire(dir, "session switched").
func (u *UnmetBound) Retire(
	dir string,
	reason string,
) error {
	u.State, u.Reason = UnmetRetired, reason
	return u.write(dir)
}

// write replaces the record atomically: a private temp file in dir renamed over it.
//
// Example: err := u.write(dir).
func (u *UnmetBound) write(dir string) (_err error) {
	if err := os.MkdirAll(dir, privateDirPerm); err != nil {
		return err
	}
	data, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+strings.TrimSuffix(filepath.Base(u.Path(dir)), unmetRecordSuffix)+"-*")
	if err != nil {
		return err
	}
	defer func() {
		if _err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), u.Path(dir))
}
