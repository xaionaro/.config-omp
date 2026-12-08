package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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
	e := newEnv(t)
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

// snapshot returns every regular file of the stock project dir with its bytes.
func (f *restartFixture) snapshot(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	project := filepath.Join(f.e.Sessions, "p")
	for _, rel := range tree(t, project) {
		path := filepath.Join(project, rel)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(path)
			require.NoError(t, err)
			out[rel] = b
		}
	}
	return out
}

// request returns the restart of the fixture's main transcript with stock.
func (f *restartFixture) request(stock string) RestartRequest {
	return RestartRequest{Path: f.main, Cwd: adoptCwd, HandoffFile: f.handoff, Stock: stock}
}

// assertOriginalIntact checks the stopped group is byte-for-byte what it was.
func (f *restartFixture) assertOriginalIntact(t *testing.T) {
	t.Helper()
	assert.Equal(t, f.before, f.snapshot(t), "the stopped stock group is untouched")
}

// hostedJournals lists the hosted project dir's entries.
func (f *restartFixture) hostedJournals(t *testing.T, a Archiver) []string {
	t.Helper()
	return tree(t, a.Store.HostedProjectDir(adoptCwd))
}

// restartsTree lists the restart archive namespace.
func (f *restartFixture) restartsTree(t *testing.T) []string {
	t.Helper()
	return tree(t, filepath.Join(f.e.Backup, restartsDirName))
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
	for rel, want := range f.before {
		got, err := os.ReadFile(filepath.Join(unit, rel))
		require.NoError(t, err)
		assert.Equal(t, want, got, "archived %s byte-identical", rel)
	}
	ai, err := os.Stat(res.Archive)
	require.NoError(t, err)
	oi, err := os.Stat(f.main)
	require.NoError(t, err)
	assert.False(t, os.SameFile(ai, oi), "an independent copy")
	assert.NoDirExists(t, filepath.Join(f.e.Backup, sessionsDirName), "nothing written to the sessions mirror")

	project := a.Store.HostedProjectDir(adoptCwd)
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

func TestRestartRefusesPriorArchiveOfTheSameVersion(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	first, err := a.Restart(f.e.ctx(), f.request(seedingStock(t, f.rec, "", "", 0)))
	require.NoError(t, err)
	archived := f.restartsTree(t)
	firstBytes, err := os.ReadFile(first.Archive)
	require.NoError(t, err)
	require.NoError(t, os.Remove(first.Successor))

	_, err = a.Restart(f.e.ctx(), f.request(seedingStock(t, t.TempDir(), "", "", 0)))

	require.ErrorAs(t, err, &RestartError{})
	assert.Equal(t, archived, f.restartsTree(t), "no second unit, no merge, no suffixed copy")
	again, err := os.ReadFile(first.Archive)
	require.NoError(t, err)
	assert.Equal(t, firstBytes, again)
	assert.Equal(t, []string{"."}, f.hostedJournals(t, a), "no successor published")
	f.assertOriginalIntact(t)
}

func TestRestartRejectsUnverifiedSeed(t *testing.T) {
	t.Parallel()
	const goodHeader = `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`
	const seed = `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:$s,display:true}`
	cases := map[string]struct {
		header string
		lines  string
		exit   int
		body   string
	}{
		"stock exit 1 without a journal": {body: "exit 1\n"},
		"malformed":                      {header: goodHeader, lines: seed + "\n" + `"not an entry"`},
		"same id as the old session":     {header: `{type:"session",version:3,id:"X",cwd:$cwd,parentSession:$p,forkTrigger:"linked"}`},
		"other parent":                   {header: `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:"/other.jsonl",forkTrigger:"linked"}`},
		"not linked":                     {header: `{type:"session",version:3,id:"01b00000-0000-7000-8000-000000000001",cwd:$cwd,parentSession:$p}`},
		"two seeds":                      {header: goodHeader, lines: seed + "\n" + seed},
		"altered seed":                   {header: goodHeader, lines: `{type:"custom_message",customType:"` + restartSeedType + `",id:"s1",content:($s+"x"),display:true}`},
		"oversize": {header: goodHeader, lines: seed + "\n" +
			`{type:"custom",customType:"pad",data:("y"*` + strconv.Itoa(restartJournalLimit) + `)}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestartFixture(t, "")
			a := f.e.archiver(t, fakeLeases{}, nil, false)
			stock := seedingStock(t, f.rec, tc.header, tc.lines, tc.exit)
			if tc.body != "" {
				stock = stockScript(t, tc.body)
			}

			_, err := a.Restart(f.e.ctx(), f.request(stock))

			var re RestartError
			require.ErrorAs(t, err, &re)
			assert.Equal(t, restartStepSeed, re.Step)
			assert.Nil(t, f.hostedJournals(t, a), "no successor published")
			assert.NotNil(t, f.restartsTree(t), "the verified archive stays")
			f.assertOriginalIntact(t)
		})
	}
}

func TestRestartNeverReplacesAnExistingHostedJournal(t *testing.T) {
	t.Parallel()
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)
	occupied := filepath.Join(a.Store.HostedProjectDir(adoptCwd), restartSuccessorName)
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

func TestRestartWithRealStockMakesNoProviderRequest(t *testing.T) {
	stock := filepath.Join(os.Getenv("HOME"), ".local", "bin", "omp")
	if _, err := os.Stat(stock); err != nil {
		t.Skip("stock omp is not installed at " + stock)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "k")
	t.Setenv("OPENAI_BASE_URL", srv.URL+"/v1")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "k")
	f := newRestartFixture(t, "")
	a := f.e.archiver(t, fakeLeases{}, nil, false)

	res, err := a.Restart(f.e.ctx(), f.request(stock))

	require.NoError(t, err)
	assert.Zero(t, requests.Load(), "the seed helper reaches no provider")
	assert.NotEqual(t, SessionID("X"), res.NewID)
	assert.Equal(t, restartHandoff, journalLines(t, res.Successor)[2]["content"], "the stock-written seed")
	f.assertOriginalIntact(t)
}
