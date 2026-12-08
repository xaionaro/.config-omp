package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeUncompactableJournal writes an idle oversized transcript with no compaction point: a header and one huge
// message.
func writeUncompactableJournal(
	t *testing.T,
	e *testEnv,
	rel string,
) string {
	t.Helper()
	path := e.write(t, rel, "", old)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	require.NoError(t, err)
	_, err = io.WriteString(f, header("NC")+`{"type":"message","id":"a","parentId":null,"message":"`)
	require.NoError(t, err)
	_, err = io.CopyN(f, zeroDigits{}, testBigLimit)
	require.NoError(t, err)
	_, err = io.WriteString(f, `"}`+"\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chtimes(path, old, old))
	return path
}

func TestBigKeepsAnUnreplaceableTranscriptInPlace(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		write     func(t *testing.T, e *testEnv) string
		verifyErr error
	}{
		"no compaction point": {
			write:     func(t *testing.T, e *testEnv) string { return writeUncompactableJournal(t, e, "p/big.jsonl") },
			verifyErr: nil,
		},
		"gate mismatch": {
			write:     func(t *testing.T, e *testEnv) string { return writeBigJournal(t, e, "p/big.jsonl", "") },
			verifyErr: testRejectionError{},
		},
		"verifier unavailable": {
			write:     func(t *testing.T, e *testEnv) string { return writeBigJournal(t, e, "p/big.jsonl", "") },
			verifyErr: ResumeError{Transcript: "x", Err: io.ErrUnexpectedEOF},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			path := tc.write(t, e)
			sum := fileSum(t, path)
			before, err := os.Stat(path)
			require.NoError(t, err)

			require.NoError(t, e.archiver(t, fakeLeases{}, tc.verifyErr, false).Big(e.ctx()))

			assert.Equal(t, sum, fileSum(t, path), "the transcript stays in place, byte-identical and resumable")
			after, err := os.Stat(path)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after), "the same file, not a copy")
			assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/big.jsonl"), "never moved to the backup")
			assert.Regexp(t, `kept [^ ]*p/big.jsonl[^ ]* in place, still over`, e.Log.String(), "reported")
		})
	}
}

func TestBigDoesNotRegateAnUnchangedRefusedVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	a := e.archiver(t, fakeLeases{}, testRejectionError{}, false)
	require.NoError(t, a.Big(e.ctx()))
	require.Equal(t, 1, e.Verifys)

	require.NoError(t, a.Big(e.ctx()))

	assert.Equal(t, 1, e.Verifys, "a deterministic refusal of the same version is remembered")
	assert.FileExists(t, path)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"message","id":"z","parentId":"k"}` + "\n")
	require.NoError(t, errors.Join(err, f.Close()))
	require.NoError(t, os.Chtimes(path, old, old))

	require.NoError(t, a.Big(e.ctx()))

	assert.Equal(t, 2, e.Verifys, "a new version is gated again")
}

func TestBigRegatesAfterAnUnavailableVerifier(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	writeBigJournal(t, e, "p/big.jsonl", "")
	a := e.archiver(t, fakeLeases{}, ResumeError{Transcript: "x", Err: io.ErrUnexpectedEOF}, false)
	require.NoError(t, a.Big(e.ctx()))

	require.NoError(t, a.Big(e.ctx()))

	assert.Equal(t, 2, e.Verifys, "a transient failure is retried on the next run")
}

func TestBigTreatsAnUnusableMemoAsAMiss(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	a := e.archiver(t, fakeLeases{}, testRejectionError{}, false)
	memo := a.refusalPath(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(memo), 0o700))
	require.NoError(t, os.WriteFile(memo, []byte("{not json"), 0o600))

	require.NoError(t, a.Big(e.ctx()), "a corrupt memo never blocks the run")

	assert.Equal(t, 1, e.Verifys, "the gate still runs")
	assert.Regexp(t, `kept [^ ]*p/big.jsonl[^ ]* in place, still over`, e.Log.String())
	assert.Contains(t, e.Log.String(), "refusal memo", "the unusable memo is diagnosed")
}

func TestBigRemembersOnlyContentRefusals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rejection Reason
		gates     int
	}{
		"content refusal":             {"responses differ", 1},
		"omp resumed another session": {resumedOtherFile("/s/p/fork.jsonl", "/b/copy.jsonl"), 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			writeBigJournal(t, e, "p/big.jsonl", "")
			a := e.archiver(t, fakeLeases{}, nil, false)
			a.Verifier = fakeVerifier{Rejection: tc.rejection, Calls: &e.Verifys}

			require.NoError(t, a.Big(e.ctx()))
			require.NoError(t, a.Big(e.ctx()))

			assert.Equal(t, tc.gates, e.Verifys)
		})
	}
}

func TestBigDryRunHonorsTheMemoAndWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	other := writeBigJournal(t, e, "q/big.jsonl", "")
	live := e.archiver(t, fakeLeases{}, testRejectionError{}, false)
	require.NoError(t, live.Big(e.ctx()))
	require.NoError(t, os.Remove(live.refusalPath(other)))
	before := treeContents(t, e.Backup)

	require.NoError(t, e.archiver(t, fakeLeases{}, testRejectionError{}, true).Big(e.ctx()))

	assert.Equal(t, before, treeContents(t, e.Backup), "a dry run writes nothing")
	assert.Regexp(t, `would keep [^ ]*p/big.jsonl[^ ]* in place`, e.Log.String(), "a known refusal shows as a keep")
	assert.Regexp(t, `would replace [^ ]*q/big.jsonl .*only if its compaction verifies`, e.Log.String(), "an unverified replacement is conditional")
	assert.FileExists(t, path)
}

func TestSweepStaleRemovesOldRefusalTemps(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.archiver(t, fakeLeases{}, nil, false)
	dir := filepath.Join(e.Backup, bigRefusalsDirName)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	stale := filepath.Join(dir, ".refusal-1")
	fresh := filepath.Join(dir, ".refusal-2")
	memo := filepath.Join(dir, "kept.json")
	for _, p := range []string{stale, fresh, memo} {
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	}
	require.NoError(t, os.Chtimes(stale, old, old))
	require.NoError(t, os.Chtimes(memo, old, old))

	require.NoError(t, a.SweepStale(e.ctx()))

	assert.NoFileExists(t, stale)
	assert.FileExists(t, fresh, "a temp of a running write is kept")
	assert.FileExists(t, memo, "memos are no temps")
}

func TestBigRemovesTheMemoTempWhenTheRenameFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := writeBigJournal(t, e, "p/big.jsonl", "")
	a := e.archiver(t, fakeLeases{}, testRejectionError{}, false)
	require.NoError(t, os.MkdirAll(filepath.Join(a.refusalPath(path), "occupied"), 0o700))

	require.NoError(t, a.Big(e.ctx()), "an unwritable memo only costs a repeated gate")

	temps, err := filepath.Glob(filepath.Join(e.Backup, bigRefusalsDirName, refusalTempPrefix+"*"))
	require.NoError(t, err)
	assert.Empty(t, temps, "no temp is left behind")
	assert.FileExists(t, path)
}
