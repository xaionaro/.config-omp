package main

import (
	"testing"
	"time"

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
	ready := Readiness{Goal: GoalInactive}
	cases := map[string]struct {
		r       Readiness
		elapsed time.Duration
		trigger SizeTrigger
		want    SealDecision
	}{
		"below the trigger":                 {ready, time.Hour, TriggerNone, SealNotNeeded},
		"empty queue seals normally":        {ready, 0, TriggerMaintenance, SealNormal},
		"queued input waits":                {Readiness{Pending: true}, time.Second, TriggerMaintenance, SealWait},
		"compaction waits":                  {Readiness{Compacting: true}, time.Second, TriggerMaintenance, SealWait},
		"grace expiry forces the seal":      {Readiness{Pending: true}, sealGrace, TriggerMaintenance, SealForced},
		"ceiling forces at once":            {Readiness{Pending: true}, 0, TriggerCeiling, SealForced},
		"ceiling with empty queue is plain": {ready, 0, TriggerCeiling, SealNormal},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, DecideSeal(tc.r, tc.elapsed, tc.trigger))
		})
	}
}

func TestGoalPermitsStop(t *testing.T) {
	t.Parallel()
	assert.True(t, GoalInactive.PermitsStop())
	assert.True(t, GoalPaused.PermitsStop(), "an intentionally paused goal stays paused through a restore")
	assert.False(t, GoalActive.PermitsStop())
	assert.False(t, GoalUnknown.PermitsStop(), "an unknown mode is no permission to stop")
}
