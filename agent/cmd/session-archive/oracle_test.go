package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/stockbuild"
)

// stockHeader is a header stock 19.4.8 loads.
const stockHeader = `{"type":"session","version":3,"id":"01a251ba-803a-7641-8783-bd040221df8a",` +
	`"timestamp":"2026-12-07T18:18:26.746Z","cwd":"/tmp"}`

// testOracle returns a header oracle over the executable at stock, skipping without bwrap.
func testOracle(
	t *testing.T,
	stock string,
) *HeaderOracle {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap is not installed")
	}
	build, err := stockbuild.Select(stock)
	require.NoError(t, err)
	o, err := NewHeaderOracle(build, bwrap)
	require.NoError(t, err)
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// realStock returns the installed stock omp, skipping when it is absent.
func realStock(t *testing.T) string {
	t.Helper()
	stock := filepath.Join(os.Getenv("HOME"), ".local", "bin", "omp")
	if _, err := os.Stat(stock); err != nil {
		t.Skip("stock omp is not installed at " + stock)
	}
	return stock
}

// classifyWith classifies the file content at a fresh path through a Store carrying o.
func classifyWith(
	t *testing.T,
	o *HeaderOracle,
	name string,
	content string,
) (fileClass, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return Store{Headers: o}.classifyVertex(path)
}

func TestStockOracleSettlesWingoutSidecarsAndProtectsHeaders(t *testing.T) {
	t.Parallel()
	o := testOracle(t, realStock(t))
	for name, content := range map[string]string{
		"dashes": "----\n[Tool output]\nthe \"session\" header was rewritten\n",
		"total":  "total 1000\n-rw-r--r-- 1 u u 12 \"session\".jsonl\n",
		"colon":  "1:{\"type\":\"session\" matched\n2:more\n",
		"date":   "06 Dec 14:00 \"session\" rotated\n",
	} {
		c, err := classifyWith(t, o, name+".log", content)
		require.NoError(t, err, "%s: stock's exact refusal certifies it", name)
		assert.Equal(t, roleOrdinary, c, name)
	}
	for name, content := range map[string]string{
		"late header in a .log":      "----\n[Tool output]\n" + stockHeader + "\n",
		"multiline header in a .log": "----\n{\n" + strings.TrimPrefix(stockHeader, "{") + "\n",
		"invalid UTF-8 header":       "----\n" + strings.TrimSuffix(stockHeader, "}") + `,"x":"` + "\xff" + `"}` + "\n",
		"over-cap header": "----\n" + strings.TrimSuffix(stockHeader, "}") + `,"pad":"` +
			strings.Repeat("y", headerMaxPrefix) + `"}` + "\n",
	} {
		_, err := classifyWith(t, o, strings.ReplaceAll(name, " ", "-")+".log", content)
		require.ErrorAs(t, err, &HeaderUncertainError{}, "%s: stock loads it, so it stays protected", name)
	}
	s := o.Stats()
	assert.Equal(t, 8, s.Versions)
	assert.Equal(t, 10, s.Launches, "two controls once, then one launch per uncertain version")
	t.Logf("cost: %d launches, %d snapshot bytes, %v", s.Launches, s.Bytes, s.Elapsed)
}

func TestStockOracleNeverSettlesExtentOrVersionFailures(t *testing.T) {
	t.Parallel()
	o := testOracle(t, stockScript(t, "exit 1\n"))
	path := filepath.Join(t.TempDir(), "x.log")
	require.NoError(t, os.WriteFile(path, []byte("----\n\"session\"\n"), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	s := Store{Headers: o}
	for name, failure := range map[string]error{
		"extent":  ExtentMismatchError{Path: path},
		"version": VersionChangedError{Path: path},
		"joined":  errors.Join(HeaderUncertainError{Path: path, Version: v}, os.ErrClosed),
	} {
		_, err := s.settle(nil, failure)
		assert.Equal(t, failure, err, name)
	}
	assert.Zero(t, o.Stats().Launches, "no failure but content uncertainty reaches stock")
}

// refusingScript answers a valid header with a ready frame and anything else with the refusal body.
func refusingScript(refusal string) string {
	return `for a; do last=$a; done
if head -c 16 "$last" | grep -q '^{"type":"session'; then echo '{"type":"ready"}'; exit 0; fi
` + refusal
}

func TestStockOracleAcceptsOnlyTheExactRefusal(t *testing.T) {
	t.Parallel()
	exact := `echo "error: Cannot resume session \"$last\": the session header is missing or malformed. The file was not modified." >&2; exit 1` + "\n"
	for name, tc := range map[string]struct {
		body    string
		refused bool
	}{
		"exact refusal":           {exact, true},
		"refusal of another path": {strings.Replace(exact, `\"$last\"`, `\"/tmp/other.log\"`, 1), false},
		"refusal with exit 0":     {strings.Replace(exact, "exit 1", "exit 0", 1), false},
		"refusal with exit 2":     {strings.Replace(exact, "exit 1", "exit 2", 1), false},
		"refusal plus stdout":     {"echo noise; " + exact, false},
		"another error":           {`echo "error: boom" >&2; exit 1` + "\n", false},
		"killed":                  {"kill -9 $$\n", false},
		"timeout":                 {"sleep 5\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := testOracle(t, stockScript(t, refusingScript(tc.body)))
			o.timeout = 2e9
			c, err := classifyWith(t, o, "x.log", "----\n\"session\"\n")
			if tc.refused {
				require.NoError(t, err)
				assert.Equal(t, roleOrdinary, c)
				return
			}
			require.ErrorAs(t, err, &HeaderUncertainError{}, "anything but the exact refusal keeps it protected")
		})
	}
}

func TestStockOracleFollowsTheBinding(t *testing.T) {
	t.Parallel()
	refuse := refusingScript(`echo "error: Cannot resume session \"$last\": the session header is missing or malformed. The file was not modified." >&2; exit 1` + "\n")
	stock := stockScript(t, refuse)
	content := "----\n\"session\"\n"

	first := testOracle(t, stock)
	c, err := classifyWith(t, first, "x.log", content)
	require.NoError(t, err)
	assert.Equal(t, roleOrdinary, c)

	require.NoError(t, os.Remove(stock))
	resumeAll := stockScript(t, `echo '{"type":"ready"}'; exit 0`+"\n")
	require.NoError(t, os.Rename(resumeAll, stock), "an update replaces the installed executable")
	next := testOracle(t, stock)
	_, err = classifyWith(t, next, "x.log", content)
	require.ErrorAs(t, err, &HeaderUncertainError{}, "the next run asks the new build; no old verdict is reused")
	assert.Equal(t, 2, next.Stats().Launches, "the new build fails its invalid control, so nothing is certified")

	changing := testOracle(t, stockScript(t, refuse+"\n"))
	require.NoError(t, os.WriteFile(changing.build.Path, []byte("#!/bin/sh\n"+refuse+"\n# updated in place\n"), 0o700))
	_, err = classifyWith(t, changing, "y.log", content)
	require.ErrorAs(t, err, &HeaderUncertainError{}, "a build changed under the run certifies nothing")
}

func TestStockOracleKeepsALiveDescendantPinningItsAncestor(t *testing.T) {
	t.Parallel()
	o := testOracle(t, realStock(t))
	e := newEnv(t)
	root := e.write(t, "r/r.jsonl", header("R"), old)
	rootSum := fileSum(t, root)
	child := strings.TrimSuffix(stockHeader, "}") + `,"parentSession":"` + root + `"}`
	child = strings.Replace(child, "01a251ba-803a-7641-8783-bd040221df8a", "M", 1)
	e.write(t, "q/m/local/3.log", "----\n[Tool output]\n"+child+"\n", old)
	a := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"M": true}}, nil, false)
	a.Store.Headers = o

	_ = a.Unused(e.ctx())

	assert.Equal(t, rootSum, fileSum(t, root), "the live descendant's ancestor stays")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "r/r.jsonl"))
}

func TestStockOracleCostsNothingOnTheFastPath(t *testing.T) {
	t.Parallel()
	o := testOracle(t, stockScript(t, "exit 1\n"))
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.write(t, "p/y.jsonl", header("Y"), old)
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.Store.Headers = o

	require.NoError(t, a.All(e.ctx()))

	assert.Zero(t, o.Stats().Launches, "decided headers never launch stock")
}
