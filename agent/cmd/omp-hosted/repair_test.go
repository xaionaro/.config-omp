package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"omp.local/stockbuild"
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
	t.Cleanup(func() { _ = r.s.gen.Retire(context.Background()) })
	argsFile := filepath.Join(r.dir, "args")
	archive := filepath.Join(r.dir, "archive")
	require.NoError(t, os.WriteFile(archive, []byte("#!/bin/sh\necho \"$@\" > "+argsFile+"\nexit 1\n"), 0o700))
	r.m.Host.Archive = archive
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	info, err := os.Stat(r.journal)
	require.NoError(t, err)
	id := identityOf(info)

	outcome, _, err := r.m.place(context.Background(), r.journal)

	assert.Equal(t, PlaceFailed, outcome)
	assert.Error(t, err)
	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	want := "-expect " + strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10) + ":" +
		strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	assert.Contains(t, string(args), want, "placement names the exact stopped version")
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
	_, err := r.m.restore(ctx, r.s, nil, SealNormal, ControlMessage{Draft: "half"}, "")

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
	assert.Equal(t, ResolvedRestart, got.Kind)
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
			require.NoError(t, os.WriteFile(stock, []byte("#!/bin/sh\necho \"$@\" > "+argsFile+"\necho '"+tc.reply+"'\n"), 0o700))
			m := Maintainer{Host: Host{Stock: bindStock(t, stock), Runtime: []string{"--model=m", "--config=/op.yml"}}}

			assert.Equal(t, tc.reason, m.goalRouteBlocked(context.Background()))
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
	require.NoError(t, os.WriteFile(stock, []byte("#!/bin/sh\necho '{\"key\":\"extensionHandlers.modeControl\",\"value\":false}'\n"), 0o700))
	r.m.Host.Stock = bindStock(t, stock)
	require.NoError(t, os.Truncate(r.journal, ceilingSize))
	ctx := context.Background()
	r.m.evaluate(ctx, r.s)
	jobs := 0
	for _, busy := range []bool{false, true} {
		status := ControlMessage{Op: OpStatus, Generation: 1, SessionFile: r.journal, SessionID: "S", Goal: "active",
			GoalID: "G", Idle: !busy, Jobs: &jobs}
		require.NoError(t, r.m.decide(ctx, r.s, nil, status))
	}

	r.assertUntouched(t)
	assert.Zero(t, r.count(OpFence), "the goal is never paused against the operator's setting")
	require.NotNil(t, r.s.record)
	assert.Equal(t, unmetReasonModeControlDisabled, r.s.record.Reason, "the unmet bound names the reason")
	require.NoError(t, r.s.gen.Retire(ctx))
}

func TestStockUpdateDefersTheCutAndBlocksTheSuccessor(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	stock := r.m.Host.Stock.Path
	require.NoError(t, os.WriteFile(stock+".new", []byte("#!/bin/sh\nexec sleep 300\n# new build\n"), 0o700))
	require.NoError(t, os.Rename(stock+".new", stock))

	require.NoError(t, r.decide(t, false, maintenanceSize+1))

	r.assertUntouched(t)
	require.NotNil(t, r.s.record)
	assert.Contains(t, r.s.record.Reason, unmetReasonStockChanged, "the cut waits for a restart on the new build")

	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
	<-r.s.gen.Exited()
	r.m.Term.Seal()
	_, err := r.m.restore(context.Background(), r.s, nil, SealNormal, ControlMessage{}, "")
	require.ErrorAs(t, err, &stockbuild.ChangedError{}, "no successor runs a different build")
	assert.Nil(t, r.m.Term.target.Load(), "and nothing gets ingress")
}
