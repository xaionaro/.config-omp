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
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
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

// row3OffBranch is an off-branch entry id on parent that replays to the captured leaf active (stock's late usage).
func row3OffBranch(
	id string,
	parent string,
	active string,
) string {
	return `{"type":"model_usage","id":"` + id + `","parentId":"` + parent + `","activeLeafId":"` + active + `"}`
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
		"C-15 A-17 B-18 the descendant Q, not P or the later off-branch tail": {
			lines: []string{row3Header, p, row3Mode("q", "p", "goal", "active", "12"), row3OffBranch("x", "", "q")},
			leaf:  "q", tokens: "12"},
		"E2E-1 stock's exit and aborted reply below P": {
			lines: []string{row3Header, p, row3Exit, row3Abort}, leaf: "abort", tokens: "10"},
		"C-15 control stopped at P": {lines: []string{row3Header, p, row3OffBranch("x", "", "p")},
			leaf: "p", tokens: "10"},
		"B-18 a sampling change below Q keeps Q": {lines: []string{row3Header, p, row3Mode("q", "p", "goal", "active", "12"),
			`{"type":"sampling_change","id":"s","parentId":"q","activeLeafId":"q","sampling":{}}`}, leaf: "q", tokens: "12"},
		"A-17 a metadata child of P keeps P": {lines: []string{row3Header, p,
			`{"type":"model_usage","id":"u","parentId":"p","activeLeafId":"p"}`}, leaf: "p", tokens: "10"},
		"B-18 a fork below P replays its newest self-selected leaf": {
			lines: []string{row3Header, p, row3Mode("q", "p", "goal", "active", "12"), row3Mode("y", "p", "goal", "active", "13")},
			leaf:  "y", tokens: "13"},
		"B-18 a dangling captured leaf falls back to the newest self-selected": {lines: []string{row3Header, p,
			row3Mode("q", "p", "goal", "active", "12"), row3OffBranch("u", "q", "gone")}, leaf: "q", tokens: "12"},
		"B-18 a replayed leaf off P's branch accounts for no branch": {
			lines: []string{row3Header, p, row3Mode("z", "", "goal", "active", "13")}},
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

			got := ContinuationFailed
			// As restore does: the stopped branch is read from the checked stopped journal before anything runs.
			if stopped, err := StoppedBranch(r.journal, identityOf(info), info.Size(), r.s.id, "p", "G"); err == nil {
				got = r.m.continueGoal(ctx, r.s, nil, 1, SealForcedGoal, "G", stopped, identityOf(info), info.Size())
			}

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
	stopped, err := StoppedBranch(r.journal, identityOf(info), info.Size(), r.s.id, "p", "G")
	require.NoError(t, err)
	return r.m.continueGoal(ctx, r.s, watcher, 1, SealForcedGoal, "G", stopped, identityOf(info), info.Size())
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
		"A-22 a switch first, then the report": {[]string{"persist", "switch", "report"}, ContinuationFailed},
		// The stream ends only after the outcome (rig cleanup): an EOF already queued when the witness is read wins.
		"A-22 C-25 control: the report before EOF": {[]string{"persist", "report"}, ContinuationAdmitted},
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

// row3StockJournal returns the lines of the real stock 19.4.8 journal of E2E-1, each with its newline.
func row3StockJournal(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "e2e1-stock-19.4.8.jsonl"))
	require.NoError(t, err)
	return strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
}

const (
	// row3StockSession, row3StockGoal and row3StockSampled are the E2E-1 journal's session, goal and the leaf of the
	// final busy sample (stock's goal-continuation message); stock then wrote its exit and aborted reply.
	row3StockSession = "01a251ba-803a-7641-8783-bd040221df8a"
	row3StockGoal    = "15ebbbfb8111a4cc"
	row3StockSampled = "133ce926"
	// row3StockStopped counts the lines the stopped predecessor wrote (through the aborted reply 276ab9ea); the
	// next two are the successor's session_activation and its startup pause 497751aa.
	row3StockStopped = 20
)

func TestRow3RealStockChainResumes(t *testing.T) {
	t.Parallel()
	lines := row3StockJournal(t)
	arms := make(chan GoalRestoreIntent, 1)
	confirms := make(chan bool, 1)
	r, _ := row3Rig(t, func(r *cutRig, m ControlMessage, send func(ControlMessage), _ net.Conn) {
		if m.Op == OpConfirm {
			confirms <- m.OK
			return
		}
		arms <- *m.Intent
		// The successor: stock's own activation and startup pause exactly as recorded, then the resume on the pause.
		r.appendJournal(strings.TrimSuffix(lines[row3StockStopped]+lines[row3StockStopped+1], "\n"))
		r.appendJournal(`{"type":"mode_change","id":"res","parentId":"497751aa","mode":"goal","data":{"goal":{"id":"` +
			row3StockGoal + `","status":"active","tokensUsed":2,"timeUsedSeconds":4}}}`)
		send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "res"})
	})
	require.NoError(t, os.WriteFile(r.journal, []byte(strings.Join(lines[:row3StockStopped], "")), 0o600))
	r.s.id = row3StockSession
	info, err := os.Stat(r.journal)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	stopped, err := StoppedBranch(r.journal, identityOf(info), info.Size(), r.s.id, row3StockSampled, row3StockGoal)
	require.NoError(t, err)
	got := r.m.continueGoal(ctx, r.s, nil, 1, SealForcedGoal, row3StockGoal, stopped, identityOf(info), info.Size())

	assert.Equal(t, ContinuationFailed, got, "no continuation turn is played")
	require.Len(t, arms, 1)
	arm := <-arms
	assert.Equal(t, EntryID("276ab9ea"), arm.StoppedLeaf, "stock's aborted reply is the replayed stopped leaf")
	assert.Equal(t, GoalAccounting{TokensUsed: "2", TimeUsedSeconds: "4"}, arm.Accounting)
	require.Len(t, confirms, 1)
	assert.True(t, <-confirms, "the resume on stock's recorded startup pause is confirmed")
}

// row3QueueThenOpen makes the next journal open after armed is set run queue (which puts a stream event in the
// launcher's control queue) and then write, so a durable fact lands with the stream fact already queued.
func row3QueueThenOpen(
	t *testing.T,
	r *cutRig,
	armed *atomic.Bool,
	queue func(),
	write func(),
) {
	t.Helper()
	openJournal = func(path string) (*os.File, error) {
		if armed.CompareAndSwap(true, false) {
			queue()
			for len(r.m.Control.events) == 0 {
				runtime.Gosched()
			}
			write()
		}
		return os.Open(path)
	}
	t.Cleanup(func() { openJournal = os.Open })
}

func TestRow3QueuedStreamEndOvertakesLateDisk(t *testing.T) {
	// Not parallel: the read-boundary barrier replaces the package's journal opener.
	durable := row3Mode("q", "p", "goal_paused", "paused", "10") + "\n" + row3Mode("r", "q", "goal", "active", "10")
	for name, tc := range map[string]struct {
		admission bool
		end       string
		want      ContinuationOutcome
		confirmed bool
	}{
		"B-19 a queued switch before the durable resume":    {end: "switch", want: ContinuationFailed},
		"B-19 control: the durable resume confirms":         {want: ContinuationFailed, confirmed: true},
		"A-22 a queued EOF before the turn's witness":       {admission: true, end: "eof", want: ContinuationFailed, confirmed: true},
		"A-22 a queued switch before the turn's witness":    {admission: true, end: "switch", want: ContinuationFailed, confirmed: true},
		"A-22 control: the witness after the report admits": {admission: true, want: ContinuationAdmitted, confirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var armed atomic.Bool
			confirms := make(chan bool, 2)
			var conn net.Conn
			var send func(ControlMessage)
			r, watcher := row3Rig(t, func(r *cutRig, m ControlMessage, s func(ControlMessage), c net.Conn) {
				conn, send = c, s
				if m.Op == OpConfirm {
					confirms <- m.OK
					if m.OK && tc.admission {
						report := row3Turn(0)
						report.Token = m.Token
						armed.Store(true)
						send(report)
					}
					return
				}
				if tc.admission {
					r.appendJournal(durable)
				} else {
					armed.Store(true)
				}
				send(ControlMessage{Op: OpResumed, Generation: 1, Token: m.Intent.Token, OK: true, EntryID: "r"})
			})
			row3QueueThenOpen(t, r, &armed, func() {
				switch tc.end {
				case "switch":
					send(ControlMessage{Op: OpHello, Generation: 1, SessionFile: r.journal + ".other", SessionID: "O"})
				case "eof":
					_ = conn.Close()
				default:
					send(ControlMessage{Op: OpChanged, Generation: 1})
				}
			}, func() {
				if tc.admission {
					r.appendJournal(row3Tag("r"))
					return
				}
				r.appendJournal(durable)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			assert.Equal(t, tc.want, row3Continue(ctx, t, r, watcher))
			got := false
			for len(confirms) > 0 {
				got = got || <-confirms
			}
			assert.Equal(t, tc.confirmed, got, "a positive confirm only without a queued stream end")
		})
	}
}

func TestRow3StoppedBranchKeepsNoPayloads(t *testing.T) {
	// Not parallel: it measures the process's allocations.
	payload := strings.Repeat("x", 256<<10)
	lines := []string{row3Header, row3Mode("p", "", "goal", "active", "10")}
	parent := "p"
	for i := range 24 {
		id := "m" + strconv.Itoa(i)
		lines = append(lines, `{"type":"message","id":"`+id+`","parentId":"`+parent+
			`","message":{"role":"assistant","content":[{"type":"text","text":"`+payload+`"}]}}`)
		parent = id
	}
	journal := journalWith(t, lines...)
	info, err := os.Stat(journal)
	require.NoError(t, err)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stopped, err := StoppedBranch(journal, identityOf(info), info.Size(), "S", "p", "G")
	runtime.ReadMemStats(&after)

	require.NoError(t, err)
	assert.Equal(t, EntryID("m23"), stopped.Leaf)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d bytes for a %d-byte journal", allocated, info.Size())
	assert.Less(t, allocated, uint64(info.Size())*5/2, "the replay keeps no copy of message payloads")
}
