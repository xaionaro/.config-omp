package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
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

// testRetireGrace is test generations' retirement grace, so a forced kill proof does not wait 10 s.
const testRetireGrace = time.Second

// startShell runs script under sh as a generation and returns it.
func startShell(t *testing.T, script string) *Generation {
	t.Helper()
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	g, err := StartGeneration(context.Background(), GenerationSpec{Number: 1, Stock: bindStock(t, sh), Args: []string{"-c", script}, Leaf: testLeaf(t),
		RetireGrace: testRetireGrace, Size: &pty.Winsize{Rows: 24, Cols: 80}}, io.Discard)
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
	t.Run("a setsid descendant without the pty is part of the family", func(t *testing.T) {
		t.Parallel()
		ready := filepath.Join(t.TempDir(), "ready")
		g := startShell(t, `setsid sh -c 'touch `+ready+`; exec sleep 60' >/dev/null 2>&1 </dev/null & `+
			`while [ ! -f `+ready+` ]; do sleep 0.01; done; exit 0`)
		<-g.Exited()
		assert.Equal(t, 0, g.ExitCode())
		require.ErrorAs(t, g.Settle(context.Background(), 100*time.Millisecond), &FamilyNotSettledError{},
			"the main process's exit and the pty do not settle a family whose child lives on")
		require.NoError(t, g.Retire(context.Background()))
		assertGroupGone(t, g)
	})
}

// assertGroupGone checks that g's leaf holds no live process.
func assertGroupGone(t *testing.T, g *Generation) {
	t.Helper()
	populated, err := g.leaf.Populated()
	require.NoError(t, err)
	assert.False(t, populated, "no member of the family remains")
}

// testLeaf makes a fresh leaf of the test scope.
func testLeaf(t *testing.T) *Leaf {
	t.Helper()
	leaf, err := testScope.Leaf("t")
	require.NoError(t, err)
	return leaf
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

// writeExecutable writes an executable script while holding syscall.ForkLock for reading, so no process forked
// concurrently by a parallel test inherits its write descriptor; an inherited one makes exec fail with ETXTBSY.
func writeExecutable(
	t *testing.T,
	path string,
	content string,
) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o700))
}
