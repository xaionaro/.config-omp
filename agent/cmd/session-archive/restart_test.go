package main

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartSuccessorName is the file name the fake stock gives its seeded journal.
const restartSuccessorName = "2026-12-08T00-00-00-000Z_01b00000-0000-7000-8000-000000000001.jsonl"

// restartHandoff is the operator handoff the focused tests seed.
const restartHandoff = "HANDOFF: continue from the reviewed checklist.\nsecond line \"quoted\"\n"

// seedingStock returns a fake stock that records its invocation into dir and writes a seeded journal into the stage
// the restart names; seedLines, when set, replaces the seed entry line(s) it writes after the header (jq filters over
// $s, the seed bytes, $p, the parent and $cwd); exit is its exit status.
func seedingStock(
	t *testing.T,
	dir string,
	header string,
	seedLines string,
	exit int,
) string {
	t.Helper()
	if header == "" {
		header = `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`
	}
	if seedLines == "" {
		seedLines = `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:$s,display:true}`
	}
	return stockScript(t, `
printf '%s\n' "$@" > '`+dir+`/args'
env > '`+dir+`/env'
readlink /proc/self/fd/0 > '`+dir+`/stdin'
: >> '`+dir+`/calls'
f="$RESTART_STAGE/`+restartSuccessorName+`"
for filter in '`+header+`' '`+strings.ReplaceAll(seedLines, "\n", "' '")+`'; do
	jq -nc --rawfile s "$RESTART_SEED_FILE" --arg p "$RESTART_PARENT" --arg cwd "$RESTART_WORKSPACE" "$filter" >> "$f" || exit 9
done
: > "$RESTART_STAGE/.`+restartSuccessorName+`.lock.os"
[ -n "$RESTART_RECEIPT" ] && jq -nc --arg path "$f" --arg id "$(jq -rs 'map(select(.type=="session"))[0].id // ""' "$f")" '{path:$path,id:$id}' > "$RESTART_RECEIPT"
exit `+strconv.Itoa(exit)+`
`)
}

// stockScript writes a standalone executable shell script with body: the restart pins and execs it through a
// descriptor, so it may not locate siblings through $0.
func stockScript(
	t *testing.T,
	body string,
) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "omp")
	// Written under ForkLock, so no parallel test's fork inherits the write descriptor (ETXTBSY at exec).
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700)
	syscall.ForkLock.RUnlock()
	require.NoError(t, err)
	return path
}

// restartFixture is one stopped stock session with its handoff file and a recorder dir for the fake stock.
type restartFixture struct {
	e       *testEnv
	main    string
	handoff string
	rec     string
	before  map[string][]byte
}

// newRestartFixture writes the stopped group x (main, subagent, lock dotfile) plus extra lines in the main journal.
func newRestartFixture(
	t *testing.T,
	extra string,
) *restartFixture {
	t.Helper()
	return newRestartFixtureIn(t, newEnv(t), extra)
}

// newRestartFixtureIn writes the fixture group into e.
func newRestartFixtureIn(
	t *testing.T,
	e *testEnv,
	extra string,
) *restartFixture {
	t.Helper()
	e.group(t, "x", old, "")
	main := filepath.Join(e.Sessions, "p", "x.jsonl")
	if extra != "" {
		e.write(t, "p/x.jsonl", header("X")+extra, old)
	}
	handoff := filepath.Join(t.TempDir(), "handoff.md")
	require.NoError(t, os.WriteFile(handoff, []byte(restartHandoff), 0o600))
	f := &restartFixture{e: e, main: main, handoff: handoff, rec: t.TempDir()}
	f.before = f.snapshot(t)
	return f
}

// snapshot returns every entry of the stock project dir: a regular file's bytes, and a marker naming any other
// type, so a stray directory or link shows as a difference too.
func (f *restartFixture) snapshot(t *testing.T) map[string][]byte {
	t.Helper()
	return treeContents(t, filepath.Join(f.e.Sessions, "p"))
}

// treeContents maps every path below dir to its bytes (regular files) or "<type>" (anything else).
func treeContents(
	t *testing.T,
	dir string,
) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, rel := range tree(t, dir) {
		if rel == "." {
			continue
		}
		path := filepath.Join(dir, rel)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		if !info.Mode().IsRegular() {
			out[rel] = []byte("<" + info.Mode().Type().String() + ">")
			continue
		}
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		out[rel] = b
	}
	return out
}

// request returns the restart of the fixture's main transcript with stock.
func (f *restartFixture) request(stock string) RestartRequest {
	return RestartRequest{Path: f.main, Cwd: restartCwd, HandoffFile: f.handoff, Stock: stock}
}

// assertOriginalIntact checks the stopped group is byte-for-byte what it was.
func (f *restartFixture) assertOriginalIntact(t *testing.T) {
	t.Helper()
	assert.Equal(t, f.before, f.snapshot(t), "the stopped stock group is untouched")
}

// hostedJournals lists the hosted project dir's entries.
func (f *restartFixture) hostedJournals(t *testing.T, a Archiver) []string {
	t.Helper()
	return tree(t, a.Store.HostedProjectDir(restartCwd))
}

// restartsTree lists the restart archive namespace.
func (f *restartFixture) restartsTree(t *testing.T) []string {
	t.Helper()
	return tree(t, filepath.Join(f.e.Backup, restartsDirName))
}

// unitDir returns the single restart unit of project p.
func (f *restartFixture) unitDir(t *testing.T) string {
	t.Helper()
	units, err := filepath.Glob(filepath.Join(f.e.Backup, restartsDirName, "p", "x@*"))
	require.NoError(t, err)
	require.Len(t, units, 1)
	return units[0]
}

// unitPath returns rel inside the single restart unit.
func (f *restartFixture) unitPath(t *testing.T, rel string) string {
	t.Helper()
	return filepath.Join(f.unitDir(t), rel)
}

// unitBytes returns treeContents of the single restart unit.
func (f *restartFixture) unitBytes(t *testing.T) map[string][]byte {
	t.Helper()
	return treeContents(t, f.unitDir(t))
}

// assertArchivedGroup checks the single restart unit holds exactly the stopped group's bytes.
func (f *restartFixture) assertArchivedGroup(t *testing.T) {
	t.Helper()
	assert.Equal(t, f.before, f.unitBytes(t), "the archived unit is the complete stopped group")
}

// journalLines decodes every line of path.
func journalLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var out []map[string]any
	s := bufio.NewScanner(strings.NewReader(string(b)))
	for s.Scan() {
		var m map[string]any
		require.NoError(t, json.Unmarshal(s.Bytes(), &m), s.Text())
		out = append(out, m)
	}
	return out
}

func TestRestartPublishesArchiveAndLinkedSuccessor(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	stock := seedingStock(t, f.rec, "", "", 1)

	res, err := a.Restart(f.e.ctx(), f.request(stock))
	require.NoError(t, err, "stock's exit status is logged, never the success signal")

	f.assertOriginalIntact(t)
	assert.Equal(t, 1, res.StockExit)
	assert.Equal(t, SessionID("X"), res.OldID)

	unit := filepath.Dir(res.Archive)
	assert.Equal(t, "x.jsonl", filepath.Base(res.Archive), "the main file keeps its own name in a version-unique unit")
	assert.True(t, strings.HasPrefix(unit, filepath.Join(f.e.Backup, restartsDirName)+string(filepath.Separator)),
		"own backup namespace, not the sessions mirror")
	assert.Equal(t, []string{".", ".x.jsonl.lock.os", "x", "x.jsonl", "x/Worker.jsonl"}, tree(t, unit), "complete group")
	assert.Equal(t, f.before, treeContents(t, unit), "archived group byte-identical")
	ai, err := os.Stat(res.Archive)
	require.NoError(t, err)
	oi, err := os.Stat(f.main)
	require.NoError(t, err)
	assert.False(t, os.SameFile(ai, oi), "an independent copy")
	assert.NoDirExists(t, filepath.Join(f.e.Backup, sessionsDirName), "nothing written to the sessions mirror")

	project := a.Store.HostedProjectDir(restartCwd)
	assert.Equal(t, filepath.Join(project, restartSuccessorName), res.Successor)
	assert.Equal(t, []string{".", restartSuccessorName}, f.hostedJournals(t, a), "only the journal, no stage dotfile")
	assert.True(t, journalIn(t, res.Successor, project), "omp-hosted accepts the successor for --resume")
	lines := journalLines(t, res.Successor)
	assert.Equal(t, res.Archive, lines[0]["parentSession"])
	assert.Equal(t, "linked", lines[0]["forkTrigger"])
	assert.Equal(t, SessionID("01b00000-0000-7000-8000-000000000001"), res.NewID)
	assert.Equal(t, restartHandoff, lines[1]["content"], "exactly the operator's handoff bytes")

	args, err := os.ReadFile(filepath.Join(f.rec, "args"))
	require.NoError(t, err)
	for _, want := range []string{"--offline", "--no-session", "--trusted-extension"} {
		assert.Contains(t, strings.Split(string(args), "\n"), want)
	}
	stdin, err := os.ReadFile(filepath.Join(f.rec, "stdin"))
	require.NoError(t, err)
	assert.Equal(t, "/dev/null\n", string(stdin), "no input reaches stock")
	env, err := os.ReadFile(filepath.Join(f.rec, "env"))
	require.NoError(t, err)
	home := os.Getenv("HOME")
	for _, line := range strings.Split(string(env), "\n") {
		assert.NotContains(t, line, "_API_KEY=", "no credentials reach the seed helper")
		if v, ok := strings.CutPrefix(line, "HOME="); ok {
			assert.NotEqual(t, home, v, "a private HOME")
		}
	}
}

func TestRestartSeedsLatestHandoffCompaction(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, `{"type":"compaction","id":"c1","method":"handoff","summary":"OLD"}`+"\n"+
		`{"type":"compaction","id":"c2","method":"handoff","summary":"LATEST HANDOFF"}`+"\n"+
		`{"type":"compaction","id":"c3","method":"summarize","summary":"NOT A HANDOFF"}`+"\n")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	req := f.request(seedingStock(t, f.rec, "", "", 0))
	req.HandoffFile = ""

	res, err := a.Restart(f.e.ctx(), req)
	require.NoError(t, err)
	assert.Equal(t, "LATEST HANDOFF", journalLines(t, res.Successor)[1]["content"])
	f.assertOriginalIntact(t)
}

func TestRestartRefusesPublishingNothing(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		extra  string
		leases func(f *restartFixture) LeaseQuery
		noSeed bool
	}{
		"busy":    {leases: func(*restartFixture) LeaseQuery { return fakeLeases{Held: map[SessionID]bool{"X": true}} }},
		"unknown": {leases: func(*restartFixture) LeaseQuery { return fakeLeases{Unknown: map[SessionID]bool{"X": true}} }},
		"busy subagent": {leases: func(*restartFixture) LeaseQuery {
			return fakeLeases{Held: map[SessionID]bool{"X-SUB": true}}
		}},
		"changed": {leases: func(f *restartFixture) LeaseQuery {
			return fakeLeases{OnQuery: func() {
				w, err := os.OpenFile(filepath.Join(f.e.Sessions, "p", "x", "Worker.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
				if err == nil {
					_, _ = w.WriteString("{\"type\":\"late\"}\n")
					_ = w.Close()
				}
			}}
		}},
		"missing blob": {extra: `{"type":"message","content":"blob:sha256:` + hexSum("absent") + `"}` + "\n"},
		"no handoff":   {noSeed: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, tc.extra)
			var leases LeaseQuery = fakeLeases{}
			if tc.leases != nil {
				leases = tc.leases(f)
			}
			a := f.e.archiver(t, leases, nil, false)
			req := f.request(seedingStock(t, f.rec, "", "", 0))
			if tc.noSeed {
				req.HandoffFile = ""
			}

			_, err := a.Restart(f.e.ctx(), req)

			require.ErrorAs(t, err, &RestartError{})
			if name != "changed" {
				f.assertOriginalIntact(t)
			}
			assert.Nil(t, f.restartsTree(t), "no archive published")
			assert.Nil(t, f.hostedJournals(t, a), "no successor published")
			assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "stock never ran")
		})
	}
}

func TestRestartRerunsAfterAFailedSeedReusingTheVerifiedArchive(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
	var re RestartError
	require.ErrorAs(t, err, &re)
	require.Equal(t, restartStepSeed, re.Step)
	archived := f.restartsTree(t)
	require.NotNil(t, archived)
	before := f.unitBytes(t)

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 1)))

	require.NoError(t, err, "a corrected rerun of the same stopped version succeeds")
	assert.Equal(t, archived, f.restartsTree(t), "the archive is reused: no second unit, no merge, no suffix")
	assert.Equal(t, before, f.unitBytes(t), "the prior archive is unchanged")
	assert.Equal(t, []string{".", restartSuccessorName}, f.hostedJournals(t, a), "exactly one successor")
	assert.Equal(t, res.Archive, journalLines(t, res.Successor)[0]["parentSession"])
	f.assertOriginalIntact(t)

	again := t.TempDir()
	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, again, "", "", 0)))
	var restarted RestartedError
	require.ErrorAs(t, err, &restarted, "a version already restarted is not restarted twice")
	assert.Equal(t, res.Successor, restarted.Successor)
	assert.NoFileExists(t, filepath.Join(again, "calls"), "stock never ran")
	assert.Equal(t, []string{".", restartSuccessorName}, f.hostedJournals(t, a))
}

func TestRestartRefusesAnArchiveThatDiffersFromTheGroup(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
	require.Error(t, err)
	worker := f.unitPath(t, "x/Worker.jsonl")
	require.NoError(t, os.WriteFile(worker, []byte("tampered\n"), 0o600))
	tampered := f.unitBytes(t)

	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.ErrorAs(t, err, &RestartError{})
	assert.Equal(t, tampered, f.unitBytes(t), "the existing archive is never replaced or merged")
	assert.Nil(t, f.hostedJournals(t, a), "no successor published")
	assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "stock never ran")
	f.assertOriginalIntact(t)
}

func TestRestartVersionKeyCoversTheWholeGroup(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
	require.Error(t, err)
	first := f.restartsTree(t)
	worker := filepath.Join(f.e.Sessions, "p", "x", "Worker.jsonl")
	b, err := os.ReadFile(worker)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(worker, append(b, "{\"type\":\"later\"}\n"...), 0o640))
	require.NoError(t, os.Chtimes(worker, old, old))
	f.before = f.snapshot(t)

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.NoError(t, err, "a changed child is a new version, not a collision with the old unit")
	got, err := os.ReadFile(filepath.Join(filepath.Dir(res.Archive), "x", "Worker.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, f.before["x/Worker.jsonl"], got)
	assert.Len(t, f.restartsTree(t), len(first)+5, "a second complete unit")
}

func TestRestartRejectsUnverifiedSeed(t *testing.T) {
	t.Parallel()
	const goodHeader = `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`
	const seed = `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:$s,display:true}`
	cases := map[string]struct {
		header    string
		lines     string
		exit      int
		body      string
		noReceipt bool
		line      int
	}{
		"stock exit 1 without a journal": {body: "exit 1\n"},
		"malformed":                      {header: goodHeader, lines: seed + "\n" + `"not an entry"`, line: 3},
		"same id as the old session":     {header: `{type:"session",version:3,id:"X",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`},
		"other parent":                   {header: `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:"/other.jsonl",forkTrigger:"linked"}`},
		"not linked":                     {header: `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p}`},
		"two seeds":                      {header: goodHeader, lines: seed + "\n" + seed},
		"altered seed":                   {header: goodHeader, lines: `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:($s+"x"),display:true}`},
		"oversize": {header: goodHeader, lines: seed + "\n" +
			`{type:"custom",customType:"pad",data:("y"*` + strconv.Itoa(restartJournalLimit) + `)}`},
		"seed before the header":     {header: seed, lines: goodHeader},
		"malformed title slot first": {header: `{type:"title",v:2,title:"t",updatedAt:"u",pad:""}`, lines: goodHeader + "\n" + seed},
		"not a uuid":                 {header: `{type:"session",version:3,id:"not-a-uuid",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`},
		"no helper receipt":          {noReceipt: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, "")
			a := f.e.archiver(t, fakeLeases{}, nil, false)
			stock := seedingStock(t, f.rec, tc.header, tc.lines, tc.exit)
			if tc.noReceipt {
				b, err := os.ReadFile(stock)
				require.NoError(t, err)
				syscall.ForkLock.RLock()
				err = os.WriteFile(stock, []byte(strings.Replace(string(b), `[ -n "$RESTART_RECEIPT" ]`, "false", 1)), 0o700)
				syscall.ForkLock.RUnlock()
				require.NoError(t, err)
			}
			if tc.body != "" {
				stock = stockScript(t, tc.body)
			}

			_, err := a.Restart(f.e.ctx(), f.request(stock))

			var re RestartError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, restartStepSeed, re.Step)
			if tc.line != 0 {
				var se SeedError
				require.ErrorAs(t, err, &se)
				assert.Equal(t, tc.line, se.Line, "the failing physical line is named")
			}
			assert.Nil(t, f.hostedJournals(t, a), "no successor published")
			f.assertArchivedGroup(t)
			f.assertOriginalIntact(t)
		})
	}
}

func TestRestartNeverReplacesAnExistingHostedJournal(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	occupied := filepath.Join(a.Store.HostedProjectDir(restartCwd), restartSuccessorName)
	require.NoError(t, os.MkdirAll(filepath.Dir(occupied), 0o700))
	require.NoError(t, os.WriteFile(occupied, []byte("hosted"), 0o600))

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	var re RestartError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, restartStepPublish, re.Step)
	got, err := os.ReadFile(occupied)
	require.NoError(t, err)
	assert.Equal(t, "hosted", string(got), "the existing hosted journal is untouched")
	f.assertOriginalIntact(t)
}

func TestRestartWithRealStockWritesAVerifiedSeed(t *testing.T) {
	stock := filepath.Join(os.Getenv("HOME"), ".local", "bin", "omp")
	if _, err := os.Stat(stock); err != nil {
		t.Skip("stock omp is not installed at " + stock)
	}
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)

	res, err := a.Restart(f.e.ctx(), f.request(stock))

	require.NoError(t, err)
	assert.NotEqual(t, SessionID("X"), res.NewID)
	assert.Equal(t, restartHandoff, journalLines(t, res.Successor)[2]["content"], "the stock-written seed")
	f.assertArchivedGroup(t)
	f.assertOriginalIntact(t)
}

func TestRestartHelperSeesNoAmbientCredentialsOrHome(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".omp", "agent", "models.yml"),
		[]byte("providers:\n  sentinel:\n    baseUrl: http://127.0.0.1:9/SENTINEL-ENDPOINT\n    apiKey: SENTINEL-KEY\n"), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".omp", "agent"))
	t.Setenv("OPENAI_API_KEY", "SENTINEL-KEY")
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9/SENTINEL-ENDPOINT")
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	probe := stockScript(t, `
env > '`+f.rec+`/env'
grep -rl SENTINEL "$HOME" "${PI_CODING_AGENT_DIR:-/nonexistent}" > '`+f.rec+`/visible' 2>/dev/null
exit 1
`)

	_, err := a.Restart(f.e.ctx(), f.request(probe))

	require.Error(t, err, "the probe writes no journal")
	env, err := os.ReadFile(filepath.Join(f.rec, "env"))
	require.NoError(t, err)
	assert.NotContains(t, string(env), "SENTINEL", "no ambient credential or endpoint reaches the helper")
	assert.NotContains(t, string(env), "HOME="+home+"\n", "not the operator's home")
	visible, err := os.ReadFile(filepath.Join(f.rec, "visible"))
	require.NoError(t, err)
	assert.Empty(t, string(visible), "no provider config is readable from the helper's home or agent dir")
}

func TestRestartRefusesASymlinkedHostedBucket(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	external := filepath.Join(filepath.Dir(f.e.Backup), "external")
	require.NoError(t, os.MkdirAll(external, 0o700))
	bucket := a.Store.HostedProjectDir(restartCwd)
	require.NoError(t, os.MkdirAll(filepath.Dir(bucket), 0o700))
	require.NoError(t, os.Symlink(external, bucket))

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.ErrorAs(t, err, &RestartError{})
	assert.Equal(t, []string{"."}, tree(t, external), "nothing written outside the hosted store")
	target, err := os.Readlink(bucket)
	require.NoError(t, err)
	assert.Equal(t, external, target, "the bucket is left as it was")
	f.assertOriginalIntact(t)
}

func TestRestartRefusesWithoutEveryBlobVerifiedInTheBackup(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, f *restartFixture, h string) LeaseQuery{
		"gone during the guard": func(t *testing.T, f *restartFixture, h string) LeaseQuery {
			return fakeLeases{OnQuery: func() {
				for _, n := range []string{h, h + ".png"} {
					_ = os.Remove(filepath.Join(f.e.Blobs, n))
				}
			}}
		},
		"wrong bytes already in the backup": func(t *testing.T, f *restartFixture, h string) LeaseQuery {
			require.NoError(t, os.MkdirAll(filepath.Join(f.e.Backup, blobsDirName), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(f.e.Backup, blobsDirName, h), []byte("unrelated"), 0o600))
			return fakeLeases{}
		},
	}
	for name, leases := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			h := e.storeBlob(t, "image A")
			f := newRestartFixtureIn(t, e, `{"type":"message","content":"blob:sha256:`+h+`"}`+"\n")
			q := leases(t, f, h)
			wrong, _ := os.ReadFile(filepath.Join(f.e.Backup, blobsDirName, h))
			a := f.e.archiver(t, q, nil, false)

			_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			require.ErrorAs(t, err, &RestartError{})
			assert.Nil(t, f.restartsTree(t), "no archive unit published")
			assert.Nil(t, f.hostedJournals(t, a), "no successor published")
			if wrong != nil {
				still, err := os.ReadFile(filepath.Join(f.e.Backup, blobsDirName, h))
				require.NoError(t, err)
				assert.Equal(t, wrong, still, "existing backup data is never overwritten")
			}
		})
	}
}

func TestRestartPreservesAndVerifiesReferencedBlobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := e.storeBlob(t, "image A")
	f := newRestartFixtureIn(t, e, `{"type":"message","content":"blob:sha256:`+h+`"}`+"\n")
	a := f.e.archiver(t, fakeLeases{}, nil, false)

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(f.e.Backup, blobsDirName, h))
	require.NoError(t, err)
	assert.Equal(t, "image A", string(got))
}

func TestRestartResolvesABareStockNameThroughPATHBeforeArchiving(t *testing.T) {
	f := newRestartFixture(t, "")
	stock := seedingStock(t, f.rec, "", "", 1)
	t.Setenv("PATH", filepath.Dir(stock)+string(os.PathListSeparator)+os.Getenv("PATH"))
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	req := f.request("omp")

	res, err := a.Restart(f.e.ctx(), req)

	require.NoError(t, err, "a bare -omp resolves through PATH, not the working directory")
	assert.FileExists(t, res.Successor)

	g := newRestartFixture(t, "")
	t.Setenv("PATH", t.TempDir())
	_, err = g.e.archiver(t, fakeLeases{}, nil, false).Restart(g.e.ctx(), g.request("omp"))
	require.ErrorAs(t, err, &RestartError{})
	assert.Nil(t, g.restartsTree(t), "an unresolvable stock refuses before any archive is published")
}

// syncFailBelowFS fails every directory sync below Under, after the rename it follows has committed.
type syncFailBelowFS struct {
	osFileSystem
	Under string
}

func (f syncFailBelowFS) SyncDir(dir string) error {
	if strings.HasPrefix(dir, f.Under) {
		return syscall.EIO
	}
	return f.osFileSystem.SyncDir(dir)
}

func TestRestartReportsCommittedPlacementsWhoseSyncFails(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		under  func(f *restartFixture, a Archiver) string
		placed func(res RestartResult) string
	}{
		"archive unit": {
			under:  func(f *restartFixture, _ Archiver) string { return filepath.Join(f.e.Backup, restartsDirName) },
			placed: func(res RestartResult) string { return filepath.Dir(res.Archive) },
		},
		"successor": {
			under:  func(_ *restartFixture, a Archiver) string { return a.Store.HostedProjectDir(restartCwd) },
			placed: func(res RestartResult) string { return res.Successor },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, "")
			a := f.e.archiver(t, fakeLeases{}, nil, false)
			a.Mover.FS = syncFailBelowFS{Under: tc.under(f, a)}

			res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			var placed PlacedError
			require.ErrorAs(t, err, &placed, "a committed rename is reported as placed")
			assert.ErrorIs(t, err, syscall.EIO)
			assert.FileExists(t, res.Archive, "the placed archive is reported")
			assert.Equal(t, tc.placed(res), placed.Path)
			if name == "successor" {
				assert.FileExists(t, res.Successor, "the placed successor is reported")
			} else {
				assert.Empty(t, res.Successor)
				assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "no seed after an undurable archive")
			}
			f.assertOriginalIntact(t)
		})
	}
}

func TestRestartRefusesASymlinkedArchiveDestination(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	require.NoError(t, os.MkdirAll(filepath.Join(f.e.Backup, restartsDirName), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(f.e.Sessions, "p"), filepath.Join(f.e.Backup, restartsDirName, "p")))

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	var bad DirPathError
	require.ErrorAs(t, err, &bad)
	assert.Nil(t, f.hostedJournals(t, a))
	f.assertOriginalIntact(t)
}

func TestRestartFinalCheckBeforeTheArchiveRenameVetoes(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]func(f *restartFixture, held map[SessionID]bool){
		"late lease": func(_ *restartFixture, held map[SessionID]bool) { held["X"] = true },
		"late member": func(f *restartFixture, _ map[SessionID]bool) {
			f.e.write(t, "p/x/Late.jsonl", header("L"), old)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, "")
			held := map[SessionID]bool{}
			calls := 0
			a := f.e.archiver(t, fakeLeases{Held: held, OnQuery: func() {
				if calls++; calls == 2 {
					late(f, held)
				}
			}}, nil, false)

			_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			var re RestartError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, restartStepGuard, re.Step)
			assert.Equal(t, 2, calls, "vetoed by the check right before the rename")
			units, _ := filepath.Glob(filepath.Join(f.e.Backup, restartsDirName, "p", "x@*"))
			assert.Empty(t, units, "no archive unit published")
			assert.Nil(t, f.hostedJournals(t, a))
		})
	}
}

func TestRestartReuseKeepsTheSyncBarrier(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
	require.Error(t, err)
	a.Mover.FS = syncFailBelowFS{Under: filepath.Join(f.e.Backup, restartsDirName)}

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	var placed PlacedError
	require.ErrorAs(t, err, &placed, "an undurable reused archive is reported as placed")
	assert.FileExists(t, res.Archive)
	assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "no seed before the archive is durable")
	assert.Nil(t, f.hostedJournals(t, a))

	a.Mover.FS = osFileSystem{}
	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))
	require.NoError(t, err)
	assert.Equal(t, []string{".", restartSuccessorName}, f.hostedJournals(t, a), "exactly one successor")
	f.assertOriginalIntact(t)
}

func TestRestartReuseFinalCheckVetoes(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]func(f *restartFixture, held map[SessionID]bool){
		"late lease": func(_ *restartFixture, held map[SessionID]bool) { held["X"] = true },
		"late member": func(f *restartFixture, _ map[SessionID]bool) {
			f.e.write(t, "p/x/Late.jsonl", header("L"), old)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, "")
			held := map[SessionID]bool{}
			calls := 0
			a := f.e.archiver(t, fakeLeases{Held: held, OnQuery: func() {
				if calls++; calls == 4 {
					late(f, held)
				}
			}}, nil, false)
			_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
			require.Error(t, err)
			require.Equal(t, 2, calls)

			_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			var re RestartError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, restartStepGuard, re.Step)
			assert.Equal(t, 4, calls, "the reuse is vetoed by its own final check")
			assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "stock never ran")
			assert.Nil(t, f.hostedJournals(t, a))
		})
	}
}

func TestRestartRefusesUnverifiableBlobSources(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, f *restartFixture, h string){
		"corrupt blob store copy": func(t *testing.T, f *restartFixture, h string) {
			for _, n := range []string{h, h + ".png"} {
				p := filepath.Join(f.e.Blobs, n)
				require.NoError(t, os.Remove(p))
				require.NoError(t, os.WriteFile(p, []byte("corrupt"), 0o600))
			}
		},
		"symlinked backup name": func(t *testing.T, f *restartFixture, h string) {
			outside := filepath.Join(t.TempDir(), "same-bytes")
			require.NoError(t, os.WriteFile(outside, []byte("image A"), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Join(f.e.Backup, blobsDirName), 0o700))
			require.NoError(t, os.Symlink(outside, filepath.Join(f.e.Backup, blobsDirName, h)))
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			h := e.storeBlob(t, "image A")
			f := newRestartFixtureIn(t, e, `{"type":"message","content":"blob:sha256:`+h+`"}`+"\n")
			prepare(t, f, h)
			link, _ := os.Readlink(filepath.Join(f.e.Backup, blobsDirName, h))
			a := f.e.archiver(t, fakeLeases{}, nil, false)

			_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			var bad BlobVerifyError
			require.ErrorAs(t, err, &bad)
			assert.Nil(t, f.hostedJournals(t, a))
			if link == "" {
				assert.NoFileExists(t, filepath.Join(f.e.Backup, blobsDirName, h), "no unverified blob is published")
			} else {
				got, err := os.Readlink(filepath.Join(f.e.Backup, blobsDirName, h))
				require.NoError(t, err)
				assert.Equal(t, link, got, "the existing name is left as it was")
			}
		})
	}
}

func TestRestartCreatesNothingBelowASymlinkedAncestor(t *testing.T) {
	t.Parallel()
	cases := map[string]func(f *restartFixture, a Archiver) string{
		"restarts": func(f *restartFixture, _ Archiver) string { return filepath.Join(f.e.Backup, restartsDirName) },
		"hosted":   func(_ *restartFixture, a Archiver) string { return a.Store.Hosted },
		"blobs":    func(f *restartFixture, _ Archiver) string { return filepath.Join(f.e.Backup, blobsDirName) },
	}
	for name, link := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			h := e.storeBlob(t, "image A")
			f := newRestartFixtureIn(t, e, `{"type":"message","content":"blob:sha256:`+h+`"}`+"\n")
			a := f.e.archiver(t, fakeLeases{}, nil, false)
			external := t.TempDir()
			at := link(f, a)
			require.NoError(t, os.MkdirAll(filepath.Dir(at), 0o700))
			require.NoError(t, os.RemoveAll(at))
			require.NoError(t, os.Symlink(external, at))

			_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

			var bad DirPathError
			require.ErrorAs(t, err, &bad)
			assert.Equal(t, []string{"."}, tree(t, external), "nothing is created through the symlink")
			got, err := os.Readlink(at)
			require.NoError(t, err)
			assert.Equal(t, external, got)
			f.assertOriginalIntact(t)
		})
	}
}

func TestRestartAcceptsStockTitleSlotFirst(t *testing.T) {
	t.Parallel()
	const slot = `{type:"title",v:1,title:"t",updatedAt:"2026-12-08T00:00:00Z",pad:"  ",source:"auto"}`
	const hdr = `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`
	const seed = `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:$s,display:true}`
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, slot, hdr+"\n"+seed, 0)))

	require.NoError(t, err, "a valid stock title slot may precede the header")
	assert.Equal(t, SessionID("01b00000-0000-7000-8000-000000000001"), res.NewID)
}

func TestRestartVersionKeyIncludesCtime(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	_, err := a.Restart(f.e.ctx(), f.request(stockScript(t, "exit 1\n")))
	require.Error(t, err)
	first := f.restartsTree(t)
	worker := filepath.Join(f.e.Sessions, "p", "x", "Worker.jsonl")
	b, err := os.ReadFile(worker)
	require.NoError(t, err)
	same := []byte(strings.Repeat("z", len(b)-1) + "\n")
	require.NoError(t, os.WriteFile(worker, same, 0o640))
	require.NoError(t, os.Chtimes(worker, old, old))
	f.before = f.snapshot(t)

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.NoError(t, err, "a same-size rewrite with a restored mtime is a new version, not a mismatching reuse")
	got, err := os.ReadFile(filepath.Join(filepath.Dir(res.Archive), "x", "Worker.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, same, got)
	assert.Len(t, f.restartsTree(t), len(first)+5, "a second complete unit")
}

func TestRestartRetriesACorrectedBlobSourceAndNeedsTheBareName(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := e.storeBlob(t, "image A")
	f := newRestartFixtureIn(t, e, `{"type":"message","content":"blob:sha256:`+h+`"}`+"\n")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	bare := filepath.Join(f.e.Blobs, h)
	require.NoError(t, os.Rename(bare, bare+".moved"))

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	var bad BlobVerifyError
	require.ErrorAs(t, err, &bad, "a typed alias alone does not stand for the bare blob stock reads")
	assert.NoFileExists(t, filepath.Join(f.e.Backup, blobsDirName, h+".png"))

	require.NoError(t, os.Remove(bare+".moved"))
	require.NoError(t, os.WriteFile(bare, []byte("corrupt"), 0o600))
	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))
	require.ErrorAs(t, err, &bad)
	assert.Equal(t, map[string][]byte{}, treeContents(t, filepath.Join(f.e.Backup, blobsDirName)), "no name is created from a wrong source")

	require.NoError(t, os.Remove(bare))
	require.NoError(t, os.WriteFile(bare, []byte("image A"), 0o600))
	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))
	require.NoError(t, err, "a corrected source is not poisoned by the earlier refusals")
	got, err := os.ReadFile(filepath.Join(f.e.Backup, blobsDirName, h))
	require.NoError(t, err)
	assert.Equal(t, "image A", string(got))
}

// numericParentHeader is a valid session header whose optional parentSession is not a string.
const numericParentHeader = titleSlot + "\n" + `{"type":"session","version":3,"id":"X","cwd":"/x","parentSession":123}` + "\n"

func TestRestartAcceptsANonStringParentSession(t *testing.T) {
	t.Parallel()
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		f := newRestartFixture(t, "")
		f.e.write(t, "p/x.jsonl", numericParentHeader, old)
		f.before = f.snapshot(t)
		a := f.e.archiver(t, fakeLeases{}, nil, false)

		_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

		require.NoError(t, err)
	})
}

func TestRestartSkipsProvenOrdinaryHostedRecords(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	project := a.Store.HostedProjectDir(restartCwd)
	require.NoError(t, os.MkdirAll(project, 0o700))
	big := `{"type":"custom","data":"` + strings.Repeat("y", 1<<20+10) + `"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "notes.jsonl"), []byte(big), 0o600))

	res, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.NoError(t, err, "an unrelated large record is not a successor and not uncertainty")
	assert.FileExists(t, res.Successor)
}

func TestRestartRefusesWhenAHostedJournalCannotBeRead(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	project := a.Store.HostedProjectDir(restartCwd)
	require.NoError(t, os.MkdirAll(project, 0o700))
	locked := filepath.Join(project, "locked.jsonl")
	require.NoError(t, os.WriteFile(locked, []byte(header("L")), 0o000))

	_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

	require.ErrorIs(t, err, fs.ErrPermission, "an unreadable journal could be the successor: never assumed absent")
	assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "no seed")
	assert.Equal(t, []string{".", "locked.jsonl"}, f.hostedJournals(t, a), "no successor")
}

// numericCwdHeader is a session header whose cwd is not a string: a decode failure, not a wrong entry type.
const numericCwdHeader = titleSlot + "\n" + `{"type":"session","id":"01b00000-0000-7000-8000-000000000009","cwd":123}` + "\n"

func TestRestartKeepsTheHeaderDecodeCause(t *testing.T) {
	t.Parallel()
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		f := newRestartFixture(t, "")
		f.e.write(t, "p/x.jsonl", numericCwdHeader, old)
		a := f.e.archiver(t, fakeLeases{}, nil, false)

		_, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))

		var typeErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &typeErr, "the decode cause is kept")
		assert.Equal(t, "cwd", typeErr.Field)
	})
}

// journalIn mirrors omp-hosted's acceptance of a --resume journal: canonical, regular, inside the hosted dir.
func journalIn(t *testing.T, path string, dir string) bool {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	rel, err := filepath.Rel(dir, path)
	return err == nil && resolved == path && info.Mode().IsRegular() && filepath.Dir(rel) == "."
}

// restartCwd is the fixture project dir, the header cwd of every fixture journal.
const restartCwd = "/x"

func TestRestartRefusesACwdOtherThanTheHeaderCwd(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	req := f.request(seedingStock(t, f.rec, "", "", 0))
	req.Cwd = "/elsewhere"

	_, err := a.Restart(f.e.ctx(), req)

	var re RestartError
	require.ErrorAs(t, err, &re, "a project dir that is not the session's is refused")
	assert.Equal(t, restartStepGuard, re.Step)
	assert.Nil(t, f.restartsTree(t), "no archive")
	assert.Nil(t, tree(t, a.Store.HostedProjectDir(req.Cwd)), "no successor")
	assert.NoFileExists(t, filepath.Join(f.rec, "calls"), "stock never ran")
	f.assertOriginalIntact(t)
}
