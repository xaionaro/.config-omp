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

// prose is an over-long line of plain text that quotes "session" and cannot start a JSON value.
var prose = "Prose: " + strings.Repeat(`the "session" word `, headerMaxPrefix/16)

func TestRecoveryFollowsStockRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clipped := `  {"type":"session","id":"W","cwd":"/home/u/p, continuing the quoted text` + "\n"
	for name, tc := range map[string]struct {
		content string
		id      SessionID
	}{
		"wingout clipped sidecar, first line":      {`{"type":"session","id":"W","cwd":"/x` + "\ncontinued prose\n" + `{"k":1}` + "\n", ""},
		"wingout clipped sidecar after a log line": {"Running omp\n" + clipped + "rest of the log\n", ""},
		"overlong prose alone":                     {prose + "\n" + prose + "\n", ""},
		"overlong prose then an escaped header":    {prose + "\n" + `{"type":"se\u0073sion","id":"E"}` + "\n", "E"},
		"pretty-printed header after prose":        {"Prose line\n{\n  \"type\": \"session\",\n  \"id\": \"P\"\n}\n", "P"},
		"complete header then junk on its line":    {"Prose line\n" + `{"type":"session","id":"J"}!` + "\n", "J"},
		"genuine header after a clipped record":    {clipped + `{"type":"session","id":"G"}` + "\n", "G"},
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

func TestRecoveryFailsClosedOnParserLimits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	deep := `{"x":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + `,"type":"session","id":"D"}`
	for name, content := range map[string]string{
		"invalid UTF-8":      "Prose\n" + `{"type":"session","id":"I","x":"` + "\xff" + `"}` + "\n",
		"depth 10,001":       "Prose\n" + deep + "\n",
		"U+0085 prefix":      "\u0085" + `{"type":"session","id":"U"}` + "\n",
		"possible multiline": "Prose\n{\n" + prose + "\n" + `"type":"session","id":"M"}` + "\n",
		"failed multiline candidate over a header": "Prose\n{\"a\":1,\n" + `{"type":"session","id":"H"}` +
			"\n\"x\":\"open\nrest\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			h, err := readTranscriptHeader(path)
			if err == nil {
				assert.NotEmpty(t, h.ID, "found, never certified ordinary")
				return
			}
			require.ErrorAs(t, err, &HeaderUncertainError{}, "fails closed")
		})
	}
}

func TestRecoverySurfacesIOAndExtent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "spill.log")
	require.NoError(t, os.WriteFile(path, []byte(prose+"\n"+`{"k":1}`+"\n"), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	_, err = readHeader(&eioAfter{File: f, N: headerMaxPrefix + 100}, v, path)
	require.ErrorIs(t, err, syscall.EIO, "a read error never classifies")

	only := filepath.Join(dir, "prose.log")
	require.NoError(t, os.WriteFile(only, []byte(prose+"\n"), 0o600))
	w, err := statVersion(only)
	require.NoError(t, err)
	g, err := os.Open(only)
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close() })
	w.Size += 5
	_, err = readHeader(g, w, only)
	require.ErrorAs(t, err, &ExtentMismatchError{}, "an EOF before the observed extent proves nothing")
}

func TestRunOutcomeSinkIsCheckedAndFailuresSurface(t *testing.T) {
	t.Parallel()
	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte("keep\n"), 0o600))
		require.NoError(t, os.MkdirAll(e.Backup, 0o700))
		require.NoError(t, os.Symlink(target, filepath.Join(e.Backup, runLogName)))

		err := e.archiver(t, fakeLeases{}, nil, false).Run(e.ctx(), subcommandUnused)

		require.Error(t, err, "a symlinked sink is refused and reported")
		assertContent(t, target, "keep\n")
	})
	t.Run("fifo", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		require.NoError(t, os.MkdirAll(e.Backup, 0o700))
		require.NoError(t, syscall.Mkfifo(filepath.Join(e.Backup, runLogName), 0o600))

		err := e.archiver(t, fakeLeases{}, nil, false).Run(e.ctx(), subcommandUnused)

		require.Error(t, err, "a FIFO sink is refused without waiting")
	})
	t.Run("unwritable", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		require.NoError(t, os.MkdirAll(e.Backup, 0o700))
		sink := filepath.Join(e.Backup, runLogName)
		require.NoError(t, os.WriteFile(sink, nil, 0o400))

		err := e.archiver(t, fakeLeases{}, nil, false).Run(e.ctx(), subcommandUnused)

		require.ErrorIs(t, err, os.ErrPermission, "a failed recording is surfaced")
	})
	t.Run("dry run", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)

		require.NoError(t, e.archiver(t, fakeLeases{}, nil, true).Run(e.ctx(), subcommandUnused))

		assert.NoFileExists(t, filepath.Join(e.Backup, runLogName), "a dry run writes nothing")
	})
}

func TestFastPathDecisionChecksTheExtent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(header("H")), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	v.Size--

	_, err = readHeader(f, v, path)

	require.ErrorAs(t, err, &ExtentMismatchError{}, "a decided header past the observed size is no class")
}

func TestUncertaintyCarriesItsVersion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.log")
	require.NoError(t, os.WriteFile(path, []byte("----\n\"session\"\n"), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)

	_, err = classifyVertex(path)

	var u HeaderUncertainError
	require.ErrorAs(t, err, &u)
	assert.Equal(t, v, u.Version, "the oracle adjudicates exactly the classified version")
}

func TestKnownEOFBeforeTheObservedSizeIsAnExtentMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"x"}`+"\n\n"), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	require.EqualValues(t, 14, v.Size)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	v.Size = 37

	c, err := readHeader(f, v, path)
	require.ErrorAs(t, err, &ExtentMismatchError{}, "14 bytes then EOF never stand for 37")
	assert.Nil(t, c, "and no class comes with it")
}

func TestKnownEOFWithOnlyAVersionChangeIsABareSkip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(header("H")), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	v.Ino++

	c, err := readHeader(f, v, path)

	assert.Nil(t, c)
	_, bare := err.(VersionChangedError)
	assert.True(t, bare, "a bare VersionChangedError, which asChanged treats as a skip: %v", err)
}
