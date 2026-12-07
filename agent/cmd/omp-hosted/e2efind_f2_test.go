package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/unmetrecord"
)

// f2Stock is a fake stock omp for Run: it answers the settings and the session lease query the host and the real
// archiver ask, runs a generation that holds the journal open for writing, records SIGTERM in $DIR/termed, and as a successor (--restore) runs
// $DIR/on-restore first when that exists.
const f2Stock = `#!/bin/sh
case "$*" in
*goal.continuationModes*) echo '{"key":"goal.continuationModes","value":["interactive","rpc"]}'; exit 0;;
*extensionHandlers.modeControl*) echo '{"key":"extensionHandlers.modeControl","value":true}'; exit 0;;
*"session lease"*) echo '{"held":[],"unknown":[]}'; exit 0;;
*--restore*) [ -x DIR/on-restore ] && DIR/on-restore;;
esac
exec 4>>"$(cat DIR/journal)"; touch DIR/held
trap 'touch DIR/termed; exit 0' TERM
while :; do sleep 0.05; done
`

// f2Run is one hosted session driven by the real Run event loop: a fake stock generation, the cut rig's scripted
// extension on the control socket, and the given archiver.
type f2Run struct {
	rig  *cutRig
	done chan f2Result
}

// f2Result is what Run returned.
type f2Result struct {
	code int
	err  error
}

// startF2Run writes the journal at journal (already in its hosted project dir), starts Run on it with archive and
// plays its extension; the generation reports an idle, goal-free session, so the oversize journal is cut at once.
func startF2Run(
	t *testing.T,
	journal string,
	archive string,
	onRestore string,
) *f2Run {
	t.Helper()
	dir := t.TempDir()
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
	require.NoError(t, os.WriteFile(filepath.Join(dir, "journal"), []byte(journal), 0o600))
	writeExecutable(t, stock, strings.ReplaceAll(f2Stock, "DIR", dir))
	writeExecutable(t, filepath.Join(dir, "on-restore"), "#!/bin/sh\ntouch "+dir+"/successor\n"+onRestore+"\n")
	r := &cutRig{dir: dir, journal: journal}
	r.m = Maintainer{
		Host:     Host{Stock: stock, Archive: archive, Scope: testScope, SessionDir: filepath.Dir(journal)},
		Term:     &Terminal{in: devnull, out: out},
		Control:  control,
		UnmetDir: filepath.Join(dir, "unmet"),
		Budget:   5 * time.Second,
	}
	run := &f2Run{rig: r, done: make(chan f2Result, 1)}
	go func() {
		code, err := r.m.Run(ctx)
		run.done <- f2Result{code: code, err: err}
	}()
	// The extension reports only once the generation holds its journal: the writer it then proves.
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "held")); return err == nil },
		5*time.Second, 5*time.Millisecond)
	conn, err := net.Dial("unix", control.Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go r.fake(conn, fakeState{})
	return run
}

// wait returns Run's result; Run must end within the handoff budget.
func (f *f2Run) wait(t *testing.T) f2Result {
	t.Helper()
	select {
	case res := <-f.done:
		return res
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not end")
		return f2Result{}
	}
}

// unmetOf reads the unmet-bound record Run left for journal.
func (f *f2Run) unmetOf(
	t *testing.T,
	journal string,
) unmetrecord.Record {
	t.Helper()
	return readUnmet(t, unmetrecord.Path(f.rig.m.UnmetDir, canonicalJournal(journal))).Record
}

// f2Journal writes a valid oversize transcript for session S below a scratch hosted store and returns its
// canonical path and the store's agent dir. It has no summarized compaction, so placing it finds no candidate.
func f2Journal(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	agent := filepath.Join(base, "a")
	project := filepath.Join(agent, "hosted-sessions", "p")
	require.NoError(t, os.MkdirAll(project, 0o700))
	journal := filepath.Join(project, "x.jsonl")
	f, err := os.Create(journal)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"session","version":3,"id":"S","cwd":"/x","timestamp":"2026-12-07T10:00:00.000Z"}` + "\n" +
		`{"type":"message","id":"p","parentId":null,"timestamp":"2026-12-07T10:00:01.000Z","message":{"role":"user","content":"`)
	require.NoError(t, err)
	_, err = f.Write(bytes.Repeat([]byte("x"), maintenanceSize+1))
	require.NoError(t, err)
	_, err = f.WriteString(`"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return journal, agent
}

// f2ArchiverDir is the directory f2Archiver built into, if it ran; TestMain removes it.
var f2ArchiverDir string

// f2Archiver builds the real session-archive once per test binary.
var f2Archiver = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "f2-archive-")
	if err != nil {
		return "", err
	}
	f2ArchiverDir = dir
	bin := filepath.Join(dir, "session-archive")
	cmd := exec.Command("go", "build", "-o", bin, "../session-archive")
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", F2BuildError{Output: string(out), Err: err}
	}
	return bin, nil
})

// F2BuildError is a failed build of the real archiver.
type F2BuildError struct {
	Output string
	Err    error
}

// Error names the cause and the compiler's output.
func (e F2BuildError) Error() string {
	return "building session-archive: " + e.Err.Error() + ": " + e.Output
}

// realArchive writes a wrapper running the real archiver on agent's scratch store, logging when each placement
// starts and ends to events.
func realArchive(
	t *testing.T,
	agent string,
	events string,
) string {
	t.Helper()
	bin, err := f2Archiver()
	require.NoError(t, err)
	runtime := t.TempDir()
	wrapper := filepath.Join(t.TempDir(), "archive")
	writeExecutable(t, wrapper, "#!/bin/sh\ncmd=$1; shift\necho start >> "+events+"\n"+
		"XDG_RUNTIME_DIR="+runtime+" "+bin+" \"$cmd\" -agent-dir "+agent+" -backup "+filepath.Dir(agent)+"/b \"$@\"\n"+
		"code=$?\necho end >> "+events+"\nexit $code\n")
	return wrapper
}

// holder is an independent process holding journal open read-only; it records any signal it gets.
type holder struct {
	cmd  *exec.Cmd
	dir  string
	done chan struct{}
}

// holdOpen starts a holder of journal and waits for its open acknowledgment.
func holdOpen(
	t *testing.T,
	journal string,
) *holder {
	t.Helper()
	dir := t.TempDir()
	h := &holder{dir: dir, done: make(chan struct{})}
	h.cmd = exec.Command("sh", "-c", `exec 3<"$1"; trap 'echo sig >> `+dir+`/signals' TERM HUP INT QUIT USR1 USR2; `+
		`touch `+dir+`/open; while [ ! -f `+dir+`/release ]; do sleep 0.02; done; exec 3<&-; touch `+dir+`/closed`, "holder", journal)
	require.NoError(t, h.cmd.Start())
	go func() { _ = h.cmd.Wait(); close(h.done) }()
	t.Cleanup(func() { _ = h.cmd.Process.Kill(); <-h.done })
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "open")); return err == nil },
		5*time.Second, 5*time.Millisecond, "the holder opened the journal")
	return h
}

// release closes the holder's descriptor and waits for its close acknowledgment and exit.
func (h *holder) release(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "release"), nil, 0o600))
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the holder did not release")
	}
	require.FileExists(t, filepath.Join(h.dir, "closed"))
}

// digest is the journal's version and content hash.
func digest(
	t *testing.T,
	journal string,
) (unmetrecord.Version, [32]byte) {
	t.Helper()
	data, err := os.ReadFile(journal)
	require.NoError(t, err)
	return stoppedOf(t, journal), sha256.Sum256(data)
}

// notice meanings, classified by claim rather than prose.
const (
	claimsHolder    = "held by another process"
	releaseAdvice   = "Release whatever still holds the journal"
	unprovenClaim   = "without proof of its state"
	noReplaceClaim  = "nothing was replaced"
	publishedClaim  = "replaced at the path"
	backupClaim     = "backed up at"
	restoreAdvice   = "restore it from the backup"
	checkJournalAdv = "check the journal"
)

func TestF2RealHeldDescriptor(t *testing.T) {
	t.Parallel()
	journal, agent := f2Journal(t)
	events := filepath.Join(t.TempDir(), "events")
	archive := realArchive(t, agent, events)
	h := holdOpen(t, journal)
	before, sum := stoppedOf(t, journal), [32]byte{}

	run := startF2Run(t, journal, archive, "")
	res := run.wait(t)

	require.NoError(t, os.WriteFile(events, append(mustRead(t, events), "observer-read\n"...), 0o600))
	after, afterSum := digest(t, journal)
	_, sum = after, afterSum
	text := termText(t, run.rig)
	rec := run.unmetOf(t, journal)
	t.Run("FB-6 FA-20 the real archiver vetoes the held journal", func(t *testing.T) {
		require.ErrorAs(t, res.err, &PlaceConflictError{})
		var conflict PlaceConflictError
		require.ErrorAs(t, res.err, &conflict)
		assert.Contains(t, conflict.Reason, "open", "the veto is the open descriptor")
	})
	t.Run("FB-7 FA-20 the original is intact", func(t *testing.T) {
		assert.Equal(t, before.Dev, after.Dev)
		assert.Equal(t, before.Ino, after.Ino, "no replacement was published")
		assert.Equal(t, before.Size, after.Size)
		assert.Equal(t, sum, afterSum)
		assert.NoFileExists(t, filepath.Join(filepath.Dir(agent), "b", "hosted-sessions", "p", "x.jsonl"), "no backup")
	})
	t.Run("FB-8 no successor", func(t *testing.T) {
		assert.Equal(t, 1, res.code)
		assert.NoFileExists(t, filepath.Join(run.rig.dir, "successor"))
	})
	t.Run("FB-9 the holder is untouched", func(t *testing.T) {
		select {
		case <-h.done:
			t.Fatal("the holder must still run")
		default:
		}
		assert.NoFileExists(t, filepath.Join(h.dir, "signals"), "no signal reached the holder")
	})
	t.Run("FB-10 the conflict is not joined with cleanup errors", func(t *testing.T) {
		assert.NotErrorIs(t, res.err, os.ErrClosed)
		assert.False(t, errors.As(res.err, &LeafError{}), "no leaf cleanup error is joined")
	})
	t.Run("FB-11 FB-12 FB-13 the record", func(t *testing.T) {
		assert.Equal(t, UnmetOutstanding, rec.State)
		assert.Equal(t, "conflict", rec.Archive)
		assert.Equal(t, ContinuationNone, rec.Continuation)
		assert.Empty(t, rec.Location)
	})
	t.Run("FB-14 FB-15 FB-16 FA-15 the notice", func(t *testing.T) {
		assert.Contains(t, text, releaseAdvice)
		assert.Contains(t, text, checkJournalAdv)
		assert.NotContains(t, text, backupClaim)
		assert.NotContains(t, text, restoreAdvice)
		assert.NotContains(t, text, publishedClaim)
	})
	t.Run("FA-22 nothing reads the journal while placement runs", func(t *testing.T) {
		assert.Equal(t, "start\nend\nobserver-read\n", string(mustRead(t, events)))
	})
	t.Run("FA-21 after the holder releases, the real archiver places", func(t *testing.T) {
		h.release(t)
		stopped := stoppedOf(t, journal)
		outcome, report, err := run.rig.m.place(context.Background(), journal, stopped, "S",
			bindStock(t, run.rig.m.Host.Stock))
		require.NoError(t, err)
		assert.NotEqual(t, PlaceConflict, outcome)
		_, proven := placementReceipt(outcome, report, journal, "S", stopped)
		assert.True(t, proven, "a guarded receipt with its backup: %+v", report)
		assert.FileExists(t, report.Backup)
	})
}

func TestF2UnprovenConflictIsFailed(t *testing.T) {
	t.Parallel()
	// A settled conflict naming this journal and session but another stopped version: unproven, not a veto.
	wrongVersion := `echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"1:2:3:4\",` +
		`\"reason\":\"live: open\"}"; exit 4`
	// A matching conflict whose archiver family cannot be settled: custody unproven.
	unsettled := `cg=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup); chmod 400 $cg/cgroup.kill; echo $cg > CG; ` +
		`setsid sleep 30 >/dev/null 2>&1 </dev/null &` + "\n" +
		`echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",\"reason\":\"live: open\"}"; exit 4`
	// A matching settled conflict that is no live holder.
	otherSession := `echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",` +
		`\"reason\":\"not the stopped session\"}"; exit 4`
	for name, tc := range map[string]struct {
		body     string
		archive  string
		errCheck func(t *testing.T, err error)
		holder   bool
	}{
		"FA-13a FA-14a FB-3 FB-4 FB-5 FB-17 FC-4b wrong version": {body: wrongVersion, archive: "failed",
			errCheck: func(t *testing.T, err error) { assert.ErrorAs(t, err, &PlaceUnprovenError{}) }},
		"FA-13b FA-14b FC-4c custody unproven": {body: unsettled, archive: "failed",
			errCheck: func(t *testing.T, err error) { assert.ErrorAs(t, err, &FamilyNotSettledError{}) }},
		"FA-16 a non-liveness conflict": {body: otherSession, archive: "conflict",
			errCheck: func(t *testing.T, err error) { assert.ErrorAs(t, err, &PlaceConflictError{}) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			journal, _ := f2Journal(t)
			cg := filepath.Join(t.TempDir(), "cg")
			archive := filepath.Join(t.TempDir(), "archive")
			writeExecutable(t, archive, "#!/bin/sh\n"+archiveArgs+strings.ReplaceAll(tc.body, "CG", cg)+"\n")
			t.Cleanup(func() {
				if data, err := os.ReadFile(cg); err == nil {
					kill := filepath.Join(strings.TrimSpace(string(data)), "cgroup.kill")
					_ = os.Chmod(kill, 0o600)
					_ = os.WriteFile(kill, []byte("1"), 0o600)
				}
			})
			before, sum := digest(t, journal)

			run := startF2Run(t, journal, archive, "")
			res := run.wait(t)

			text := termText(t, run.rig)
			assert.NotErrorIs(t, res.err, os.ErrClosed, "the released predecessor is not cleaned up again")
			if name != "FA-16 a non-liveness conflict" {
				assert.False(t, errors.As(res.err, &PlaceConflictError{}), "no conflict error for an unproven result")
				assert.Contains(t, text, unprovenClaim, "the notice reports an unproven placement")
				assert.Contains(t, text, checkJournalAdv)
				assert.NotContains(t, text, noReplaceClaim)
			}
			tc.errCheck(t, res.err)
			assert.NotContains(t, text, claimsHolder, "no holder is claimed")
			assert.NotContains(t, text, releaseAdvice, "no holder release is advised")
			assert.Equal(t, tc.archive, run.unmetOf(t, journal).Archive)
			after, afterSum := digest(t, journal)
			assert.Equal(t, before.Ino, after.Ino)
			assert.Equal(t, sum, afterSum)
		})
	}
}

func TestF2NoticeAndErrorDiscloseOnlyWhatWasReported(t *testing.T) {
	t.Parallel()
	j := "/h/p/x.jsonl"
	t.Run("FA-17", func(t *testing.T) {
		none := manualRecoveryNotice(j, PlaceReport{Outcome: "failed"}, recoveryUnproven)
		assert.NotContains(t, none, backupClaim)
		assert.NotContains(t, none, restoreAdvice)
		with := manualRecoveryNotice(j, PlaceReport{Outcome: "failed", Backup: "/b/x.jsonl"}, recoveryUnproven)
		assert.Contains(t, with, backupClaim+" /b/x.jsonl")
		assert.Contains(t, with, restoreAdvice+" if needed")
	})
	t.Run("FA-18", func(t *testing.T) {
		assert.NotContains(t, manualRecoveryNotice(j, PlaceReport{Outcome: "failed"}, recoveryUnproven), publishedClaim)
		assert.Contains(t, manualRecoveryNotice(j, PlaceReport{Outcome: "failed", Published: true}, recoveryUnproven), publishedClaim)
	})
	t.Run("FA-19", func(t *testing.T) {
		assert.NotContains(t, PlaceUnprovenError{Journal: j, Cause: "c"}.Error(), "original at")
		assert.Contains(t, PlaceUnprovenError{Journal: j, Backup: "/b/x", Cause: "c"}.Error(), strconv.Quote("/b/x"))
	})
}

func TestF2ThePredecessorIsDetachedOnce(t *testing.T) {
	t.Parallel()
	t.Run("FA-09 FA-11", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		barrier := filepath.Join(r.dir, "go-on")
		archiveWith(t, r, `touch `+r.dir+`/placing; while [ ! -f `+barrier+` ]; do sleep 0.01; done; `+
			`echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",\"reason\":\"live: open\"}"; exit 4`)
		g := r.s.gen
		decided := make(chan error, 1)
		go func() { decided <- r.decide(t, false, maintenanceSize+1) }()
		require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(r.dir, "placing")); return err == nil },
			10*time.Second, 5*time.Millisecond)

		owned := r.s.gen

		require.NoError(t, os.WriteFile(barrier, nil, 0o600))
		err := <-decided
		_, abandonErr := r.m.abandon(context.Background(), r.s, err)
		assert.Nil(t, owned, "while placement runs the session owns no generation")
		assert.NotErrorIs(t, abandonErr, os.ErrClosed, "the predecessor was closed once")
		assert.ErrorIs(t, g.Close(), os.ErrClosed, "and it was closed")
	})
	t.Run("FA-10", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		number := r.s.gen.Number
		require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
		<-r.s.gen.Exited()
		require.NoError(t, r.s.gen.Close())
		r.s.gen = nil
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, err := r.m.restore(ctx, r.s, nil, SealNormal, number, ControlMessage{}, "", bindStock(t, r.m.Host.Stock),
			stoppedOf(t, r.journal))

		require.Error(t, err, "the unreporting successor fails")
		require.NotNil(t, r.s.gen, "restore started generation number+1 from the scalar alone")
		assert.Equal(t, number+1, r.s.gen.Number)
		_, _ = r.m.abandon(context.Background(), r.s, err)
	})
	t.Run("FA-12", func(t *testing.T) {
		t.Parallel()
		journal, _ := f2Journal(t)
		archive := unchangedArchive(t, t.TempDir())
		cg := filepath.Join(t.TempDir(), "successor-cg")
		// The successor makes its own leaf unremovable (a child cgroup) and never reports.
		run := startF2Run(t, journal, archive, `c=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup); mkdir $c/block; echo $c > `+cg)
		t.Cleanup(func() {
			if data, err := os.ReadFile(cg); err == nil {
				_ = os.Remove(filepath.Join(strings.TrimSpace(string(data)), "block"))
				_ = os.Remove(strings.TrimSpace(string(data)))
			}
		})

		res := run.wait(t)

		require.Error(t, res.err)
		assert.ErrorIs(t, res.err, syscall.EBUSY, "the successor's cleanup failure is kept")
		assert.ErrorAs(t, res.err, &LeafError{})
	})
}
