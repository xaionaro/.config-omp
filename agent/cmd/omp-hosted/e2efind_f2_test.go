package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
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
	"omp.local/archivepolicy"
	"omp.local/unmetrecord"
)

// f2Stock is a fake stock omp for Run: it answers the settings and the session lease query the host and the real
// archiver ask, (the lease from $DIR/lease when the test wrote one), runs a generation that holds the journal open for writing, records SIGTERM in $DIR/termed, and as a successor (--restore) runs
// $DIR/on-restore first when that exists.
const f2Stock = `#!/bin/sh
case "$*" in
*goal.continuationModes*) echo '{"key":"goal.continuationModes","value":["interactive","rpc"]}'; exit 0;;
*extensionHandlers.modeControl*) echo '{"key":"extensionHandlers.modeControl","value":true}'; exit 0;;
*"session lease"*) if [ -f DIR/lease ]; then cat DIR/lease; else echo '{"held":[],"unknown":[]}'; fi; exit 0;;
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
	lease string,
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
	if lease != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "lease"), []byte(lease), 0o600))
	}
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
// canonical path, the store's agent dir and the SHA-256 of the bytes written, hashed as they were generated (the
// file is never read back for it). It has no summarized compaction, so placing it finds no candidate.
func f2Journal(t *testing.T) (string, string, [32]byte) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	agent := filepath.Join(base, "a")
	project := filepath.Join(agent, "hosted-sessions", "p")
	require.NoError(t, os.MkdirAll(project, 0o700))
	journal := filepath.Join(project, "x.jsonl")
	f, err := os.Create(journal)
	require.NoError(t, err)
	sum := sha256.New()
	w := io.MultiWriter(f, sum)
	_, err = io.WriteString(w, `{"type":"session","version":3,"id":"S","cwd":"/x","timestamp":"2026-12-07T10:00:00.000Z"}`+"\n"+
		`{"type":"message","id":"p","parentId":null,"timestamp":"2026-12-07T10:00:01.000Z","message":{"role":"user","content":"`)
	require.NoError(t, err)
	_, err = w.Write(bytes.Repeat([]byte("x"), maintenanceSize+1))
	require.NoError(t, err)
	_, err = io.WriteString(w, `"}}`+"\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	var digest [32]byte
	copy(digest[:], sum.Sum(nil))
	return journal, agent, digest
}

// f2Fork writes a fork transcript C beside journal whose header continues journal (parentSession): a descendant
// whose liveness protects journal too.
func f2Fork(
	t *testing.T,
	journal string,
) string {
	t.Helper()
	child := filepath.Join(filepath.Dir(journal), "child.jsonl")
	require.NoError(t, os.WriteFile(child, []byte(`{"type":"session","version":3,"id":"C","cwd":"/x",`+
		`"timestamp":"2026-12-07T11:00:00.000Z","parentSession":`+strconv.Quote(journal)+`}`+"\n"), 0o600))
	return child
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
// starts and ends to events and keeping each receipt line the archiver printed in events+".receipt".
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
		"XDG_RUNTIME_DIR="+runtime+" "+bin+" \"$cmd\" -agent-dir "+agent+" -backup "+filepath.Dir(agent)+"/b \"$@\" > "+
		events+".out\ncode=$?\ncat "+events+".out\ncat "+events+".out >> "+events+".receipt\necho end >> "+events+
		"\nexit $code\n")
	return wrapper
}

// receiptKind parses the first receipt the real archiver printed for a conflict (exit 4) and returns the host's
// own classification of it for journal at stopped, with the parsed report.
func receiptKind(
	t *testing.T,
	events string,
	journal string,
	stopped unmetrecord.Version,
) (recoveryKind, PlaceReport) {
	t.Helper()
	line, _, _ := strings.Cut(string(mustRead(t, events+".receipt")), "\n")
	outcome, report, err := ParsePlaceResult([]byte(line), placeExitConflict)
	require.NoError(t, err, line)
	require.Equal(t, PlaceConflict, outcome, line)
	return recoveryOf(outcome, report, journal, "S", stopped), report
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
	releaseAdvice   = "Release whatever still holds"
	unprovenClaim   = "without proof of its state"
	noReplaceClaim  = "nothing was replaced"
	publishedClaim  = "replaced at the path"
	backupClaim     = "backed up at"
	restoreAdvice   = "restore it from the backup"
	checkJournalAdv = "check the journal"
)

func TestF2RealHeldDescriptor(t *testing.T) {
	t.Parallel()
	journal, agent, sum := f2Journal(t)
	// The stopped inputs, captured before any holder exists; both placements use exactly these.
	before := stoppedOf(t, journal)
	events := filepath.Join(t.TempDir(), "events")
	archive := realArchive(t, agent, events)
	h := holdOpen(t, journal)

	run := startF2Run(t, journal, archive, "", "")
	res := run.wait(t)

	after, afterSum := digest(t, journal)
	text := termText(t, run.rig)
	rec := run.unmetOf(t, journal)
	t.Run("FB-6 FA-20 the real archiver vetoes the held journal", func(t *testing.T) {
		var conflict PlaceConflictError
		require.ErrorAs(t, res.err, &conflict)
		assert.Contains(t, conflict.Reason, "open", "the veto is the open descriptor")
	})
	t.Run("LH2 the exact conflict is typed target", func(t *testing.T) {
		kind, report := receiptKind(t, events, journal, before)
		assert.Equal(t, archivepolicy.BlockerTarget, report.Blocker)
		assert.Equal(t, recoveryHeld, kind)
	})
	t.Run("FB-7 FA-20 the original is intact", func(t *testing.T) {
		assert.Equal(t, before, after, "the same file version: no replacement was published")
		assert.Equal(t, sum, afterSum, "the same bytes as generated before the holder existed")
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
	t.Run("FA-21 after the holder releases, the identical inputs place", func(t *testing.T) {
		h.release(t)
		outcome, report, err := run.rig.m.place(context.Background(), journal, before, "S",
			bindStock(t, run.rig.m.Host.Stock))
		require.NoError(t, err)
		assert.NotEqual(t, PlaceConflict, outcome)
		_, proven := placementReceipt(outcome, report, journal, "S", before)
		assert.True(t, proven, "a guarded receipt with its backup: %+v", report)
		backup, err := os.Stat(report.Backup)
		require.NoError(t, err)
		original, err := os.Stat(journal)
		require.NoError(t, err)
		assert.False(t, os.SameFile(backup, original), "the backup is an independent file")
		_, backupSum := digest(t, report.Backup)
		assert.Equal(t, sum, backupSum, "holding the original bytes")
	})
}

func TestF2DescendantAndUnknownLeases(t *testing.T) {
	t.Parallel()
	t.Run("RG-3 LH3 a descendant holder gets the release advice", func(t *testing.T) {
		t.Parallel()
		journal, agent, _ := f2Journal(t)
		stopped := stoppedOf(t, journal)
		child := f2Fork(t, journal)
		events := filepath.Join(t.TempDir(), "events")
		archive := realArchive(t, agent, events)
		holdOpen(t, child)

		run := startF2Run(t, journal, archive, "", "")
		res := run.wait(t)

		var conflict PlaceConflictError
		require.ErrorAs(t, res.err, &conflict, "the veto stands")
		assert.Contains(t, conflict.Reason, "child.jsonl", "the descendant's descriptor is the veto")
		kind, report := receiptKind(t, events, journal, stopped)
		assert.Equal(t, archivepolicy.BlockerDescendant, report.Blocker)
		assert.Equal(t, recoveryDescendantHeld, kind)
		text := termText(t, run.rig)
		assert.Contains(t, text, releaseAdvice, "a held descendant is a holder to release before reopening")
		assert.NotContains(t, text, claimsHolder, "the journal itself is not claimed open")
	})
	t.Run("RG-3 LH4 an unknown-only lease claims no holder", func(t *testing.T) {
		t.Parallel()
		journal, agent, _ := f2Journal(t)
		stopped := stoppedOf(t, journal)
		events := filepath.Join(t.TempDir(), "events")
		archive := realArchive(t, agent, events)

		run := startF2Run(t, journal, archive, "", `{"held":[],"unknown":["S"]}`)
		res := run.wait(t)

		require.ErrorAs(t, res.err, &PlaceConflictError{}, "the veto stands")
		assert.Equal(t, "conflict", run.unmetOf(t, journal).Archive)
		kind, report := receiptKind(t, events, journal, stopped)
		assert.Equal(t, archivepolicy.BlockerUnknown, report.Blocker)
		assert.Equal(t, recoveryUnknownLease, kind)
		text := termText(t, run.rig)
		assert.NotContains(t, text, claimsHolder, "an unknown lease proves no holder")
		assert.NotContains(t, text, releaseAdvice)
	})
	t.Run("RG-3 LH1 a held fork with an unknown target lease is a descendant", func(t *testing.T) {
		t.Parallel()
		journal, agent, sum := f2Journal(t)
		stopped := stoppedOf(t, journal)
		f2Fork(t, journal)
		events := filepath.Join(t.TempDir(), "events")
		archive := realArchive(t, agent, events)

		run := startF2Run(t, journal, archive, "", `{"held":["C"],"unknown":["S"]}`)
		res := run.wait(t)

		require.ErrorAs(t, res.err, &PlaceConflictError{}, "the veto stands")
		kind, report := receiptKind(t, events, journal, stopped)
		assert.Equal(t, archivepolicy.BlockerDescendant, report.Blocker, "the confirmed holder is the fork C")
		assert.Equal(t, recoveryDescendantHeld, kind)
		text := termText(t, run.rig)
		assert.Contains(t, text, releaseAdvice+" that session", "release the descendant holder before reopening")
		assert.NotContains(t, text, releaseAdvice+" the journal", "do not instruct release of the target")
		assert.NotContains(t, text, claimsHolder, "the target itself is not claimed open")
		rec := run.unmetOf(t, journal)
		assert.Equal(t, "conflict", rec.Archive)
		assert.Empty(t, rec.Location, "no backup")
		assert.NoFileExists(t, filepath.Join(run.rig.dir, "successor"), "no successor")
		after, afterSum := digest(t, journal)
		assert.Equal(t, stopped, after, "no publication")
		assert.Equal(t, sum, afterSum, "no mutation")
	})
	t.Run("LW2 an unrecognized blocker is no credible conflict", func(t *testing.T) {
		t.Parallel()
		outcome, _, err := ParsePlaceResult([]byte(`{"outcome":"conflict","path":"/h/p/x.jsonl","session":"S",`+
			`"checked":"1:2:3:4","reason":"r","blocker":"held"}`), placeExitConflict)
		require.Error(t, err, "a parse failure")
		assert.NotEqual(t, PlaceConflict, outcome, "never a conflict or a clear result")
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
			journal, _, _ := f2Journal(t)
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

			run := startF2Run(t, journal, archive, "", "")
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
	t.Run("FA-09", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		barrier := filepath.Join(r.dir, "go-on")
		archiveWith(t, r, `touch `+r.dir+`/placing; while [ ! -f `+barrier+` ]; do sleep 0.01; done; `+
			`echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",\"reason\":\"live: open\"}"; exit 4`)
		decided := make(chan error, 1)
		go func() { decided <- r.decide(t, false, maintenanceSize+1) }()
		require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(r.dir, "placing")); return err == nil },
			10*time.Second, 5*time.Millisecond)

		owned := r.s.gen

		require.NoError(t, os.WriteFile(barrier, nil, 0o600))
		<-decided
		assert.Nil(t, owned, "while placement runs the session owns no generation")
	})
	t.Run("FA-10 FA-12", func(t *testing.T) {
		t.Parallel()
		journal, _, _ := f2Journal(t)
		archive := unchangedArchive(t, t.TempDir())
		dir := t.TempDir()
		cg, number := filepath.Join(dir, "successor-cg"), filepath.Join(dir, "successor-number")
		// The successor records the generation number the real handoff started it as, makes its own leaf
		// unremovable (a child cgroup) and never reports.
		run := startF2Run(t, journal, archive, `echo "$OMP_HOSTED_GENERATION" > `+number+`; `+
			`c=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup); mkdir $c/block; echo $c > `+cg, "")
		t.Cleanup(func() {
			if data, err := os.ReadFile(cg); err == nil {
				_ = os.Remove(filepath.Join(strings.TrimSpace(string(data)), "block"))
				_ = os.Remove(strings.TrimSpace(string(data)))
			}
		})

		res := run.wait(t)

		assert.Equal(t, "2\n", string(mustRead(t, number)), "FA-10: restore started the predecessor's number plus one")
		assert.FileExists(t, filepath.Join(run.rig.dir, "successor"), "FA-10: it launched, and no Hello from it ever came")
		assert.Equal(t, GenerationNumber(1), run.unmetOf(t, journal).Identity.Generation, "FA-10: the record names the predecessor g")
		require.Error(t, res.err)
		assert.ErrorIs(t, res.err, syscall.EBUSY, "FA-12: the successor's cleanup failure is kept")
		assert.ErrorAs(t, res.err, &LeafError{})
	})
}

// removedLeaves counts, in an strace trace of unlinkat, the directory removals of leaves named use.N.
func removedLeaves(
	trace string,
	use string,
) int {
	n := 0
	for _, line := range strings.Split(trace, "\n") {
		if strings.Contains(line, "unlinkat(") && strings.Contains(line, "AT_REMOVEDIR") &&
			strings.Contains(line, "/"+use+".") {
			n++
		}
	}
	return n
}

// TestF2PredecessorClosesOnceThroughRun traces this test process itself, so it does not run in parallel: every
// predecessor close attempt is a removal of its leaf directory, observed as the syscall Run's own goroutines make.
func TestF2PredecessorClosesOnceThroughRun(t *testing.T) {
	t.Run("FA-11", func(t *testing.T) {
		journal, _, _ := f2Journal(t)
		archive := filepath.Join(t.TempDir(), "archive")
		writeExecutable(t, archive, "#!/bin/sh\n"+archiveArgs+`echo "{\"outcome\":\"conflict\",\"path\":\"$p\",`+
			`\"session\":\"$s\",\"checked\":\"$e\",\"reason\":\"live: open\"}"; exit 4`+"\n")
		trace := filepath.Join(t.TempDir(), "trace")
		args := []string{"-f", "-e", "trace=unlinkat", "-o", trace}
		// -f with the process ID attaches every thread of this test binary, and follows new ones.
		args = append(args, "-p", strconv.Itoa(os.Getpid()))
		tracer := exec.Command("strace", args...)
		stderr, err := tracer.StderrPipe()
		require.NoError(t, err)
		require.NoError(t, tracer.Start())
		// The attach is acknowledged before Run starts.
		lines := bufio.NewScanner(stderr)
		for lines.Scan() && !strings.Contains(lines.Text(), "attached") {
		}
		require.Contains(t, lines.Text(), "attached")
		go func() { _, _ = io.Copy(io.Discard, stderr) }()

		res := startF2Run(t, journal, archive, "", "").wait(t)

		require.NoError(t, tracer.Process.Signal(syscall.SIGINT))
		_ = tracer.Wait()
		require.ErrorAs(t, res.err, &PlaceConflictError{})
		assert.Equal(t, 1, removedLeaves(string(mustRead(t, trace)), "gen-1"),
			"exactly one predecessor close from retirement to Run's end")
	})
}

func TestF2FinalGuardHoldGetsReleaseAdvice(t *testing.T) {
	t.Parallel()
	t.Run("RG-3 final guard", func(t *testing.T) {
		stopped := unmetrecord.Version{Dev: 42, Ino: 7, Size: 66448, ModNs: 5}
		// The receipt session-archive writes when its final guard finds the journal open (TestPlaceFinalGuardHoldIsTyped).
		body := `{"outcome":"conflict","path":"/h/p/x.jsonl","backup":"/b/p/x.jsonl","reason":"live: \"/h/p/x.jsonl\" is open",` +
			`"session":"S","unchanged":false,"checked":"` + stopped.String() + `","published":false,"blocker":"target"}`
		outcome, report, err := ParsePlaceResult([]byte(body), placeExitConflict)
		require.NoError(t, err)

		kind := recoveryOf(outcome, report, "/h/p/x.jsonl", "S", stopped)

		assert.Equal(t, recoveryHeld, kind)
		text := manualRecoveryNotice("/h/p/x.jsonl", report, kind)
		assert.Contains(t, text, releaseAdvice)
		assert.Contains(t, text, backupClaim+" /b/p/x.jsonl", "the backup it reported is named")
	})
}
