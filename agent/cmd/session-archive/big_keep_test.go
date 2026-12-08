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
