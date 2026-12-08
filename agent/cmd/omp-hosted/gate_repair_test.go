package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

func TestGatePendingAfterCheckpointReblocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newF1Rig(t, maintenanceSize+1, "refuse")
	stopped := f.refuseA(t)
	successor := f.s.gen
	require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
	f.m.evaluate(ctx, f.s)
	require.NotZero(t, f.s.seq)
	pending := f.next(t)
	require.Equal(t, f.s.seq, pending.Seq)
	require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
	f.m.evaluate(ctx, f.s)
	require.False(t, f.s.wantsSample())
	exact := f.recordOf(t, f.journal)
	f.settled(t, f.m.onMessage(ctx, f.s, nil, pending))
	require.Zero(t, f.s.seq, "the matching reply consumes the pending sequence")
	require.Equal(t, exact.Record, f.recordOf(t, f.journal).Record)
	require.Len(t, f.placementsOf(t, f.journal), 1)
	require.Zero(t, f.signalsTo(t, successor))
}

func TestGateParkedWriteFailure(t *testing.T) {
	t.Parallel()
	for _, shrink := range []bool{false, true} {
		name := "growth"
		if shrink {
			name = "shrink"
		}
		t.Run(name, func(t *testing.T) {
			f, w, stopped, refused := awayFromA(t, maintenanceSize+1, "refuse")
			size := stopped.Size + maintenanceSize
			if shrink {
				size = maintenanceSize
			}
			require.NoError(t, os.Truncate(f.journal, size))
			require.NoError(t, os.Chmod(f.m.UnmetDir, 0o500))
			t.Cleanup(func() { _ = os.Chmod(f.m.UnmetDir, 0o700) })
			f.switchTo(t, w, f.journal, "S")
			require.Equal(t, refused.Record, f.recordOf(t, f.journal).Record)
			require.False(t, f.s.cuttable(), "failed durable reconciliation cannot enable a cut")
			require.Nil(t, f.s.record, "failed durable reconciliation cannot activate the handle")
			successor := f.s.gen
			require.NoError(t, os.Chmod(f.m.UnmetDir, 0o700))
			warnings := f.warnings(t)
			f.m.bridgeUnavailable(context.Background(), f.s, "test disconnect")
			require.Equal(t, refused.Record, f.recordOf(t, f.journal).Record)
			require.Nil(t, f.s.record, "bridge loss must not activate a proposed episode")
			require.Equal(t, warnings, f.warnings(t), "bridge loss must not report a new busy episode")
			f.m.evaluate(context.Background(), f.s)
			got := f.recordOf(t, f.journal)
			if shrink {
				assertRetiredAt(t, refused, got)
			} else {
				info, err := os.Lstat(f.journal)
				require.NoError(t, err)
				require.Equal(t, refused.Episode, got.Episode)
				require.Equal(t, refused.Location, got.Location)
				require.Equal(t, unmetrecord.VersionOf(info), got.Identity.Version)
			}
			require.Zero(t, f.signalsTo(t, successor))
		})
	}
}

func TestGatePendingProvesReplacementAfterOriginalWatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newF1Rig(t, maintenanceSize+1, "refuse")
	writeJournal(t, f.journal, "S", maintenanceSize+1, entryLine("p", ""))
	f.refuseA(t)
	old := f.recordOf(t, f.journal)
	original := filepath.Join(f.dir, "original")
	require.NoError(t, os.Rename(f.journal, original))
	v := f.replaceA(t, maintenanceSize+28)
	replacement := filepath.Join(f.dir, "replacement")
	f.holdSuccessor(t, f.journal)
	f.m.evaluate(ctx, f.s)
	require.NotZero(t, f.s.seq)
	require.NoError(t, os.Rename(f.journal, replacement))
	require.NoError(t, os.Rename(original, f.journal))
	f.m.evaluate(ctx, f.s)
	require.False(t, f.s.wantsSample())
	require.NoError(t, os.Rename(replacement, f.journal))
	f.dispatchPendingBusy(t)
	got := f.recordOf(t, f.journal)
	require.Equal(t, v, got.Identity.Version)
	require.NotEqual(t, old.Episode, got.Episode)
	require.Empty(t, got.Location)
}
