package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/unmetrecord"
)

// readUnmet reads the status record at path.
func readUnmet(t *testing.T, path string) UnmetBound {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var u UnmetBound
	require.NoError(t, json.Unmarshal(data, &u))
	return u
}

func TestUnmetBoundLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	since := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	id := JournalIdentity{Generation: 2, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"}

	u, err := EnterUnmetBound(dir, id, since, 150<<20, waitReason(id))
	require.NoError(t, err)
	path := u.Path(dir)
	got := readUnmet(t, path)
	assert.Equal(t, UnmetOutstanding, got.State)
	assert.Equal(t, int64(150<<20), got.EntrySize)
	assert.Equal(t, since, got.Since)

	require.NoError(t, u.Grow(dir, unmetrecord.Version{Size: 160 << 20}))
	assert.Equal(t, int64(160<<20), readUnmet(t, path).CurrentSize)

	for name, outcome := range map[string]Resolution{
		"placement not compactable": {Kind: ResolvedQuiet, Archive: PlaceNotCompactable, Goal: true, Continuation: ContinuationGated},
		"placement conflict":        {Kind: ResolvedCeiling, Archive: PlaceConflict, Goal: true, Continuation: ContinuationNone},
		"placed but too big":        {Kind: ResolvedQuiet, Archive: PlacePlaced, Size: maintenanceSize + 1, Goal: true, Continuation: ContinuationGated},
		"placed, activation failed": {Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true, Continuation: ContinuationFailed},
		"placed, no continuation":   {Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true, Continuation: ContinuationNone},
		"exit without placement":    {Kind: ResolvedRestart, Archive: PlaceFailed},
	} {
		require.NoError(t, u.Resolve(dir, outcome), name)
		got := readUnmet(t, path)
		assert.Equal(t, UnmetOutstanding, got.State, "%s keeps the bound outstanding", name)
		assert.Equal(t, outcome.Archive.String(), got.Archive, "%s records the archive outcome", name)
		assert.Equal(t, since, got.Since, "%s keeps the original sinceUTC", name)
	}

	require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true,
		Continuation: ContinuationGated}))
	got = readUnmet(t, path)
	assert.Equal(t, UnmetResolved, got.State, "a placed bounded journal with its continuation disposed resolves")
	assert.Equal(t, ResolvedQuiet, got.Kind)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), "."+filepath.Base(path)), "records are written atomically, no temp left")
	}
	other := &UnmetBound{Record: unmetrecord.Record{Identity: JournalIdentity{Journal: "/h/q/x.jsonl"}}}
	assert.NotEqual(t, path, other.Path(dir), "equal base names in different stores keep separate records")
}

func TestUnmetBoundSwitchRetiresWithoutClaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/a.jsonl", SessionID: "A", GoalID: "G"},
		time.Now().UTC(), 150<<20, "busy")
	require.NoError(t, err)

	require.NoError(t, u.Retire(dir, "session switched"))

	got := readUnmet(t, u.Path(dir))
	assert.Equal(t, UnmetRetired, got.State, "a switch retires the watch")
	assert.NotEqual(t, UnmetResolved, got.State, "and never claims the old bound met")
}

func TestHostNeverOverwritesAColdResolution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v := unmetrecord.Version{Dev: 1, Ino: 2, Size: 150 << 20, ModNs: 3}
	u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S", Version: v},
		time.Now().UTC(), v.Size, "busy")
	require.NoError(t, err)
	changed, err := unmetrecord.Reconcile(dir, unmetrecord.ColdOutcome{Journal: "/h/p/x.jsonl", SessionID: "S",
		Version: v, Archive: "cold-moved", Location: "/b/x"}, maintenanceSize)
	require.NoError(t, err)
	require.True(t, changed)

	require.NoError(t, u.Grow(dir, unmetrecord.Version{Dev: 1, Ino: 2, Size: 151 << 20, ModNs: 4}))

	got := readUnmet(t, u.Path(dir))
	assert.Equal(t, UnmetResolved, got.State, "a stale host update must not reopen what the cold owner resolved")
	assert.Equal(t, "cold-moved", got.Archive)
}

// journalWith writes lines, one JSON entry each, to a fresh journal and returns its path.
func journalWith(
	t *testing.T,
	lines ...string,
) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func TestResumeRecordNamesTheExactNewEntry(t *testing.T) {
	t.Parallel()
	before := `{"type":"mode_change","id":"old","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}`
	journal := journalWith(t, before,
		`{"type":"mode_change","id":"other","mode":"goal","data":{"goal":{"id":"OTHER","status":"active"}}}`,
		`{"type":"mode_change","id":"r","parentId":"p","mode":"goal","data":{"goal":{"id":"G","status":"budget-limited"}}}`)
	offset := int64(len(before) + 1)

	for name, tc := range map[string]struct {
		entry, goal string
		found       bool
	}{
		"the reported entry":               {"r", "G", true},
		"a preexisting record":             {"old", "G", false},
		"another goal's record":            {"other", "G", false},
		"no reported entry":                {"", "G", false},
		"the reported entry, another goal": {"r", "OTHER", false},
	} {
		status, found, err := ResumeRecord(journal, offset, tc.goal, tc.entry)
		require.NoError(t, err, name)
		assert.Equal(t, tc.found, found, name)
		if found {
			assert.Equal(t, goalBudgetLimited, status, "the persisted status decides a native gate")
		}
	}
}

func TestContinuationWitnessNeedsTheTaggedTurnOnTheResumedBranch(t *testing.T) {
	t.Parallel()
	resume := `{"type":"mode_change","id":"r","parentId":"p","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}`
	for name, tc := range map[string]struct {
		lines   []string
		witness bool
	}{
		"tagged continuation after the resume": {[]string{resume,
			`{"type":"custom_message","id":"c","parentId":"r","customType":"goal-continuation"}`}, true},
		"tagged continuation deeper on the branch": {[]string{resume, `{"type":"message","id":"m","parentId":"r"}`,
			`{"type":"custom_message","id":"c","parentId":"m","customType":"goal-continuation"}`}, true},
		"untagged run after the resume": {[]string{resume,
			`{"type":"message","id":"u","parentId":"r","message":{"role":"user"}}`}, false},
		"other custom message": {[]string{resume,
			`{"type":"custom_message","id":"c","parentId":"r","customType":"async-result"}`}, false},
		"tagged message on another branch": {[]string{resume,
			`{"type":"custom_message","id":"c","parentId":"p","customType":"goal-continuation"}`}, false},
		"tagged message before the resume": {[]string{
			`{"type":"custom_message","id":"c","parentId":"r","customType":"goal-continuation"}`, resume}, false},
	} {
		ok, err := ContinuationWitnessed(journalWith(t, tc.lines...), 0, "r")
		require.NoError(t, err, name)
		assert.Equal(t, tc.witness, ok, name)
	}
}
