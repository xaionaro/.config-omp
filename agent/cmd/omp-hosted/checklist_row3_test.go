package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Row 3 of the frozen O1 checklist: the C4 handoff binds the actual stopped branch, confirms only the resume on
// stock's attested startup pause, admits only the exact first native turn on the anchored journal, and the shipped
// terminal fence cuts a kernel-blocked keystroke write.

const (
	// row3Header is the stock session header of the fixtures' session S.
	row3Header = `{"type":"session","version":3,"id":"S"}`
	// row3Exit, row3Abort and row3Activation are what real stock 19.4.8 writes between a signal stop at p and the
	// successor's startup pause (E2E-1).
	row3Exit       = `{"type":"custom","customType":"session_exit","id":"exit","parentId":"p"}`
	row3Abort      = `{"type":"message","id":"abort","parentId":"exit","message":{"role":"assistant","content":[],"stopReason":"aborted"}}`
	row3Activation = `{"type":"custom","customType":"session_activation","id":"act","parentId":"abort"}`
	// row3TagAt is the fixtures' native continuation message timestamp.
	row3TagAt = "2026-12-07T10:00:00.123Z"
)

// row3Mode is a goal mode entry of goal G.
func row3Mode(
	id string,
	parent string,
	mode string,
	status string,
	tokens string,
) string {
	return `{"type":"mode_change","id":"` + id + `","parentId":"` + parent + `","mode":"` + mode +
		`","data":{"goal":{"id":"G","status":"` + status + `","tokensUsed":` + tokens + `}}}`
}

// row3Tag is stock's tagged goal-continuation message c on parent.
func row3Tag(parent string) string {
	return `{"type":"custom_message","id":"c","parentId":"` + parent +
		`","customType":"goal-continuation","content":"go on","timestamp":"` + row3TagAt + `"}`
}

// row3Turn is the extension's fingerprint of row3Tag, shifted by skew milliseconds.
func row3Turn(skew int64) ControlMessage {
	sum := sha256.Sum256([]byte("go on"))
	at, _ := time.Parse(time.RFC3339Nano, row3TagAt)
	return ControlMessage{Op: OpContinuationStarted, Generation: 1, Timestamp: at.UnixMilli() + skew,
		Digest: hex.EncodeToString(sum[:])}
}

// appendTo appends lines to path.
func appendTo(
	t *testing.T,
	path string,
	lines ...string,
) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	require.NoError(t, errors.Join(err, f.Close()))
}

func TestRow3ArmNamesTheActualStoppedBranch(t *testing.T) {
	t.Parallel()
	p := row3Mode("p", "", "goal", "active", "10")
	for name, tc := range map[string]struct {
		lines  []string
		swap   bool
		leaf   EntryID
		tokens json.Number
	}{
		"C-15 A-17 B-18 the descendant Q, not P or the later tail sibling": {
			lines: []string{row3Header, p, row3Mode("q", "p", "goal", "active", "12"), row3Mode("x", "", "goal", "active", "99")},
			leaf:  "q", tokens: "12"},
		"E2E-1 stock's exit and aborted reply below P": {
			lines: []string{row3Header, p, row3Exit, row3Abort}, leaf: "abort", tokens: "10"},
		"C-15 control stopped at P": {lines: []string{row3Header, p, row3Mode("x", "", "goal", "active", "99")},
			leaf: "p", tokens: "10"},
		"B-18 a fork below P accounts for no branch": {
			lines: []string{row3Header, p, row3Mode("q", "p", "goal", "active", "12"), row3Mode("y", "p", "goal", "active", "13")}},
		"A-17 C-26 an unrelated header": {lines: []string{`{"type":"session","version":3,"id":"OTHER"}`, p,
			row3Mode("q", "p", "goal", "active", "12")}},
		"C-26 the checked binding swapped before the arm": {lines: []string{row3Header, p}, swap: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			arms := make(chan GoalRestoreIntent, 2)
			r := newCutRig(t, fakeState{c4Script: func(m ControlMessage, send func(ControlMessage), _ net.Conn) {
				if m.Op == OpArm {
					arms <- *m.Intent
					send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token})
				}
			}})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, os.WriteFile(r.journal, []byte(strings.Join(tc.lines, "\n")+"\n"), 0o600))
			info, err := os.Stat(r.journal)
			require.NoError(t, err)
			if tc.swap {
				// Same-looking goal and branch IDs, unrelated session header and accounting, at the same path.
				other := filepath.Join(r.dir, "other.jsonl")
				require.NoError(t, os.WriteFile(other, []byte(`{"type":"session","version":3,"id":"OTHER"}`+"\n"+
					row3Mode("p", "", "goal", "active", "77")+"\n"), 0o600))
				require.NoError(t, os.Rename(other, r.journal))
			}

			got := r.m.continueGoal(ctx, r.s, nil, 1, SealForcedGoal, "G", "p", identityOf(info), info.Size())

			assert.Equal(t, ContinuationFailed, got, "the fake refuses every resume")
			if tc.leaf == "" {
				assert.Empty(t, arms, "nothing is armed without the exact stopped branch of the checked session")
				return
			}
			require.Len(t, arms, 1)
			arm := <-arms
			assert.Equal(t, tc.leaf, arm.StoppedLeaf, "the arm names the actual stopped leaf")
			assert.Equal(t, tc.tokens, arm.Accounting.TokensUsed, "with that leaf's stopped accounting")
		})
	}
}

func TestRow3ResumeNeedsTheAttestedStartupPause(t *testing.T) {
	t.Parallel()
	pre := []string{row3Header, row3Mode("p", "", "goal", "active", "10"), row3Exit, row3Abort}
	offset := int64(len(strings.Join(pre, "\n")) + 1)
	pause := row3Mode("q", "act", "goal_paused", "paused", "10")
	for name, tc := range map[string]struct {
		post   []string
		status string
	}{
		"E2E-1 the resume on the pause through stock's activation": {
			post: []string{row3Activation, pause, row3Mode("r", "q", "goal", "active", "10")}, status: "active"},
		"A-19 C-21 durable budget-limited is the stock gate": {
			post: []string{row3Activation, pause, row3Mode("r", "q", "goal", goalBudgetLimited, "10")}, status: goalBudgetLimited},
		"A-18 C-20 an unproved bridge between pause and resume": {post: []string{row3Activation, pause,
			`{"type":"message","id":"b","parentId":"q","message":{"role":"user"}}`, row3Mode("r", "b", "goal", "active", "10")}},
		"A-18 a resume orphaned from the pause": {post: []string{row3Activation, pause,
			`{"type":"message","id":"o","parentId":"act","message":{"role":"user"}}`, row3Mode("r", "o", "goal", "active", "10")}},
		"C-21 a paused status at R":   {post: []string{row3Activation, pause, row3Mode("r", "q", "goal", "paused", "10")}},
		"A-19 an invalid status at R": {post: []string{row3Activation, pause, row3Mode("r", "q", "goal", "bogus", "10")}},
		"E2E-1 a foreign entry before the pause": {post: []string{
			`{"type":"message","id":"act","parentId":"abort","message":{"role":"user"}}`, pause,
			row3Mode("r", "q", "goal", "active", "10")}},
		"another goal's pause": {post: []string{row3Activation,
			`{"type":"mode_change","id":"q","parentId":"act","mode":"goal_paused","data":{"goal":{"id":"H","status":"paused"}}}`,
			row3Mode("r", "q", "goal", "active", "10")}},
	} {
		journal := journalWith(t, append(append([]string(nil), pre...), tc.post...)...)
		info, err := os.Stat(journal)
		require.NoError(t, err)

		status, found, err := ResumeRecord(journal, identityOf(info), offset, "G", "r", "abort")

		require.NoError(t, err, name)
		assert.Equal(t, tc.status != "", found, name)
		assert.Equal(t, tc.status, status, name)
	}
}

func TestRow3AnchoredReadsIgnoreASubstitute(t *testing.T) {
	// Not parallel: the read-boundary barrier replaces the package's journal opener.
	resume := row3Mode("r", "p", "goal", "active", "10")
	// swapOnOpen installs substitute at the journal path between the anchored check and the read.
	swapOnOpen := func(substitute string) {
		openJournal = func(path string) (*os.File, error) {
			openJournal = os.Open
			if err := os.Rename(substitute, path); err != nil {
				return nil, err
			}
			return os.Open(path)
		}
	}
	t.Cleanup(func() { openJournal = os.Open })
	turn := row3Turn(0)
	fp := TurnFingerprint{Timestamp: turn.Timestamp, Digest: turn.Digest}

	t.Run("C-22 resume", func(t *testing.T) {
		journal := journalWith(t, row3Header, row3Mode("p", "", "goal", "active", "10"))
		info, err := os.Stat(journal)
		require.NoError(t, err)
		offset := info.Size()
		substitute := journalWith(t, row3Header, row3Mode("p", "", "goal", "active", "10"),
			row3Mode("q", "p", "goal_paused", "paused", "10"), row3Mode("r", "q", "goal", "active", "10"))
		swapOnOpen(substitute)
		_, found, err := ResumeRecord(journal, identityOf(info), offset, "G", "r", "p")
		assert.ErrorAs(t, err, &JournalReplacedError{}, "a substitute read after the check confirms nothing")
		assert.False(t, found)

		anchored := journalWith(t, row3Header, row3Mode("p", "", "goal", "active", "10"))
		info, err = os.Stat(anchored)
		require.NoError(t, err)
		appendTo(t, anchored, row3Mode("q", "p", "goal_paused", "paused", "10"), row3Mode("r", "q", "goal", "active", "10"))
		_, found, err = ResumeRecord(anchored, identityOf(info), info.Size(), "G", "r", "p")
		require.NoError(t, err)
		assert.True(t, found, "the same write on the anchored inode confirms")
	})
	t.Run("A-20 C-22 admission", func(t *testing.T) {
		journal := journalWith(t, resume)
		info, err := os.Stat(journal)
		require.NoError(t, err)
		swapOnOpen(journalWith(t, resume, row3Tag("r")))
		ok, err := ContinuationWitnessed(journal, identityOf(info), 0, "r", fp)
		assert.ErrorAs(t, err, &JournalReplacedError{}, "a substitute's witness admits nothing")
		assert.False(t, ok)

		journal = journalWith(t, resume)
		appendTo(t, journal, row3Tag("r"))
		info, err = os.Stat(journal)
		require.NoError(t, err)
		ok, err = ContinuationWitnessed(journal, identityOf(info), 0, "r", fp)
		require.NoError(t, err)
		assert.True(t, ok, "the anchored file's witness is creditable")
	})
}

// row3Rig is a cut rig whose fake extension runs script, with a watcher on its journal directory.
func row3Rig(
	t *testing.T,
	script func(r *cutRig, m ControlMessage, send func(ControlMessage), conn net.Conn),
) (*cutRig, *fsnotify.Watcher) {
	t.Helper()
	var r *cutRig
	ready := make(chan struct{})
	r = newCutRig(t, fakeState{c4Script: func(m ControlMessage, send func(ControlMessage), conn net.Conn) {
		<-ready
		script(r, m, send, conn)
	}})
	close(ready)
	require.NoError(t, os.WriteFile(r.journal, []byte(row3Header+"\n"+row3Mode("p", "", "goal", "active", "10")+"\n"), 0o600))
	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	t.Cleanup(func() { _ = watcher.Close() })
	require.NoError(t, watcher.Add(r.dir))
	return r, watcher
}

// row3Continue runs continueGoal on r and returns its outcome.
func row3Continue(
	ctx context.Context,
	t *testing.T,
	r *cutRig,
	watcher *fsnotify.Watcher,
) ContinuationOutcome {
	t.Helper()
	info, err := os.Stat(r.journal)
	require.NoError(t, err)
	return r.m.continueGoal(ctx, r.s, watcher, 1, SealForcedGoal, "G", "p", identityOf(info), info.Size())
}

func TestRow3DurabilityWaitEndsOnTheStream(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]string{
		"B-19 a session switch while awaiting the durable resume": "switch",
		"B-20 EOF while awaiting the durable resume":              "eof",
		"B-19 B-20 control: the durable resume confirms":          "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			confirms := make(chan bool, 2)
			r, watcher := row3Rig(t, func(r *cutRig, m ControlMessage, send func(ControlMessage), conn net.Conn) {
				switch {
				case m.Op == OpConfirm:
					confirms <- m.OK
				case end == "":
					r.appendJournal(row3Mode("q", "p", "goal_paused", "paused", "10") + "\n" + row3Mode("r", "q", "goal", "active", "10"))
					send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "r"})
				case end == "switch":
					send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "r"})
					send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal + ".other", SessionID: "O"})
				default:
					send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "r"})
					_ = conn.Close()
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan ContinuationOutcome, 1)
			go func() {
				admit, stop := context.WithTimeout(ctx, 2*time.Second)
				defer stop()
				if end != "" {
					admit = ctx
				}
				done <- row3Continue(admit, t, r, watcher)
			}()
			var got ContinuationOutcome
			late := false
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				// The harness can still deliver the durable entry at the old anchored path.
				late = true
				r.appendJournal(row3Mode("q", "p", "goal_paused", "paused", "10") + "\n" + row3Mode("r", "q", "goal", "active", "10"))
				got = <-done
			}

			assert.Equal(t, ContinuationFailed, got)
			if end == "" {
				require.Len(t, confirms, 1)
				assert.True(t, <-confirms, "the durable resume is confirmed")
				return
			}
			assert.False(t, late, "the wait ended on the stream, not on the enclosing deadline")
			for len(confirms) > 0 {
				assert.False(t, <-confirms, "no positive confirm after the stream ended")
			}
		})
	}
}

func TestRow3AdmissionNeedsTheExactStreamAndDisk(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		steps []string
		want  ContinuationOutcome
	}{
		"B-21 event first, then persistence":           {[]string{"report", "persist"}, ContinuationAdmitted},
		"B-21 the fingerprint alone":                   {[]string{"report"}, ContinuationFailed},
		"B-22 persistence first, then the exact event": {[]string{"persist", "report"}, ContinuationAdmitted},
		"B-22 persistence and another input":           {[]string{"persist", "other"}, ContinuationFailed},
		"A-22 C-25 EOF first, the report on a stale stream": {[]string{"persist", "eof", "stale"},
			ContinuationFailed},
		"A-22 a switch first, then the report":     {[]string{"persist", "switch", "report"}, ContinuationFailed},
		"A-22 C-25 control: the report before EOF": {[]string{"persist", "report", "eof"}, ContinuationAdmitted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, watcher := row3Rig(t, func(r *cutRig, m ControlMessage, send func(ControlMessage), conn net.Conn) {
				if m.Op == OpArm {
					r.appendJournal(row3Mode("q", "p", "goal_paused", "paused", "10") + "\n" + row3Mode("r", "q", "goal", "active", "10"))
					send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "r"})
					return
				}
				for _, step := range tc.steps {
					report := row3Turn(0)
					report.Token = m.Token
					switch step {
					case "persist":
						r.appendJournal(row3Tag("r"))
					case "report":
						send(report)
					case "other":
						other := row3Turn(5)
						other.Token = m.Token
						send(other)
					case "switch":
						send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal + ".other", SessionID: "O"})
					case "eof":
						_ = conn.Close()
					case "stale":
						stale, err := net.Dial("unix", r.m.Control.Path)
						if err != nil {
							return
						}
						line, _ := json.Marshal(report)
						_, _ = stale.Write(append(line, '\n'))
						_ = stale.Close()
					}
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			assert.Equal(t, tc.want, row3Continue(ctx, t, r, watcher))
		})
	}
}

// writable reports whether the kernel would accept a write on f now.
func writable(
	t *testing.T,
	f *os.File,
) bool {
	t.Helper()
	raw, err := f.SyscallConn()
	require.NoError(t, err)
	ready := false
	require.NoError(t, raw.Control(
		// poll the master's write side without blocking.
		func(fd uintptr) {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			n, _ := unix.Poll(fds, 0)
			ready = n > 0 && fds[0].Revents&unix.POLLOUT != 0
		}))
	return ready
}

func TestRow3SealCutsAKernelBlockedWrite(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]bool{
		"A-23 the shipped open/resize keeps the fence":        false,
		"A-23 broken control: a blocking master cannot fence": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startShell(t, `exec sleep 30`) // never reads its input
			defer func() { _ = g.Retire(context.Background()) }()
			outer, tty, err := pty.Open()
			require.NoError(t, err)
			defer outer.Close()
			defer tty.Close()
			require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 30, Cols: 100}))
			master := g.PTY
			if broken {
				// A blocking descriptor of the same master, as File.Fd leaves it: no deadline can cut its write.
				master = blockingDup(t, g.PTY)
			}
			term := &Terminal{in: tty}
			term.Open(master)
			// The shipped resize relay path, on the routed master.
			require.NoError(t, inheritSize(term.in, master))
			done := make(chan struct{})
			go func() {
				defer close(done)
				term.deliver(bytes.Repeat([]byte("p"), 1<<20))
			}()
			// Kernel-side backpressure, not just a claimed write: the master's queue is full.
			require.Eventually(t, func() bool {
				term.mu.Lock()
				defer term.mu.Unlock()
				return term.inflight != nil && !writable(t, master)
			}, 5*time.Second, time.Millisecond)

			sealed := make(chan error, 1)
			go func() { sealed <- term.Seal() }()
			var sealErr error
			select {
			case sealErr = <-sealed:
			case <-time.After(5 * time.Second):
				t.Fatal("Seal hung on a blocked write to the session's pty")
			}
			if broken {
				assert.ErrorAs(t, sealErr, &SealError{}, "a fence that cannot cut the write must not authorize a cut")
				return
			}
			require.NoError(t, sealErr)
			select {
			case <-done:
			default:
				t.Fatal("Seal returned while the write was still in flight")
			}

			// The successor gets only what is typed after it opens.
			out := filepath.Join(t.TempDir(), "in")
			next := startShell(t, `stty raw -echo; head -c 3 > `+out+`; sleep 30`)
			defer func() { _ = next.Retire(context.Background()) }()
			term.Open(next.PTY)
			term.deliver([]byte("new"))
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(out)
				return err == nil && len(data) == 3
			}, 5*time.Second, 5*time.Millisecond)
			assert.Equal(t, "new", string(mustRead(t, out)), "no old input reached the successor")
		})
	}
}

// blockingDup returns a blocking, non-pollable descriptor of f's open file.
func blockingDup(
	t *testing.T,
	f *os.File,
) *os.File {
	t.Helper()
	raw, err := f.SyscallConn()
	require.NoError(t, err)
	dup := -1
	require.NoError(t, raw.Control(
		// duplicate the descriptor without changing the original's mode.
		func(fd uintptr) { dup, err = unix.Dup(int(fd)) }))
	require.NoError(t, err)
	// O_NONBLOCK is shared by the open file; clearing it makes NewFile a plain blocking file.
	require.NoError(t, unix.SetNonblock(dup, false))
	blocking := os.NewFile(uintptr(dup), f.Name())
	t.Cleanup(func() { _ = blocking.Close() })
	return blocking
}
