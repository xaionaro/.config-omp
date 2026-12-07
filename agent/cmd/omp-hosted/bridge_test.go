package main

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheBridgeIsBoundToItsConnectionAndRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	oversize := func(t *testing.T, r *cutRig) {
		t.Helper()
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		require.NotZero(t, r.s.seq, "an oversize journal asks for a sample")
	}
	t.Run("an unanswered request reports the bridge, never cuts", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		oversize(t, r)

		r.m.statusExpired(ctx, r.s)

		require.NotNil(t, r.s.record)
		assert.Contains(t, r.s.record.Reason, unmetReasonBridge)
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(ctx))
	})
	t.Run("a late answer to an earlier request is ignored", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		oversize(t, r)
		pending := r.s.seq
		jobs := 0

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpStatus, Seq: pending - 1, Generation: 1,
			Conn: r.s.conn, SessionFile: r.journal, SessionID: "S", Goal: "inactive", Idle: true, Jobs: &jobs}))

		assert.Equal(t, pending, r.s.seq, "the pending request still waits for its own answer")
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(ctx))
	})
	t.Run("a message from another connection is not heard", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		oversize(t, r)
		pending := r.s.seq
		jobs := 0

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpStatus, Seq: pending, Generation: 1,
			Conn: r.s.conn + 1, SessionFile: r.journal, SessionID: "S", Goal: "inactive", Idle: true, Jobs: &jobs}))

		assert.Equal(t, pending, r.s.seq)
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(ctx))
	})
	t.Run("a disconnect is reported once the journal is over the bound", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		oversize(t, r)

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpClosed, Conn: r.s.conn}))

		require.NotNil(t, r.s.record)
		assert.Contains(t, r.s.record.Reason, "disconnected")
		assert.Zero(t, r.s.seq, "nothing is awaited from a closed connection")
		require.NoError(t, r.s.gen.Retire(ctx))
	})
	t.Run("a change while a sample is pending is sampled again", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		oversize(t, r)
		pending := r.s.seq
		jobs := 1

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 1, Conn: r.s.conn}))
		assert.Equal(t, pending, r.s.seq, "the change coalesces into the pending request")
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpStatus, Seq: pending, Generation: 1,
			Conn: r.s.conn, SessionFile: r.journal, SessionID: "S", Goal: "inactive", Jobs: &jobs}))

		assert.Greater(t, r.s.seq, pending, "the retained wake asks once more")
		require.NoError(t, r.s.gen.Retire(ctx))
	})
}
