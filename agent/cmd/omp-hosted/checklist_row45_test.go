package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/unmetrecord"
)

// Fake archiver bodies for the receipt checks; each runs after archiveArgs, with $p, $s and $e set.
const (
	// placedBody places a 10-byte journal at the same inode with a known mtime and prints its full receipt.
	placedBody = `truncate -s 10 "$p"; touch -d @1700000000 "$p"; r="$(stat -c %d:%i:%s "$p"):1700000000000000000"` + "\n"
	// receiptHead is the common start of a receipt naming this journal, session and checked version.
	receiptHead = `{\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",\"backup\":\"$p.bak\"`
)

// archiveWith installs a fake archiver running body after archiveArgs.
func archiveWith(
	t *testing.T,
	r *cutRig,
	body string,
) {
	t.Helper()
	path := filepath.Join(r.dir, "archive-row45")
	writeExecutable(t, path, "#!/bin/sh\n"+archiveArgs+body+"\n")
	r.m.Host.Archive = path
}

// echoReceipt is a body printing receiptHead plus rest, then exiting with code.
func echoReceipt(
	rest string,
	code string,
) string {
	return `echo "` + receiptHead + rest + `}"; exit ` + code
}

// termText is everything the rig's terminal showed so far.
func termText(
	t *testing.T,
	r *cutRig,
) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, "term.out"))
	require.NoError(t, err)
	return string(data)
}

// retireCurrent retires whichever generation the rig ends with.
func retireCurrent(
	t *testing.T,
	r *cutRig,
) {
	t.Helper()
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
}

func TestRow4ReceiptGatesTheSuccessor(t *testing.T) {
	t.Parallel()
	placed := placedBody + echoReceipt(`,\"outcome\":\"placed\",\"published\":true,\"size\":10,\"result\":\"$r\"`, "0")
	guarded := func(refusal string) string {
		return echoReceipt(`,\"outcome\":\"not_compactable\",\"unchanged\":true,\"refusal\":\"`+refusal+`\"`, "3")
	}
	for name, tc := range map[string]struct {
		body    string
		starts  bool
		archive string
	}{
		"A-28 zero exit with a failed body":         {body: echoReceipt(`,\"outcome\":\"failed\",\"unchanged\":true`, "0"), archive: "failed"},
		"A-28 C-43 placed with a wrong checked":     {body: placedBody + `e=1:2:3:4; ` + strings.TrimPrefix(placed, placedBody), archive: "failed"},
		"A-28 C-43 placed with a wrong result":      {body: placedBody + `r=1:2:3:4; ` + strings.TrimPrefix(placed, placedBody), archive: "failed"},
		"A-28 C-30 positive placed starts once":     {body: placed, starts: true},
		"C-29 failed and unchanged starts no stock": {body: echoReceipt(`,\"outcome\":\"failed\",\"unchanged\":true`, "1"), archive: "failed"},
		"C-29 C-31 guarded original starts once":    {body: guarded("irreducible"), starts: true},
		"C-30 placed and unchanged at once":         {body: placedBody + echoReceipt(`,\"outcome\":\"placed\",\"published\":true,\"unchanged\":true,\"size\":10,\"result\":\"$r\"`, "0"), archive: "failed"},
		"C-31 guarded without a backup":             {body: `echo "{\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",\"outcome\":\"not_compactable\",\"unchanged\":true}"; exit 3`, archive: "failed"},
		"C-31 guarded with a contradicting result":  {body: echoReceipt(`,\"outcome\":\"not_compactable\",\"unchanged\":true,\"result\":\"1:2:3:4\"`, "3"), archive: "failed"},
		"C-33 rejected refusal starts once":         {body: guarded("rejected"), starts: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			r.m.Budget = 5 * time.Second
			archiveWith(t, r, tc.body)
			g := r.s.gen
			// An outstanding non-goal episode of this exact generation, journal and session (C-43).
			id := JournalIdentity{Generation: 1, Journal: r.journal, SessionID: "S"}
			rec, err := EnterUnmetBound(r.m.UnmetDir, id, time.Now().UTC(), maintenanceSize+1, waitReason(id))
			require.NoError(t, err)
			r.s.record = rec
			retireCurrent(t, r)

			err = r.decide(t, false, maintenanceSize+1)

			got := readUnmet(t, rec.Path(r.m.UnmetDir))
			if tc.starts {
				require.NoError(t, err)
				assert.NotSame(t, g, r.s.gen, "a proven receipt starts the successor")
				assert.Equal(t, GenerationNumber(2), r.s.gen.Number, "exactly once")
				return
			}
			require.ErrorAs(t, err, &PlaceUnprovenError{}, "manual recovery is named")
			assert.Nil(t, r.s.gen, "no successor starts on an unproven receipt: the predecessor is detached and nothing replaced it")
			assert.Equal(t, UnmetOutstanding, got.State, "an unproven placement never resolves the episode")
			assert.Empty(t, got.Kind)
			assert.Equal(t, tc.archive, got.Archive, "an unproven placement is never recorded as placed")
			if strings.Contains(tc.body, "backup") {
				assert.Equal(t, r.journal+".bak", got.Location, "the observed backup stays visible")
				return
			}
			assert.Empty(t, got.Location, "no backup is invented")
		})
	}
}

func TestRow4RefusalKindsAreTyped(t *testing.T) {
	t.Parallel()
	_, irreducible, err := ParsePlaceResult([]byte(`{"outcome":"not_compactable","refusal":"irreducible"}`), placeExitNotCompactable)
	require.NoError(t, err)
	_, rejected, err := ParsePlaceResult([]byte(`{"outcome":"not_compactable","refusal":"rejected"}`), placeExitNotCompactable)
	require.NoError(t, err)

	t.Run("C-33", func(t *testing.T) {
		assert.Equal(t, RefusalIrreducible, irreducible.Refusal)
		assert.Equal(t, RefusalRejected, rejected.Refusal, "a semantic rejection is not irreducibility")
		_, _, err := ParsePlaceResult([]byte(`{"outcome":"not_compactable","refusal":"bogus"}`), placeExitNotCompactable)
		assert.Error(t, err, "an unknown refusal is no receipt")
	})
}

func TestRow4ConflictNamesManualRecovery(t *testing.T) {
	t.Parallel()
	t.Run("A-32", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		archiveWith(t, r, echoReceipt(`,\"outcome\":\"conflict\",\"reason\":\"live\"`, "4"))
		retireCurrent(t, r)

		err := r.decide(t, false, maintenanceSize+1)

		require.ErrorAs(t, err, &PlaceConflictError{})
		assert.Nil(t, r.s.gen, "no successor after a conflict: the predecessor is detached and nothing replaced it")
		text := termText(t, r)
		assert.Contains(t, text, r.journal+".bak", "the operator is told the known backup")
		assert.Contains(t, text, "--resume "+r.journal, "and how to reopen the original")
	})
}

func TestRow4UnsettledFamilyKeepsObservations(t *testing.T) {
	t.Parallel()
	for name, report := range map[string]string{
		"A-31 B-28 C-34 a complete report": `echo "` + receiptHead + `,\"outcome\":\"placed\",\"published\":true,\"size\":10,\"result\":\"1:2:3:4\"}"`,
		"C-34 control without a report":    `:`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			r.m.Budget = 15 * time.Second
			pidFile := filepath.Join(r.dir, "escaped.pid")
			// The archiver makes its own family unkillable and leaves a child behind: custody cannot be proved.
			archiveWith(t, r, `cg=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup); chmod 400 $cg/cgroup.kill; `+
				`echo $cg > `+pidFile+`.cg; setsid sleep 30 >/dev/null 2>&1 </dev/null & echo $! > `+pidFile+"\n"+report)
			t.Cleanup(func() {
				if cg, err := os.ReadFile(pidFile + ".cg"); err == nil {
					kill := filepath.Join(strings.TrimSpace(string(cg)), "cgroup.kill")
					_ = os.Chmod(kill, 0o600)
					_ = os.WriteFile(kill, []byte("1"), 0o600)
				}
			})
			retireCurrent(t, r)

			err := r.decide(t, false, maintenanceSize+1)

			require.ErrorAs(t, err, &FamilyNotSettledError{})
			assert.Nil(t, r.s.gen, "no successor without custody: the predecessor is detached and nothing replaced it")
			text := termText(t, r)
			rec := r.s.record
			require.NotNil(t, rec, "the unmet bound is recorded")
			got := readUnmet(t, rec.Path(r.m.UnmetDir))
			assert.Equal(t, UnmetOutstanding, got.State)
			assert.NotEqual(t, "placed", got.Archive, "custody failure is never placed authority")
			if report == ":" {
				assert.Empty(t, got.Location, "no backup is invented")
				assert.NotContains(t, text, "backed up at", "no empty backup clause")
				return
			}
			assert.Equal(t, r.journal+".bak", got.Location, "the observed backup is kept")
			assert.Contains(t, text, r.journal+".bak", "and reported")
			assert.Contains(t, text, "replaced", "the observed publication is reported")
		})
	}
}

// restoreSeen is what a restored successor's stream received and whether ingress opened.
type restoreSeen struct {
	ops    []Op
	opened bool
}

// restoreWithHello retires generation 1, runs restore of cut from a guarded anchor with a successor whose start
// script runs onStart, and sends the successor's Hello carrying the file identity at the path after it. It returns
// every op the successor's stream received and restore's error.
func restoreWithHello(
	t *testing.T,
	cut SealDecision,
	onStart func(journal string) string,
) (restoreSeen, error) {
	t.Helper()
	r := newCutRig(t, fakeState{})
	r.appendJournal(`{"type":"mode_change","id":"p","mode":"goal","data":{"goal":{"id":"G","status":"active","tokensUsed":10}}}`)
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
	<-r.s.gen.Exited()
	started := filepath.Join(r.dir, "started")
	stock := filepath.Join(r.dir, "successor")
	writeExecutable(t, stock, "#!/bin/sh\n"+onStart(r.journal)+"\ntouch "+started+"\nexec sleep 300\n")
	anchor := stoppedOf(t, r.journal)
	conn, err := net.Dial("unix", r.m.Control.Path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ops := make(chan []Op, 1)
	go func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(started); err == nil {
				break
			}
		}
		info, err := os.Stat(r.journal)
		hello := ControlMessage{Op: OpHello, Generation: 2, SessionFile: r.journal, SessionID: "S"}
		if err == nil {
			hello.FileID = fileIDOf(info)
		}
		line, _ := json.Marshal(hello)
		_, _ = conn.Write(append(line, '\n'))
		var seen []Op
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			var m ControlMessage
			if json.Unmarshal(scanner.Bytes(), &m) == nil {
				seen = append(seen, m.Op)
			}
		}
		ops <- seen
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err = r.m.restore(ctx, r.s, nil, cut, r.s.gen.Number, ControlMessage{GoalID: "G", LeafID: "p", Draft: "half"}, "",
		bindStock(t, stock), anchor)

	opened := r.m.Term.target.Load() == r.s.gen.PTY
	_ = r.s.gen.Retire(context.Background())
	_ = conn.Close()
	return restoreSeen{ops: <-ops, opened: opened}, err
}

// fileIDOf is info's identity as an extension reports it.
func fileIDOf(info os.FileInfo) string {
	v := unmetrecord.VersionOf(info)
	return strconv.FormatUint(v.Dev, 10) + ":" + strconv.FormatUint(v.Ino, 10)
}

func TestRow4SuccessorIsAnchoredToTheResultInode(t *testing.T) {
	t.Parallel()
	swap := func(r string) string { return `cp ` + r + ` ` + r + `.n; mv ` + r + `.n ` + r }
	t.Run("A-30 B-24 C-32", func(t *testing.T) {
		t.Parallel()
		seen, err := restoreWithHello(t, SealNormal, swap)
		require.Error(t, err, "a substituted inode is an explicit failure")
		assert.False(t, seen.opened, "no ingress on the substituted file")
		assert.NotContains(t, seen.ops, OpDraft, "no draft reaches it")
	})
	t.Run("A-30 C-32 control: successor-owned append", func(t *testing.T) {
		t.Parallel()
		seen, err := restoreWithHello(t, SealNormal, func(journal string) string { return `echo '{}' >> ` + journal })
		require.NoError(t, err)
		assert.True(t, seen.opened, "growth on the anchored inode opens ingress")
	})
	t.Run("B-25", func(t *testing.T) {
		t.Parallel()
		seen, _ := restoreWithHello(t, SealQuiet, swap)
		assert.NotContains(t, seen.ops, OpArm, "no arm on the substituted inode")
	})
	t.Run("B-25 control", func(t *testing.T) {
		t.Parallel()
		seen, _ := restoreWithHello(t, SealQuiet, func(string) string { return ":" })
		assert.Contains(t, seen.ops, OpArm, "the anchored inode can arm")
	})
}

// coldEpisode begins an episode for a journal at v and commits a cold outcome of size on it.
func coldEpisode(
	t *testing.T,
	dir string,
	archive string,
	size int64,
) (*UnmetBound, unmetrecord.Version) {
	t.Helper()
	v := unmetrecord.Version{Dev: 1, Ino: 2, Size: maintenanceSize + 40, ModNs: 3}
	u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G",
		Version: v}, time.Now().UTC(), v.Size, "busy")
	require.NoError(t, err)
	changed, err := unmetrecord.Reconcile(dir, unmetrecord.ColdOutcome{Journal: "/h/p/x.jsonl", SessionID: "S",
		Version: v, Archive: archive, Location: "/b/x", Episode: u.Episode, Size: size}, maintenanceSize)
	require.NoError(t, err)
	require.True(t, changed)
	return u, v
}

// assertCold checks that the cold tuple of the record at u's path is intact.
func assertCold(
	t *testing.T,
	dir string,
	u *UnmetBound,
	archive string,
	size int64,
	state unmetrecord.State,
) unmetrecord.Record {
	t.Helper()
	got := readUnmet(t, u.Path(dir)).Record
	assert.Equal(t, archive, got.Archive, "cold archive survives")
	assert.Equal(t, "/b/x", got.Location, "cold location survives")
	assert.Equal(t, size, got.CurrentSize, "cold result size survives")
	assert.Equal(t, unmetrecord.KindRestart, got.Kind, "cold kind survives")
	assert.Equal(t, state, got.State, "cold state survives")
	return got
}

func TestRow5HostOperationsKeepColdFacts(t *testing.T) {
	t.Parallel()
	big := int64(maintenanceSize + 1)
	t.Run("A-33 B-32 C-37", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, _ := coldEpisode(t, dir, "cold-replaced", big)

		require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceConflict, Size: 7,
			Goal: true, Continuation: ContinuationFailed, Location: "/b/host"}))

		got := assertCold(t, dir, u, "cold-replaced", big, UnmetOutstanding)
		assert.Equal(t, ContinuationFailed, got.Continuation, "only the separately observed continuation changes")
	})
	t.Run("C-37 control without a cold result", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S"},
			time.Now().UTC(), big, "busy")
		require.NoError(t, err)

		require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceFailed, Location: "/b/host"}))

		got := readUnmet(t, u.Path(dir))
		assert.Equal(t, "failed", got.Archive)
		assert.Equal(t, "/b/host", got.Location, "an ordinary host failure is recorded")
	})
	t.Run("A-34 C-39", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, _ := coldEpisode(t, dir, "cold-replaced", big)
		stale := *u
		stale.Episode = unmetrecord.NewEpisode()

		require.NoError(t, u.Retire(dir, "session switched"))

		assertCold(t, dir, u, "cold-replaced", big, UnmetOutstanding)
		require.ErrorAs(t, stale.Retire(dir, "session switched"), &StaleEpisodeError{}, "a stale episode is refused")
	})
	t.Run("C-39 control", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S"},
			time.Now().UTC(), big, "busy")
		require.NoError(t, err)
		require.NoError(t, u.Retire(dir, "session switched"))
		assert.Equal(t, UnmetRetired, readUnmet(t, u.Path(dir)).State, "a watch with no cold result retires")
	})
	t.Run("A-35 C-38", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, _ := coldEpisode(t, dir, "cold-moved", 0)
		for name, mutate := range map[string]func(*UnmetBound){
			"another episode":    func(b *UnmetBound) { b.Episode = unmetrecord.NewEpisode() },
			"another goal":       func(b *UnmetBound) { b.Identity.GoalID = "H" },
			"another generation": func(b *UnmetBound) { b.Identity.Generation = 9 },
		} {
			wrong := *u
			mutate(&wrong)
			assert.Error(t, wrong.Resolve(dir, Resolution{Kind: ResolvedQuiet, Goal: true,
				Continuation: ContinuationAdmitted}), name)
			assert.Equal(t, ContinuationNone, readUnmet(t, u.Path(dir)).Continuation, "%s changes nothing", name)
		}

		require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceFailed, Goal: true,
			Continuation: ContinuationAdmitted}))

		got := assertCold(t, dir, u, "cold-moved", 0, UnmetResolved)
		assert.Equal(t, ContinuationAdmitted, got.Continuation, "the exact new continuation is recorded")
	})
	t.Run("B-33 C-38", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"},
			time.Now().UTC(), big, "busy")
		require.NoError(t, err)
		cached := *u
		require.NoError(t, u.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceNotCompactable, Goal: true,
			Continuation: ContinuationAdmitted}))

		require.NoError(t, cached.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceFailed, Goal: true}))
		assert.Equal(t, ContinuationAdmitted, readUnmet(t, u.Path(dir)).Continuation, "no new evidence erases nothing")

		require.NoError(t, cached.Resolve(dir, Resolution{Kind: ResolvedQuiet, Archive: PlaceFailed, Goal: true,
			Continuation: ContinuationGated}))
		assert.Equal(t, ContinuationGated, readUnmet(t, u.Path(dir)).Continuation, "a genuine new observation records")
	})
}

// guardedBody is a genuine guarded-unchanged refusal receipt.
const guardedBody = `echo "` + receiptHead + `,\"outcome\":\"not_compactable\",\"unchanged\":true,\"refusal\":\"irreducible\"}"; exit 3`

func TestRow5HandoffWritesOnlyItsExactEpisode(t *testing.T) {
	t.Parallel()
	t.Run("B-31 C-40 exact handle tracks the stopped version", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		archiveWith(t, r, guardedBody)
		retireCurrent(t, r)
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(context.Background(), r.s)
		r.m.deferBusy(context.Background(), r.s, ControlMessage{}, "")
		require.NotNil(t, r.s.record)
		v1 := r.s.version
		path := r.s.record.Path(r.m.UnmetDir)

		require.NoError(t, r.decideAfter(t, false, maintenanceSize+1, func() { r.appendJournal("{}") }))

		got := readUnmet(t, path)
		assert.NotEqual(t, v1, got.Identity.Version, "not the earlier live version")
		assert.Equal(t, int64(maintenanceSize+4), got.Identity.Version.Size, "the checked stopped version V2")
	})
	for name, tc := range map[string]struct {
		mutate func(*JournalIdentity)
		body   string
	}{
		"A-36 B-30 another predecessor": {func(id *JournalIdentity) { id.Generation = 7 }, guardedBody},
		"C-40 another predecessor, placed": {func(id *JournalIdentity) { id.Generation = 7 },
			placedBody + `echo "` + receiptHead + `,\"outcome\":\"placed\",\"published\":true,\"size\":10,\"result\":\"$r\"}"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			r.m.Budget = 5 * time.Second
			archiveWith(t, r, tc.body)
			retireCurrent(t, r)
			require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
			id := JournalIdentity{Generation: 1, Journal: r.journal, SessionID: "S", Version: stoppedOf(t, r.journal)}
			tc.mutate(&id)
			stale, err := EnterUnmetBound(r.m.UnmetDir, id, time.Now().UTC(), maintenanceSize+1, "busy")
			require.NoError(t, err)
			before := stale.Record
			r.s.record = stale

			require.NoError(t, r.decideAfter(t, false, maintenanceSize+1, func() { r.appendJournal("{}") }))
			// After the takeover the journal grows and the host observes it.
			r.appendJournal(`{"grown":true}`)
			r.m.evaluate(context.Background(), r.s)

			assert.Equal(t, before.Identity, stale.Identity, "the stale handle is never assigned the stopped version")
			got := readUnmet(t, stale.Path(r.m.UnmetDir))
			if got.Episode == before.Episode {
				assert.Equal(t, before.Identity.Version, got.Identity.Version, "nor is its stored episode")
				assert.Equal(t, before.Archive, got.Archive, "nor attributed the outcome")
			}
		})
	}
}

func TestRow5GoalCutNeverWritesAnotherGoalsEpisode(t *testing.T) {
	t.Parallel()
	t.Run("B-30", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		retireCurrent(t, r)
		id := JournalIdentity{Generation: 1, Journal: r.journal, SessionID: "S", GoalID: "H", Version: stoppedOf(t, r.journal)}
		stale, err := EnterUnmetBound(r.m.UnmetDir, id, time.Now().UTC(), maintenanceSize+1, "busy")
		require.NoError(t, err)
		before := stale.Record
		r.s.record = stale
		id.GoalID = "G"

		r.m.recordOutcome(context.Background(), r.s, id, SealQuiet, Resolution{Archive: PlaceNotCompactable,
			Continuation: ContinuationFailed})

		assert.Equal(t, before, stale.Record, "the other goal's handle is untouched")
		got := readUnmet(t, stale.Path(r.m.UnmetDir)).Record
		assert.NotEqual(t, before.Episode, got.Episode, "the outcome is its own episode, not attributed to the old one")
		assert.Equal(t, GoalID("G"), got.Identity.GoalID)
	})
}

func TestRow5OrdinaryExitRecordsOnlyProvenPlacement(t *testing.T) {
	t.Parallel()
	placed := placedBody + `echo "` + receiptHead + `,\"outcome\":\"placed\",\"published\":true,\"size\":10,\"result\":\"$r\"}"`
	for name, tc := range map[string]struct {
		body     string
		resolved bool
		stale    bool
	}{
		"A-29 B-26 C-44 zero exit with a failed body": {body: `echo "` + receiptHead + `,\"outcome\":\"failed\"}"; exit 0`},
		"B-26 C-44 placed with a wrong checked":       {body: placedBody + `e=1:2:3:4; ` + strings.TrimPrefix(placed, placedBody)},
		"A-29 B-26 C-44 matching placed receipt":      {body: placed, resolved: true},
		"A-37 a stale record at the same path":        {body: placed, resolved: true, stale: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			archiveWith(t, r, tc.body)
			require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
			r.m.evaluate(context.Background(), r.s)
			id := JournalIdentity{Generation: 1, Journal: r.journal, SessionID: "S", Version: r.s.version}
			if tc.stale {
				id.Generation = 7
			}
			rec, err := EnterUnmetBound(r.m.UnmetDir, id, time.Now().UTC(), maintenanceSize+1, "busy")
			require.NoError(t, err)
			before := readUnmet(t, rec.Path(r.m.UnmetDir)).Record
			r.s.record = rec
			g := r.s.gen
			require.NoError(t, g.Retire(context.Background()))

			r.m.placeAfterExit(context.Background(), r.s, nil)

			assert.Same(t, g, r.s.gen, "an ordinary exit never restarts")
			got := readUnmet(t, rec.Path(r.m.UnmetDir)).Record
			switch {
			case tc.stale:
				if got.Episode == before.Episode {
					assert.Equal(t, before, got, "the stale episode is unchanged")
				}
			case tc.resolved:
				assert.Equal(t, UnmetResolved, got.State)
				assert.Equal(t, ResolvedRestart, got.Kind, "a sound receipt resolves the matching record")
			default:
				assert.Equal(t, UnmetOutstanding, got.State, "an unproven raw exit label resolves nothing")
				assert.NotEqual(t, "placed", got.Archive)
				assert.Equal(t, r.journal+".bak", got.Location, "the reported backup is kept")
			}
		})
	}
}

func TestRow5FirstNoticeNamesTheActualReason(t *testing.T) {
	t.Parallel()
	t.Run("A-38 B-29 C-45 stock selection", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		retireCurrent(t, r)
		stock := r.m.Host.Stock
		require.NoError(t, os.Rename(stock, stock+".away"))

		require.NoError(t, r.decide(t, false, maintenanceSize+1))
		require.NoError(t, r.decide(t, false, maintenanceSize+2))

		text := termText(t, r)
		assert.Equal(t, 1, strings.Count(text, unmetReasonStockSelection), "the actual reason is shown once")
		assert.NotContains(t, text, "Waiting for the session to reach a quiet point", "not just the busy wait")
	})
	t.Run("A-38 B-29 disabled mode control", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		retireCurrent(t, r)
		stock := filepath.Join(r.dir, "omp-config")
		writeExecutable(t, stock, "#!/bin/sh\necho '{\"key\":\"extensionHandlers.modeControl\",\"value\":false}'\n")
		r.s.stock = bindStock(t, stock)
		require.NoError(t, os.Truncate(r.journal, ceilingSize))
		r.m.evaluate(context.Background(), r.s)
		jobs := 0
		status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "active",
			GoalID: "G", Idle: true, Jobs: &jobs, Conn: r.s.conn, LeafID: "p"}

		require.NoError(t, r.m.decide(context.Background(), r.s, nil, status))
		require.NoError(t, r.m.decide(context.Background(), r.s, nil, status))

		assert.Equal(t, 1, strings.Count(termText(t, r), unmetReasonModeControlDisabled), "shown once, by its reason")
	})
	t.Run("C-45 busy control", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true})
		retireCurrent(t, r)

		require.NoError(t, r.decide(t, true, maintenanceSize+1))
		require.NoError(t, r.decide(t, true, maintenanceSize+2))

		assert.Equal(t, 1, strings.Count(termText(t, r), unmetBaseWarning), "the genuine busy wait reports busy once")
	})
}

func TestRow5AReasonChangesOnlyOnTheAuthoritativeRecord(t *testing.T) {
	t.Parallel()
	t.Run("A-38 a genuine change", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: "/h/p/x.jsonl", SessionID: "S"},
			time.Now().UTC(), maintenanceSize+1, "busy")
		require.NoError(t, err)

		changed, err := u.SetReason(dir, unmetReasonBridge)

		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, unmetReasonBridge, readUnmet(t, u.Path(dir)).Reason, "the durable reason changed")
	})
	t.Run("A-38 no change on a record resolved meanwhile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		u, _ := coldEpisode(t, dir, "cold-moved", 0)

		changed, err := u.SetReason(dir, unmetReasonBridge)

		require.NoError(t, err)
		assert.False(t, changed, "nothing changed on the authoritative record, so nothing is logged")
		assert.Equal(t, "busy", readUnmet(t, u.Path(dir)).Reason)
	})
}

// overBoundPlaced places nothing smaller: the result is the journal itself, still over the bound, with its full
// version receipted and no separate size claim.
const overBoundPlaced = `touch -d @1700000000 "$p"; r="$(stat -c %d:%i:%s "$p"):1700000000000000000"` + "\n" +
	`echo "` + receiptHead + `,\"outcome\":\"placed\",\"published\":true,\"result\":\"$r\"}"`

func TestRow5AnOverBoundResultNeverResolves(t *testing.T) {
	t.Parallel()
	t.Run("C-43", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		archiveWith(t, r, overBoundPlaced)
		id := JournalIdentity{Generation: 1, Journal: r.journal, SessionID: "S"}
		rec, err := EnterUnmetBound(r.m.UnmetDir, id, time.Now().UTC(), maintenanceSize+1, waitReason(id))
		require.NoError(t, err)
		r.s.record = rec
		retireCurrent(t, r)

		_ = r.decide(t, false, maintenanceSize+1)

		got := readUnmet(t, rec.Path(r.m.UnmetDir))
		assert.Equal(t, UnmetOutstanding, got.State, "an over-bound result resolves nothing")
		assert.Empty(t, got.Kind)
		assert.Equal(t, int64(maintenanceSize+1), got.CurrentSize, "the size is the receipted result's")
	})
	t.Run("C-44", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		archiveWith(t, r, overBoundPlaced)
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(context.Background(), r.s)
		g := r.s.gen
		require.NoError(t, g.Retire(context.Background()))

		r.m.placeAfterExit(context.Background(), r.s, nil)

		assert.Same(t, g, r.s.gen, "an ordinary exit never restarts")
		require.NotNil(t, r.s.record, "the unmet bound is recorded")
		got := readUnmet(t, r.s.record.Path(r.m.UnmetDir))
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Equal(t, int64(maintenanceSize+1), got.CurrentSize, "not a default zero size")
		assert.Equal(t, r.journal+".bak", got.Location)
	})
}
