package main

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

// refusedRig cuts a settled oversize session whose archiver refuses with a guarded not_compactable receipt and
// restores it in a successor; the fake extension then answers as that successor. It returns the rig, its placement
// log and the refused stopped version.
func refusedRig(t *testing.T) (*cutRig, string, unmetrecord.Version) {
	t.Helper()
	ctx := context.Background()
	var rig atomic.Pointer[cutRig]
	r := newCutRig(t, fakeState{answer: func(_ int, m *ControlMessage) {
		if rig.Load().termed() {
			m.Generation = 2
		}
	}})
	rig.Store(r)
	marker := r.markPlacements(t)
	r.m.Budget = 3 * time.Second
	t.Cleanup(func() { _ = r.s.gen.Retire(ctx) })
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	first := r.s.gen
	r.sampleAndDecide(t)
	require.True(t, r.termed())
	require.NotSame(t, first, r.s.gen, "the refusal's successor took over once")
	calls := placements(t, marker)
	require.Len(t, calls, 1)
	stopped, err := unmetrecord.ParseVersion(argOf(calls[0], "-expect"))
	require.NoError(t, err)
	return r, marker, stopped
}

// assertStillRefused checks that the refusal stands: one guarded placement, the same successor running and the
// bound outstanding.
func assertStillRefused(
	t *testing.T,
	r *cutRig,
	marker string,
	successor *Generation,
) {
	t.Helper()
	assert.Len(t, placements(t, marker), 1, "no second signal or placement")
	assert.Same(t, successor, r.s.gen, "the same successor keeps working")
	select {
	case <-successor.Exited():
		t.Fatal("the successor was stopped")
	default:
	}
	records := unmetRecords(t, r.m.UnmetDir)
	require.Len(t, records, 1)
	assert.NotEqual(t, UnmetResolved, records[0].State, "the bound stays outstanding")
	assert.NotEmpty(t, records[0].Location, "with its guarded backup")
}

// dispatchPending acts on the answer to a pending status request, if one was sent.
func (r *cutRig) dispatchPending(t *testing.T) {
	t.Helper()
	if r.s.seq == 0 {
		return
	}
	r.settled(t, r.m.onMessage(context.Background(), r.s, nil, r.next(t)))
}

func TestF1AGuardedRefusalWaitsForGrowth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("F1/successor readiness on the same journal", func(t *testing.T) {
		t.Parallel()
		r, marker, _ := refusedRig(t)
		successor := r.s.gen

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 2, Conn: r.s.conn}))
		r.dispatchPending(t)

		assertStillRefused(t, r, marker, successor)
	})
	t.Run("F1/growth of 100 MiB minus one byte", func(t *testing.T) {
		t.Parallel()
		r, marker, stopped := refusedRig(t)
		successor := r.s.gen
		require.NoError(t, os.Truncate(r.journal, stopped.Size+maintenanceSize-1))

		r.m.evaluate(ctx, r.s)
		r.dispatchPending(t)
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 2, Conn: r.s.conn}))
		r.dispatchPending(t)

		assertStillRefused(t, r, marker, successor)
	})
	t.Run("F1/growth of exactly 100 MiB", func(t *testing.T) {
		t.Parallel()
		r, marker, stopped := refusedRig(t)
		require.NoError(t, os.Truncate(r.journal, stopped.Size+maintenanceSize))

		r.m.evaluate(ctx, r.s)
		r.dispatchPending(t)

		calls := placements(t, marker)
		require.Len(t, calls, 2, "one new eligible attempt")
		assert.Equal(t, r.journal, argOf(calls[1], "-path"))
	})
	t.Run("F1/native exit is placed only", func(t *testing.T) {
		t.Parallel()
		r, marker, _ := refusedRig(t)
		successor := r.s.gen
		require.NoError(t, syscall.Kill(successor.Pid(), syscall.SIGKILL))
		<-successor.Exited()

		r.m.placeAfterExit(ctx, r.s, nil)

		calls := placements(t, marker)
		require.Len(t, calls, 2, "the exit gets its guarded placement")
		assert.True(t, strings.Contains(calls[1], r.journal))
		assert.Same(t, successor, r.s.gen, "and no relaunch")
	})
}
