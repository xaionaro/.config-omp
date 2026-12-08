package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixture group's header cwd is "/x" (header()), so its hosted dir is <hosted>/--x--.
const adoptCwd = "/x"

func TestAdoptMovesStoppedGroupIntoHostedStoreKeepingBackup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.write(t, "p/y.jsonl", header("Y"), old)
	src := filepath.Join(e.Sessions, "p", "x.jsonl")
	orig, err := os.ReadFile(src)
	require.NoError(t, err)

	a := e.archiver(t, fakeLeases{}, nil, false)
	hosted, err := a.Adopt(e.ctx(), src, adoptCwd)
	require.NoError(t, err)

	project := a.Store.HostedProjectDir(adoptCwd)
	assert.Equal(t, filepath.Join(project, "x.jsonl"), hosted)
	assert.Equal(t, []string{".", "p", "p/y.jsonl"}, tree(t, e.Sessions), "only the adopted group left the stock store")
	assert.Equal(t, []string{".", ".x.jsonl.lock.os", "x", "x.jsonl", "x/Worker.jsonl"}, tree(t, project))
	got, err := os.ReadFile(hosted)
	require.NoError(t, err)
	assert.Equal(t, orig, got, "journal bytes unchanged")
	assert.True(t, journalIn(t, hosted, project), "omp-hosted accepts the adopted journal for --resume")

	backup := filepath.Join(e.Backup, sessionsDirName, "p")
	assert.Equal(t, []string{".", ".x.jsonl.lock.os", "x", "x.jsonl", "x/Worker.jsonl"}, tree(t, backup))
	bi, err := os.Stat(filepath.Join(backup, "x.jsonl"))
	require.NoError(t, err)
	hi, err := os.Stat(hosted)
	require.NoError(t, err)
	assert.False(t, os.SameFile(bi, hi), "backup is an independent copy, not a second name")
	f, err := os.OpenFile(hosted, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("{\"type\":\"stale-append\"}\n")
	require.NoError(t, errors.Join(err, f.Close()))
	backed, err := os.ReadFile(filepath.Join(backup, "x.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, orig, backed, "a later append to the adopted journal does not reach the backup")
}

func TestAdoptRefusesWithoutMoving(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		leases LeaseQuery
		cwd    string
		prep   func(t *testing.T, e *testEnv, a Archiver)
	}{
		"live lease":    {leases: fakeLeases{Held: map[SessionID]bool{"X": true}}, cwd: adoptCwd},
		"live subagent": {leases: fakeLeases{Held: map[SessionID]bool{"X-SUB": true}}, cwd: adoptCwd},
		"other cwd":     {leases: fakeLeases{}, cwd: "/elsewhere"},
		"target occupied": {leases: fakeLeases{}, cwd: adoptCwd, prep: func(t *testing.T, e *testEnv, a Archiver) {
			p := filepath.Join(a.Store.HostedProjectDir(adoptCwd), "x.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
			require.NoError(t, os.WriteFile(p, []byte("hosted"), 0o600))
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.group(t, "x", old, "")
			a := e.archiver(t, tc.leases, nil, false)
			if tc.prep != nil {
				tc.prep(t, e, a)
			}
			_, err := a.Adopt(e.ctx(), filepath.Join(e.Sessions, "p", "x.jsonl"), tc.cwd)
			require.Error(t, err)
			assert.Equal(t, []string{".", "p", "p/.x.jsonl.lock.os", "p/x", "p/x.jsonl", "p/x/Worker.jsonl"},
				tree(t, e.Sessions), "group stays in the stock store")
		})
	}
}

func TestAdoptRefusesNonMainTranscript(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	_, err := e.archiver(t, fakeLeases{}, nil, false).Adopt(e.ctx(), filepath.Join(e.Sessions, "p", "x", "Worker.jsonl"), adoptCwd)
	require.ErrorAs(t, err, &AdoptError{})
}

// journalIn mirrors omp-hosted's acceptance of a --resume journal: canonical, regular, inside the hosted dir.
func journalIn(t *testing.T, path string, dir string) bool {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	rel, err := filepath.Rel(dir, path)
	return err == nil && resolved == path && info.Mode().IsRegular() && filepath.Dir(rel) == "."
}
