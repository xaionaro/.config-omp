package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/unmetrecord"
)

func TestPlanLaunchPassesThroughBeforeHostedPrerequisites(t *testing.T) {
	t.Parallel()
	noStore := func() (string, string, error) {
		t.Error("a pass-through must not consult the archiver")
		return "", "", errors.New("unreachable")
	}
	for name, args := range map[string][]string{
		"update":     {"update"},
		"print mode": {"-p", "hi"},
		"cwd":        {"--cwd", "/x"},
	} {
		plan := planLaunch(args, true, noEnv, noStore)
		assert.False(t, plan.Hosted, name)
	}

	plan := planLaunch(nil, true, noEnv, func() (string, string, error) { return "", "", errors.New("no store") })
	assert.False(t, plan.Hosted, "an unavailable archiver runs stock omp unhosted")
	assert.NotEmpty(t, plan.Report, "and says so")

	store := t.TempDir()
	inStore := filepath.Join(store, "x.jsonl")
	require.NoError(t, os.WriteFile(inStore, nil, 0o600))
	resolved, err := filepath.EvalSymlinks(store)
	require.NoError(t, err)
	hostedStore := func() (string, string, error) { return "/bin/sa", resolved, nil }
	plan = planLaunch(nil, true, noEnv, hostedStore)
	assert.True(t, plan.Hosted, "a bare interactive start is hosted")
	plan = planLaunch([]string{"--resume", filepath.Join(resolved, "x.jsonl")}, true, noEnv, hostedStore)
	assert.True(t, plan.Hosted, "a canonical journal in the hosted store is reopened hosted")
	plan = planLaunch([]string{"--resume", "/elsewhere/x.jsonl"}, true, noEnv, hostedStore)
	assert.False(t, plan.Hosted, "a journal outside the store passes through")
	assert.NotEmpty(t, plan.Report)
}

func TestPlaceBindsTheStoppedVersion(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
	argsFile := filepath.Join(r.dir, "args")
	archive := filepath.Join(r.dir, "archive")
	writeExecutable(t, archive, "#!/bin/sh\necho \"$@\" > "+argsFile+"\nexit 1\n")
	r.m.Host.Archive = archive
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	info, err := os.Stat(r.journal)
	require.NoError(t, err)
	id := identityOf(info)

	outcome, _, err := r.m.place(context.Background(), r.journal, stoppedOf(t, r.journal), "S", bindStock(t, r.m.Host.Stock))

	assert.Equal(t, PlaceFailed, outcome)
	assert.Error(t, err)
	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	want := "-expect " + strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10) + ":" +
		strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	assert.Contains(t, string(args), want, "placement names the exact stopped version")
	assert.Contains(t, string(args), "-omp-fd 3", "the verifier gets the cut's pinned stock by descriptor")
}

func TestRestoreRetiresASuccessorThatNeverReports(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	first := r.s.gen
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
	<-first.Exited()
	r.m.Term.Seal()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, err := os.Stat(r.journal)
	require.NoError(t, err)
	_, err = r.m.restore(ctx, r.s, nil, SealNormal, r.s.gen.Number, ControlMessage{Draft: "half"}, "", bindStock(t, r.m.Host.Stock),
		unmetrecord.VersionOf(info))

	require.Error(t, err)
	assert.NotSame(t, first, r.s.gen)
	select {
	case <-r.s.gen.Exited():
	default:
		t.Fatal("the unconfirmed successor is retired")
	}
	assert.Nil(t, r.m.Term.target.Load(), "it never receives ingress")
}

func TestOrdinaryExitOverTheBoundIsPlacedAndRecorded(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	require.NoError(t, r.s.gen.Retire(context.Background()))
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	require.Nil(t, r.s.record, "the exit came before any wait was recorded")

	r.m.placeAfterExit(context.Background(), r.s, nil)

	require.NotNil(t, r.s.record, "a failed placement after exit is reported as an unmet bound")
	got := readUnmet(t, r.s.record.Path(r.m.UnmetDir))
	assert.Equal(t, UnmetOutstanding, got.State)
	assert.Empty(t, got.Kind, "an unproven attempt claims no resolution kind")
	assert.True(t, strings.HasSuffix(got.Identity.Journal, "x.jsonl"))
}

func TestGoalRouteFollowsStockModeControl(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reply  string
		reason string
	}{
		"enabled":  {`{"key":"extensionHandlers.modeControl","value":true}`, ""},
		"disabled": {`{"key":"extensionHandlers.modeControl","value":false}`, unmetReasonModeControlDisabled},
		"unknown":  {`not json`, unmetReasonModeControlUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			argsFile := filepath.Join(dir, "args")
			stock := filepath.Join(dir, "omp")
			writeExecutable(t, stock, "#!/bin/sh\necho \"$@\" > "+argsFile+"\necho '"+tc.reply+"'\n")
			m := Maintainer{Host: Host{Runtime: []string{"--model=m", "--config=/op.yml"}}}

			assert.Equal(t, tc.reason, m.goalRouteBlocked(context.Background(), bindStock(t, stock)))
			args, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			assert.Equal(t, "--config=/op.yml config get extensionHandlers.modeControl --json\n", string(args),
				"stock's own effective setting, with the session's overlays, is asked")
		})
	}
}

func TestDisabledModeControlLeavesAnActiveGoalRunning(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	stock := filepath.Join(r.dir, "omp-config")
	writeExecutable(t, stock, "#!/bin/sh\necho '{\"key\":\"extensionHandlers.modeControl\",\"value\":false}'\n")
	r.s.stock = bindStock(t, stock)
	require.NoError(t, os.Truncate(r.journal, ceilingSize))
	ctx := context.Background()
	r.m.evaluate(ctx, r.s)
	jobs := 0
	for _, busy := range []bool{false, true} {
		status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "active",
			GoalID: "G", Idle: !busy, Jobs: &jobs, Conn: r.s.conn, LeafID: "p"}
		require.NoError(t, r.m.decide(ctx, r.s, nil, status))
	}

	r.assertUntouched(t)
	require.NotNil(t, r.s.record)
	assert.Equal(t, unmetReasonModeControlDisabled, r.s.record.Reason, "the unmet bound names the reason")
	require.NoError(t, r.s.gen.Retire(ctx))
}

// installStock renames a new stock script over path, as `omp update` does; the script appends text to ran.
func installStock(
	t *testing.T,
	path string,
	ran string,
	text string,
) {
	t.Helper()
	script := "#!/bin/sh\necho " + text + " >> " + ran + "\nexec sleep 300\n"
	writeExecutable(t, path+".new", script)
	require.NoError(t, os.Rename(path+".new", path))
}

func TestACutKeepsTheStockItSelectedAcrossAnUpdate(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	r.m.Budget = time.Second
	stock, ran := r.m.Host.Stock, filepath.Join(r.dir, "ran")
	installStock(t, stock, ran, "B")
	// The update lands after the cut committed: the archiver, which runs between retirement and the successor,
	// renames build C over the stock path.
	archive := filepath.Join(r.dir, "archive")
	writeExecutable(t, archive, "#!/bin/sh\nprintf '#!/bin/sh\\necho C >> "+ran+"\\nexec sleep 300\\n' > "+stock+".new\n"+
		"chmod 700 "+stock+".new\nmv "+stock+".new "+stock+"\nexec "+unchangedArchive(t, r.dir)+" \"$@\"\n")
	r.m.Host.Archive = archive

	_ = r.decide(t, false, maintenanceSize+1)

	assert.True(t, r.termed(), "the settled cut retired the generation by signal")
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
	var got []byte
	require.Eventually(t, func() bool { got, _ = os.ReadFile(ran); return len(got) > 0 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "B\n", string(got), "the successor runs the build selected before commitment, not the update")
	later, err := r.m.selectStock()
	require.NoError(t, err)
	defer later.Close()
	cmd, err := later.Command(context.Background())
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	require.Eventually(t, func() bool {
		got, err = os.ReadFile(ran)
		return err == nil && len(got) > 2
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "B\nC\n", string(got), "the next cut selects the update")
}

func TestAMissingStockLeavesTheSessionAndRetriesAtTheNextTrigger(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	stock := r.m.Host.Stock
	require.NoError(t, os.Rename(stock, stock+".away"))

	require.NoError(t, r.decide(t, false, maintenanceSize+1))

	r.assertUntouched(t)
	require.NotNil(t, r.s.record)
	assert.Contains(t, r.s.record.Reason, unmetReasonStockSelection, "a retryable selection failure is recorded")
	require.NoError(t, os.Rename(stock+".away", stock))
	require.NoError(t, r.decide(t, false, maintenanceSize+2))
	assert.True(t, r.termed(), "the next trigger selects afresh and cuts")
}

func TestADifferingBuildWithDisabledModeControlKeepsTheGoalRunning(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{goalID: "G"})
	enabled := filepath.Join(r.dir, "enabled")
	writeExecutable(t, enabled, "#!/bin/sh\necho '{\"key\":\"extensionHandlers.modeControl\",\"value\":true}'\n")
	r.s.stock = bindStock(t, enabled)
	writeExecutable(t, r.m.Host.Stock, "#!/bin/sh\necho '{\"key\":\"extensionHandlers.modeControl\",\"value\":false}'\n")
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	ctx := context.Background()
	r.m.evaluate(ctx, r.s)
	jobs := 0
	status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "active",
		GoalID: "G", Idle: true, Jobs: &jobs, Conn: r.s.conn, LeafID: "p"}

	require.NoError(t, r.m.decide(ctx, r.s, nil, status))

	r.assertUntouched(t)
	require.NotNil(t, r.s.record)
	assert.Equal(t, unmetReasonModeControlDisabled, r.s.record.Reason)
	require.NoError(t, r.s.gen.Retire(ctx))
}

func TestAPlacementAttemptsLeftoverIsKilledWithItsLeaf(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
	pidFile := filepath.Join(r.dir, "verifier.pid")
	archive := filepath.Join(r.dir, "archive")
	script := "#!/bin/sh\nsetsid sh -c 'echo $$ > " + pidFile + "; exec sleep 60' >/dev/null 2>&1 </dev/null &\n" +
		"while [ ! -s " + pidFile + " ]; do sleep 0.01; done\nexit 1\n"
	writeExecutable(t, archive, script)
	r.m.Host.Archive = archive
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))

	_, _, err := r.m.place(context.Background(), r.journal, stoppedOf(t, r.journal), "S", bindStock(t, r.m.Host.Stock))

	assert.Error(t, err)
	raw, readErr := os.ReadFile(pidFile)
	require.NoError(t, readErr)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, convErr)
	assert.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 10*time.Millisecond, "the escaped verifier child is gone with the attempt's leaf")
}

func TestAForcedCutRechecksTheJournalAfterStockSelection(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		during  func(r *cutRig)
		retired bool
	}{
		"truncated below the ceiling": {during: func(r *cutRig) { _ = os.Truncate(r.journal, ceilingSize-1) }},
		"replaced at the same path": {during: func(r *cutRig) {
			_ = os.WriteFile(r.journal+".new", nil, 0o600)
			_ = os.Truncate(r.journal+".new", ceilingSize)
			_ = os.Rename(r.journal+".new", r.journal)
		}},
		"unchanged at the ceiling": {during: func(*cutRig) {}, retired: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{busy: true})
			r.m.Budget = time.Second
			stock := r.m.Host.Stock
			r.m.Host.ResolveStock = func() (string, error) {
				tc.during(r)
				return stock, nil
			}
			ctx := context.Background()

			_ = r.decide(t, true, ceilingSize)

			if tc.retired {
				assert.True(t, r.termed(), "an unchanged ceiling journal is cut")
				return
			}
			r.assertUntouched(t)
			require.NoError(t, r.s.gen.Retire(ctx))
		})
	}
}

func TestAPlacementReturnsWhileAnEscapedChildHoldsItsOutput(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
	pidFile := filepath.Join(r.dir, "verifier.pid")
	archive := filepath.Join(r.dir, "archive")
	// The child keeps the archiver's stdout and stderr open: no redirection.
	writeExecutable(t, archive, "#!/bin/sh\nsetsid sh -c 'echo $$ > "+pidFile+"; exec sleep 60' &\n"+
		"while [ ! -s "+pidFile+" ]; do sleep 0.01; done\nexit 1\n")
	r.m.Host.Archive = archive
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	sentinel := exec.Command("sleep", "30")
	require.NoError(t, sentinel.Start())
	defer func() { _ = sentinel.Process.Kill(); _ = sentinel.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, _, err := r.m.place(ctx, r.journal, stoppedOf(t, r.journal), "S", bindStock(t, r.m.Host.Stock))

	assert.Error(t, err)
	raw, readErr := os.ReadFile(pidFile)
	require.NoError(t, readErr)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, convErr)
	assert.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 10*time.Millisecond, "the escaped child is settled with the attempt")
	assert.NoError(t, sentinel.Process.Signal(syscall.Signal(0)), "an unrelated process survives")
}

func TestAPlacementLeafThatCannotBeKilledBlocksTheSuccessor(t *testing.T) {
	t.Parallel()
	leaf := testLeaf(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = leaf.Attach(&syscall.SysProcAttr{})
	require.NoError(t, child.Start())
	defer func() { _ = leaf.Kill(); _ = child.Wait(); _ = leaf.Close() }()
	kill := filepath.Join(leaf.Path, "cgroup.kill")
	require.NoError(t, os.Chmod(kill, 0o400))
	defer func() { _ = os.Chmod(kill, 0o600) }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := settleLeaf(ctx, leaf)

	require.ErrorAs(t, err, &FamilyNotSettledError{}, "a denied kill leaves custody unknown, so no successor runs")
	require.NoError(t, os.Chmod(kill, 0o600))
}

// processGone reports whether pid no longer runs: absent, or a zombie its new parent has not reaped yet.
func processGone(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	end := strings.LastIndexByte(string(stat), ')')
	return end > 0 && strings.HasPrefix(string(stat[end+1:]), " Z")
}

// stoppedOf returns journal's current version, as the stopped target a placement acts on.
func stoppedOf(
	t *testing.T,
	journal string,
) unmetrecord.Version {
	t.Helper()
	info, err := os.Stat(journal)
	require.NoError(t, err)
	return unmetrecord.VersionOf(info)
}

func TestASubstitutedStoppedJournalIsNeitherPlacedNorRestored(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{swapOnTerm: true})
	r.m.Budget = time.Second
	calls := filepath.Join(r.dir, "archive.calls")
	archive := filepath.Join(r.dir, "archive")
	writeExecutable(t, archive, "#!/bin/sh\necho called >> "+calls+"\nexit 1\n")
	r.m.Host.Archive = archive

	err := r.decide(t, false, maintenanceSize+1)

	require.ErrorAs(t, err, &StoppedTargetError{}, "the substitution is reported")
	assert.True(t, r.termed())
	assert.NoFileExists(t, calls, "nothing is backed up or compacted")
	assert.Nil(t, r.s.gen, "no successor opens the substituted file: the predecessor is detached and nothing replaced it")
}

func TestAnUnprovenPlacementIsNotRestarted(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"published, durability unconfirmed":                  `echo '{"outcome":"failed","published":true,"backup":"/b/x.jsonl"}'; exit 1`,
		"no report at all":                                   `exit 1`,
		"this journal, not affirmed unchanged":               archiveArgs + `echo "{\"outcome\":\"failed\",\"path\":\"$p\",\"session\":\"$s\"}"; exit 1`,
		"a receipt for another journal":                      `echo '{"outcome":"failed","unchanged":true,"path":"/x","session":"S"}'; exit 1`,
		"placed, but not the size and mtime the journal has": archiveArgs + `echo "{\"outcome\":\"placed\",\"published\":true,\"path\":\"$p\",\"session\":\"$s\",\"result\":\"$(stat -c %d:%i $p):1:1\"}"`,
		"a success body with a failing exit":                 archiveArgs + `echo "{\"outcome\":\"placed\",\"published\":true,\"path\":\"$p\",\"session\":\"$s\",\"result\":\"$(stat -c %d:%i:%s:%Y000000000 $p)\"}"; exit 1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			r.m.Budget = time.Second
			archive := filepath.Join(r.dir, "archive")
			writeExecutable(t, archive, "#!/bin/sh\n"+script+"\n")
			r.m.Host.Archive = archive

			err := r.decide(t, false, maintenanceSize+1)

			require.ErrorAs(t, err, &PlaceUnprovenError{}, "manual recovery is named")
			assert.Nil(t, r.s.gen, "no successor starts on an unproven journal: the predecessor is detached and nothing replaced it")
		})
	}
}
