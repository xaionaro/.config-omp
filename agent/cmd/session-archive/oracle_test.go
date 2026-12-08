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

// testOracle returns a header oracle over the executable at stock for stores, skipping without bwrap.
func testOracle(
	t *testing.T,
	stock string,
	stores ...string,
) *HeaderOracle {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap is not installed")
	}
	build, err := stockbuild.Select(stock)
	require.NoError(t, err)
	o, err := NewHeaderOracle(build, bwrap, stores)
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

// Shell fragments of a fake stock speaking the oracle's RPC: $p is the requested sessionPath.
const (
	fakeReadRequests = `read -r a; read -r b
p=$(printf '%s' "$a" | sed -n 's/.*"sessionPath":"\([^"]*\)".*/\1/p')
echo '{"type":"ready"}'
`
	fakeRefuse = `printf '{"id":"session-archive-switch","type":"response","command":"switch_session","success":false,"error":"Cannot resume session \\"%s\\": the session header is missing or malformed. The file was not modified."}\n' "$p"
echo '{"id":"session-archive-state","type":"response","command":"get_state","success":true,"data":{"sessionFile":"/x/other.jsonl","sessionId":"z"}}'
`
	fakeLoad = `printf '{"id":"session-archive-switch","type":"response","command":"switch_session","success":true,"data":{"cancelled":false}}\n'
printf '{"id":"session-archive-state","type":"response","command":"get_state","success":true,"data":{"sessionFile":"%s","sessionId":"` + oracleControlID + `"}}\n' "$p"
`
)

// fakeStock returns a fake stock whose canaries (the control snapshots) answer like stock and whose candidate
// snapshots run candidate.
func fakeStock(
	t *testing.T,
	candidate string,
) string {
	t.Helper()
	return stockScript(t, fakeReadRequests+`case "$p" in
*/control-valid/*) `+strings.ReplaceAll(fakeLoad, "\n", "; ")+` exit 0;;
*/control-invalid/*) `+strings.ReplaceAll(fakeRefuse, "\n", "; ")+` exit 0;;
esac
`+candidate)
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
		require.ErrorAs(t, err, &OracleError{}, "%s: with the oracle's reason", name)
	}
	s := o.Stats()
	assert.Equal(t, 8, s.Versions)
	assert.Equal(t, 10, s.Attempts, "two controls once, then one attempt per uncertain version")
	t.Logf("cost: %d attempts, %d snapshot bytes, %v", s.Attempts, s.Bytes, s.Elapsed)
}

func TestStockOracleNeverSettlesExtentOrVersionFailures(t *testing.T) {
	t.Parallel()
	o := testOracle(t, fakeStock(t, fakeRefuse))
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
	assert.Zero(t, o.Stats().Attempts, "no failure but content uncertainty reaches stock")
}

func TestStockOracleAcceptsOnlyTheExactCorrelatedRefusal(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		candidate string
		refused   bool
	}{
		"exact refusal":           {fakeRefuse, true},
		"refusal of another path": {strings.Replace(fakeRefuse, `"$p"`, `"/tmp/other.log"`, 1), false},
		"refusal for another id":  {strings.Replace(fakeRefuse, `"id":"session-archive-switch"`, `"id":"other"`, 1), false},
		"refusal, then exit 1":    {fakeRefuse + "exit 1\n", false},
		"extra stdout line":       {fakeRefuse + "echo noise\n", false},
		"unknown frame":           {fakeRefuse + `echo '{"type":"surprise"}'` + "\n", false},
		"malformed frame":         {fakeRefuse + `echo '{"type":'` + "\n", false},
		"stderr noise":            {fakeRefuse + "echo warn >&2\n", false},
		"no state response":       {strings.SplitN(fakeRefuse, "\n", 2)[0] + "\n", false},
		"loaded instead":          {fakeLoad, false},
		"killed":                  {"kill -9 $$\n", false},
		"timeout":                 {"sleep 5\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := testOracle(t, fakeStock(t, tc.candidate))
			o.timeout = 2e9
			c, err := classifyWith(t, o, "x.log", "----\n\"session\"\n")
			if tc.refused {
				require.NoError(t, err)
				assert.Equal(t, roleOrdinary, c)
				return
			}
			require.ErrorAs(t, err, &HeaderUncertainError{}, "anything but the exact correlated refusal is protected")
			require.ErrorAs(t, err, &OracleError{}, "and its reason is kept")
		})
	}
}

func TestStockOracleFollowsTheBinding(t *testing.T) {
	t.Parallel()
	content := "----\n\"session\"\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "x.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	stock := fakeStock(t, fakeRefuse)
	first := testOracle(t, stock)
	c, err := Store{Headers: first}.classifyVertex(path)
	require.NoError(t, err)
	require.Equal(t, roleOrdinary, c)

	// The cache is warm; changing the pinned build in place must void the cached certificate.
	require.NoError(t, os.WriteFile(stock, []byte("#!/bin/sh\n# updated in place\nexit 1\n"), 0o700))
	_, err = Store{Headers: first}.classifyVertex(path)
	require.ErrorAs(t, err, &HeaderUncertainError{}, "a cached certificate needs the same build")
	assert.Equal(t, 3, first.Stats().Attempts, "the cached hit launches nothing")

	// An update-style replacement (a new file at the path) is pinned by the next run and adjudicates afresh.
	replacement := fakeStock(t, "# a later release\n"+fakeRefuse)
	require.NoError(t, os.Rename(replacement, stock))
	next := testOracle(t, stock)
	c, err = Store{Headers: next}.classifyVertex(path)
	require.NoError(t, err, "the same unchanged input is certified again by the new build")
	assert.Equal(t, roleOrdinary, c)
	assert.Equal(t, 3, next.Stats().Attempts, "fresh controls, then one attempt")
}

func TestStockOracleKeepsALiveDescendantPinningItsAncestor(t *testing.T) {
	t.Parallel()
	o := testOracle(t, realStock(t))
	e := newEnv(t)
	root := e.write(t, "r/r.jsonl", header("R"), old)
	rootSum := fileSum(t, root)
	e.write(t, "q/m.jsonl", childHeader("M", root), old)
	e.write(t, "q/m/local/1559.log", "----\n[Tool output]\nthe \"session\" header was rewritten\n", old)
	a := e.archiver(t, fakeLeases{Held: map[SessionID]bool{"M": true}}, nil, false)
	a.Store.Headers = o

	require.NoError(t, a.Unused(e.ctx()), "the sidecar is settled by stock, so the run succeeds")

	assert.Positive(t, o.Stats().Attempts, "the sidecar was adjudicated")
	assert.Equal(t, rootSum, fileSum(t, root), "the live descendant's ancestor stays")
	assert.NoFileExists(t, filepath.Join(e.Backup, sessionsDirName, "r/r.jsonl"))
}

func TestStockOracleCostsNothingOnTheFastPath(t *testing.T) {
	t.Parallel()
	o := testOracle(t, fakeStock(t, fakeRefuse))
	e := newEnv(t)
	e.group(t, "x", old, "")
	e.write(t, "p/y.jsonl", header("Y"), old)
	a := e.archiver(t, fakeLeases{}, nil, false)
	a.Store.Headers = o

	require.NoError(t, a.All(e.ctx()))

	assert.Zero(t, o.Stats().Attempts, "decided headers never launch stock")
}

func TestStockOracleSeesNoStore(t *testing.T) {
	t.Parallel()
	store, err := os.MkdirTemp("/tmp", "oracle-store-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(store) })
	require.NoError(t, os.WriteFile(filepath.Join(store, "marker"), []byte("x"), 0o600))
	e := newEnv(t)
	probe := `for d in ` + store + ` ` + e.Sessions + ` ` + e.Backup + ` ` + os.Getenv("HOME") + `; do
[ -e "$d" ] && echo "visible $d" >&2
done
` + fakeRefuse
	o := testOracle(t, fakeStock(t, probe), store, e.Sessions, e.Backup)

	c, err := classifyWith(t, o, "x.log", "----\n\"session\"\n")
	require.NoError(t, err, "no store, home or temp dir is visible to stock")
	assert.Equal(t, roleOrdinary, c)

	e.write(t, "p/x/local/1559.log", "----\n\"session\"\n", old)
	e.write(t, "p/x.jsonl", header("X"), old)
	a := e.archiver(t, fakeLeases{}, nil, true)
	a.Store.Headers = o
	require.NoError(t, a.All(e.ctx()), "a dry run adjudicates in the same sandbox")
	assert.Nil(t, tree(t, e.Backup), "and writes nothing")
}

func TestStockOracleRefusesARootInsideAStore(t *testing.T) {
	t.Parallel()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap is not installed")
	}
	build, err := stockbuild.Select(fakeStock(t, fakeRefuse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = build.Close() })
	stores := []string{"/tmp"}
	if run := os.Getenv("XDG_RUNTIME_DIR"); run != "" {
		stores = append(stores, run)
	}

	_, err = NewHeaderOracle(build, bwrap, stores)

	require.ErrorAs(t, err, &OracleOverlapError{}, "no private root inside a configured store")
}

func TestStockOracleChargesFailedAttemptsAndCleansUp(t *testing.T) {
	t.Parallel()
	o := testOracle(t, fakeStock(t, fakeRefuse))
	path := filepath.Join(t.TempDir(), "gone.log")
	require.NoError(t, os.WriteFile(path, []byte("----\n\"session\"\n"), 0o600))
	v, err := statVersion(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))

	ok, why := o.ordinary(HeaderUncertainError{Path: path, Version: v})

	assert.False(t, ok)
	require.ErrorIs(t, why, os.ErrNotExist, "the original reason is kept")
	assert.Equal(t, 3, o.Stats().Attempts, "the failed copy is charged")
	attempts, err := filepath.Glob(filepath.Join(o.root, "attempt-*"))
	require.NoError(t, err)
	assert.Empty(t, attempts, "no partial attempt is left")

	o.stats.Attempts = oracleMaxAttempts
	_, err = classifyWith(t, o, "y.log", "----\n\"session\"\n")
	require.ErrorAs(t, err, &OracleBudgetError{}, "an exhausted budget is a reported, protected uncertainty")
}

func TestOracleSetupFailureKeepsTheFastPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	header := filepath.Join(dir, "x.jsonl")
	require.NoError(t, os.WriteFile(header, []byte(stockHeader+"\n"), 0o600))
	spill := filepath.Join(dir, "x.log")
	require.NoError(t, os.WriteFile(spill, []byte("----\n\"session\"\n"), 0o600))
	setup := errors.New("bwrap missing")
	s := Store{HeadersErr: setup}

	c, err := s.classifyVertex(header)
	require.NoError(t, err)
	_, transcript := c.Transcript()
	assert.True(t, transcript, "decided headers do not need the oracle")

	_, err = s.classifyVertex(spill)
	require.ErrorAs(t, err, &HeaderUncertainError{})
	require.ErrorIs(t, err, setup, "the uncertainty carries why there is no oracle")
}

func TestStockOracleValidControlMustLoadTheExactFile(t *testing.T) {
	t.Parallel()
	wrongLoad := strings.Replace(strings.ReplaceAll(fakeLoad, "\n", "; "), `"sessionFile":"%s"`, `"sessionFile":"/x/%s"`, 1)
	o := testOracle(t, stockScript(t, fakeReadRequests+`case "$p" in
*/control-valid/*) `+wrongLoad+` exit 0;;
esac
`+fakeRefuse))

	_, err := classifyWith(t, o, "x.log", "----\n\"session\"\n")

	require.ErrorAs(t, err, &OracleControlError{}, "a valid control that loaded another path certifies nothing")
}
