package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

// cutRig is a maintainer wired to a real control socket, a scripted fake extension and a shell generation that
// records any SIGTERM it gets and otherwise exits only when the fake extension's "stock" closes it.
type cutRig struct {
	m       Maintainer
	s       *session
	dir     string
	journal string
}

// fakeState is what the fake extension reports and how it answers a quiet shutdown.
type fakeState struct {
	busy bool
	// c4 scripts a C4 successor: "" answers nothing; "admitted" journals the tagged continuation and reports its run;
	// "untagged" reports a run start but journals only an ordinary message; "gated" resumes budget-limited.
	c4 string
	// goalID, when set, makes status samples report that goal active.
	goalID string
	// continuationModes is the fake stock's goal.continuationModes JSON value; empty is stock's default.
	continuationModes string
	// swapOnTerm makes the generation put another file at the journal path when it is stopped.
	swapOnTerm bool
	// busyFrom, when set, makes the busyFrom-th status answer and later ones report a running turn.
	busyFrom int
	// c4Script, when set, answers arm and confirm frames instead of the scripted c4 modes.
	c4Script func(m ControlMessage, send func(ControlMessage), conn net.Conn)
	// answer, when set, adjusts the n-th status answer (from 1) before it is sent; it runs on the fake's goroutine,
	// so a fixture can change the journal or the stock exactly at that barrier.
	answer func(n int, m *ControlMessage)
	// termScript runs in the generation's TERM trap before it records the signal.
	termScript string
}

// newCutRig starts generation 1 and a fake extension answering per state.
func newCutRig(t *testing.T, state fakeState) *cutRig {
	t.Helper()
	dir := t.TempDir()
	r := &cutRig{dir: dir, journal: filepath.Join(dir, "x.jsonl")}
	require.NoError(t, os.WriteFile(r.journal, []byte(headerLine("S")), 0o600))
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
	modes := state.continuationModes
	if modes == "" {
		modes = `["interactive","rpc"]`
	}
	// The fake stock answers the two settings the host reads and otherwise runs like a session.
	writeExecutable(t, stock, "#!/bin/sh\ncase \"$*\" in\n"+
		"*goal.continuationModes*) echo '{\"key\":\"goal.continuationModes\",\"value\":"+modes+"}'; exit 0;;\n"+
		"*extensionHandlers.modeControl*) echo '{\"key\":\"extensionHandlers.modeControl\",\"value\":true}'; exit 0;;\n"+
		"esac\nexec sleep 300\n")
	r.m = Maintainer{
		Host:     Host{Stock: stock, Archive: unchangedArchive(t, dir), Scope: testScope, SessionDir: dir},
		Term:     &Terminal{in: devnull, out: out},
		Control:  control,
		UnmetDir: filepath.Join(dir, "unmet"),
		Budget:   10 * time.Second,
	}
	onTerm := ""
	if state.swapOnTerm {
		// The path gets another file as the session stops: what a substituted transcript looks like.
		onTerm = `cp ` + r.journal + ` ` + r.journal + `.new; mv ` + r.journal + `.new ` + r.journal + `; `
	}
	onTerm += state.termScript
	// The generation holds the file named in $dir/hold open for appending once asked: a real writer descriptor.
	g := startShell(t, `trap '`+onTerm+`touch `+dir+`/termed; exit 0' TERM; touch `+dir+`/trapped; `+
		`while [ ! -f `+dir+`/close ]; do if [ -f `+dir+`/hold ] && [ -z "$h" ]; then exec 3>>"$(cat `+dir+`/hold)"; `+
		`h=1; touch `+dir+`/held; fi; sleep 0.05; done`)
	// A signal before the trap is set would end the shell without the record the tests read.
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "trapped")); return err == nil },
		5*time.Second, 10*time.Millisecond)
	r.s = &session{gen: g, journal: r.journal, id: "S", oversize: true, stock: bindStock(t, stock)}
	info, err := os.Lstat(r.journal)
	require.NoError(t, err)
	// The extension's first report observed this file live.
	r.s.version = unmetrecord.VersionOf(info)
	r.m.Term.Open(g.PTY)
	conn, err := net.Dial("unix", control.Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go r.fake(conn, state)
	go r.helloAfterTerm(conn)
	select {
	case hello := <-control.Events():
		require.Equal(t, OpHello, hello.Op)
		r.s.conn = hello.Conn
	case <-time.After(5 * time.Second):
		t.Fatal("the fake extension did not connect")
	}
	return r
}

// fake is the scripted extension: status samples per state, scripted C4 answers, and a hello from generation 2
// after a stop.
func (r *cutRig) fake(
	conn net.Conn,
	state fakeState,
) {
	send := func(m ControlMessage) {
		line, _ := json.Marshal(m)
		_, _ = conn.Write(append(line, '\n'))
	}
	send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal, SessionID: "S"})
	answers := 0
	jobs := 0
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var m ControlMessage
		if json.Unmarshal(scanner.Bytes(), &m) != nil {
			continue
		}
		if state.c4Script != nil && (m.Op == OpArm || m.Op == OpConfirm) {
			state.c4Script(m, send, conn)
			continue
		}
		switch m.Op {
		case OpStatus:
			answers++
			busy := state.busy || (state.busyFrom != 0 && answers >= state.busyFrom)
			goal := "inactive"
			if state.goalID != "" {
				goal = "active"
			}
			answer := ControlMessage{Op: OpStatus, Seq: m.Seq, Generation: 1, SessionFile: r.journal, SessionID: "S",
				Goal: goal, GoalID: GoalID(state.goalID), Idle: !busy, Jobs: &jobs, LeafID: "p"}
			if state.answer != nil {
				state.answer(answers, &answer)
			}
			send(answer)
		case OpArm:
			status := "active"
			if state.c4 == "gated" {
				status = goalBudgetLimited
			}
			// Stock's native startup pause on the stopped leaf, then the resume on it.
			r.appendJournal(`{"type":"mode_change","id":"q","parentId":"p","mode":"goal_paused","data":{"goal":{"id":"G","status":"paused","tokensUsed":10}}}`)
			r.appendJournal(`{"type":"mode_change","id":"r","parentId":"q","mode":"goal","data":{"goal":{"id":"G","status":"` +
				status + `"}}}`)
			send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, Goal: "active", EntryID: "r"})
		case OpConfirm:
			switch state.c4 {
			case "switched":
				send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal + ".other", SessionID: "O"})
			case "closed":
				_ = conn.Close()
				return
			case "replaced":
				data, _ := os.ReadFile(r.journal)
				_ = os.WriteFile(r.journal+".new", data, 0o600)
				_ = os.Rename(r.journal+".new", r.journal)
			}
			switch state.c4 {
			case "admitted", "mismatched", "switched", "replaced":
				r.appendJournal(`{"type":"custom_message","id":"c","parentId":"r","customType":"goal-continuation",` +
					`"content":"go on","timestamp":"2026-12-07T10:00:00.123Z"}`)
			case "untagged":
				r.appendJournal(`{"type":"message","id":"u","parentId":"r","message":{"role":"user"}}`)
			}
			if state.c4 != "gated" {
				// The turn report fingerprints the message it carried; "mismatched" names another instant.
				sum := sha256.Sum256([]byte("go on"))
				at := time.Date(2026, 12, 7, 10, 0, 0, 123e6, time.UTC).UnixMilli()
				if state.c4 == "mismatched" {
					at++
				}
				send(ControlMessage{Op: OpContinuationStarted, Generation: 1, Token: m.Token, Timestamp: at,
					Digest: hex.EncodeToString(sum[:])})
			}
		}
	}
}

// helloAfterTerm plays the successor's extension: once generation 1 got SIGTERM, generation 2 reports the same
// session.
func (r *cutRig) helloAfterTerm(conn net.Conn) {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r.termed() {
			// The successor reports the file it opened, as a real extension does.
			hello := ControlMessage{Op: OpHello, Generation: 2, SessionFile: r.journal, SessionID: "S"}
			if info, err := os.Stat(r.journal); err == nil {
				id := identityOf(info)
				hello.FileID = strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10)
			}
			line, _ := json.Marshal(hello)
			_, _ = conn.Write(append(line, '\n'))
			return
		}
	}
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
		Idle: !busy, Jobs: &jobs, Conn: r.s.conn, LeafID: "p"}
	return r.m.decide(ctx, r.s, nil, status)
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
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(context.Background())
			}
		})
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
	for scenario, tc := range map[string]struct {
		state fakeState
		want  ContinuationOutcome
	}{
		"admitted":                {fakeState{c4: "admitted"}, ContinuationAdmitted},
		"untagged":                {fakeState{c4: "untagged"}, ContinuationFailed},
		"another run's message":   {fakeState{c4: "mismatched"}, ContinuationFailed},
		"a session switch first":  {fakeState{c4: "switched"}, ContinuationFailed},
		"the stream ends first":   {fakeState{c4: "closed"}, ContinuationFailed},
		"the journal is replaced": {fakeState{c4: "replaced"}, ContinuationFailed},
		"budget gate":             {fakeState{c4: "gated"}, ContinuationGated},
		"interactive mode is off": {fakeState{c4: "untagged", continuationModes: `["rpc"]`}, ContinuationGated},
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, tc.state)
			r.m.Budget = time.Second
			ctx, cancel := context.WithTimeout(context.Background(), r.m.Budget)
			defer cancel()

			r.appendJournal(`{"type":"mode_change","id":"p","mode":"goal","data":{"goal":{"id":"G","status":"active","tokensUsed":10}}}`)
			info, err := os.Stat(r.journal)
			require.NoError(t, err)
			stopped, err := StoppedBranch(r.journal, identityOf(info), info.Size(), "S", "p", "G")
			require.NoError(t, err)
			got := r.m.continueGoal(ctx, r.s, nil, 0, SealQuiet, "G", stopped, identityOf(info), info.Size())

			assert.Equal(t, tc.want, got, "a generic run start next to a resume record is not admission")
			require.NoError(t, r.s.gen.Retire(context.Background()))
		})
	}
}

func TestSettledCutRetiresBySignalOnlyWhileStillSettled(t *testing.T) {
	t.Parallel()
	t.Run("at the bound nothing happens", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		require.NoError(t, r.decide(t, false, maintenanceSize))
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("one byte over the bound at a settled point retires the generation", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = time.Second
		g := r.s.gen
		_ = r.decide(t, false, maintenanceSize+1)
		assert.True(t, r.termed(), "the settled cut signals; stock is asked for nothing")
		select {
		case <-g.Exited():
		default:
			t.Fatal("the predecessor is gone")
		}
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(context.Background())
			}
		})
	})
	t.Run("a turn started before the final sample is no cut and no busy promotion", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busyFrom: 2})
		require.NoError(t, r.decide(t, false, maintenanceSize+1))
		r.assertUntouched(t)
		require.NoError(t, r.s.gen.Retire(context.Background()))
	})
	t.Run("an exit before the signal is an ordinary exit with no successor", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		g := r.s.gen
		stock := r.m.Host.Stock
		r.m.Host.ResolveStock = func() (string, error) {
			_ = os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600)
			<-g.Exited()
			return stock, nil
		}
		require.NoError(t, r.decide(t, false, maintenanceSize+1))
		assert.False(t, r.termed(), "nothing was signaled")
		assert.Same(t, g, r.s.gen, "no successor started; Run takes the ordinary-exit route")
	})
}

// unchangedArchive writes an archiver that completes a structural refusal: the original kept unchanged and backed
// up, the genuine guarded receipt that permits the one successor.
func unchangedArchive(
	t *testing.T,
	dir string,
) string {
	t.Helper()
	path := filepath.Join(dir, "archive-unchanged")
	writeExecutable(t, path, "#!/bin/sh\n"+archiveArgs+"echo \"{\\\"outcome\\\":\\\"not_compactable\\\",\\\"refusal\\\":"+
		"\\\"irreducible\\\",\\\"published\\\":false,\\\"unchanged\\\":true,\\\"backup\\\":\\\"$p.bak\\\",\\\"path\\\":"+
		"\\\"$p\\\",\\\"session\\\":\\\"$s\\\",\\\"checked\\\":\\\"$e\\\"}\"\nexit 3\n")
	return path
}

func TestTheWriterAndStoreAreAuthorizedBeforeAnyCut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("a journal outside the hosted store keeps stock's lifecycle", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		watcher, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer watcher.Close()
		outside := filepath.Join(t.TempDir(), "other.jsonl")
		require.NoError(t, os.WriteFile(outside, nil, 0o600))
		require.NoError(t, os.Truncate(outside, ceilingSize))

		r.m.attach(ctx, r.s, watcher, ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: outside,
			SessionID: "O"})
		r.m.evaluate(ctx, r.s)

		assert.Zero(t, r.s.seq, "no maintenance on a session the picker opened elsewhere")
		r.m.attach(ctx, r.s, watcher, ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: r.journal,
			SessionID: "S"})
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		assert.NotZero(t, r.s.seq, "back in the store, maintenance resumes")
	})
	t.Run("a new file at the path is not the writer until the generation reports it", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		writer := r.s.version
		require.NoError(t, os.WriteFile(r.journal+".new", nil, 0o600))
		require.NoError(t, os.Truncate(r.journal+".new", maintenanceSize+2))
		require.NoError(t, os.Rename(r.journal+".new", r.journal))

		r.m.evaluate(ctx, r.s)

		assert.Equal(t, writer.Ino, r.s.version.Ino, "a file event alone does not rebase the writer")
		jobs := 0
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpStatus, Seq: r.s.seq, Generation: 1,
			Conn: r.s.conn, SessionFile: r.journal, SessionID: "S", Goal: "inactive", Idle: true, Jobs: &jobs, LeafID: "p"}))
		assert.Equal(t, writer.Ino, r.s.version.Ino, "nor does the same path and ID echoed in a status")
		r.assertUntouched(t)
	})
	t.Run("a moved leaf at the final sample is no settled cut", func(t *testing.T) {
		t.Parallel()
		jobs := 0
		before := ControlMessage{SessionFile: "j", SessionID: "S", Goal: "inactive", Idle: true, Jobs: &jobs, LeafID: "a"}
		final := before
		final.LeafID = "b"
		assert.False(t, sameCut(SealNormal, before, final, &session{journal: "j", id: "S"}))
		paused := before
		paused.Goal = "paused"
		assert.False(t, sameCut(SealNormal, before, paused, &session{journal: "j", id: "S"}), "paused is not inactive")
		assert.True(t, sameCut(SealNormal, before, before, &session{journal: "j", id: "S"}))
	})
}

// archiveArgs is a fake archiver's prologue that reads place's -path and -session into $p and $s.
const archiveArgs = "while [ $# -gt 0 ]; do case \"$1\" in -path) p=$2;; -session) s=$2;; -expect) e=$2;; esac; shift; done\n"
