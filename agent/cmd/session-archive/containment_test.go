package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpillMentioningSessionIsOrdinaryButALateHeaderIsFound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		content string
		id      SessionID
	}{
		"spill quoting session after a non-JSON first line": {
			"$ omp --resume x.jsonl\n" + `{"msg":"the \"session\" header moved","type":"note"}` + "\n", ""},
		"plain text quoting session only": {`grep "session" out` + "\n" + `matched "session"` + "\n", ""},
		"late header after non-JSON lines": {"log line one\nlog \"session\" two\n" +
			`{"type":"session","id":"L","cwd":"/x"}` + "\n", "L"},
		"escaped late header after non-JSON lines": {"Noise\n" + `{"type":"se\u0073sion","id":"E"}` + "\n", "E"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".log")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			h, err := readTranscriptHeader(path)
			require.NoError(t, err)
			assert.Equal(t, tc.id, h.ID)
		})
	}
}

func TestAllArchivesAGroupWhoseSpillMentionsSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.write(t, "p/x/local/1559.log", `Running: omp "session" check`+"\n"+`{"note":"see docs"}`+"\n", old)
	for _, d := range []string{"p/x/local", "p/x"} {
		require.NoError(t, os.Chtimes(filepath.Join(e.Sessions, d), old, old))
	}

	require.NoError(t, e.archiver(t, fakeLeases{}, nil, false).All(e.ctx()), "a spill mention is no header")

	assert.FileExists(t, filepath.Join(e.Backup, sessionsDirName, "p/x.jsonl"), "the idle group is archived")
}

func TestAllStillReplacesBesideAnUndecidableFile(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "q/m/local/5.log", `{"pad":"`+strings.Repeat("x", headerMaxPrefix)+`","type":"se\u0073sio\u006E","id":"M"}`+"\n", testNow)
	big := writeBigJournal(t, e, "p/big.jsonl", "")

	err := e.archiver(t, fakeLeases{}, nil, false).All(e.ctx())

	require.ErrorAs(t, err, &HeaderUncertainError{}, "the undecidable item is still reported")
	info, statErr := os.Stat(big)
	require.NoError(t, statErr)
	assert.Less(t, info.Size(), int64(testBigLimit), "one item's classifier failure does not stop another's cut")
}

func TestAllRecordsItsOutcomeDurably(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.write(t, "q/m/local/5.log", `{"pad":"`+strings.Repeat("x", headerMaxPrefix)+`","type":"se\u0073sio\u006E","id":"M"}`+"\n", testNow)
	a := e.archiver(t, fakeLeases{}, nil, false)

	err := a.Run(e.ctx(), subcommandAll)

	require.Error(t, err)
	b, readErr := os.ReadFile(filepath.Join(e.Backup, runLogName))
	require.NoError(t, readErr, "the outcome is readable without the journal")
	assert.Contains(t, string(b), `"outcome":"failed"`)
	assert.Contains(t, string(b), "possible session header not decidable")
}

func TestSweepStaleNeverFollowsASymlinkedRefusalDir(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	external := t.TempDir()
	stale := filepath.Join(external, refusalTempPrefix+"1")
	require.NoError(t, os.WriteFile(stale, []byte("x"), 0o600))
	require.NoError(t, os.Chtimes(stale, old, old))
	require.NoError(t, os.MkdirAll(e.Backup, 0o700))
	require.NoError(t, os.Symlink(external, filepath.Join(e.Backup, bigRefusalsDirName)))

	err := e.archiver(t, fakeLeases{}, nil, false).SweepStale(e.ctx())

	require.ErrorAs(t, err, &DirPathError{})
	assert.FileExists(t, stale, "nothing is removed through the symlink")
}

func TestBigTreatsAFifoMemoAsAMiss(t *testing.T) {
	t.Parallel()
	for _, dry := range []bool{true, false} {
		e := newEnv(t)
		path := writeBigJournal(t, e, "p/big.jsonl", "")
		a := e.archiver(t, fakeLeases{}, testRejectionError{}, dry)
		memo := a.refusalPath(path)
		require.NoError(t, os.MkdirAll(filepath.Dir(memo), 0o700))
		require.NoError(t, syscall.Mkfifo(memo, 0o600))

		require.NoError(t, a.Big(e.ctx()), "dry=%v: a FIFO memo never hangs or blocks", dry)

		assert.Contains(t, e.Log.String(), "ignoring unusable refusal memo", "dry=%v", dry)
	}
}

func TestBigDryRunShowsAKnownKeepWithoutTheBlobStore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := e.storeBlob(t, "image")
	path := writeBigJournal(t, e, "p/big.jsonl", "blob:sha256:"+h+" ")
	require.NoError(t, e.archiver(t, fakeLeases{}, testRejectionError{}, false).Big(e.ctx()))
	require.NoError(t, os.Chmod(e.Blobs, 0))
	t.Cleanup(func() { _ = os.Chmod(e.Blobs, 0o700) })

	require.NoError(t, e.archiver(t, fakeLeases{}, testRejectionError{}, true).Big(e.ctx()))

	assert.Regexp(t, `would keep [^ ]*p/big.jsonl[^ ]* in place`, e.Log.String())
	assert.FileExists(t, path)
}
