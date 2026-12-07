package main

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/stockbuild"
)

func TestParsePlaceResult(t *testing.T) {
	t.Parallel()
	line := []byte(`{"outcome":"placed","path":"/h/p/x.jsonl","backup":"/b/x.jsonl","size":42,"preferred":true}` + "\n")
	cases := map[string]struct {
		stdout  []byte
		code    int
		want    PlaceOutcome
		wantErr bool
	}{
		"placed":                {line, 0, PlacePlaced, false},
		"not compactable":       {[]byte(`{"outcome":"not_compactable","reason":"no summary"}`), 3, PlaceNotCompactable, false},
		"conflict":              {[]byte(`{"outcome":"conflict","reason":"live"}`), 4, PlaceConflict, false},
		"failure":               {nil, 1, PlaceFailed, false},
		"usage failure":         {nil, 2, PlaceFailed, false},
		"placed without report": {nil, 0, PlaceFailed, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, report, err := ParsePlaceResult(tc.stdout, tc.code)
			assert.Equal(t, tc.want, got)
			if tc.wantErr {
				require.ErrorAs(t, err, &PlaceReportError{}, "a success without its report is no success")
				return
			}
			require.NoError(t, err)
			if got == PlacePlaced {
				assert.Equal(t, "/b/x.jsonl", report.Backup)
			}
		})
	}
}

// startShell runs script under sh as a generation and returns it.
func startShell(t *testing.T, script string) *Generation {
	t.Helper()
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	g, err := StartGeneration(context.Background(), GenerationSpec{Number: 1, Stock: bindStock(t, sh), Args: []string{"-c", script}}, io.Discard)
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestRetireSettlesTheWholeFamily(t *testing.T) {
	t.Parallel()
	t.Run("a cooperative generation exits on SIGTERM", func(t *testing.T) {
		t.Parallel()
		g := startShell(t, `trap 'exit 0' TERM; while :; do sleep 1; done`)
		start := time.Now()
		require.NoError(t, g.Retire(context.Background()))
		assert.Less(t, time.Since(start), retireGrace, "no forced kill was needed")
		assertGroupGone(t, g)
	})
	t.Run("a background child holding the pty is part of the family", func(t *testing.T) {
		t.Parallel()
		g := startShell(t, `sleep 60 & exit 0`)
		<-g.Exited()
		assert.Equal(t, 0, g.ExitCode())
		require.NoError(t, g.Settle(context.Background(), 100*time.Millisecond))
		assertGroupGone(t, g)
	})
}

// assertGroupGone checks that no runnable member of g's process group remains (an unreaped zombie may).
func assertGroupGone(t *testing.T, g *Generation) {
	t.Helper()
	alive, err := liveGroupMembers(g.cmd.Process.Pid)
	require.NoError(t, err)
	assert.Zero(t, alive, "no runnable member of the family remains")
}

func TestNoticeComposition(t *testing.T) {
	t.Parallel()
	assert.Equal(t, forcedSealNotice, joinNotice("", forcedSealNotice))
	got := joinNotice("bound unmet", forcedSealNotice)
	assert.True(t, strings.HasPrefix(got, "bound unmet; "), "both notices reach the user")
}

// bindStock pins the executable at path for the test.
func bindStock(
	t *testing.T,
	path string,
) *stockbuild.Binding {
	t.Helper()
	b, err := stockbuild.Select(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	return b
}
