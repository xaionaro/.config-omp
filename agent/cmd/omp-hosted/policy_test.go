package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTriggerFor(t *testing.T) {
	t.Parallel()
	cases := map[int64]SizeTrigger{
		0:                   TriggerNone,
		maintenanceSize:     TriggerNone,
		maintenanceSize + 1: TriggerMaintenance,
		ceilingSize - 1:     TriggerMaintenance,
		ceilingSize:         TriggerCeiling,
		ceilingSize + 1:     TriggerCeiling,
	}
	for size, want := range cases {
		assert.Equal(t, want, TriggerFor(size), "size %d", size)
	}
	assert.Equal(t, int64(100<<20), int64(maintenanceSize))
	assert.Equal(t, int64(200<<20), int64(ceilingSize))
}

func TestSealDecision(t *testing.T) {
	t.Parallel()
	quiet := Readiness{Goal: GoalInactive, Idle: true}
	activeQuiet := Readiness{Goal: GoalActive, Idle: true}
	cases := map[string]struct {
		r       Readiness
		trigger SizeTrigger
		want    SealDecision
	}{
		"below the trigger":                    {quiet, TriggerNone, SealNotNeeded},
		"quiet session is cut":                 {quiet, TriggerMaintenance, SealNormal},
		"paused goal takes the base route":     {Readiness{Goal: GoalPaused, Idle: true}, TriggerMaintenance, SealNormal},
		"a streaming turn with empty queue":    {Readiness{Goal: GoalInactive}, TriggerMaintenance, SealDefer},
		"queued input":                         {Readiness{Goal: GoalInactive, Idle: true, Pending: true}, TriggerMaintenance, SealDefer},
		"compaction":                           {Readiness{Goal: GoalInactive, Idle: true, Compacting: true}, TriggerMaintenance, SealDefer},
		"a live job behind an idle main":       {Readiness{Goal: GoalInactive, Idle: true, Jobs: 1}, TriggerMaintenance, SealDefer},
		"unknown job state is not quiet":       {Readiness{Goal: GoalInactive, Idle: true, Jobs: -1}, TriggerMaintenance, SealDefer},
		"busy session at the ceiling":          {Readiness{Goal: GoalInactive}, TriggerCeiling, SealForced},
		"quiet session at the ceiling":         {quiet, TriggerCeiling, SealNormal},
		"busy active goal defers":              {Readiness{Goal: GoalActive}, TriggerMaintenance, SealDefer},
		"quiet active goal is fenced":          {activeQuiet, TriggerMaintenance, SealQuiet},
		"busy active goal at the ceiling":      {Readiness{Goal: GoalActive}, TriggerCeiling, SealForcedGoal},
		"quiet active goal at the ceiling":     {activeQuiet, TriggerCeiling, SealQuiet},
		"unknown status never cuts":            {Readiness{Goal: GoalUnknown, Idle: true}, TriggerCeiling, SealWait},
		"unknown status below the ceiling too": {Readiness{Goal: GoalUnknown}, TriggerMaintenance, SealWait},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, DecideSeal(tc.r, tc.trigger))
		})
	}
}

func TestSuccessorArgsByCut(t *testing.T) {
	t.Parallel()
	journal := "/h/p/x.jsonl"
	assert.Equal(t, []string{"--model", "m", "--restore", journal}, SuccessorFor(SealNormal).Args([]string{"--model", "m"}, journal),
		"a non-goal cut restores the interrupted turn natively")
	assert.Equal(t, []string{"--model", "m", "--restore", journal}, SuccessorFor(SealForced).Args([]string{"--model", "m"}, journal))
	for _, cut := range []SealDecision{SealQuiet, SealForcedGoal} {
		got := SuccessorFor(cut).Args([]string{"--model", "m"}, journal)
		assert.Equal(t, []string{"--model", "m", "--resume", journal, goalRestoreFlag, goalRestoreCommand}, got,
			"an active-goal cut resumes and continues the same goal, never --restore")
		assert.NotContains(t, got, "--restore")
	}
}
