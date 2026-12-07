package main

import (
	"crypto/sha256"
	"encoding/hex"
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
		Version: v, Archive: "cold-moved", Location: "/b/x", Episode: u.Episode}, maintenanceSize)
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

func TestResumeRecordNamesTheExactNewEntryOnTheStoppedBranch(t *testing.T) {
	t.Parallel()
	before := `{"type":"message","id":"L","parentId":"x"}` + "\n" + `{"type":"message","id":"S","parentId":"x"}`
	journal := journalWith(t, before,
		`{"type":"mode_change","id":"old","parentId":"L","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}`,
		`{"type":"mode_change","id":"pause","parentId":"L","mode":"goal_paused","data":{"goal":{"id":"G"}}}`,
		`{"type":"mode_change","id":"r","parentId":"pause","mode":"goal","data":{"goal":{"id":"G","status":"budget-limited"}}}`,
		`{"type":"mode_change","id":"sib","parentId":"S","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}`,
		`{"type":"mode_change","id":"other","parentId":"L","mode":"goal","data":{"goal":{"id":"OTHER","status":"active"}}}`)
	offset := int64(len(before) + 1)
	info, err := os.Stat(journal)
	require.NoError(t, err)
	anchor := identityOf(info)

	for name, tc := range map[string]struct {
		entry, goal, leaf string
		found             bool
	}{
		"the reported entry, through stock's auto-pause": {"r", "G", "L", true},
		"a sibling branch's resume":                      {"sib", "G", "L", false},
		"the right entry, another stopped leaf":          {"r", "G", "S", false},
		"an unknown stopped leaf":                        {"r", "G", "", false},
		"another goal's record":                          {"other", "G", "L", false},
		"no reported entry":                              {"", "G", "L", false},
		"the reported entry, another goal":               {"r", "OTHER", "L", false},
	} {
		status, found, err := ResumeRecord(journal, anchor, offset, GoalID(tc.goal), EntryID(tc.entry), EntryID(tc.leaf))
		require.NoError(t, err, name)
		assert.Equal(t, tc.found, found, name)
		if found {
			assert.Equal(t, goalBudgetLimited, status, "the persisted status decides a native gate")
		}
	}

	copied := journalWith(t, strings.Split(strings.TrimSuffix(string(mustRead(t, journal)), "\n"), "\n")...)
	require.NoError(t, os.Rename(copied, journal))
	_, found, err := ResumeRecord(journal, anchor, offset, "G", "r", "L")
	assert.ErrorAs(t, err, &JournalReplacedError{}, "a same-path rewrite after placement confirms nothing")
	assert.False(t, found)
}

// mustRead returns path's content.
func mustRead(
	t *testing.T,
	path string,
) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestHostRecordClaimsOnlyWhatWasProven(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v := unmetrecord.Version{Dev: 1, Ino: 2, Size: 150 << 20, ModNs: 3}
	id := JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S", Version: v}
	u, err := EnterUnmetBound(dir, id, time.Now().UTC(), v.Size, waitReason(id))
	require.NoError(t, err)

	changed, err := u.SetReason(dir, unmetReasonModeControlDisabled)
	require.NoError(t, err)
	assert.True(t, changed, "busy turning into disabled is a real change")
	changed, err = u.SetReason(dir, unmetReasonModeControlDisabled)
	require.NoError(t, err)
	assert.False(t, changed, "the same reason again writes nothing")
	assert.Equal(t, unmetReasonModeControlDisabled, readUnmet(t, u.Path(dir)).Reason)

	require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20,
		Continuation: ContinuationFailed}))
	got := readUnmet(t, u.Path(dir))
	assert.Equal(t, UnmetOutstanding, got.State, "a placed journal whose successor failed proves nothing")
	assert.Empty(t, got.Kind)
	assert.Equal(t, "placed", got.Archive, "the archive fact stays beside it")
	assert.Equal(t, ContinuationFailed, got.Continuation)

	other := *u
	other.Episode = unmetrecord.NewEpisode()
	require.ErrorAs(t, other.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlacePlaced, Size: 4 << 20}),
		&StaleEpisodeError{}, "an update for another episode is stale")
	assert.Equal(t, UnmetOutstanding, readUnmet(t, u.Path(dir)).State, "another episode never writes this one")
}

func TestASecondOversizeEpisodeBeginsFresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v := unmetrecord.Version{Dev: 1, Ino: 2, Size: 150 << 20, ModNs: 3}
	id := JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S", Version: v}
	first, err := EnterUnmetBound(dir, id, time.Now().UTC(), v.Size, "busy")
	require.NoError(t, err)
	require.NoError(t, first.Retire(dir, "session switched"))

	id.Generation = 2
	second, err := EnterUnmetBound(dir, id, time.Now().UTC(), v.Size, "busy")
	require.NoError(t, err)

	got := readUnmet(t, second.Path(dir))
	assert.Equal(t, UnmetOutstanding, got.State, "a later episode begins, not stuck behind the retired one")
	assert.Equal(t, GenerationNumber(2), got.Identity.Generation)
	assert.Equal(t, second.Episode, got.Episode)
	assert.ErrorAs(t, first.Grow(dir, v), &StaleEpisodeError{}, "the old episode's handle is stale")
}

func TestContinuationWitnessNeedsTheTaggedTurnOnTheResumedBranch(t *testing.T) {
	t.Parallel()
	resume := `{"type":"mode_change","id":"r","parentId":"p","mode":"goal","data":{"goal":{"id":"G","status":"active"}}}`
	tagged := func(id, parent, content, at string) string {
		return `{"type":"custom_message","id":"` + id + `","parentId":"` + parent +
			`","customType":"goal-continuation","content":"` + content + `","timestamp":"` + at + `"}`
	}
	const at = "2026-12-07T10:00:00.123Z"
	sum := sha256.Sum256([]byte("go on"))
	turn := TurnFingerprint{Timestamp: time.Date(2026, 12, 7, 10, 0, 0, 123e6, time.UTC).UnixMilli(),
		Digest: hex.EncodeToString(sum[:])}
	for name, tc := range map[string]struct {
		lines   []string
		witness bool
	}{
		"the turn's message after the resume": {[]string{resume, tagged("c", "r", "go on", at)}, true},
		"deeper on the branch": {[]string{resume, `{"type":"message","id":"m","parentId":"r"}`,
			tagged("c", "m", "go on", at)}, true},
		"untagged run after the resume": {[]string{resume,
			`{"type":"message","id":"u","parentId":"r","message":{"role":"user"}}`}, false},
		"on another branch":           {[]string{resume, tagged("c", "p", "go on", at)}, false},
		"before the resume":           {[]string{tagged("c", "r", "go on", at), resume}, false},
		"equal text, another instant": {[]string{resume, tagged("c", "r", "go on", "2026-12-07T10:00:01.000Z")}, false},
		"another text, same instant":  {[]string{resume, tagged("c", "r", "stop", at)}, false},
		"two matching entries":        {[]string{resume, tagged("c", "r", "go on", at), tagged("d", "c", "go on", at)}, false},
	} {
		journal := journalWith(t, tc.lines...)
		info, err := os.Stat(journal)
		require.NoError(t, err)
		ok, err := ContinuationWitnessed(journal, identityOf(info), 0, "r", turn)
		require.NoError(t, err, name)
		assert.Equal(t, tc.witness, ok, name)
	}
}
