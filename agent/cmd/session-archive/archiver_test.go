package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testNow is the fixed reference time of every test run.
var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// fakeLeases reports ids in Held as held; a non-nil Err fails every query; OnQuery runs before answering.
type fakeLeases struct {
	Held    map[SessionID]bool
	Unknown map[SessionID]bool
	Err     error
	OnQuery func()
}

func (f fakeLeases) Query(_ context.Context, ids []SessionID) (LeaseReport, error) {
	if f.OnQuery != nil {
		f.OnQuery()
	}
	if f.Err != nil {
		return LeaseReport{}, f.Err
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

// fakeVerifier returns Err and counts calls.
type fakeVerifier struct {
	Err   error
	Calls *int
}

func (f fakeVerifier) Verify(context.Context, string, string) error {
	*f.Calls++
	return f.Err
}

// testEnv is a sessions root reached through a symlink, a backup root and an archiver over them.
type testEnv struct {
	Root    string // resolved sessions root
	Backup  string
	Out     *bytes.Buffer
	Verifys int
}

// newEnv builds a store whose configured root is a symlink to the real dir, so every test also covers symlinked roots.
func newEnv(t *testing.T) *testEnv {
	t.Helper()
	base := t.TempDir()
	real := filepath.Join(base, "real-sessions")
	require.NoError(t, os.Mkdir(real, 0o700))
	link := filepath.Join(base, "sessions")
	require.NoError(t, os.Symlink(real, link))
	resolved, err := filepath.EvalSymlinks(real)
	require.NoError(t, err)
	backupBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	return &testEnv{Root: resolved, Backup: filepath.Join(backupBase, "backup"), Out: &bytes.Buffer{}}
}

func (e *testEnv) archiver(t *testing.T, leases LeaseQuery, verifyErr error, dryRun bool) Archiver {
	t.Helper()
	store, err := NewStore(filepath.Join(filepath.Dir(e.Root), "sessions"), e.Backup)
	require.NoError(t, err)
	return Archiver{
		Store:    store,
		Live:     LiveCheck{Leases: leases},
		Mover:    Mover{RunTime: testNow},
		Verifier: fakeVerifier{Err: verifyErr, Calls: &e.Verifys},
		Now:      testNow,
		DryRun:   dryRun,
		Out:      e.Out,
	}
}

// write creates rel under the root with content and mtime, creating parents.
func (e *testEnv) write(t *testing.T, rel string, content string, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(e.Root, rel)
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
	return fmt.Sprintf(`{"type":"title","v":1,"title":"t"}`+"\n"+`{"type":"session","version":3,"id":%q,"cwd":"/x"}`+"\n", id)
}

var old = testNow.Add(-8 * 24 * time.Hour)

// group writes project p's session x: main transcript, nested subagent transcript and a lock dotfile.
func (e *testEnv) group(t *testing.T, mtime time.Time) {
	t.Helper()
	e.write(t, "p/x.jsonl", header("MAIN"), mtime)
	e.write(t, "p/x/Worker.jsonl", header("SUB"), mtime)
	e.write(t, "p/.x.jsonl.lock.os", "", mtime)
	require.NoError(t, os.Chtimes(filepath.Join(e.Root, "p/x"), mtime, mtime))
}

func TestUnusedMovesWholeGroupThroughSymlinkedRoot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, old)
	e.write(t, "p/y.jsonl", header("Y"), testNow.Add(-time.Hour))

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(context.Background(), defaultMinAge))

	assert.Equal(t, []string{".", "p", "p/y.jsonl"}, tree(t, e.Root), "recent group stays")
	assert.Equal(t, []string{".", "p", "p/.x.jsonl.lock.os", "p/x", "p/x.jsonl", "p/x/Worker.jsonl"}, tree(t, e.Backup))
	info, err := os.Stat(filepath.Join(e.Backup, "p/x.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm(), "mode kept")
	assert.True(t, info.ModTime().Equal(old), "mtime kept")
	dir, err := os.Stat(filepath.Join(e.Backup, "p/x"))
	require.NoError(t, err)
	assert.True(t, dir.ModTime().Equal(old), "dir mtime kept")
}

func TestUnusedKeepsLiveGroups(t *testing.T) {
	t.Parallel()
	cases := map[string]LeaseQuery{
		"nested transcript lease held": fakeLeases{Held: map[SessionID]bool{"SUB": true}},
		"lease unknown":                fakeLeases{Unknown: map[SessionID]bool{"MAIN": true}},
	}
	for name, leases := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.group(t, old)
			require.NoError(t, e.archiver(t, leases, nil, false).Unused(context.Background(), defaultMinAge))
			assert.Nil(t, tree(t, e.Backup))
			assert.Contains(t, e.Out.String(), "skip live")
		})
	}
}

func TestUnusedKeepsOpenGroup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, old)
	f, err := os.Open(filepath.Join(e.Root, "p/x/Worker.jsonl"))
	require.NoError(t, err)
	defer f.Close()

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(context.Background(), defaultMinAge))
	assert.Nil(t, tree(t, e.Backup))
	assert.Contains(t, e.Out.String(), "is open")
}

func TestLeaseFailureMovesNothing(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	cases := map[string]string{
		"exit status": "#!/bin/sh\necho boom >&2\nexit 3\n",
		"bad json":    "#!/bin/sh\necho '{\"held\":'\n",
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			omp := filepath.Join(bin, strings.ReplaceAll(name, " ", "-"))
			require.NoError(t, os.WriteFile(omp, []byte(script), 0o700))
			e := newEnv(t)
			e.group(t, old)
			err := e.archiver(t, OmpLeaseQuery{Binary: omp}, nil, false).Unused(context.Background(), defaultMinAge)
			require.Error(t, err)
			assert.Nil(t, tree(t, e.Backup))
		})
	}
}

func TestMoveNeverClobbers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "p/z.txt", "new", old)
	existing := filepath.Join(e.Backup, "p/z.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(existing), 0o700))
	require.NoError(t, os.WriteFile(existing, []byte("first"), 0o600))

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(context.Background(), defaultMinAge))

	got, err := os.ReadFile(existing)
	require.NoError(t, err)
	assert.Equal(t, "first", string(got), "existing backup untouched")
	got, err = os.ReadFile(existing + ".20261206T120000Z")
	require.NoError(t, err)
	assert.Equal(t, "new", string(got))
}

func TestDryRunChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, old)
	e.sparse(t, "p/w.jsonl", header("W"), bigLimit+1, old)
	before := tree(t, e.Root)

	a := e.archiver(t, fakeLeases{}, nil, true)
	require.NoError(t, a.Unused(context.Background(), defaultMinAge))
	require.NoError(t, a.Big(context.Background()))

	assert.Equal(t, before, tree(t, e.Root))
	assert.Nil(t, tree(t, e.Backup))
	assert.Contains(t, e.Out.String(), "would move")
	assert.Contains(t, e.Out.String(), "would archive")
}

func TestBigSelectsTargets(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	bak := e.sparse(t, "p/a.jsonl.shrink-1.bak", "garbage", bigLimit+1, old)
	e.sparse(t, "p/a/changes.jsonl", `{"type":"change"}`+"\n", bigLimit+1, old)
	e.sparse(t, "p/small.jsonl", header("SMALL"), bigLimit, old)
	e.sparse(t, "p/recent.jsonl", header("RECENT"), bigLimit+1, testNow.Add(-time.Minute))
	e.sparse(t, "p/held.jsonl", header("HELD"), bigLimit+1, old)
	e.sparse(t, "p/plain.jsonl", header("PLAIN"), bigLimit+1, old)

	leases := fakeLeases{Held: map[SessionID]bool{"HELD": true}}
	require.NoError(t, e.archiver(t, leases, nil, false).Big(context.Background()))

	assert.Equal(t, []string{".", "p", "p/a.jsonl.shrink-1.bak", "p/plain.jsonl"}, tree(t, e.Backup))
	assert.NoFileExists(t, bak)
	assert.Equal(t, []string{".", "p", "p/a", "p/a/changes.jsonl", "p/held.jsonl", "p/recent.jsonl", "p/small.jsonl"},
		tree(t, e.Root))
	assert.Zero(t, e.Verifys, "shrink backups and uncompactable transcripts never reach the gate")
}

// bigJournal is the compact_test journal with a message padded beyond bigLimit before the retained start.
func bigJournal() string {
	lines := append([]string(nil), journal...)
	lines[1] = `{"type":"session","version":3,"id":"BIG","cwd":"/x"}`
	lines[5] = `{"type":"message","id":"d","parentId":"c","message":"` + strings.Repeat("x", bigLimit) + `"}`
	return strings.Join(lines, "\n") + "\n"
}

func TestBigReplacesOnlyVerifiedCandidate(t *testing.T) {
	t.Parallel()
	content := bigJournal()
	sum := sha256.Sum256([]byte(content))
	cases := map[string]struct {
		verifyErr   error
		replacement bool
	}{
		"gate match":    {nil, true},
		"gate mismatch": {errors.New("differs"), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := e.write(t, "p/big.jsonl", content, old)

			require.NoError(t, e.archiver(t, fakeLeases{}, tc.verifyErr, false).Big(context.Background()))

			backup, err := os.ReadFile(filepath.Join(e.Backup, "p/big.jsonl"))
			require.NoError(t, err)
			assert.Equal(t, sum, sha256.Sum256(backup), "original bytes at the backup path")
			assert.Equal(t, 1, e.Verifys)
			if !tc.replacement {
				assert.NoFileExists(t, path)
				assert.Equal(t, []string{".", "p"}, tree(t, e.Root), "no candidate left behind")
				return
			}
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Less(t, info.Size(), int64(compactLimit))
			assert.True(t, info.ModTime().Equal(old), "replacement keeps the original mtime")
			assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm())
			assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Root))
		})
	}
}

// appendingVerifier passes the gate but appends to the original meanwhile, like an omp resuming it.
type appendingVerifier struct{}

func (appendingVerifier) Verify(_ context.Context, original string, _ string) error {
	f, err := os.OpenFile(original, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(`{"type":"message","id":"z","parentId":"k"}` + "\n")
	return errors.Join(err, f.Close())
}

func TestBigSkipsTranscriptChangedDuringGate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := e.write(t, "p/big.jsonl", bigJournal(), old)
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.Verifier = appendingVerifier{}

	require.NoError(t, a.Big(context.Background()))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(bigLimit), "original stays in place")
	assert.Nil(t, tree(t, e.Backup))
	assert.Equal(t, []string{".", "p", "p/big.jsonl"}, tree(t, e.Root), "candidate removed")
}

func TestVanishedFileIsSkipped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, old)
	leases := fakeLeases{OnQuery: func() { _ = os.Remove(filepath.Join(e.Root, "p/x.jsonl")) }}

	require.NoError(t, e.archiver(t, leases, nil, false).Unused(context.Background(), defaultMinAge))
	assert.NotContains(t, e.Out.String(), "moved", "the changed group waits for the next run")
	assert.DirExists(t, filepath.Join(e.Root, "p/x"))
}

func TestSecondRunExitsOnLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, err := AcquireRunLock(dir)
	require.NoError(t, err)
	_, err = AcquireRunLock(dir)
	require.ErrorIs(t, err, errLockHeld)
	require.NoError(t, first.Release())
	again, err := AcquireRunLock(dir)
	require.NoError(t, err)
	require.NoError(t, again.Release())

	_, err = AcquireRunLock("")
	require.Error(t, err)
}
