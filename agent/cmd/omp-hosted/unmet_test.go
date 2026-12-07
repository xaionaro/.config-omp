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
		"placed, resume only":       {Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20, Goal: true, Continuation: ContinuationResumed},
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

func TestGoalResumeDurable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	journal := filepath.Join(dir, "x.jsonl")
	before := `{"type":"mode_change","id":"a","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}` + "\n"
	require.NoError(t, os.WriteFile(journal, []byte(before), 0o600))
	offset := int64(len(before))

	ok, err := GoalResumeDurable(journal, offset, "G")
	require.NoError(t, err)
	assert.False(t, ok, "a preexisting record is no evidence of the successor's write")

	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"mode_change","id":"b","mode":"goal","data":{"goal":{"id":"OTHER","status":"active"}}}` + "\n")
	require.NoError(t, err)
	ok, err = GoalResumeDurable(journal, offset, "G")
	require.NoError(t, err)
	assert.False(t, ok, "another goal's record does not confirm this goal")

	_, err = f.WriteString(`{"type":"mode_change","id":"c","mode":"goal_paused","data":{"goal":{"id":"G","status":"paused"}}}` + "\n")
	require.NoError(t, err)
	ok, err = GoalResumeDurable(journal, offset, "G")
	require.NoError(t, err)
	assert.False(t, ok, "a pause record is no resume")

	_, err = f.WriteString(`{"type":"mode_change","id":"d","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	ok, err = GoalResumeDurable(journal, offset, "G")
	require.NoError(t, err)
	assert.True(t, ok, "the successor's new active record of the same goal confirms it")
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
