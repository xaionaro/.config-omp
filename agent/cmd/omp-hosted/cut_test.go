package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cutRig is a maintainer wired to a real control socket, a scripted fake extension and a shell generation that
// records any SIGTERM it gets and otherwise exits only when the fake extension's "stock" closes it.
type cutRig struct {
	m       Maintainer
	s       *session
	dir     string
	journal string
	// mu guards seen, the ops the fake extension received.
	mu   sync.Mutex
	seen []Op
}

// fakeState is what the fake extension reports and how it answers a quiet shutdown.
type fakeState struct {
	busy        bool
	refuseClose bool
}

// newCutRig starts generation 1 and a fake extension answering per state.
func newCutRig(t *testing.T, state fakeState) *cutRig {
	t.Helper()
	dir := t.TempDir()
	r := &cutRig{dir: dir, journal: filepath.Join(dir, "x.jsonl")}
	require.NoError(t, os.WriteFile(r.journal, nil, 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	control, err := ListenControl(ctx, filepath.Join(dir, "c.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	devnull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = devnull.Close() })
	out, err := os.Create(filepath.Join(dir, "term.out"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = out.Close() })
	stock := filepath.Join(dir, "stock")
	require.NoError(t, os.WriteFile(stock, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700))
	r.m = Maintainer{
		Host:     Host{Stock: stock, Archive: "/bin/false"},
		Term:     &Terminal{in: devnull, out: out},
		Control:  control,
		UnmetDir: filepath.Join(dir, "unmet"),
	}
	g := startShell(t, `trap 'touch `+dir+`/termed; exit 0' TERM; while [ ! -f `+dir+`/close ]; do sleep 0.05; done`)
	r.s = &session{gen: g, journal: r.journal, id: "S", oversize: true}
	conn, err := net.Dial("unix", control.Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go r.fake(conn, state)
	select {
	case hello := <-control.Events():
		require.Equal(t, OpHello, hello.Op)
	case <-time.After(5 * time.Second):
		t.Fatal("the fake extension did not connect")
	}
	return r
}

// fake is the scripted extension: status samples per state, quiet shutdown answered then "stock" closing natively
// after a delay, forced shutdown recorded, and a hello from generation 2 after a forced stop.
func (r *cutRig) fake(
	conn net.Conn,
	state fakeState,
) {
	send := func(m ControlMessage) {
		line, _ := json.Marshal(m)
		_, _ = conn.Write(append(line, '\n'))
	}
	send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal, SessionID: "S"})
	jobs := 0
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var m ControlMessage
		if json.Unmarshal(scanner.Bytes(), &m) != nil {
			continue
		}
		r.mu.Lock()
		r.seen = append(r.seen, m.Op)
		r.mu.Unlock()
		switch m.Op {
		case OpStatus:
			send(ControlMessage{Op: OpStatus, Seq: m.Seq, Generation: 1, SessionFile: r.journal, SessionID: "S",
				Goal: "inactive", Idle: !state.busy, Jobs: &jobs})
		case OpQuietShutdown:
			send(ControlMessage{Op: OpShutdownAnswer, Seq: m.Seq, Generation: 1, OK: !state.refuseClose})
			if !state.refuseClose {
				go func() {
					time.Sleep(300 * time.Millisecond)
					_ = os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600)
				}()
			}
		case OpShutdown:
			_ = os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600)
			go func() {
				time.Sleep(200 * time.Millisecond)
				send(ControlMessage{Op: OpHello, Generation: 2, SessionFile: r.journal, SessionID: "S"})
			}()
		}
	}
}

// saw reports whether the fake extension received op.
func (r *cutRig) saw(op Op) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, o := range r.seen {
		if o == op {
			return true
		}
	}
	return false
}

// termed reports whether generation 1 got SIGTERM.
func (r *cutRig) termed() bool {
	_, err := os.Stat(filepath.Join(r.dir, "termed"))
	return err == nil
}

// decide runs one decision on a status sample of the given readiness at size.
func (r *cutRig) decide(
	t *testing.T,
	busy bool,
	size int64,
) error {
	t.Helper()
	jobs := 0
	r.s.size, r.s.trigger = size, TriggerFor(size)
	status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "inactive",
		Idle: !busy, Jobs: &jobs}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return r.m.decide(ctx, r.s, nil, status)
}

func TestQuietCutClosesNativelyWithoutSignals(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	g := r.s.gen
	require.NoError(t, r.decide(t, false, maintenanceSize+1))

	require.NotNil(t, r.s.closing, "stock committed the close; the handoff waits for the real exit")
	assert.Same(t, g.PTY, r.m.Term.target.Load(), "ingress reopens after the commit, so a close prompt stays answerable")
	assert.False(t, r.saw(OpShutdown), "no forced shutdown below the ceiling")
	select {
	case <-g.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("the generation did not close natively")
	}
	assert.False(t, r.termed(), "a quiet cut never signals the live generation")
}

func TestQuietCutLateAdmissionRefusalKeepsSession(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{refuseClose: true})
	g := r.s.gen
	require.NoError(t, r.decide(t, false, maintenanceSize+1))

	assert.Nil(t, r.s.closing, "a refusal before stock committed is no cut")
	assert.Same(t, g.PTY, r.m.Term.target.Load(), "ingress reopens and the session goes on")
	select {
	case <-g.Exited():
		t.Fatal("a refused close must leave the generation running")
	case <-time.After(500 * time.Millisecond):
	}
	assert.False(t, r.termed())
	require.NoError(t, g.Retire(context.Background()))
}

func TestBusyCutOnlyAtTheCeiling(t *testing.T) {
	t.Parallel()
	t.Run("busy below the ceiling defers without a signal", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		require.NoError(t, r.decide(t, true, ceilingSize-1))
		assert.NotNil(t, r.s.record, "the unmet bound is recorded")
		assert.False(t, r.saw(OpShutdown) || r.saw(OpQuietShutdown), "nothing asks the busy session to stop")
		select {
		case <-r.s.gen.Exited():
			t.Fatal("a busy session below the ceiling keeps running")
		case <-time.After(500 * time.Millisecond):
		}
		assert.False(t, r.termed())
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("busy at the ceiling is forced", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		first := r.s.gen
		require.NoError(t, r.decide(t, true, ceilingSize))
		assert.True(t, r.saw(OpShutdown), "the ceiling stops the busy session")
		select {
		case <-first.Exited():
		default:
			t.Fatal("the forced cut stopped the busy generation before the successor")
		}
		assert.NotSame(t, first, r.s.gen, "a successor took over")
		out, err := os.ReadFile(filepath.Join(r.dir, "term.out"))
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(out), forcedSealWarning), "the user is warned first")
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
}
