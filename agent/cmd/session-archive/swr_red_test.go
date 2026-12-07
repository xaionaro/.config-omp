package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

func TestSWRRow4VerifierErrorIsNoUnchangedReceipt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	a := e.archiver(t, fakeLeases{}, errors.New("verifier transport"), false)

	res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.Error(t, err)
	assert.False(t, res.Unchanged, "an errored placement carries no unchanged receipt")
}

func TestSWRRow4LeaseErrorIsNoUnchangedReceipt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	a := e.archiver(t, fakeLeases{Fail: true}, nil, false)

	res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.Error(t, err)
	assert.False(t, res.Unchanged, "a failed liveness guard carries no unchanged receipt")
}

func TestSWRRow6ExactAliasKeepsStockRoot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	require.NoError(t, os.Symlink(e.Sessions, filepath.Join(e.AgentDir, hostedSessionsDirName)))

	s, err := NewStore(e.AgentDir, e.Backup)

	require.NoError(t, err)
	var namespaces []string
	for _, r := range s.roots() {
		namespaces = append(namespaces, r.Namespace)
	}
	assert.Equal(t, []string{sessionsDirName}, namespaces, "only the hosted role is refused; stock stays a duty root")
}

func TestSWRRow6NestedHostedNotListedAsStock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	nested := filepath.Join(e.Sessions, "proj", "hosted")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, "p"), 0o700))
	require.NoError(t, os.Symlink(nested, filepath.Join(e.AgentDir, hostedSessionsDirName)))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "p", "x.jsonl"), []byte("{}\n"), 0o600))
	s, err := NewStore(e.AgentDir, e.Backup)
	require.NoError(t, err)

	groups, err := s.ListGroups()

	require.NoError(t, err)
	for _, g := range groups {
		for _, m := range g.Members {
			assert.False(t, pathWithin(m, nested) || pathWithin(nested, m), "group %v holds the nested hosted root", g.Key)
		}
	}
}

func TestC4ColdRootMoveBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("exact alias keeps the stock duty", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		require.NoError(t, os.Symlink(e.Sessions, filepath.Join(e.AgentDir, hostedSessionsDirName)))
		e.write(t, "p/x.jsonl", header("X"), old)

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/x.jsonl"), "the stock group still moves")
	})
	t.Run("a group holding the nested hosted root stays whole; its neighbour moves", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		a := e.write(t, "proj/a.jsonl", header("A"), old)
		nested := filepath.Join(e.Sessions, "proj", "a", "artifacts", "hosted")
		require.NoError(t, os.MkdirAll(filepath.Join(nested, "q"), 0o700))
		require.NoError(t, os.Symlink(nested, filepath.Join(e.AgentDir, hostedSessionsDirName)))
		inner := e.write(t, "proj/a/artifacts/hosted/q/session.jsonl", header("Q"), old)
		e.write(t, "proj/b.jsonl", header("B"), old)
		require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, "proj", "a"), old, old))

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).Unused(e.ctx()))

		assert.FileExists(t, a, "the affected group is not moved")
		assert.FileExists(t, inner, "nothing below the nested hosted root relocates")
		assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "proj/b.jsonl"), "an unaffected group moves")
	})
}

func TestSWRRow5ColdReconcilesOnlyHostedEpisodes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ordinary := e.write(t, "p/x.jsonl", header("X"), old)
	hosted := writeHostedJournal(t, e, "p/h.jsonl", "", old)
	unmet := t.TempDir()
	versionOf := func(p string) unmetrecord.Version {
		info, err := os.Stat(p)
		require.NoError(t, err)
		return unmetrecord.VersionOf(info)
	}
	ordinaryBefore := unmetEpisode(t, unmet, ordinary, versionOf(ordinary))
	unmetEpisode(t, unmet, hosted, versionOf(hosted))
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.UnmetDir = unmet

	require.NoError(t, a.Unused(e.ctx()))

	assert.Equal(t, ordinaryBefore, unmetRead(t, unmet, ordinary), "an ordinary-root move is no hosted episode")
	assert.Equal(t, unmetrecord.Resolved, unmetRead(t, unmet, hosted).State, "the hosted episode resolves")
}

func TestSWRRow7BorrowedProjection(t *testing.T) {
	data := []byte(`[` + strings.Repeat(`null,`, 1<<16) + `{"type":"toolCall","name":"eval"}]`)
	var before, after runtime.MemStats
	var hit evalCalls
	runtime.ReadMemStats(&before)
	err := json.Unmarshal(data, &hit)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.True(t, bool(hit), "the eval witness after the nulls")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<10), "the projection allocates per content block")
}

func TestSWRRow4ACompletedRefusalIsReceiptedUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeHostedJournal(t, e, "p/live.jsonl", "", testNow)
	a := e.archiver(t, fakeLeases{}, testRejectionError{}, false)

	res, err := a.Place(e.ctx(), path, stopped(t, path), headerID(t, path))

	require.NoError(t, err)
	assert.Equal(t, placeNotCompactable, res.Outcome)
	assert.Contains(t, string(res.Reason), "verifier refused", "a verdict is told apart from no candidate")
	assert.True(t, res.Unchanged, "the final guards held after the refusal")
	assert.False(t, res.Published)
	assert.Equal(t, stopped(t, path).String(), res.Checked)
	assert.NotEmpty(t, res.Backup, "the independent backup is reported")
}

func TestSWRRow6ANestedHostedFileIsNoStockFile(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	nested := filepath.Join(e.Sessions, "proj", "a", "hosted")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, "q"), 0o700))
	require.NoError(t, os.Symlink(nested, filepath.Join(e.AgentDir, hostedSessionsDirName)))
	s, err := NewStore(e.AgentDir, e.Backup)
	require.NoError(t, err)

	_, ok := s.rootOf(filepath.Join(nested, "q", "x.jsonl"))

	assert.False(t, ok, "a file below the nested hosted root maps to no movable root")
	_, ok = s.rootOf(filepath.Join(e.Sessions, "proj", "b.jsonl"))
	assert.True(t, ok, "an unaffected stock file still does")
}

func TestSWRRow7ProjectionKeepsStdlibFieldRules(t *testing.T) {
	t.Parallel()
	for _, content := range []string{
		`[{"type":"toolCall","name":"eval"}]`,
		`[null,{"type":"toolCall","name":"eval"}]`,
		`[{"TYPE":"toolCall","Name":"eval"}]`,
		`[{"type":"text","type":"toolCall","name":"eval"}]`,
		`[{"type":"toolCall","name":"eval","name":null}]`,
		`[{"type":"toolCall","name":"\u0065val"}]`,
		`[{"typ\u0065":"toolCall","name":"eval"}]`,
		`[{"type":"toolCall","name":"eval"},{"type":1}]`,
		`[{"type":"toolCall","name":"eval"},"x"]`,
		`[{"type":"toolCall","name":"eval"},[]]`,
		`[{"type":"toolCall","name":"Eval"}]`,
		`[{"type":"toolCall"}]`,
	} {
		var blocks []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		want := false
		if json.Unmarshal([]byte(content), &blocks) == nil {
			for _, b := range blocks {
				want = want || (b.Type == contentToolCall && b.Name == evalToolName)
			}
		}
		var got evalCalls
		require.NoError(t, json.Unmarshal([]byte(content), &got))
		assert.Equal(t, want, bool(got), "%s decodes as the standard library would", content)
	}
}
