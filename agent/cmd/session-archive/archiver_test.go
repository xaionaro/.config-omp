package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	logrusimpl "github.com/facebookincubator/go-belt/tool/logger/implementation/logrus"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/archivepolicy"
	"omp.local/unmetrecord"
)

// testNow is the fixed reference time of every test run.
var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// old is an mtime older than defaultMinAge at testNow.
var old = testNow.Add(-8 * 24 * time.Hour)

// testBigLimit stands in for bigLimit so oversized fixtures stay small; real-size proof is the E2E.
const testBigLimit = 64 << 10

// fakeLeases reports ids in Held/Unknown; Fail fails every query with a LivenessError; OnQuery runs first.
type fakeLeases struct {
	Held    map[SessionID]bool
	Unknown map[SessionID]bool
	Fail    bool
	// FailCause, when set with Fail, is the LivenessError's cause, as a failed exec of omp would be.
	FailCause error
	OnQuery   func()
}

func (f fakeLeases) Query(_ context.Context, ids []SessionID) (LeaseReport, error) {
	if f.OnQuery != nil {
		f.OnQuery()
	}
	if f.Fail {
		cause := f.FailCause
		if cause == nil {
			cause = testError{Msg: "fake lease failure"}
		}
		return LeaseReport{}, LivenessError{Step: leaseRunStep, Err: cause}
	}
	report := LeaseReport{Held: []SessionID{}, Unknown: []SessionID{}}
	for _, id := range ids {
		if f.Held[id] {
			report.Held = append(report.Held, id)
		}
		if f.Unknown[id] {
			report.Unknown = append(report.Unknown, id)
		}
	}
	return report, nil
}

// testError is an own failure the tests inject.
type testError struct {
	Msg string
}

func (e testError) Error() string {
	return e.Msg
}

// testRejectionError, passed as the archiver's verifyErr, makes fakeVerifier reject the candidate with no own error.
type testRejectionError struct{}

func (testRejectionError) Error() string {
	return "rejected"
}

// fakeVerifier returns Rejection and Err and counts calls; a testRejectionError Err is a bare rejection.
type fakeVerifier struct {
	Rejection Reason
	Err       error
	Calls     *int
}

func (f fakeVerifier) Verify(context.Context, string, string) (Reason, error) {
	*f.Calls++
	if errors.As(f.Err, &testRejectionError{}) {
		return "responses differ", nil
	}
	return f.Rejection, f.Err
}

// exdevFS fails every same-filesystem primitive with EXDEV, forcing the copy path.
type exdevFS struct{}

func (exdevFS) RenameNoReplace(string, string) error { return syscall.EXDEV }
func (exdevFS) Link(string, string) error            { return syscall.EXDEV }
func (exdevFS) SyncDir(dir string) error             { return syncDir(dir) }

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testEnv is an agent dir whose sessions root is a symlink to another dir, a blob store and a backup root.
type testEnv struct {
	AgentDir string
	Sessions string // resolved sessions root
	Blobs    string
	Backup   string
	Log      *syncBuffer
	Verifys  int
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	sessions := filepath.Join(base, "elsewhere", "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	agent := filepath.Join(base, "agent")
	require.NoError(t, os.MkdirAll(filepath.Join(agent, blobsDirName), 0o700))
	require.NoError(t, os.Symlink(sessions, filepath.Join(agent, sessionsDirName)))
	return &testEnv{
		AgentDir: agent,
		Sessions: sessions,
		Blobs:    filepath.Join(agent, blobsDirName),
		Backup:   filepath.Join(base, "backup"),
		Log:      &syncBuffer{},
	}
}

func (e *testEnv) ctx() context.Context {
	l := logrus.New()
	l.Out = e.Log
	l.Level = logrus.DebugLevel
	return logger.CtxWithLogger(context.Background(), logrusimpl.New(l))
}

func (e *testEnv) archiver(t *testing.T, leases LeaseQuery, verifyErr error, dryRun bool) Archiver {
	t.Helper()
	store, err := NewStore(e.AgentDir, e.Backup)
	require.NoError(t, err)
	return Archiver{
		Store:    store,
		Live:     LiveCheck{Leases: leases},
		Mover:    Mover{FS: osFileSystem{}, RunTime: testNow, Scratch: store.Scratch()},
		Verifier: fakeVerifier{Err: verifyErr, Calls: &e.Verifys},
		Now:      testNow,
		DryRun:   dryRun,
		BigLimit: testBigLimit,
		MinAge:   defaultMinAge,
	}
}

// write creates rel under the sessions root with content and mtime, creating parents.
func (e *testEnv) write(t *testing.T, rel string, content string, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(e.Sessions, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o640))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	return path
}

// sparse creates rel as a sparse file of size bytes starting with head.
func (e *testEnv) sparse(t *testing.T, rel string, head string, size int64, mtime time.Time) string {
	t.Helper()
	path := e.write(t, rel, head, mtime)
	require.NoError(t, os.Truncate(path, size))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	return path
}

// tree lists every path under dir relative to it (nil when dir is missing).
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		paths = append(paths, rel)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	sort.Strings(paths)
	return paths
}

func header(id string) string {
	return fmt.Sprintf(titleSlot+"\n"+`{"type":"session","version":3,"id":%q,"cwd":"/x"}`+"\n", id)
}

// titleSlot is a native omp title slot line, which the header reader skips.
const titleSlot = `{"type":"title","v":1,"title":"t","updatedAt":"2026-12-06T12:00:00Z","pad":""}`

// group writes project p's session x: main transcript, nested subagent transcript and a lock dotfile.
func (e *testEnv) group(t *testing.T, stem string, mtime time.Time, nestedExtra string) {
	t.Helper()
	e.write(t, "p/"+stem+".jsonl", header(strings.ToUpper(stem)), mtime)
	e.write(t, "p/"+stem+"/Worker.jsonl", header(strings.ToUpper(stem)+"-SUB")+nestedExtra, mtime)
	e.write(t, "p/."+stem+".jsonl.lock.os", "", mtime)
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p", stem), mtime, mtime))
}

func TestUnusedMovesWholeGroupThroughSymlinkedRoot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.write(t, "p/y.jsonl", header("Y"), testNow.Add(-time.Hour))

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

	assert.Equal(t, []string{".", "p", "p/y.jsonl"}, tree(t, e.Sessions), "recent group stays")
	assert.Equal(t, []string{".", "p", "p/.x.jsonl.lock.os", "p/x", "p/x.jsonl", "p/x/Worker.jsonl"},
		tree(t, filepath.Join(e.Backup, sessionsDirName)))
	info, err := os.Stat(filepath.Join(e.Backup, sessionsDirName, "p/x.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm(), "mode kept")
	assert.True(t, info.ModTime().Equal(old), "mtime kept")
	dir, err := os.Stat(filepath.Join(e.Backup, sessionsDirName, "p/x"))
	require.NoError(t, err)
	assert.True(t, dir.ModTime().Equal(old), "dir mtime kept")
}

func TestUnusedKeepsLiveGroups(t *testing.T) {
	t.Parallel()
	cases := map[string]LeaseQuery{
		"nested transcript lease held": fakeLeases{Held: map[SessionID]bool{"X-SUB": true}},
		"lease unknown":                fakeLeases{Unknown: map[SessionID]bool{"X": true}},
	}
	for name, leases := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.group(t, "x", old, "")
			require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))
			assert.Nil(t, tree(t, e.Backup))
			assert.Len(t, tree(t, e.Sessions), 6)
		})
	}
}

func TestUnusedKeepsOpenGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	f, err := os.Open(filepath.Join(e.Sessions, "p/x/Worker.jsonl"))
	require.NoError(t, err)
	defer f.Close()

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))
	assert.Nil(t, tree(t, e.Backup))
}

func TestLivenessFailureAborts(t *testing.T) {
	t.Parallel()
	failing := fakeLeases{Fail: true}

	t.Run("unused, lease failure wrapping ENOENT", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.group(t, "a", old, "")
		e.group(t, "b", old, "")
		err := e.archiver(t, fakeLeases{Fail: true, FailCause: fs.ErrNotExist}, nil, false).All(e.ctx())
		require.ErrorAs(t, err, &LivenessError{}, "a missing omp is a liveness failure, not a vanished item")
		assert.Nil(t, tree(t, e.Backup))
	})

	t.Run("unused", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.group(t, "a", old, "")
		e.group(t, "b", old, "")
		err := e.archiver(t, failing, nil, false).Unused(e.ctx())
		require.ErrorAs(t, err, &LivenessError{})
		assert.Nil(t, tree(t, e.Backup), "nothing moves after the failure")
	})
	t.Run("big", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.sparse(t, "p/a.jsonl", header("A"), testBigLimit+1, old)
		e.sparse(t, "p/b.jsonl.shrink-1.bak", "x", testBigLimit+1, old)
		err := e.archiver(t, failing, nil, false).Big(e.ctx())
		require.ErrorAs(t, err, &LivenessError{})
		assert.Nil(t, tree(t, e.Backup), "the later shrink backup stays")
	})
	t.Run("all never runs big", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.group(t, "a", old, "")
		e.sparse(t, "q/b.jsonl.shrink-1.bak", "x", testBigLimit+1, old)
		err := e.archiver(t, failing, nil, false).All(e.ctx())
		require.ErrorAs(t, err, &LivenessError{})
		assert.Nil(t, tree(t, e.Backup))
	})
	t.Run("lease CLI", func(t *testing.T) {
		t.Parallel()
		for name, script := range map[string]string{
			"exit-status": "echo boom >&2\nexit 3\n",
			"bad-json":    "echo '{\"held\":'\n",
			"extra-field": "echo '{\"held\":[],\"unknown\":[],\"busy\":[\"x\"]}'\n",
			"no-unknown":  "echo '{\"held\":[]}'\n",
		} {
			omp := fakeBinary(t, script)
			_, err := OmpLeaseQuery{Binary: omp}.Query(context.Background(), []SessionID{"x"})
			require.ErrorAs(t, err, &LivenessError{}, name)
			if name == "bad-json" || name == "no-unknown" {
				assert.Contains(t, err.Error(), `{\"held\":`, "the error carries omp's whole stdout")
			}
		}
		ok := fakeBinary(t, "echo '{\"held\":[\"x\"],\"unknown\":[]}'\n")
		report, err := OmpLeaseQuery{Binary: ok}.Query(context.Background(), []SessionID{"x"})
		require.NoError(t, err)
		assert.True(t, report.Busy())
	})
}

// unreadableGroups writes idle groups a and b, plus an oversized transcript; a fails only at its own backup
// destination (both names for p/a.jsonl are taken), a failure no other item's ancestry depends on.
func unreadableGroups(t *testing.T) *testEnv {
	t.Helper()
	e := newEnv(t)
	e.group(t, "a", old, "")
	e.group(t, "b", old, "")
	taken := filepath.Join(e.Backup, sessionsDirName, "p/a.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(taken), 0o700))
	require.NoError(t, os.WriteFile(taken, []byte("earlier"), 0o600))
	require.NoError(t, os.WriteFile(taken+".20261206T120000Z", []byte("earlier"), 0o600))
	e.sparse(t, "q/big.jsonl", header("BIG"), testBigLimit+1, old)
	return e
}

func TestGroupLocalErrorSkipsOnlyThatGroup(t *testing.T) {
	t.Parallel()
	e := unreadableGroups(t)
	err := e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx())
	require.Error(t, err)
	require.False(t, errors.As(err, &LivenessError{}))
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/b.jsonl"), "the other group moves")
	assert.FileExists(t, filepath.Join(e.Sessions, "p/a.jsonl"), "the failing group stays")
}

func TestAllRunsBigAfterUnusedError(t *testing.T) {
	t.Parallel()
	e := unreadableGroups(t)
	err := e.archiver(t, fakeLeases{}, nil, false).All(e.ctx())
	require.Error(t, err, "all reports unused's group error")
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "q/big.jsonl"), "big still archived")
}

func TestPlacement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m := Mover{FS: osFileSystem{}, RunTime: testNow, Scratch: filepath.Join(dir, "scratch")}
	src := filepath.Join(dir, "src")
	require.NoError(t, os.WriteFile(src, []byte("new"), 0o640))
	dst := filepath.Join(dir, "b", "x")
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o700))
	require.NoError(t, os.WriteFile(dst, []byte("first"), 0o600))

	got, err := m.Move(src, dst)
	require.NoError(t, err)
	assert.Equal(t, dst+".20261206T120000Z", got)
	assertContent(t, dst, "first")
	assertContent(t, got, "new")
	assert.NoFileExists(t, src)

	require.NoError(t, os.WriteFile(src, []byte("third"), 0o640))
	_, err = m.Move(src, dst)
	require.ErrorIs(t, err, fs.ErrExist, "both names taken")
	assertContent(t, src, "third")
	assertContent(t, got, "new")

	exdev := Mover{FS: exdevFS{}, RunTime: testNow, Scratch: m.Scratch}
	_, err = exdev.Move(src, filepath.Join(dir, "b", "y"))
	require.ErrorIs(t, err, syscall.EXDEV, "session moves never copy across filesystems")
	assertContent(t, src, "third")
	assert.NoFileExists(t, filepath.Join(dir, "b", "y"))
}

func TestBlobLinkPreserved(t *testing.T) {
	t.Parallel()
	for name, fsys := range map[string]FileSystem{"same filesystem": osFileSystem{}, "EXDEV copy": exdevFS{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			m := Mover{FS: fsys, RunTime: testNow, Scratch: filepath.Join(dir, "scratch")}
			blob := filepath.Join(dir, hexSum("blob"))
			require.NoError(t, os.WriteFile(blob, []byte("blob"), 0o640))
			dst := filepath.Join(dir, "b", hexSum("blob"))

			require.NoError(t, m.PreserveBlob(blob, dst))
			assertContent(t, dst, "blob")
			assert.FileExists(t, blob, "link keeps the source")

			require.NoError(t, m.PreserveBlob(blob, dst), "an existing destination is already preserved")
			assert.NoFileExists(t, dst+".20261206T120000Z", "no new name")
			leftovers, err := os.ReadDir(m.Scratch)
			if !errors.Is(err, fs.ErrNotExist) {
				require.NoError(t, err)
			}
			assert.Empty(t, leftovers, "no temp left")
		})
	}
}

func TestExdevBlobCopyChecksHash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m := Mover{FS: exdevFS{}, RunTime: testNow, Scratch: filepath.Join(dir, "scratch")}
	src := filepath.Join(dir, hexSum("real"))
	require.NoError(t, os.WriteFile(src, []byte("forged"), 0o640))
	require.Error(t, m.PreserveBlob(src, filepath.Join(dir, "b", hexSum("real"))))
	assert.NoFileExists(t, filepath.Join(dir, "b", hexSum("real")))
}

func TestMirrorMerge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "p/x.jsonl", header("X"), old)
	e.sparse(t, "p/x/tool.log", "x", testBigLimit+1, old)
	e.write(t, "p/x/Worker.md", "notes", old)
	e.write(t, "p/x/Other.md", "other", old)
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/x"), old, old))
	a := e.archiver(t, fakeLeases{}, nil, false)

	require.NoError(t, a.Big(e.ctx()))
	mirror := filepath.Join(e.Backup, sessionsDirName, "p/x")
	assert.FileExists(t, filepath.Join(mirror, "tool.log"), "big moved an oversized non-transcript into the mirror")
	require.NoError(t, os.WriteFile(filepath.Join(mirror, "Other.md"), []byte("earlier"), 0o600))
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/x"), old, old))

	require.NoError(t, a.Unused(e.ctx()))

	assert.NoDirExists(t, filepath.Join(e.Sessions, "p/x"), "source dir merged away")
	assert.FileExists(t, filepath.Join(mirror, "Worker.md"))
	assertContent(t, filepath.Join(mirror, "Other.md"), "earlier")
	assertContent(t, filepath.Join(mirror, "Other.md.20261206T120000Z"), "other")
	assert.NoDirExists(t, mirror+".20261206T120000Z", "the mirror is not split")
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/x.jsonl"))
	info, err := os.Stat(mirror)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "merged dir takes the source dir's mtime")
}

// openOnLinkFS opens Target (making it live) when a blob is linked, i.e. during blob preservation.
// SyncDir syncs dir for real.
func (openOnLinkFS) SyncDir(dir string) error { return syncDir(dir) }

type openOnLinkFS struct {
	Target string
	Opened *[]*os.File
}

func (f openOnLinkFS) RenameNoReplace(src, dst string) error {
	return osFileSystem{}.RenameNoReplace(src, dst)
}

func (f openOnLinkFS) Link(src, dst string) error {
	if _, ok := blobNameHash(filepath.Base(dst)); ok {
		h, err := os.Open(f.Target)
		if err != nil {
			return err
		}
		*f.Opened = append(*f.Opened, h)
	}
	return osFileSystem{}.Link(src, dst)
}

func TestLiveDuringPreservation(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, e *testEnv, ref string) string{
		"unused": func(t *testing.T, e *testEnv, ref string) string {
			e.group(t, "x", old, ref)
			return filepath.Join(e.Sessions, "p/x.jsonl")
		},
		"big replacement": func(t *testing.T, e *testEnv, ref string) string {
			return writeBigJournal(t, e, "q/big.jsonl", "blob:sha256:"+strings.TrimSuffix(strings.TrimPrefix(ref, `{"content":"blob:sha256:`), "\"}\n")+" ")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			h := e.storeBlob(t, "image")
			target := setup(t, e, `{"content":"blob:sha256:`+h+`"}`+"\n")
			before, err := os.Stat(target)
			require.NoError(t, err)
			var opened []*os.File
			t.Cleanup(func() {
				for _, f := range opened {
					_ = f.Close()
				}
			})
			a := e.archiver(t, fakeLeases{}, nil, false)
			a.Mover.FS = openOnLinkFS{Target: target, Opened: &opened}

			if strings.HasPrefix(name, "big") {
				require.NoError(t, a.Big(e.ctx()))
			} else {
				require.NoError(t, a.Unused(e.ctx()))
			}

			require.NotEmpty(t, opened, "the item turned live during preservation")
			after, err := os.Stat(target)
			require.NoError(t, err, "neither moved")
			assert.Equal(t, before.Size(), after.Size(), "nor replaced")
			assert.NoDirExists(t, filepath.Join(e.Backup, sessionsDirName))
		})
	}
}

func TestUnreadableSubtreeStaysLocal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	bad := filepath.Join(e.Sessions, "a-bad")
	require.NoError(t, os.MkdirAll(filepath.Join(bad, "inner"), 0o700))
	require.NoError(t, os.Chmod(bad, 0))
	t.Cleanup(func() { _ = os.Chmod(bad, 0o700) })
	e.write(t, "p/notes.txt", "n", old)
	// Idle for big (past the active window) but too recent for unused, so only big can archive it.
	e.sparse(t, "q/y.jsonl.shrink-1.bak", "x", testBigLimit+1, testNow.Add(-time.Hour))

	err := e.archiver(t, fakeLeases{}, nil, false).Run(e.ctx(), subcommandAll)
	require.Error(t, err)
	require.False(t, errors.As(err, &LivenessError{}))
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/notes.txt"), "unused still moved")
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "q/y.jsonl.shrink-1.bak"), "big still archived")
}

func TestOwnErrorsFailTheItem(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		verifier fakeVerifier
		kept     bool
	}{
		"own error":                {fakeVerifier{Err: testError{Msg: "scratch dir unwritable"}}, false},
		"rejection plus own error": {fakeVerifier{Rejection: "differs", Err: testError{Msg: "scratch removal failed"}}, false},
		"gate rejection":           {fakeVerifier{Rejection: "differs"}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeBigJournal(t, e, "p/big.jsonl", "")
			before, err := os.Stat(path)
			require.NoError(t, err)
			a := e.archiver(t, fakeLeases{}, nil, false)
			tc.verifier.Calls = &e.Verifys
			a.Verifier = tc.verifier

			err = a.Big(e.ctx())

			if tc.kept {
				require.NoError(t, err, "a refusal keeps the transcript in place")
			} else {
				require.Error(t, err)
			}
			after, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, before.Size(), after.Size(), "neither moved nor replaced")
			assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Sessions), "candidate removed")
		})
	}
}

// chmodRejectingVerifier makes Dir unwritable (so the candidate cannot be removed), then rejects the candidate.
type chmodRejectingVerifier struct{ Dir string }

func (v chmodRejectingVerifier) Verify(context.Context, string, string) (Reason, error) {
	if err := os.Chmod(v.Dir, 0o500); err != nil {
		return "", err
	}
	return "responses differ", nil
}

func TestCandidateRemovalFailureFailsTheItem(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	dir := filepath.Dir(path)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.Verifier = chmodRejectingVerifier{Dir: dir}

	err := a.Big(e.ctx())

	require.ErrorIs(t, err, fs.ErrPermission, "the removal failure is reported with its cause")
	before := testBigLimit
	info, statErr := os.Stat(path)
	require.NoError(t, statErr, "not moved")
	assert.Greater(t, info.Size(), int64(before), "not replaced")
	assert.NoDirExists(t, filepath.Join(e.Backup, sessionsDirName))
}

func TestKeepItemError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assert.NoError(t, keepItemError(ctx, "x", &fs.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}), "vanished")
	assert.Error(t, keepItemError(ctx, "x", errors.Join(fs.ErrNotExist, syscall.EACCES)), "ENOENT beside an own failure")
	assert.ErrorAs(t, keepItemError(ctx, "x", LivenessError{Step: procfsScanStep, Err: fs.ErrNotExist}), &LivenessError{})
	assert.Error(t, keepItemError(ctx, "x", OmpStartError{Binary: "omp", err: syscall.ENOENT}), "missing omp is an own failure")
	assert.NoError(t, keepItemError(ctx, "x", GroupGoneError{Name: "g", Project: "/s/p"}), "a group gone is vanished")
}

func TestUsageFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		args []string
		line string
	}{
		"extra argument":    {[]string{"all", "x"}, "unexpected arguments [x]"},
		"help flag":         {[]string{"all", "-h"}, ""},    // the flag package already printed the usage text
		"bad flag":          {[]string{"all", "-nope"}, ""}, // the flag package already printed it
		"hosted-dir no cwd": {[]string{"hosted-dir"}, "-cwd is required"},
		"hosted-dir empty":  {[]string{"hosted-dir", "-cwd", ""}, "-cwd is required"},
	} {
		line, isUsage := usageLine(run(ctx, tc.args, io.Discard))
		assert.True(t, isUsage, name)
		assert.Equal(t, tc.line, line, name)
	}
	_, isUsage := usageLine(LockHeldError{})
	assert.False(t, isUsage, "an own failure is not a usage failure")
	assert.Equal(t, "invalid flags", UsageError{Problem: flagsProblem}.Error(), "a nil Err never panics")
}

func TestUsageNamesEverySubcommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		args    []string
		problem UsageProblem
	}{
		"no subcommand":      {nil, missingSubcommandProblem},
		"unknown subcommand": {[]string{"gc"}, unknownSubcommandProblem},
	} {
		err := run(ctx, tc.args, io.Discard)
		var ue UsageError
		require.ErrorAs(t, err, &ue, name)
		assert.Equal(t, tc.problem, ue.Problem, name)
		line, isUsage := usageLine(err)
		assert.True(t, isUsage, name)
		for _, sub := range []string{"unused", "big", "all", "place", "hosted-dir", "restart"} {
			assert.Contains(t, line, sub, name)
		}
	}
}

// fakeRunner is an executable written once by TestMain, before any test forks: it sources the file "body" beside
// the path it was run as. Each fake binary is a symlink to it plus its own body, so no test execs a file it just
// wrote, which a parallel test's fork could still hold open for writing (ETXTBSY).
var fakeRunner string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "session-archive-test-")
	if err != nil {
		panic(err)
	}
	fakeRunner = filepath.Join(dir, "runner")
	if err := os.WriteFile(fakeRunner, []byte("#!/bin/sh\n. \"$(dirname \"$0\")/body\"\n"), 0o700); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// fakeBinary returns a path that runs the shell script body when executed.
func fakeBinary(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "body"), []byte(body), 0o600))
	path := filepath.Join(dir, "omp")
	require.NoError(t, os.Symlink(fakeRunner, path))
	return path
}

// fakeOmpScript answers the gate's two requests with data templates: the original's copy (0.jsonl) gets
// {"sessionFile":"FILE","sessionId":"S","v":1} and the candidate's dataCand. FILE becomes the symlink-resolved path
// of the resumed file, as omp reports it.
func fakeOmpScript(t *testing.T, dataCand string) string {
	t.Helper()
	return fakeBinary(t, `data='`+dataCand+`'
case "$*" in *"/0.jsonl"*) data='{"sessionFile":"FILE","sessionId":"S","v":1}';; esac
data=$(printf '%s' "$data" | sed "s#FILE#$(readlink -f "$4")#")
read a; read b
echo '{"type":"response","id":"1","success":true,"data":'"$data"'}'
echo '{"type":"response","id":"2","success":true,"data":'"$data"'}'
cat >/dev/null
`)
}

func TestGateVerdict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	orig := filepath.Join(dir, "orig.jsonl")
	require.NoError(t, os.WriteFile(orig, []byte("x\n"), 0o600))
	// The scratch dir is reached through a symlink, so a pass also proves omp's resolved path matches the copy.
	realScratch := filepath.Join(dir, "real-scratch")
	require.NoError(t, os.Mkdir(realScratch, 0o700))
	scratch := filepath.Join(dir, "scratch")
	require.NoError(t, os.Symlink(realScratch, scratch))
	for name, tc := range map[string]struct {
		data string
		pass bool
	}{
		"equal":                    {`{"sessionFile":"FILE","sessionId":"S","v":1}`, true},
		"differing value":          {`{"sessionFile":"FILE","sessionId":"S","v":2}`, false},
		"differing sessionId":      {`{"sessionFile":"FILE","sessionId":"T","v":1}`, false},
		"non-object data":          {`[1]`, false},
		"resumed another file":     {`{"sessionFile":"` + orig + `","sessionId":"S","v":1}`, false},
		"sessionFile missing":      {`{"sessionId":"S","v":1}`, false},
		"sessionFile not a string": {`{"sessionFile":7,"sessionId":"S","v":1}`, false},
	} {
		v := OmpResumeVerifier{Binary: fakeOmpScript(t, tc.data), Scratch: scratch}
		rejection, err := v.Verify(context.Background(), orig, orig)
		require.NoError(t, err, name)
		assert.Equal(t, tc.pass, rejection == "", name)
		if name == "resumed another file" {
			assert.Contains(t, string(rejection), orig, "names the file omp resumed")
			assert.Contains(t, string(rejection), "1.jsonl", "names the copy it was given")
		}
	}
	failing := fakeBinary(t, "exit 1\n")
	rejection, err := OmpResumeVerifier{Binary: failing, Scratch: scratch}.Verify(context.Background(), orig, orig)
	require.ErrorAs(t, err, &ResumeError{}, "omp ending without an answer says nothing about the journal")
	assert.Empty(t, rejection, "and is no verdict")
	refusing := fakeBinary(t, `echo '{"type":"response","id":"1","success":false}'`+"\n")
	rejection, err = OmpResumeVerifier{Binary: refusing, Scratch: scratch}.Verify(context.Background(), orig, orig)
	require.NoError(t, err, "stock refusing the transcript is not the tool's own error")
	assert.NotEmpty(t, rejection, "stock refusing the transcript is the gate's verdict")
	refusingThenFailing := fakeBinary(t, `echo '{"type":"response","id":"1","success":false}'`+"\nexit 3\n")
	rejection, err = OmpResumeVerifier{Binary: refusingThenFailing, Scratch: scratch}.Verify(context.Background(), orig, orig)
	require.ErrorAs(t, err, &ResumeError{}, "a refusal beside a failed exit is no completed verdict")
	assert.Empty(t, rejection)
	rejection, err = OmpResumeVerifier{Binary: filepath.Join(dir, "missing"), Scratch: scratch}.Verify(context.Background(), orig, orig)
	require.Error(t, err, "omp that cannot start is the tool's own error")
	assert.Empty(t, rejection)
	t.Run("EPIPE P8 another write error takes the immediate path", func(t *testing.T) {
		read := false
		_, err := sendAndRead(failingWriter{err: io.ErrShortWrite}, readRecorder{read: &read})
		require.ErrorIs(t, err, io.ErrShortWrite, "the same operational write cause")
		assert.False(t, read, "no fallback read")
	})
}

// failingWriter fails every write with err.
type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

// readRecorder records whether anything read from it.
type readRecorder struct {
	read *bool
}

func (r readRecorder) Read([]byte) (int, error) {
	*r.read = true
	return 0, io.EOF
}

func TestAnExistingRootOnAnotherFilesystemIsReportedAndNotMoved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s, err := NewStore(e.AgentDir, "/proc/session-archive-test/backup")
	require.NoError(t, err)
	require.Len(t, s.Unsupported, 1)
	assert.Equal(t, s.Sessions, s.Unsupported[0].Dir, "the existing sessions root is named")
	assert.Empty(t, s.roots(), "no duty walks a root whose moves would not be atomic renames")
}

func assertContent(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

func hexSum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestDryRunChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.sparse(t, "p/w.jsonl", header("W"), testBigLimit+1, old)
	before := tree(t, e.Sessions)

	ctx := e.ctx()
	require.NoError(t, e.archiver(t, fakeLeases{}, nil, true).All(ctx))

	assert.Equal(t, before, tree(t, e.Sessions))
	assert.Nil(t, tree(t, e.Backup))
	assert.Contains(t, e.Log.String(), "would move")
	assert.Contains(t, e.Log.String(), "would replace", "an oversized transcript is replaced only if verified")
}

func TestBigSelectsTargets(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sparse(t, "p/a.jsonl.shrink-1.bak", header("SHR"), testBigLimit+1, old)
	e.sparse(t, "p/.c.jsonl.session-archive-1.tmp", header("CAND"), testBigLimit+1, old)
	e.sparse(t, "p/a/changes.jsonl", `{"type":"change"}`+"\n", testBigLimit+1, old)
	e.sparse(t, "p/small.jsonl", header("SMALL"), testBigLimit, old)
	e.sparse(t, "p/recent.jsonl", header("RECENT"), testBigLimit+1, testNow.Add(-time.Minute))
	e.sparse(t, "p/held.jsonl", header("HELD"), testBigLimit+1, old)
	e.sparse(t, "p/plain.jsonl", header("PLAIN"), testBigLimit+1, old)

	leases := fakeLeases{Held: map[SessionID]bool{"HELD": true, "SHR": true}}
	require.NoError(t, e.archiver(t, leases, nil, false).Big(e.ctx()))

	assert.Equal(t, []string{".", "p", "p/a", "p/a.jsonl.shrink-1.bak", "p/a/changes.jsonl"},
		tree(t, filepath.Join(e.Backup, sessionsDirName)), "a header-looking shrink backup stays FD-only")
	assert.Equal(t, []string{".", "p", "p/.c.jsonl.session-archive-1.tmp", "p/a", "p/held.jsonl", "p/plain.jsonl",
		"p/recent.jsonl", "p/small.jsonl"}, tree(t, e.Sessions), "a header-looking candidate temp is no target")
	assert.Zero(t, e.Verifys, "shrink backups, other files and uncompactable transcripts never reach the gate")
}

// writeBigJournal writes the compact_test journal with session id BIG, streaming a message padded beyond testBigLimit
// before the retained start; the padded message carries extra.
func writeBigJournal(t *testing.T, e *testEnv, rel string, extra string) string {
	t.Helper()
	path := e.write(t, rel, "", old)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	require.NoError(t, err)
	for i, line := range journal {
		switch i {
		case 1:
			line = `{"type":"session","version":3,"id":"BIG","cwd":"/x"}`
		case 5:
			_, err = io.WriteString(f, `{"type":"message","id":"d","parentId":"c","message":"`+extra)
			require.NoError(t, err)
			_, err = io.CopyN(f, zeroDigits{}, testBigLimit)
			require.NoError(t, err)
			line = `"}`
		}
		_, err = io.WriteString(f, line+"\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
	require.NoError(t, os.Chtimes(path, old, old))
	return path
}

// zeroDigits is an endless stream of '0'.
type zeroDigits struct{}

func (zeroDigits) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func TestBigReplacesOnlyVerifiedCandidate(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		verifyErr   error
		replacement bool
	}{
		"gate match":    {nil, true},
		"gate mismatch": {testRejectionError{}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeBigJournal(t, e, "p/big.jsonl", "")
			sum := fileSum(t, path)

			require.NoError(t, e.archiver(t, fakeLeases{}, tc.verifyErr, false).Big(e.ctx()))

			assert.Equal(t, 1, e.Verifys)
			if !tc.replacement {
				assert.Equal(t, sum, fileSum(t, path), "kept in place, byte-identical")
				assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Sessions), "kept, no candidate left behind")
				assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl"))
				return
			}
			assert.Equal(t, sum, fileSum(t, filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl")), "original bytes at the backup path")
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Less(t, info.Size(), int64(compactLimit))
			assert.True(t, info.ModTime().Equal(old), "replacement keeps the original mtime")
			assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm())
			assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Sessions))
		})
	}
}

// appendingVerifier passes the gate but appends to the original meanwhile, like an omp resuming it.
type appendingVerifier struct{}

func (appendingVerifier) Verify(_ context.Context, original string, _ string) (Reason, error) {
	f, err := os.OpenFile(original, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(`{"type":"message","id":"z","parentId":"k"}` + "\n")
	return "", errors.Join(err, f.Close())
}

func TestBigSkipsTranscriptChangedDuringGate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.Verifier = appendingVerifier{}

	require.NoError(t, a.Big(e.ctx()))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(testBigLimit), "original stays in place")
	assert.Nil(t, tree(t, e.Backup))
	assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Sessions), "candidate removed")
}

// storeBlob writes content into the blob store as <sha> and a hard-linked <sha>.png, and returns the hash.
func (e *testEnv) storeBlob(t *testing.T, content string) string {
	t.Helper()
	h := hexSum(content)
	require.NoError(t, os.WriteFile(filepath.Join(e.Blobs, h), []byte(content), 0o644))
	require.NoError(t, os.Link(filepath.Join(e.Blobs, h), filepath.Join(e.Blobs, h+".png")))
	return h
}

func TestBlobPreservation(t *testing.T) {
	t.Parallel()

	t.Run("unused", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		a := e.storeBlob(t, "image A")
		missing := hexSum("image B")
		e.group(t, "x", old, `{"type":"message","content":"blob:sha256:`+a+` and BLOB:SHA256:`+missing+`"}`+"\n")
		e.group(t, "y", old, `{"type":"message","content":"blob:sha256:`+a+`"}`+"\n")

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

		backupBlobs := filepath.Join(e.Backup, blobsDirName)
		assert.Equal(t, []string{".", a, a + ".png"}, tree(t, backupBlobs), "second group adds no name")
		assert.Equal(t, a, fileSum(t, filepath.Join(backupBlobs, a)))
		first, err := os.Stat(filepath.Join(backupBlobs, a))
		require.NoError(t, err)
		second, err := os.Stat(filepath.Join(backupBlobs, a+".png"))
		require.NoError(t, err)
		assert.True(t, os.SameFile(first, second), "one inode")
		assert.Regexp(t, `level=warning.*`+missing, e.Log.String())
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/y.jsonl"))
		assert.FileExists(t, filepath.Join(e.Blobs, a), "the blob store keeps its blobs")
	})
	t.Run("big replacement keeps dropped references", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		a := e.storeBlob(t, "image A")
		writeBigJournal(t, e, "p/big.jsonl", "blob:sha256:"+a+" ")

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Big(e.ctx()))

		replacement, err := os.ReadFile(filepath.Join(e.Sessions, "p/big.jsonl"))
		require.NoError(t, err)
		assert.NotContains(t, string(replacement), a, "compaction dropped the reference")
		assert.FileExists(t, filepath.Join(e.Backup, blobsDirName, a))
	})
	t.Run("unwritable backup blobs", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		a := e.storeBlob(t, "image A")
		e.group(t, "x", old, `{"content":"blob:sha256:`+a+`"}`+"\n")
		big := writeBigJournal(t, e, "q/big.jsonl", "blob:sha256:"+a+" ")
		bigSize, err := os.Stat(big)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(e.Backup, 0o700))
		require.NoError(t, os.Mkdir(filepath.Join(e.Backup, blobsDirName), 0o500))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(e.Backup, blobsDirName), 0o700) })

		err = e.archiver(t, fakeLeases{}, nil, false).All(e.ctx())
		require.Error(t, err)
		assert.FileExists(t, filepath.Join(e.Sessions, "p/x.jsonl"), "group not moved")
		info, err := os.Stat(big)
		require.NoError(t, err)
		assert.Equal(t, bigSize.Size(), info.Size(), "transcript not replaced")
		assert.NoDirExists(t, filepath.Join(e.Backup, sessionsDirName))
	})
}

func TestSweepStale(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.archiver(t, fakeLeases{}, nil, false)
	scratch := a.Store.Scratch()
	staleDir := filepath.Join(scratch, "copy-1")
	require.NoError(t, os.MkdirAll(filepath.Join(staleDir, "payload"), 0o700))
	require.NoError(t, os.Chtimes(staleDir, old, old))
	fresh := filepath.Join(scratch, "verify-2")
	require.NoError(t, os.Mkdir(fresh, 0o700))
	require.NoError(t, os.Chtimes(fresh, testNow, testNow))
	staleCandidate := e.write(t, "p/.x.jsonl.session-archive-1.tmp", "c", old)
	freshCandidate := e.write(t, "p/.y.jsonl.session-archive-2.tmp", "c", testNow)

	require.NoError(t, a.SweepStale(e.ctx()))

	assert.NoDirExists(t, staleDir)
	assert.DirExists(t, fresh)
	assert.NoFileExists(t, staleCandidate)
	assert.FileExists(t, freshCandidate)
}

func TestDryRunRunSweepsNothing(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	staleDir := filepath.Join(e.Backup, scratchDirName, "copy-1")
	require.NoError(t, os.MkdirAll(staleDir, 0o700))
	require.NoError(t, os.Chtimes(staleDir, old, old))

	require.NoError(t, run(e.ctx(), []string{"all", "-dry-run", "-agent-dir", e.AgentDir, "-backup", e.Backup}, io.Discard))
	assert.DirExists(t, staleDir)

	require.NoError(t, run(e.ctx(), []string{"all", "-agent-dir", e.AgentDir, "-backup", e.Backup}, io.Discard))
	assert.NoDirExists(t, staleDir)
}

func TestVanishedFileIsSkipped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	leases := fakeLeases{OnQuery: func() { _ = os.Remove(filepath.Join(e.Sessions, "p/x.jsonl")) }}

	require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))
	assert.DirExists(t, filepath.Join(e.Sessions, "p/x"), "the changed group waits for the next run")
}

func TestSecondRunExitsOnLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := AcquireRunLock(dir)
	require.NoError(t, err)
	_, err = AcquireRunLock(dir)
	require.ErrorAs(t, err, &LockHeldError{})
	require.NoError(t, first.Close())
	again, err := AcquireRunLock(dir)
	require.NoError(t, err)
	require.NoError(t, again.Close())

	_, err = AcquireRunLock("")
	require.Error(t, err)
}

func TestReadResponses(t *testing.T) {
	t.Parallel()
	ok := `{"type":"event","id":"1"}` + "\n" +
		`{"type":"response","id":"9","success":false}` + "\n" +
		`{"type":"response","id":"1","success":true,"data":{"sessionFile":"/a","n":1}}` + "\n" +
		`{"type":"response","id":"2","success":true,"data":{"m":2}}` + "\n"
	got, err := readResponses(strings.NewReader(ok))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"sessionFile": "/a", "n": float64(1)}, got["1"].(map[string]any)["data"])
	assert.Len(t, got, 2)

	_, err = readResponses(strings.NewReader(`{"type":"response","id":"1","success":false}` + "\n" +
		`{"type":"response","id":"2","success":true}` + "\n"))
	require.Error(t, err, "failed response")
	_, err = readResponses(strings.NewReader(`{"type":"response","id":"1","success":true}` + "\n"))
	require.Error(t, err, "EOF before both responses")
}

func TestNewStoreRoots(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s, err := NewStore(e.AgentDir, e.Backup)
	require.NoError(t, err)
	assert.Equal(t, e.Sessions, s.Sessions)
	assert.Equal(t, e.Blobs, s.Blobs, "blob store from the agent dir, not beside the resolved sessions root")

	for name, backup := range map[string]string{
		"inside agent dir":     filepath.Join(e.AgentDir, "bk"),
		"inside sessions root": filepath.Join(e.Sessions, "bk"),
		"inside blob store":    filepath.Join(e.Blobs, "bk"),
		"holding agent dir":    filepath.Dir(e.AgentDir),
		"holding sessions":     filepath.Dir(e.Sessions),
	} {
		_, err := NewStore(e.AgentDir, backup)
		require.Error(t, err, name)
	}
}

func TestBigMovesOtherFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "p/a.jsonl", header("A"), old)
	moved := []string{"p/a/changes.jsonl", "p/a/local/x.bin", "p/notes.bin"}
	sums := map[string]string{}
	for _, rel := range moved {
		path := e.sparse(t, rel, `{"type":"change"}`+"\n", testBigLimit+1, old)
		require.NoError(t, os.Chmod(path, 0o604))
		sums[rel] = fileSum(t, path)
	}
	e.sparse(t, "p/exact.bin", "x", testBigLimit, old)
	e.sparse(t, "root.bin", "x", testBigLimit+1, old)

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Big(e.ctx()))

	for _, rel := range moved {
		dst := filepath.Join(e.Backup, sessionsDirName, rel)
		assert.Equal(t, sums[rel], fileSum(t, dst), rel)
		info, err := os.Stat(dst)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o604), info.Mode().Perm(), rel)
		assert.True(t, info.ModTime().Equal(old), rel)
		assert.NoFileExists(t, filepath.Join(e.Sessions, rel))
	}
	assert.FileExists(t, filepath.Join(e.Sessions, "p/exact.bin"), "a file of exactly the limit stays")
	assert.FileExists(t, filepath.Join(e.Sessions, "root.bin"), "a root-level file is not a session file")
	assert.FileExists(t, filepath.Join(e.Sessions, "p/a.jsonl"), "the small transcript stays")
	assert.Zero(t, e.Verifys, "other files never reach the gate")
}

// heldOnLinkFS marks Held[ID] when a blob is linked, i.e. during blob preservation.
// SyncDir syncs dir for real.
func (heldOnLinkFS) SyncDir(dir string) error { return syncDir(dir) }

type heldOnLinkFS struct {
	Held map[SessionID]bool
	ID   SessionID
}

func (f heldOnLinkFS) RenameNoReplace(src, dst string) error {
	return osFileSystem{}.RenameNoReplace(src, dst)
}

func (f heldOnLinkFS) Link(src, dst string) error {
	f.Held[f.ID] = true
	return osFileSystem{}.Link(src, dst)
}

func TestOtherFileWaitsForItsGroup(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		leases fakeLeases
		mtime  time.Time
		open   string
		turn   bool
	}{
		"main id held":                  {leases: fakeLeases{Held: map[SessionID]bool{"A": true}}, mtime: old},
		"main id unknown":               {leases: fakeLeases{Unknown: map[SessionID]bool{"A": true}}, mtime: old},
		"nested id held":                {leases: fakeLeases{Held: map[SessionID]bool{"A-SUB": true}}, mtime: old},
		"group path open":               {leases: fakeLeases{}, mtime: old, open: "p/a.jsonl"},
		"recently modified":             {leases: fakeLeases{}, mtime: testNow.Add(-time.Minute)},
		"held during blob preservation": {leases: fakeLeases{Held: map[SessionID]bool{}}, mtime: old, turn: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			h := e.storeBlob(t, "image")
			e.write(t, "p/a.jsonl", header("A"), old)
			e.write(t, "p/a/W.jsonl", header("A-SUB"), old)
			target := e.sparse(t, "p/a/changes.jsonl", `{"content":"blob:sha256:`+h+`"}`+"\n", testBigLimit+1, tc.mtime)
			if tc.open != "" {
				f, err := os.Open(filepath.Join(e.Sessions, tc.open))
				require.NoError(t, err)
				t.Cleanup(func() { _ = f.Close() })
			}
			a := e.archiver(t, tc.leases, nil, false)
			if tc.turn {
				a.Mover.FS = heldOnLinkFS{Held: tc.leases.Held, ID: "A"}
			}

			require.NoError(t, a.Big(e.ctx()))

			assert.FileExists(t, target)
			assert.NoDirExists(t, filepath.Join(e.Backup, sessionsDirName))
		})
	}
	t.Run("lease failure aborts", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.write(t, "p/a.jsonl", header("A"), old)
		target := e.sparse(t, "p/a/changes.jsonl", "x", testBigLimit+1, old)

		err := e.archiver(t, fakeLeases{Fail: true}, nil, false).Big(e.ctx())

		require.ErrorAs(t, err, &LivenessError{})
		assert.FileExists(t, target)
		assert.NoDirExists(t, filepath.Join(e.Backup, sessionsDirName))
	})
}

// wholeScan is the reference result: blobRefPattern over the whole input at once.
func wholeScan(input []byte) map[BlobHash]struct{} {
	refs := map[BlobHash]struct{}{}
	for _, m := range blobRefPattern.FindAllSubmatch(input, -1) {
		refs[BlobHash(strings.ToLower(string(m[1])))] = struct{}{}
	}
	return refs
}

func TestChunkedBlobScanEqualsWholeScan(t *testing.T) {
	t.Parallel()
	const chunk = 128
	ref := blobRefPrefix + hexSum("image")
	other := blobRefPrefix + hexSum("other")
	for name, tmpl := range map[string]string{
		"plain":            " " + ref + " ",
		"word byte after":  " " + ref + "x",
		"word byte before": "x" + ref + " ",
		"at EOF":           " " + ref,
		"long s":           " blob:ſha256:" + hexSum("image") + " ",
	} {
		// Every placement of the reference around the first two chunk boundaries.
		for offset := 0; offset <= 2*chunk+blobScanCarry; offset++ {
			input := []byte(strings.Repeat("a", offset) + tmpl)
			got := map[BlobHash]struct{}{}
			require.NoError(t, addReaderBlobRefs(bytes.NewReader(input), chunk, got))
			require.Equal(t, wholeScan(input), got, "%s at offset %d", name, offset)
		}
	}
	// A newline-less input of many chunks with several references.
	input := []byte(strings.Repeat("a", 3*chunk) + " " + ref + " " + strings.Repeat("b", 5*chunk+7) + " " + other + " " +
		strings.Repeat("c", chunk) + ref + "x " + strings.Repeat("d", chunk-3) + " " + strings.ToUpper(other))
	got := map[BlobHash]struct{}{}
	require.NoError(t, addReaderBlobRefs(bytes.NewReader(input), chunk, got))
	assert.Equal(t, wholeScan(input), got)
	assert.Len(t, got, 2, "both hashes found once, the word-continued one not")

	assert.Empty(t, wholeScan([]byte(" blob:ſha256:"+hexSum("image")+" ")), "only ASCII case folds, as in omp")
	require.ErrorAs(t, addReaderBlobRefs(bytes.NewReader(input), blobScanCarry-1, got), &ScanChunkError{})
}

func TestMirrorMergeWithChangeJournal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "p/x.jsonl", header("X"), old)
	e.sparse(t, "p/x/changes.jsonl", "older\n", testBigLimit+1, old)
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/x"), old, old))
	a := e.archiver(t, fakeLeases{}, nil, false)

	require.NoError(t, a.Big(e.ctx()))
	e.write(t, "p/x/changes.jsonl", "newer\n", old)
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/x"), old, old))
	require.NoError(t, a.Unused(e.ctx()))

	mirror := filepath.Join(e.Backup, sessionsDirName, "p/x")
	older, err := os.ReadFile(filepath.Join(mirror, "changes.jsonl"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(older), "older\n"), "the unsuffixed name keeps the older segment")
	assertContent(t, filepath.Join(mirror, "changes.jsonl.20261206T120000Z"), "newer\n")
	assert.NoDirExists(t, filepath.Join(e.Sessions, "p/x"), "source dir merged away")
}

func TestReadTranscriptIDClassifies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	windowHeader := func(prefix string) string {
		start := prefix + `{"type":"session","id":"H","cwd":"`
		end := `"}`
		return start + strings.Repeat("x", headerScanLimit-len(start)-len(end)) + end
	}
	title := `{"type":"title"}` + "\n"
	for name, tc := range map[string]struct {
		content   string
		id        SessionID
		uncertain bool
	}{
		"not JSON":                       {"not json\n", "", false},
		"binary":                         {"\x00\xff\xfe binary", "", false},
		"numeric id":                     {`{"type":"session","id":5}` + "\n", "", false},
		"session header":                 {header("H"), "H", false},
		"newline-less":                   {"{" + strings.Repeat("a", headerScanLimit+10), "", false},
		"full window":                    {windowHeader("") + "\n", "H", false},
		"clipped header":                 {windowHeader("") + "!\n", "H", false},
		"clipped after title":            {windowHeader(title) + "!\n", "", false},
		"malformed parent":               {`{"type":"session","id":"H","parentSession":5}` + "\n", "H", false},
		"blank lines before a header":    {"\n \n" + `{"type":"session","id":"H"}` + "\n", "H", false},
		"malformed line before a header": {"{oops\n" + `{"type":"session","id":"H"}` + "\n", "", true},
		"ordinary first value, then a header lookalike": {`{"type":"message"}` + "\n" +
			`{"type":"session","id":"H"}` + "\n", "", false},
		"incomplete title slot, then a header lookalike": {`{"type":"title","v":1,"title":"t"}` + "\n" +
			`{"type":"session","id":"H"}` + "\n", "", false},
		"empty id": {`{"type":"session","id":""}` + "\n", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			h, err := readTranscriptHeader(path)
			if tc.uncertain {
				require.ErrorAs(t, err, &HeaderUncertainError{})
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.id, h.ID)
		})
	}
	t.Run("exact parentSession key", func(t *testing.T) {
		collision := filepath.Join(dir, "parent-key-collision")
		require.NoError(t, os.WriteFile(collision, []byte(`{"type":"session","id":"C","parentSession":"/s/p/a.jsonl",`+
			`"ParentSession":"/s/p/b.jsonl"}`+"\n"), 0o600))
		h, err := readTranscriptHeader(collision)
		require.NoError(t, err)
		assert.Equal(t, ParentRef{kind: parentByPath, value: "/s/p/a.jsonl"}, h.Parent, "only the exact key names the parent")
	})
	for name, tc := range map[string]struct {
		parent string
		want   ParentRef
	}{
		"absolute path": {`"/s/p/a.jsonl"`, ParentRef{kind: parentByPath, value: "/s/p/a.jsonl"}},
		"bare id":       {`"01a2-x"`, ParentRef{kind: parentByID, value: "01a2-x"}},
		"relative path": {`"p/a.jsonl"`, ParentRef{}},
		"empty":         {`""`, ParentRef{}},
	} {
		path := filepath.Join(dir, "parent-"+strings.ReplaceAll(name, " ", "-"))
		require.NoError(t, os.WriteFile(path, []byte(`{"type":"session","id":"C","parentSession":`+tc.parent+"}\n"), 0o600))
		h, err := readTranscriptHeader(path)
		require.NoError(t, err, name)
		assert.Equal(t, transcriptHeader{ID: "C", Parent: tc.want}, h, name)
	}
	_, err := readTranscriptHeader(dir)
	require.Error(t, err, "a reader error is returned")

	long := filepath.Join(dir, "long-header")
	require.NoError(t, os.WriteFile(long, []byte(longHeader("H", "/s/p/a.jsonl", 20<<10)), 0o600))
	h, err := readTranscriptHeader(long)
	require.NoError(t, err)
	assert.Equal(t, transcriptHeader{ID: "H", Parent: ParentRef{kind: parentByPath, value: "/s/p/a.jsonl"}}, h, "a complete header past 16 KiB")

	capped := filepath.Join(dir, "capped-header")
	require.NoError(t, os.WriteFile(capped, []byte(`{"type":"session","id":"H","cwd":"`+
		strings.Repeat("x", headerMaxPrefix+10)), 0o600))
	_, err = readTranscriptHeader(capped)
	require.ErrorAs(t, err, &HeaderUncertainError{}, "a possibly valid header still open at the cap")
}

// childHeader is a transcript header for id whose parentSession is parent.
func childHeader(id string, parent string) string {
	return fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":"/x","parentSession":%q}`+"\n", id, parent)
}

// longHeader is a one-line session header for id with parent, padded through cwd to size bytes before its LF; it
// carries a number too large for a float64 in a field the archiver ignores.
func longHeader(id string, parent string, size int) string {
	start := fmt.Sprintf(`{"type":"session","id":%q,"extra":1e500,"parentSession":%q,"cwd":"`, id, parent)
	return start + strings.Repeat("x", size-len(start)-2) + `"}` + "\n"
}

// ancestryStore writes one aged cross-project chain that only a full walk resolves: the live leaf s/l/Sub.jsonl
// (L-SUB, nested in group s/l) names t/k (K) by bare id; K names q/m (M) by the agent dir's sessions alias path; M
// names R by bare id, which both p/r and its fork p/r2 carry. Also a recent cycle c/a <-> c/b and an unrelated
// group u/x.
func ancestryStore(t *testing.T, e *testEnv) {
	t.Helper()
	e.write(t, "p/r.jsonl", header("R"), old)
	e.write(t, "p/r2.jsonl", header("R"), old)
	e.write(t, "q/m.jsonl", childHeader("M", "R"), old)
	e.write(t, "t/k.jsonl", childHeader("K", filepath.Join(e.AgentDir, sessionsDirName, "q/m.jsonl")), old)
	e.write(t, "s/l.jsonl", header("L"), old)
	e.write(t, "s/l/Sub.jsonl", childHeader("L-SUB", "K"), old)
	require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "s/l"), old, old))
	// The cycle stays recent, so every observation walks it.
	e.write(t, "c/a.jsonl", childHeader("A", filepath.Join(e.Sessions, "c/b.jsonl")), testNow)
	e.write(t, "c/b.jsonl", childHeader("B", filepath.Join(e.Sessions, "c/a.jsonl")), testNow)
	e.write(t, "u/x.jsonl", header("X"), old)
}

func TestUnusedKeepsLiveAncestry(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		leases fakeLeases
		reason string
	}{
		"leaf held":    {fakeLeases{Held: map[SessionID]bool{"L-SUB": true}}, "ancestor of a live session"},
		"leaf unknown": {fakeLeases{Unknown: map[SessionID]bool{"L-SUB": true}}, "lease liveness inconclusive"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ancestryStore(t, e)
			xSum := fileSum(t, filepath.Join(e.Sessions, "u/x.jsonl"))

			require.NoError(t, e.archiver(t, tc.leases, nil, false).Unused(e.ctx()))

			for _, rel := range []string{"p/r.jsonl", "p/r2.jsonl", "q/m.jsonl", "s/l.jsonl", "t/k.jsonl"} {
				assert.FileExists(t, filepath.Join(e.Sessions, rel), "%s stays: a live session reaches it", rel)
			}
			assert.Equal(t, xSum, fileSum(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl")), "unrelated group moves")
			assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
			assert.Regexp(t, `skip [^"]*p/r.jsonl[^"]*`+tc.reason, e.Log.String())

			require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

			for _, rel := range []string{"p/r.jsonl", "p/r2.jsonl", "q/m.jsonl", "s/l.jsonl"} {
				assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, rel), "%s moves once released", rel)
			}
		})
	}
}

// spawnOnLinkFS creates a new transcript naming Parent and marks it held when a blob is linked, i.e. during
// preparation, as a session started from a parent's path would.
// SyncDir syncs dir for real.
func (spawnOnLinkFS) SyncDir(dir string) error { return syncDir(dir) }

type spawnOnLinkFS struct {
	Child  string
	Parent string
	Held   map[SessionID]bool
}

func (f spawnOnLinkFS) RenameNoReplace(src, dst string) error {
	return osFileSystem{}.RenameNoReplace(src, dst)
}

func (f spawnOnLinkFS) Link(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(f.Child), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(f.Child, []byte(childHeader("NEW", f.Parent)), 0o600); err != nil {
		return err
	}
	f.Held["NEW"] = true
	return osFileSystem{}.Link(src, dst)
}

func TestAncestryFinalCheck(t *testing.T) {
	t.Parallel()
	// Each case writes an idle root p/r (with a blob reference, so preparation links a blob) and a control u/x.
	setup := func(t *testing.T) (*testEnv, string) {
		e := newEnv(t)
		h := e.storeBlob(t, "image")
		root := e.write(t, "p/r.jsonl", header("R")+`{"content":"blob:sha256:`+h+`"}`+"\n", old)
		e.write(t, "u/x.jsonl", header("X"), old)
		return e, root
	}
	t.Run("new linked live leaf during preparation", func(t *testing.T) {
		t.Parallel()
		e, root := setup(t)
		held := map[SessionID]bool{}
		a := e.archiver(t, fakeLeases{Held: held}, nil, false)
		a.Mover.FS = spawnOnLinkFS{Child: filepath.Join(e.Sessions, "n/new.jsonl"), Parent: root, Held: held}

		require.NoError(t, a.Unused(e.ctx()))

		assert.FileExists(t, root, "the final view sees the new descendant")
		assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl"), "an idle control moves")
	})
	t.Run("target leased during the final query", func(t *testing.T) {
		t.Parallel()
		e, root := setup(t)
		held := map[SessionID]bool{}
		leases := fakeLeases{Held: held, OnQuery: func() { held["R"] = true }}

		require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root)
		assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
	})
	t.Run("target modified during the final query", func(t *testing.T) {
		t.Parallel()
		e, root := setup(t)
		leases := fakeLeases{OnQuery: func() { _ = os.Chtimes(root, testNow, testNow) }}

		require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "the re-listed group is no longer idle")
		assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
	})
}

func TestAncestryObservationErrors(t *testing.T) {
	t.Parallel()
	t.Run("unreadable intermediate", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		middle := e.write(t, "q/m.jsonl", childHeader("M", root), old)
		e.write(t, "s/l.jsonl", childHeader("L", middle), old)
		e.write(t, "u/notes.txt", "notes", old)
		require.NoError(t, os.Chmod(middle, 0))
		t.Cleanup(func() { _ = os.Chmod(middle, 0o600) })

		err := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true}}, nil, false).Unused(e.ctx())

		require.ErrorAs(t, err, &AncestryError{})
		assert.Contains(t, err.Error(), strconv.Quote(middle), "the failing path is reported")
		assert.False(t, errors.As(err, &LivenessError{}), "not a liveness failure: the run goes on")
		assert.FileExists(t, root, "the root stays while its descendants are unknown")
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/notes.txt"), "a group without transcripts moves")
	})
	t.Run("dangling references are absent", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "s/l.jsonl", childHeader("L", filepath.Join(e.Sessions, "gone/r.jsonl")), old)
		e.write(t, "s/k.jsonl", childHeader("K", filepath.Join(root, "under-a-file.jsonl")), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true, "K": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"), "no edge reaches the root")
	})
	t.Run("header unresolved at the cap", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "z/huge.jsonl", `{"type":"session","id":"Z","cwd":"`+strings.Repeat("x", headerMaxPrefix+10), testNow)

		err := e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx())

		require.ErrorAs(t, err, &HeaderUncertainError{})
		assert.FileExists(t, root, "an unresolved possible descendant keeps the root")
	})
}

func TestAncestryScopeAndPaths(t *testing.T) {
	t.Parallel()
	t.Run("open artifact of a descendant group", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "s/l.jsonl", childHeader("L", root), old)
		notes := e.write(t, "s/l/notes.md", "notes", old)
		require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "s/l"), old, old))
		e.write(t, "u/x.jsonl", header("X"), old)
		f, err := os.Open(notes)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "the open artifact is the descendant's use")
		assert.Regexp(t, `skip [^"]*p/r.jsonl[^"]*ancestor of a live session: live: \\"[^"]*notes.md\\" is open`, e.Log.String())
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl"), "an unrelated group is not pinned")
	})
	t.Run("symlink then dotdot, fork, final symlink", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		base := filepath.Dir(filepath.Dir(e.Sessions))
		e.write(t, "p/a.jsonl", header("A"), old)
		nested := e.write(t, "p/a/r.jsonl", header("RA"), old)
		require.NoError(t, os.Mkdir(filepath.Join(e.Sessions, "p/a/b"), 0o700))
		require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/a/b"), old, old))
		require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "p/a"), old, old))
		require.NoError(t, os.Symlink(filepath.Join(e.Sessions, "p/a/b"), filepath.Join(base, "alias")))
		// The filesystem resolves alias/.. to p/a; a lexical clean would name <base>/r.jsonl instead.
		e.write(t, "q/l.jsonl", childHeader("L", filepath.Join(base, "alias")+"/../r.jsonl"), old)
		e.write(t, "u/f.jsonl", header("RA"), old)
		target := e.write(t, "w/t.jsonl", header("T"), old)
		require.NoError(t, os.Symlink(target, filepath.Join(base, "t-link.jsonl")))
		e.write(t, "q/k.jsonl", childHeader("K", filepath.Join(base, "t-link.jsonl")), old)

		leases := fakeLeases{Held: map[SessionID]bool{"L": true, "K": true}}
		require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))

		assert.FileExists(t, nested, "the filesystem-selected in-store ancestor stays")
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/f.jsonl"), "a same-id fork no path names moves")
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "w/t.jsonl"), "a final symlink creates no edge")
	})
	t.Run("complete header past 16 KiB", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "s/l.jsonl", longHeader("L", root, 20<<10), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "the long header's parent stays")
	})
}

func TestBigKeepsLiveAncestor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		verifyErr error
		replaced  bool
	}{
		"verifier rejects": {testRejectionError{}, false},
		"verifier accepts": {nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			root := writeBigJournal(t, e, "v/big.jsonl", "")
			rootSum := fileSum(t, root)
			e.write(t, "w/c.jsonl", childHeader("C", root), old)
			e.sparse(t, "u/x.jsonl", header("X"), testBigLimit+1, old)

			require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"C": true}}, tc.verifyErr, false).Big(e.ctx()))

			assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl"), "an unreplaceable transcript is never moved")
			assert.FileExists(t, filepath.Join(e.Sessions, "u/x.jsonl"))
			info, err := os.Stat(root)
			require.NoError(t, err, "the ancestor's path stays")
			if tc.replaced {
				assert.Less(t, info.Size(), int64(testBigLimit), "a verified same-path replacement still applies")
				assert.Equal(t, rootSum, fileSum(t, filepath.Join(e.Backup, sessionsDirName, "v/big.jsonl")))
				return
			}
			assert.Equal(t, rootSum, fileSum(t, root), "a rejected candidate's ancestor is not moved")
			assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "v/big.jsonl"))
		})
	}
}

func TestHeaderWindowEdges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	title := titleSlot[:len(titleSlot)-2]
	title += strings.Repeat(" ", headerScanLimit-len(title)-2) + `"}`
	for name, tc := range map[string]struct {
		content string
		id      SessionID
	}{
		"title ends at the window": {title + "\n" + `{"type":"session","id":"H"}` + "\n", "H"},
		"long clipped scalar":      {`"` + strings.Repeat("x", headerMaxPrefix+10), ""},
		"scalar after whitespace":  {"  \t" + strings.Repeat("7", headerMaxPrefix+10), ""},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
		h, err := readTranscriptHeader(path)
		require.NoError(t, err, name)
		assert.Equal(t, tc.id, h.ID, name)
	}
}

// readTranscriptHeader opens path and reads its header with the header reader alone, for the reader's own contract;
// a decided negative is the zero header.
func readTranscriptHeader(path string) (transcriptHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return transcriptHeader{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return transcriptHeader{}, err
	}
	v, err := versionOf(path, info)
	if err != nil {
		return transcriptHeader{}, err
	}
	c, err := readHeader(f, v, path)
	if c == nil {
		return transcriptHeader{}, err
	}
	h, _ := c.Transcript()
	return h, err
}

// overCap is a first record longer than the header window that names no session.
var overCap = `{"assets":"` + strings.Repeat("x", headerMaxPrefix+10) + `"}`

// eioAfter reads from its file until N bytes were read, then fails with EIO.
type eioAfter struct {
	*os.File
	N int
}

func (r *eioAfter) Read(p []byte) (int, error) {
	if r.N <= 0 {
		return 0, syscall.EIO
	}
	n, err := r.File.Read(p[:min(len(p), r.N)])
	r.N -= n
	return n, err
}

// eioWithBytes returns the one read that reaches At together with EIO: bytes and a failure from the same Read.
// Later reads succeed, so only that read's error can fail the caller.
type eioWithBytes struct {
	*os.File
	At     int
	read   int
	failed bool
}

func (r *eioWithBytes) Read(p []byte) (int, error) {
	n, err := r.File.Read(p)
	r.read += n
	if n > 0 && r.read >= r.At && !r.failed {
		r.failed = true
		return n, syscall.EIO
	}
	return n, err
}

// dataEOF reads like its file but reports EOF together with the last bytes.
type dataEOF struct {
	*os.File
	r io.Reader
}

func (d dataEOF) Read(p []byte) (int, error) {
	return d.r.Read(p)
}

func TestHeaderBeyondTheCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tokenAt := headerMaxPrefix + 1 + recoveryChunk - 3
	split := `{"pad":"` + strings.Repeat("x", tokenAt-8) + `"session"}` + "\n"
	for name, tc := range map[string]struct {
		content   string
		uncertain bool
	}{
		"no session spelling, second record ends at LF":  {overCap + "\n" + `{"k":1}` + "\n", false},
		"no session spelling, second record at true EOF": {overCap + "\n" + `{"k":1}`, false},
		"literal spelling after two physical lines":      {overCap + "\n{}\n" + `{"type":"session","id":"Z"}` + "\n", true},
		"escaped mixed-case spelling in the first record": {`{"pad":"` + strings.Repeat("x", headerMaxPrefix) +
			`","type":"se\u0073sio\u006E","id":"M"}` + "\n", true},
		"literal spelling in the second record": {overCap + "\n" + `{"type":"session","id":"Z"}` + "\n", true},
		"spelling split across read chunks":     {split, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			h, err := readTranscriptHeader(path)
			if tc.uncertain {
				require.ErrorAs(t, err, &HeaderUncertainError{})
				return
			}
			require.NoError(t, err)
			assert.Empty(t, h.ID)
		})
	}
	// observed opens path and returns it with its version now, for a reader-level case.
	observed := func(t *testing.T, name string, content string) (*os.File, fileVersion) {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		v, err := statVersion(path)
		require.NoError(t, err)
		f, err := os.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		return f, v
	}
	t.Run("growth past the observed size", func(t *testing.T) {
		f, v := observed(t, "grown", overCap+"\n"+`{"k":"`)
		w, err := os.OpenFile(f.Name(), os.O_WRONLY|os.O_APPEND, 0)
		require.NoError(t, err)
		_, err = w.WriteString(strings.Repeat("y", 100))
		require.NoError(t, errors.Join(err, w.Close()))
		_, err = readHeader(f, v, f.Name())
		require.ErrorAs(t, err, &HeaderUncertainError{}, "a record still growing past the observed size proves nothing")
	})
	t.Run("read error mid proof", func(t *testing.T) {
		f, v := observed(t, "failing", overCap+"\n"+`{"k":1}`+"\n")
		_, err := readHeader(&eioAfter{File: f, N: headerMaxPrefix + 5}, v, f.Name())
		require.ErrorIs(t, err, syscall.EIO, "a read error is no negative proof")
	})
	t.Run("error on the read that shows a spelling", func(t *testing.T) {
		content := `{"pad":"` + strings.Repeat("x", headerMaxPrefix) + `","t":"session"}`
		f, v := observed(t, "hit-with-eio", content)
		_, err := readHeader(&eioWithBytes{File: f, At: len(content)}, v, f.Name())
		require.ErrorIs(t, err, syscall.EIO, "a failure on the read that shows a spelling is still a failure")
	})
	t.Run("error on the read that fills the window", func(t *testing.T) {
		f, v := observed(t, "fill-with-eio", overCap+"\n")
		_, err := readHeader(&eioWithBytes{File: f, At: headerScanLimit + 1}, v, f.Name())
		require.ErrorIs(t, err, syscall.EIO, "a failure on the read that fills the window is not dropped")
	})
	for name, source := range map[string]func(*os.File) headerSource{
		"byte past the extent, nil then EOF":   func(f *os.File) headerSource { return f },
		"byte past the extent, EOF with bytes": func(f *os.File) headerSource { return dataEOF{File: f, r: iotest.DataErrReader(f)} },
	} {
		t.Run(name, func(t *testing.T) {
			f, v := observed(t, strings.ReplaceAll(name, " ", "-"), overCap+"\n"+`{"k":1}`+"\n")
			v.Size--
			_, err := readHeader(source(f), v, f.Name())
			require.ErrorAs(t, err, &HeaderUncertainError{}, "a byte past the observed extent certifies nothing")
		})
	}
}

func TestUnusedKeepsAncestorOfRecoverableSpillHeader(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	root := e.write(t, "r/r.jsonl", header("R"), old)
	rootSum := fileSum(t, root)
	e.write(t, "q/m/local/4.log", strings.Repeat(" ", headerMaxPrefix+100)+"\n\n"+childHeader("M", root), old)
	e.write(t, "d/d.jsonl", childHeader("D", "M"), old)
	control := e.write(t, "o/notes.txt", "notes", old)
	controlSum := fileSum(t, control)

	err := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"D": true}}, nil, false).Unused(e.ctx())

	if err != nil {
		require.ErrorAs(t, err, &HeaderUncertainError{}, "only a typed uncertainty may stop the run")
	}
	assert.Equal(t, rootSum, fileSum(t, root), "held D reaches R through M, whose header follows blank lines")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "r/r.jsonl"))
	assert.Equal(t, controlSum, fileSum(t, filepath.Join(e.Backup, sessionsDirName, "o/notes.txt")),
		"an unrelated ordinary item moves byte for byte")
}

func TestAllArchivesBesideOverCapSpill(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "p/s.jsonl", header("S"), testNow)
	spill := e.write(t, "p/s/local/7.log", overCap+"\n"+`{"k":1}`+"\n", testNow)
	root := e.write(t, "r/r.jsonl", header("R"), old)
	rootSum := fileSum(t, root)
	child := e.write(t, "q/m/local/3.log", childHeader("M", root), old)
	control := e.write(t, "u/x.jsonl", header("X"), old)
	controlSum := fileSum(t, control)

	require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"M": true}}, nil, false).All(e.ctx()))

	assert.Equal(t, controlSum, fileSum(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl")),
		"an unrelated old group moves byte for byte")
	assert.FileExists(t, spill, "the fresh spill stays")
	assert.Equal(t, rootSum, fileSum(t, root), "a transcript at a spill-shaped path still links its live chain")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "r/r.jsonl"))
	assert.FileExists(t, child)
}

func TestAllKeepsAncestorOfEscapedOverCapHeader(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	root := e.write(t, "r/r.jsonl", header("R"), old)
	rootSum := fileSum(t, root)
	e.write(t, "q/m/local/5.log", `{"pad":"`+strings.Repeat("x", headerMaxPrefix)+
		`","type":"se\u0073sio\u006E","id":"M","parentSession":"`+root+`"}`+"\n", old)
	e.write(t, "o/notes.txt", "n", old)

	err := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"M": true}}, nil, false).All(e.ctx())

	require.ErrorAs(t, err, &HeaderUncertainError{}, "an unresolved possible header stays an error")
	assert.Equal(t, rootSum, fileSum(t, root), "its possible parent stays")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "r/r.jsonl"))
	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "o/notes.txt"), "work without ancestry still moves")
}

// recordingLeases answers like fakeLeases and records every queried id list.
type recordingLeases struct {
	fakeLeases
	queries *[][]SessionID
}

func (r recordingLeases) Query(ctx context.Context, ids []SessionID) (LeaseReport, error) {
	*r.queries = append(*r.queries, slices.Clone(ids))
	return r.fakeLeases.Query(ctx, ids)
}

func TestScopeLiveAttribution(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	// Real descriptors at resolved paths: this process holds openT and openD open.
	openT, openD := filepath.Join(dir, "t.jsonl"), filepath.Join(dir, "d.jsonl")
	for _, p := range []string{openT, openD} {
		require.NoError(t, os.WriteFile(p, []byte(header("X")), 0o600))
		f, err := os.Open(p)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
	}
	idleT, idleD := filepath.Join(dir, "idle-t.jsonl"), filepath.Join(dir, "idle-d.jsonl")
	held := func(ids ...SessionID) map[SessionID]bool {
		m := map[SessionID]bool{}
		for _, id := range ids {
			m[id] = true
		}
		return m
	}
	for name, tc := range map[string]struct {
		leases fakeLeases
		target liveScope
		desc   liveScope
		want   archivepolicy.Blocker
		// cites is the path or session the display reason must be about; empty for no blocker.
		cites    string
		excludes string
	}{
		"L0 held T": {fakeLeases{Held: held("T")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, "[T]", ""},
		"L1 held D, unknown T, no open FD": {fakeLeases{Held: held("D"), Unknown: held("T")},
			liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}}, liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}},
			archivepolicy.BlockerDescendant, "[D]", "[T]"},
		"L2 unknown T, open T": {fakeLeases{Unknown: held("T")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{openT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, openT, ""},
		"L3 unknown D, open D": {fakeLeases{Unknown: held("D")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{openD}}, archivepolicy.BlockerDescendant, openD, ""},
		"L4 held D, unknown T, open T": {fakeLeases{Held: held("D"), Unknown: held("T")},
			liveScope{IDs: []SessionID{"T"}, Paths: []string{openT}}, liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}},
			archivepolicy.BlockerTarget, openT, ""},
		"L5 held D only": {fakeLeases{Held: held("D")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerDescendant, "[D]", ""},
		"L6a unknown T only": {fakeLeases{Unknown: held("T")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerUnknown, "[T]", "held"},
		"L6b unknown D only": {fakeLeases{Unknown: held("D")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerUnknown, "[D]", "held"},
		"L7 open T only": {fakeLeases{}, liveScope{IDs: []SessionID{"T"}, Paths: []string{openT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, openT, ""},
		"L8 unknown D, open T": {fakeLeases{Unknown: held("D")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{openT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, openT, ""},
		"L9 no lease or open FD": {fakeLeases{}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerNone, "", ""},
		"LV1 no candidate paths, held D, unknown T": {fakeLeases{Held: held("D"), Unknown: held("T")},
			liveScope{IDs: []SessionID{"T"}}, liveScope{IDs: []SessionID{"D"}}, archivepolicy.BlockerDescendant, "[D]", "[T]"},
		"LV2 both held": {fakeLeases{Held: held("T", "D")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, "[T]", "D"},
		"LV3 held T, unknown D": {fakeLeases{Held: held("T"), Unknown: held("D")},
			liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}}, liveScope{IDs: []SessionID{"D"}, Paths: []string{idleD}},
			archivepolicy.BlockerTarget, "[T]", "D"},
		"LV4 same id on both sides, held": {fakeLeases{Held: held("T")}, liveScope{IDs: []SessionID{"T"}, Paths: []string{idleT}},
			liveScope{IDs: []SessionID{"T"}, Paths: []string{idleD}}, archivepolicy.BlockerTarget, "[T]", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var queries [][]SessionID
			live, err := LiveCheck{Leases: recordingLeases{tc.leases, &queries}}.ScopeLive(context.Background(), tc.target, tc.desc)
			require.NoError(t, err)
			assert.Equal(t, tc.want, live.Blocker, "the classification")
			if tc.cites == "" {
				assert.Empty(t, live.Reason)
			} else {
				assert.Contains(t, string(live.Reason), tc.cites, "the reason is about the selected side's fact")
			}
			if tc.excludes != "" {
				assert.NotContains(t, string(live.Reason), tc.excludes, "the reason excludes unselected or unconfirmed evidence")
			}
			if tc.want == archivepolicy.BlockerUnknown {
				assert.Contains(t, string(live.Reason), "inconclusive")
				assert.NotContains(t, string(live.Reason), reasonAncestor, "an unknown descendant is not confirmed live")
			}
			require.Len(t, queries, 1, "one lease query for the union")
			assert.Len(t, queries[0], len(slices.Compact(slices.Sorted(slices.Values(append(tc.target.IDs, tc.desc.IDs...))))),
				"each id queried once")
		})
	}
	t.Run("LV5 a lease query failure is a liveness error", func(t *testing.T) {
		live, err := LiveCheck{Leases: fakeLeases{Fail: true}}.ScopeLive(context.Background(),
			liveScope{IDs: []SessionID{"T"}, Paths: []string{openT}}, liveScope{})
		require.ErrorAs(t, err, &LivenessError{})
		assert.Equal(t, archivepolicy.BlockerNone, live.Blocker, "no clear or classified result")
	})
}

// triggeredLeases answers only for the requested ids, and marks Target held when Trigger is among them: a target
// that turns live exactly when its descendant is queried.
type triggeredLeases struct {
	Trigger SessionID
	Target  SessionID
	Held    map[SessionID]bool
}

func (f triggeredLeases) Query(_ context.Context, ids []SessionID) (LeaseReport, error) {
	if slices.Contains(ids, f.Trigger) {
		f.Held[f.Target] = true
	}
	report := LeaseReport{Held: []SessionID{}, Unknown: []SessionID{}}
	for _, id := range ids {
		if f.Held[id] {
			report.Held = append(report.Held, id)
		}
	}
	return report, nil
}

func TestUnusedBindsCheckedVersion(t *testing.T) {
	t.Parallel()
	t.Run("same-size same-mtime replacement during the final query", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		before, err := os.Lstat(root)
		require.NoError(t, err)
		e.write(t, "u/x.jsonl", header("X"), old)
		var replaced bool
		var replaceErr error
		replace := func() {
			if replaced {
				return
			}
			replaced = true
			fresh := root + ".new"
			replaceErr = errors.Join(
				os.WriteFile(fresh, []byte(header("S")), before.Mode().Perm()),
				os.Chmod(fresh, before.Mode().Perm()),
				os.Chtimes(fresh, old, before.ModTime()),
				os.Rename(fresh, root),
			)
		}

		require.NoError(t, e.archiver(t, fakeLeases{OnQuery: replace}, nil, false).Unused(e.ctx()))

		require.True(t, replaced)
		require.NoError(t, replaceErr)
		after, err := os.Lstat(root)
		require.NoError(t, err, "the replaced version was not the one checked: it stays")
		h, err := readTranscriptHeader(root)
		require.NoError(t, err)
		require.Equal(t, SessionID("S"), h.ID, "the new generation is in place")
		require.False(t, os.SameFile(before, after), "a new inode")
		require.Equal(t, before.Size(), after.Size())
		require.Equal(t, before.Mode(), after.Mode())
		require.True(t, before.ModTime().Equal(after.ModTime()))
		assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl"), "an unchanged control moves")
	})
	t.Run("target held once its descendant is queried", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "q/m.jsonl", childHeader("M", root), old)
		leases := triggeredLeases{Trigger: "M", Target: "R", Held: map[SessionID]bool{}}

		require.NoError(t, e.archiver(t, leases, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "the final post-discovery query covers the target")
	})
}

func TestAncestryRecognitionAndCycles(t *testing.T) {
	t.Parallel()
	t.Run("nonstandard transcript name in the chain", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		middle := e.write(t, "q/m.txt", childHeader("M", root), old)
		e.write(t, "s/l.jsonl", childHeader("L", middle), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "a transcript named m.txt still links the chain")
	})
	t.Run("header-looking candidate temp is no vertex", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		candidate := e.write(t, "p/.r.jsonl.session-archive-1.tmp", childHeader("T", root), old)
		e.write(t, "s/l.jsonl", childHeader("L", candidate), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"),
			"held L reaches R only through a candidate, which no session continues")
	})
	t.Run("same chain through an ordinary name keeps the root", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		root := e.write(t, "p/r.jsonl", header("R"), old)
		middle := e.write(t, "q/m.jsonl", childHeader("M", root), old)
		e.write(t, "s/l.jsonl", childHeader("L", middle), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"L": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, root, "held L reaches R through a transcript")
		assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"))
	})
	t.Run("removal seed in a cycle", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		a := e.write(t, "c/a.jsonl", childHeader("A", filepath.Join(e.Sessions, "c/b.jsonl")), old)
		b := e.write(t, "c/b.jsonl", childHeader("B", a), old)
		e.write(t, "d/c.jsonl", childHeader("C", b), old)
		e.write(t, "u/x.jsonl", header("X"), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"C": true}}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, a, "a reaches the live child through b")
		assert.FileExists(t, b)
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "u/x.jsonl"), "an unrelated group moves")
	})
	t.Run("directory alias out of the store", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		base := filepath.Dir(filepath.Dir(e.Sessions))
		require.NoError(t, os.Mkdir(filepath.Join(base, "ext"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(base, "ext/r.jsonl"), []byte(header("E")), 0o600))
		require.NoError(t, os.Symlink(filepath.Join(base, "ext"), filepath.Join(base, "extalias")))
		lookalike := e.write(t, "ext/r.jsonl", header("E"), old)
		e.write(t, "q/e.jsonl", childHeader("Q", filepath.Join(base, "extalias/r.jsonl")), old)

		require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"Q": true}}, nil, false).Unused(e.ctx()))

		assert.NoFileExists(t, lookalike, "an in-store lookalike of an outside parent moves")
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "ext/r.jsonl"))
	})
	t.Run("clipped scalar does not veto", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		e.write(t, "p/r.jsonl", header("R"), old)
		e.write(t, "z/s.jsonl", `"`+strings.Repeat("x", headerMaxPrefix+10), testNow)

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/r.jsonl"), "a definite non-header is no uncertainty")
	})
}

// mkfifo replaces the file at path with a FIFO that no process has open for writing.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Remove(path))
	require.NoError(t, syscall.Mkfifo(path, 0o600))
}

func TestOpenObservedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	observed := func(t *testing.T, name string) groupEntry {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
		v, err := statVersion(path)
		require.NoError(t, err)
		return groupEntry{Path: path, Version: v}
	}
	t.Run("unchanged regular file opens", func(t *testing.T) {
		e := observed(t, "regular")
		f, err := openEntry(e)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	})
	t.Run("FIFO at a recorded regular path is a change", func(t *testing.T) {
		e := observed(t, "fifo")
		mkfifo(t, e.Path)
		_, err := openEntry(e)
		require.ErrorAs(t, err, &VersionChangedError{}, "no writer, so a blocking open would hang")
	})
	t.Run("final symlink is not followed", func(t *testing.T) {
		target := observed(t, "target")
		e := observed(t, "link")
		require.NoError(t, os.Remove(e.Path))
		require.NoError(t, os.Symlink(target.Path, e.Path))
		_, err := openEntry(e)
		require.ErrorIs(t, err, syscall.ELOOP)
		_, _, err = openRegular(e.Path)
		require.ErrorIs(t, err, syscall.ELOOP)
	})
	t.Run("unversioned FIFO is not regular", func(t *testing.T) {
		e := observed(t, "plain-fifo")
		mkfifo(t, e.Path)
		_, _, err := openRegular(e.Path)
		require.ErrorAs(t, err, &NonRegularError{})
	})
	t.Run("unchanged directory witness is not regular", func(t *testing.T) {
		sub := filepath.Join(dir, "sub")
		require.NoError(t, os.Mkdir(sub, 0o700))
		v, err := statVersion(sub)
		require.NoError(t, err)
		_, err = openEntry(groupEntry{Path: sub, Version: v})
		require.ErrorAs(t, err, &NonRegularError{}, "an observed directory is never read as content")
	})
}

func TestBlobPreparationSeesSwappedFIFO(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	transcript := e.write(t, "p/x.jsonl", header("X"), old)
	artifact := e.write(t, "p/x/local/a.md", "a", old)
	a := e.archiver(t, fakeLeases{}, nil, false)
	g, err := a.Store.GroupOf(transcript)
	require.NoError(t, err)
	entries, err := g.Entries()
	require.NoError(t, err)
	mkfifo(t, artifact)

	_, err = a.preserveBlobs(e.ctx(), entries)

	require.ErrorAs(t, err, &VersionChangedError{}, "a FIFO swapped in after the snapshot is a change, not a hang")
}

func TestHostedDirNeedsNoColdStore(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	agent := filepath.Join(root, "agent")
	var out strings.Builder

	err = run(context.Background(), []string{"hosted-dir", "-agent-dir", agent, "-backup", filepath.Join(t.TempDir(), "b"),
		"-cwd", "/home/u/proj"}, &out)

	require.NoError(t, err, "first use needs no existing sessions root or backup")
	assert.Equal(t, filepath.Join(agent, hostedSessionsDirName, "--home-u-proj--")+"\n", out.String())
}

// unmetEpisode writes an outstanding unmet-bound episode for path at version v into dir.
func unmetEpisode(
	t *testing.T,
	dir string,
	path string,
	v unmetrecord.Version,
) unmetrecord.Record {
	t.Helper()
	h, err := readTranscriptHeader(path)
	require.NoError(t, err)
	r := unmetrecord.Record{
		Identity: unmetrecord.Identity{Generation: 1, Journal: path, SessionID: unmetrecord.SessionID(h.ID), Version: v},
		State:    unmetrecord.Outstanding, Since: testNow.UTC(), Reason: "busy", Continuation: unmetrecord.ContinuationFailed,
		Episode: unmetrecord.NewEpisode(),
	}
	require.NoError(t, unmetrecord.Update(dir, path, func(*unmetrecord.Record) *unmetrecord.Record { return &r }))
	return r
}

// unmetRead returns path's record in dir.
func unmetRead(
	t *testing.T,
	dir string,
	path string,
) unmetrecord.Record {
	t.Helper()
	data, err := os.ReadFile(unmetrecord.Path(dir, path))
	require.NoError(t, err)
	var r unmetrecord.Record
	require.NoError(t, json.Unmarshal(data, &r))
	return r
}

func TestColdArchivalReconcilesOnlyItsExactEpisode(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		stale    bool
		dryRun   bool
		resolved bool
	}{
		"exact version":     {resolved: true},
		"different version": {stale: true},
		"dry run":           {dryRun: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeHostedJournal(t, e, "p/big.jsonl", "", old) // only hosted journals have episodes
			info, err := os.Stat(path)
			require.NoError(t, err)
			version := unmetrecord.VersionOf(info) // as the host records it
			if tc.stale {
				version.Size--
			}
			unmet := t.TempDir()
			before := unmetEpisode(t, unmet, path, version)
			a := e.archiver(t, fakeLeases{}, nil, tc.dryRun)
			a.UnmetDir = unmet

			require.NoError(t, a.Big(e.ctx()))

			got := unmetRead(t, unmet, path)
			if !tc.resolved {
				assert.Equal(t, before, got, "an archival of another version, or none, leaves the episode untouched")
				return
			}
			assert.Equal(t, unmetrecord.Resolved, got.State)
			assert.Equal(t, unmetrecord.KindRestart, got.Kind)
			assert.Contains(t, []string{coldMoved, coldReplaced}, got.Archive)
			assert.NotEmpty(t, got.Location, "the original's location is recorded")
			assert.True(t, before.Since.Equal(got.Since), "sinceUTC survives")
			assert.Equal(t, unmetrecord.ContinuationFailed, got.Continuation, "an independent continuation result survives")
		})
	}
}

func TestUnusedReconcilesOnlyCommittedExactEpisodes(t *testing.T) {
	t.Parallel()
	t.Run("an exact episode resolves after the move", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := writeHostedJournal(t, e, "p/x.jsonl", "", old) // only hosted journals have episodes
		info, err := os.Stat(path)
		require.NoError(t, err)
		unmet := t.TempDir()
		unmetEpisode(t, unmet, path, unmetrecord.VersionOf(info))
		a := e.archiver(t, fakeLeases{}, nil, false)
		a.UnmetDir = unmet

		require.NoError(t, a.Unused(e.ctx()))

		got := unmetRead(t, unmet, path)
		assert.Equal(t, unmetrecord.Resolved, got.State)
		assert.Equal(t, coldMoved, got.Archive)
	})
	t.Run("a source changing at the last validation moves nothing and records nothing", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := e.write(t, "p/x.jsonl", header("X"), old)
		info, err := os.Stat(path)
		require.NoError(t, err)
		unmet := t.TempDir()
		before := unmetEpisode(t, unmet, path, unmetrecord.VersionOf(info))
		grow := func() {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err == nil {
				_, _ = f.WriteString("{}\n")
				_ = f.Close()
				_ = os.Chtimes(path, old, old)
			}
		}
		a := e.archiver(t, fakeLeases{OnQuery: grow}, nil, false)
		a.UnmetDir = unmet

		require.NoError(t, a.Unused(e.ctx()))

		assert.FileExists(t, path, "the changed source stays")
		assert.Equal(t, before, unmetRead(t, unmet, path), "and its record is untouched")
	})
	t.Run("a move without a record creates no state", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		path := e.write(t, "p/x.jsonl", header("X"), old)
		unmet := filepath.Join(t.TempDir(), "unmet")
		a := e.archiver(t, fakeLeases{}, nil, false)
		a.UnmetDir = unmet

		require.NoError(t, a.Unused(e.ctx()))

		assert.NoFileExists(t, path, "the idle group moved")
		assert.NoDirExists(t, unmet, "no state directory appears for a journal without a record")
	})
}

func TestColdBigKeepsInPlaceWhenVerificationAloneIsUnavailable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		verifyErr error
		kept      bool
	}{
		"verifier transport failed":   {ResumeError{Transcript: "x", Err: io.ErrUnexpectedEOF}, true},
		"any other operational error": {errors.New("lease query failed"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := writeBigJournal(t, e, "p/big.jsonl", "")

			err := e.archiver(t, fakeLeases{}, tc.verifyErr, false).Big(e.ctx())

			if tc.kept {
				require.NoError(t, err, "an unavailable verifier keeps the transcript for the next run")
			} else {
				assert.Error(t, err)
			}
			assert.FileExists(t, path, "never moved")
			assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl"))
		})
	}
}

func TestANestedHostedRootIsObservedButNotMovedThrough(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// The hosted root resolves inside the sessions root: an ambiguous, unsupported layout.
	nested := filepath.Join(e.Sessions, "hosted")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	require.NoError(t, os.Symlink(nested, filepath.Join(e.AgentDir, hostedSessionsDirName)))
	root := writeBigJournal(t, e, "v/big.jsonl", "")
	rootSum := fileSum(t, root)
	e.write(t, "hosted/w/c.jsonl", childHeader("C", root), old)
	inNested := e.sparse(t, "hosted/u/x.jsonl", header("X"), testBigLimit+1, old)

	require.NoError(t, e.archiver(t, fakeLeases{Held: map[SessionID]bool{"C": true}}, testRejectionError{}, false).Big(e.ctx()))

	assert.Equal(t, rootSum, fileSum(t, root), "a live child in the nested root still keeps its ancestor")
	assert.FileExists(t, inNested, "nothing below the nested root moves through the sessions root")
}
