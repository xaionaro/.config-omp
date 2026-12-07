package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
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

func TestASuccessorOnItsOwnConnectionIsAdopted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t, fakeState{})
	defer func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(ctx)
		}
	}()
	old := r.s.conn
	conn, err := net.Dial("unix", r.m.Control.Path)
	require.NoError(t, err)
	defer conn.Close()
	hello, _ := json.Marshal(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal, SessionID: "S"})
	_, err = conn.Write(append(hello, '\n'))
	require.NoError(t, err)
	var msg ControlMessage
	require.Eventually(t, func() bool {
		select {
		case msg = <-r.m.Control.Events():
			return msg.Op == OpHello && msg.Conn != old
		default:
			return false
		}
	}, 5*time.Second, 5*time.Millisecond)

	require.NoError(t, r.m.onMessage(ctx, r.s, nil, msg))
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	r.m.evaluate(ctx, r.s)

	assert.Equal(t, msg.Conn, r.s.conn, "the same journal on a new connection moves the session to that stream")
	require.NotZero(t, r.s.seq, "later maintenance asks on the new stream")
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	require.NoError(t, err)
	var req ControlMessage
	require.NoError(t, json.Unmarshal(line, &req))
	assert.Equal(t, OpStatus, req.Op, "the request reached the successor's connection")
}

func TestAnOrderedExitPlacesTheLastReportedJournal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t, fakeState{})
	other := filepath.Join(r.dir, "switched.jsonl")
	require.NoError(t, os.WriteFile(other, nil, 0o600))
	r.m.Control.events <- ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other, SessionID: "T",
		FileID: fileID(t, other)}
	r.m.Control.events <- ControlMessage{Op: OpClosed, Conn: r.s.conn, CleanEOF: true}
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
	<-r.s.gen.Exited()

	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer watcher.Close()

	r.m.drainAfterExit(ctx, r.s, watcher)

	assert.Equal(t, other, r.s.journal, "the queued final switch names the journal placement acts on")
	assert.NotZero(t, r.s.version.Ino, "with the identity the extension observed in that frame")
}
