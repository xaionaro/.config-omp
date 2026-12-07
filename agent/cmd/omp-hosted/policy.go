package main

import "time"

const (
	// maintenanceSize is the journal size above which maintenance begins; it equals session-archive's bigLimit, the
	// bound the user set.
	//
	// Example: a 100 MiB journal is in bound, one byte more is not.
	maintenanceSize = 100 << 20

	// ceilingSize is the journal size at which a seal no longer waits for an empty input queue.
	//
	// Example: a 200 MiB journal is sealed even with queued input.
	ceilingSize = 200 << 20

	// sealGrace is how long an oversized generation may keep queued input or a compaction before a forced seal.
	//
	// Example: queued follow-ups still pending 10 s after the journal crossed 100 MiB.
	sealGrace = 10 * time.Second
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

// PermitsStop reports whether a generation in this goal status may be stopped for a native --restore successor:
// no goal, or a paused one, which --restore keeps paused. An active goal would be paused by the restore and an
// unknown status is no permission.
//
// Example: if !status.PermitsStop() { report the unmet bound and keep running }.
func (s GoalStatus) PermitsStop() bool {
	switch s {
	case GoalInactive, GoalPaused:
		return true
	default:
		return false
	}
}

// Readiness is one fresh generation-bound sample of whether input could be lost by a seal now.
//
// Example: Readiness{Pending: true, Goal: GoalInactive}.
type Readiness struct {
	// Pending reports queued messages (ctx.hasPendingMessages()).
	Pending bool
	// Compacting reports a running compaction, which holds its own queue of typed input.
	Compacting bool
	// Goal is the native goal status.
	Goal GoalStatus
}

// SealDecision is what maintenance does with an oversized generation now.
//
// Example: SealNormal on an empty queue.
type SealDecision int

const (
	// SealNotNeeded is a journal within the bound.
	//
	// Example: DecideSeal(r, 0, TriggerNone).
	SealNotNeeded SealDecision = iota
	// SealWait waits for a readiness event, the grace or the ceiling.
	//
	// Example: queued input 2 s after oversize.
	SealWait
	// SealNormal seals with nothing queued.
	//
	// Example: an idle oversized generation.
	SealNormal
	// SealForced seals with input possibly queued; that input is not replayed and the user is told so.
	//
	// Example: queued input past sealGrace, or a journal at the ceiling.
	SealForced
)

// DecideSeal decides from a fresh readiness sample, the time since the journal was found oversized and its trigger:
// seal normally on an empty queue outside compaction, otherwise wait until sealGrace or the ceiling forces the seal.
//
// Example: d := DecideSeal(r, time.Since(oversizeAt), TriggerFor(size)).
func DecideSeal(
	r Readiness,
	sinceOversize time.Duration,
	trigger SizeTrigger,
) SealDecision {
	switch {
	case trigger == TriggerNone:
		return SealNotNeeded
	case !r.Pending && !r.Compacting:
		return SealNormal
	case trigger == TriggerCeiling, sinceOversize >= sealGrace:
		return SealForced
	default:
		return SealWait
	}
}
