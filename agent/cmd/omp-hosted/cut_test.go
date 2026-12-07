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
	// silentClose never answers a quiet shutdown; with exitSilently the generation exits anyway.
	silentClose  bool
	exitSilently bool
	// c4 scripts a C4 successor: "" answers nothing; "admitted" journals the tagged continuation and reports its run;
	// "untagged" reports a run start but journals only an ordinary message; "gated" resumes budget-limited.
	c4 string
	// goalID, when set, makes status samples report that goal active.
	goalID string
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
	require.NoError(t, os.WriteFile(stock, []byte("#!/bin/sh\nexec sleep 300\n"), 0o700))
	r.m = Maintainer{
		Host:     Host{Stock: stock, Archive: "/bin/false", Scope: testScope},
		Term:     &Terminal{in: devnull, out: out},
		Control:  control,
		UnmetDir: filepath.Join(dir, "unmet"),
		Budget:   10 * time.Second,
	}
	g := startShell(t, `trap 'touch `+dir+`/termed; exit 0' TERM; while [ ! -f `+dir+`/close ]; do sleep 0.05; done`)
	r.s = &session{gen: g, journal: r.journal, id: "S", oversize: true, stock: bindStock(t, stock)}
	r.m.Term.Open(g.PTY)
	conn, err := net.Dial("unix", control.Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go r.fake(conn, state)
	go r.helloAfterTerm(conn)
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
			goal := "inactive"
			if state.goalID != "" {
				goal = "active"
			}
			send(ControlMessage{Op: OpStatus, Seq: m.Seq, Generation: 1, SessionFile: r.journal, SessionID: "S",
				Goal: goal, GoalID: state.goalID, Idle: !state.busy, Jobs: &jobs})
		case OpArm:
			status := "active"
			if state.c4 == "gated" {
				status = goalBudgetLimited
			}
			r.appendJournal(`{"type":"mode_change","id":"r","parentId":"p","mode":"goal","data":{"goal":{"id":"G","status":"` +
				status + `"}}}`)
			send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, Goal: "active", EntryID: "r"})
		case OpConfirm:
			switch state.c4 {
			case "admitted":
				r.appendJournal(`{"type":"custom_message","id":"c","parentId":"r","customType":"goal-continuation"}`)
			case "untagged":
				r.appendJournal(`{"type":"message","id":"u","parentId":"r","message":{"role":"user"}}`)
			}
			if state.c4 != "gated" {
				send(ControlMessage{Op: OpContinuationStarted, Generation: 1, Token: m.Token})
			}
		case OpQuietShutdown:
			if state.silentClose {
				if state.exitSilently {
					_ = os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600)
				}
				continue
			}
			send(ControlMessage{Op: OpShutdownAnswer, Seq: m.Seq, Generation: 1, OK: !state.refuseClose})
			if !state.refuseClose {
				go func() {
					time.Sleep(300 * time.Millisecond)
					_ = os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600)
				}()
			}
		}
	}
}

// helloAfterTerm plays the successor's extension: once generation 1 got SIGTERM, generation 2 reports the same
// session.
func (r *cutRig) helloAfterTerm(conn net.Conn) {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r.termed() {
			line, _ := json.Marshal(ControlMessage{Op: OpHello, Generation: 2, SessionFile: r.journal, SessionID: "S"})
			_, _ = conn.Write(append(line, '\n'))
			return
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
	return r.decideAfter(t, busy, size, func() {})
}

// decideAfter grows the real journal to size, lets the maintainer observe it, runs change (a native rewrite, say)
// and then decides on a status sample of the given readiness.
func (r *cutRig) decideAfter(
	t *testing.T,
	busy bool,
	size int64,
	change func(),
) error {
	t.Helper()
	require.NoError(t, os.Truncate(r.journal, size))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r.m.evaluate(ctx, r.s)
	change()
	jobs := 0
	status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "inactive",
		Idle: !busy, Jobs: &jobs}
	return r.m.decide(ctx, r.s, nil, status)
}

func TestQuietCutClosesNativelyWithoutSignals(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	g := r.s.gen
	require.NoError(t, r.decide(t, false, maintenanceSize+1))

	require.NotNil(t, r.s.closing, "stock committed the close; the handoff waits for the real exit")
	assert.Equal(t, closeCommitted, r.s.closing.State)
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
	default:
	}
	assert.False(t, r.termed())
	require.NoError(t, g.Retire(context.Background()))
}

// count returns how many op messages the fake extension received.
func (r *cutRig) count(op Op) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, o := range r.seen {
		if o == op {
			n++
		}
	}
	return n
}

func TestQuietCloseWithoutAnswerIsNeitherRefusalNorCommitment(t *testing.T) {
	t.Parallel()
	t.Run("no answer within the budget", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{silentClose: true})
		r.m.Budget = time.Second // the wait for an answer that never comes ends at the budget
		g := r.s.gen
		require.NoError(t, r.decide(t, false, maintenanceSize+1))

		require.NotNil(t, r.s.closing, "the request stays outstanding")
		assert.Equal(t, closeAwaitingAnswer, r.s.closing.State, "no answer is not a commitment")
		assert.Same(t, g.PTY, r.m.Term.target.Load(), "stock's own close UI stays reachable")
		ctx := context.Background()
		r.m.evaluate(ctx, r.s)
		assert.Equal(t, 1, r.count(OpQuietShutdown), "the close is not requested again")
		select {
		case <-g.Exited():
			t.Fatal("no answer must not stop the session")
		default:
		}
		assert.False(t, r.termed(), "no answer never leads to a signal")

		r.m.lateCloseAnswer(ctx, r.s, ControlMessage{Op: OpShutdownAnswer, Seq: r.s.closing.Seq, Generation: 1, OK: true})
		assert.Equal(t, closeCommitted, r.s.closing.State, "a late commitment still continues the handoff")
		require.NoError(t, g.Retire(ctx))
	})
	t.Run("the generation exits before answering", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{silentClose: true, exitSilently: true})
		require.NoError(t, r.decide(t, false, maintenanceSize+1))

		require.NotNil(t, r.s.closing)
		assert.Equal(t, closeAwaitingAnswer, r.s.closing.State, "an exit without an answer is not a committed cut")
	})
}

// assertUntouched checks that generation g is running and got no signal, right after a synchronous decision.
func (r *cutRig) assertUntouched(t *testing.T) {
	t.Helper()
	select {
	case <-r.s.gen.Exited():
		t.Fatal("the session must keep running")
	default:
	}
	assert.False(t, r.termed(), "no signal reached the session")
	assert.False(t, r.saw(OpShutdown) || r.saw(OpQuietShutdown), "nothing asked the session to stop")
	assert.Same(t, r.s.gen.PTY, r.m.Term.target.Load(), "ingress is open")
}

func TestBusyCutOnlyAtTheCeiling(t *testing.T) {
	t.Parallel()
	t.Run("busy below the ceiling defers without a signal", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		require.NoError(t, r.decide(t, true, ceilingSize-1))
		assert.NotNil(t, r.s.record, "the unmet bound is recorded")
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("an observed ceiling that shrank before the cut is no authorization", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		require.NoError(t, r.decideAfter(t, true, ceilingSize, func() {
			require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		}))
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("a replaced journal at the ceiling is no authorization", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		require.NoError(t, r.decideAfter(t, true, ceilingSize, func() {
			other := r.journal + ".new"
			require.NoError(t, os.WriteFile(other, nil, 0o600))
			require.NoError(t, os.Truncate(other, ceilingSize))
			require.NoError(t, os.Rename(other, r.journal))
		}))
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("busy at the ceiling is forced", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		first := r.s.gen
		require.NoError(t, r.decide(t, true, ceilingSize))
		assert.True(t, r.termed(), "the ceiling retires the busy session gracefully first")
		assert.NotSame(t, first, r.s.gen, "a successor took over")
		t.Cleanup(func() { _ = r.s.gen.Retire(context.Background()) })
		select {
		case <-first.Exited():
		default:
			t.Fatal("the forced cut stopped the busy generation")
		}
		out, err := os.ReadFile(filepath.Join(r.dir, "term.out"))
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(out), forcedSealWarning), "the user is warned first")
	})
}

// appendJournal appends one line to the rig's journal.
func (r *cutRig) appendJournal(line string) {
	f, err := os.OpenFile(r.journal, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}

func TestGoalContinuationNeedsTheTaggedNativeTurn(t *testing.T) {
	t.Parallel()
	for scenario, want := range map[string]ContinuationOutcome{
		"admitted": ContinuationAdmitted,
		"untagged": ContinuationFailed,
		"gated":    ContinuationGated,
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{c4: scenario})
			r.m.Budget = time.Second
			ctx, cancel := context.WithTimeout(context.Background(), r.m.Budget)
			defer cancel()

			got := r.m.continueGoal(ctx, r.s, nil, 0, SealQuiet, "G", 0)

			assert.Equal(t, want, got, "a generic run start next to a resume record is not admission")
			require.NoError(t, r.s.gen.Retire(context.Background()))
		})
	}
}
