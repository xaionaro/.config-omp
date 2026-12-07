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
)

func TestPlanLaunchPassesThroughBeforeHostedPrerequisites(t *testing.T) {
	t.Parallel()
	cli := stockFixture(t)
	help := func() (StockCLI, error) { return cli, nil }
	noStore := func() (string, string, error) {
		t.Error("a pass-through must not consult the archiver")
		return "", "", errors.New("unreachable")
	}
	for name, args := range map[string][]string{
		"update":     {"update"},
		"print mode": {"-p", "hi"},
	} {
		plan := planLaunch(args, true, help, noStore)
		assert.Equal(t, LaunchPassthrough, plan.Kind, name)
		assert.NoError(t, plan.Unhosted, name)
	}
	plan := planLaunch(nil, true, func() (StockCLI, error) { return StockCLI{}, errors.New("help broke") }, noStore)
	assert.Equal(t, LaunchPassthrough, plan.Kind, "a broken help runs stock omp unhosted")
	assert.Error(t, plan.Unhosted, "and says so")

	plan = planLaunch(nil, true, help, func() (string, string, error) { return "", "", errors.New("no store") })
	assert.Equal(t, LaunchPassthrough, plan.Kind, "an unavailable archiver runs stock omp unhosted")
	assert.Error(t, plan.Unhosted)

	plan = planLaunch(nil, true, help, func() (string, string, error) { return "/bin/sa", "/h/p", nil })
	assert.Equal(t, LaunchHosted, plan.Kind, "a bare interactive start is hosted")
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
