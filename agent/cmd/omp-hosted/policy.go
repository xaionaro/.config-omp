package main

import "omp.local/archivepolicy"

// Seal policy: above maintenanceSize every session, goal or not, is cut only at a positively quiet point between
// turns; a busy session waits, its bound reported unmet, however long that takes. Only a journal at or above
// ceilingSize may be cut while busy. No elapsed time authorizes a busy cut, so the policy reads no clock.

const (
	// maintenanceSize is the journal size above which maintenance begins: the shared archive bound.
	//
	// Example: a 100 MiB journal is in bound, one byte more is not.
	maintenanceSize = archivepolicy.MaxJournalSize

	// ceilingSize is the journal size at which a busy session may be cut: the only mid-turn cut.
	//
	// Example: a 200 MiB journal is cut even mid-turn.
	ceilingSize = 200 << 20
)

// SizeTrigger is what a journal size asks of maintenance.
//
// Example: TriggerFor(150 << 20) is TriggerMaintenance.
type SizeTrigger int

const (
	// TriggerNone is a journal within the bound.
	//
	// Example: TriggerFor(maintenanceSize).
	TriggerNone SizeTrigger = iota
	// TriggerMaintenance is an oversized journal below the ceiling.
	//
	// Example: TriggerFor(maintenanceSize + 1).
	TriggerMaintenance
	// TriggerCeiling is a journal at or above the ceiling.
	//
	// Example: TriggerFor(ceilingSize).
	TriggerCeiling
)

// TriggerFor classifies a journal of size bytes.
//
// Example: TriggerFor(info.Size()).
func TriggerFor(size int64) SizeTrigger {
	switch {
	case size >= ceilingSize:
		return TriggerCeiling
	case size > maintenanceSize:
		return TriggerMaintenance
	default:
		return TriggerNone
	}
}

// GoalStatus is the native goal mode of the hosted session, as its extension sampled it.
//
// Example: GoalActive while a goal runs.
type GoalStatus int

const (
	// GoalUnknown is a status the extension could not read (no mode control, a mismatched session, a transition).
	//
	// Example: a sample from a generation that has not reported yet.
	GoalUnknown GoalStatus = iota
	// GoalInactive is no goal.
	//
	// Example: an ordinary chat.
	GoalInactive
	// GoalActive is a running goal.
	//
	// Example: `omp --goal "ship it"` mid-work.
	GoalActive
	// GoalPaused is a goal the user or stock paused.
	//
	// Example: after `/goal pause`.
	GoalPaused
)

// goalStatusNames are the extension's wire names of GoalStatus.
//
// Example: goalStatusNames["active"] is GoalActive.
var goalStatusNames = map[string]GoalStatus{
	"inactive": GoalInactive,
	"active":   GoalActive,
	"paused":   GoalPaused,
}

// ParseGoalStatus maps the extension's wire name to a GoalStatus; any other name is GoalUnknown.
//
// Example: ParseGoalStatus("paused") is GoalPaused.
func ParseGoalStatus(name string) GoalStatus {
	return goalStatusNames[name]
}

// Readiness is one fresh generation-bound sample of whether a stop now would lose input or cut work.
//
// Example: Readiness{Pending: true, Goal: GoalInactive}.
type Readiness struct {
	// Pending reports queued messages (ctx.hasPendingMessages()).
	Pending bool
	// Compacting reports a running compaction, which holds its own queue of typed input.
	Compacting bool
	// Idle reports no streaming turn (ctx.isIdle()).
	Idle bool
	// Jobs counts running async jobs and results still owed to the session; -1 is unknown.
	Jobs int
	// Goal is the native goal status.
	Goal GoalStatus
}

// quiet reports a sample with nothing a stop would cut: no queued input, no compaction, no turn and no live job.
//
// Example: if r.quiet() { cut the active goal here }.
func (r Readiness) quiet() bool {
	return !r.Pending && !r.Compacting && r.Idle && r.Jobs == 0
}

// SealDecision is what maintenance does with an oversized generation now.
//
// Example: SealNormal on an empty queue.
type SealDecision int

const (
	// SealNotNeeded is a journal within the bound.
	//
	// Example: DecideSeal(r, TriggerNone).
	SealNotNeeded SealDecision = iota
	// SealWait waits for the next readiness event: the goal status is unknown.
	//
	// Example: a sample from a generation without mode control.
	SealWait
	// SealNormal cuts a non-goal (or deliberately paused goal) session at a quiet point; its successor restores
	// natively.
	//
	// Example: an idle oversized chat between turns.
	SealNormal
	// SealForced cuts a busy non-goal session at the ceiling; queued input is not replayed and unfinished work may
	// repeat effects, as the user is told.
	//
	// Example: a chat mid-turn at 200 MiB.
	SealForced
	// SealDefer keeps a busy session running below the ceiling, the bound reported unmet, until a quiet point.
	//
	// Example: a session mid-turn at 150 MiB.
	SealDefer
	// SealQuiet cuts an active goal at a quiet point; stock's own startup pause holds it in the successor, which
	// resumes and continues the same goal.
	//
	// Example: an active goal between turns at 150 MiB.
	SealQuiet
	// SealForcedGoal cuts a busy active goal at the ceiling, the only mid-turn cut of a goal; interrupted work may
	// repeat effects and the user is warned.
	//
	// Example: an active goal mid-turn at 200 MiB.
	SealForcedGoal
)

// DecideSeal decides from a fresh readiness sample and the journal's trigger. An unknown goal status never cuts. A
// quiet session is cut at once (an active goal resumed in its successor); a busy one is deferred, its bound reported
// unmet, until a quiet point or the ceiling, where it is cut mid-turn.
//
// Example: d := DecideSeal(r, TriggerFor(size)).
func DecideSeal(
	r Readiness,
	trigger SizeTrigger,
) SealDecision {
	active := r.Goal == GoalActive
	switch {
	case trigger == TriggerNone:
		return SealNotNeeded
	case r.Goal == GoalUnknown:
		return SealWait
	case r.quiet() && active:
		return SealQuiet
	case r.quiet():
		return SealNormal
	case trigger == TriggerCeiling && active:
		return SealForcedGoal
	case trigger == TriggerCeiling:
		return SealForced
	default:
		return SealDefer
	}
}
