package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conflictBody is a settled archiver's conflict for exactly the requested journal, session and stopped version,
// reporting no backup: what a descriptor another process holds on the journal makes `place` answer.
const conflictBody = `echo "{\"outcome\":\"conflict\",\"path\":\"$p\",\"session\":\"$s\",\"checked\":\"$e\",` +
	`\"reason\":\"live: open by another process\"}"; exit 4`

// abandonAfterCut runs one settled cut on the rig with the archiver body and then Run's failure route, returning
// the terminal text, the handoff error and abandon's error.
func abandonAfterCut(
	t *testing.T,
	r *cutRig,
	body string,
) (string, error, error) {
	t.Helper()
	archiveWith(t, r, body)
	cutErr := r.decide(t, false, maintenanceSize+1)
	require.Error(t, cutErr)
	_, abandonErr := r.m.abandon(context.Background(), r.s, cutErr)
	return termText(t, r), cutErr, abandonErr
}

func TestF2AHeldJournalIsAConflictOnly(t *testing.T) {
	t.Parallel()
	t.Run("F2 held FD conflict", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second
		holder, err := os.Open(r.journal)
		require.NoError(t, err)
		t.Cleanup(func() { _ = holder.Close() })
		g := r.s.gen

		text, _, abandonErr := abandonAfterCut(t, r, conflictBody)
		after := stoppedOf(t, r.journal)

		assert.True(t, r.s.gen == nil || r.s.gen == g, "no successor starts")
		assert.NotErrorIs(t, abandonErr, os.ErrClosed, "the released predecessor is not cleaned up twice")
		assert.NotContains(t, abandonErr.Error(), "already closed", "no false cleanup error")
		assert.ErrorAs(t, abandonErr, &PlaceConflictError{}, "the original handoff error is kept")
		assert.NotContains(t, text, "backed up at", "no backup clause without a reported backup")
		assert.NotContains(t, text, "restore it from the backup")
		assert.NotContains(t, text, "replaced at the path", "no publication was reported")
		assert.Contains(t, text, "Release whatever still holds the journal", "the operator is told to release the holder")
		assert.Equal(t, int64(maintenanceSize+1), after.Size, "the journal is unchanged")
		require.NotNil(t, r.s.record, "the episode is recorded")
		got := readUnmet(t, r.s.record.Path(r.m.UnmetDir))
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Equal(t, "conflict", got.Archive, "the actual outcome is reported")
		assert.Empty(t, got.Location, "no backup is invented")
		assert.Equal(t, ContinuationNone, got.Continuation, "no continuation claim")

		require.NoError(t, holder.Close())
		r.m.Host.Archive = unchangedArchive(t, t.TempDir())
		outcome, report, err := r.m.place(context.Background(), r.journal, after, "S", bindStock(t, r.m.Host.Stock))
		require.NoError(t, err)
		_, proven := placementReceipt(outcome, report, r.journal, "S", after)
		assert.True(t, proven, "after the holder releases, a fresh guarded placement succeeds")
	})
	t.Run("F2 a conflict for another version stays failed", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second

		_, _, _ = abandonAfterCut(t, r, `e=1:2:3:4; `+conflictBody)

		require.NotNil(t, r.s.record)
		assert.Equal(t, "failed", readUnmet(t, r.s.record.Path(r.m.UnmetDir)).Archive)
	})
	t.Run("F2 unproven error has no empty backup clause", func(t *testing.T) {
		t.Parallel()
		msg := PlaceUnprovenError{Journal: "/h/p/x.jsonl", Cause: "no report"}.Error()
		assert.NotContains(t, msg, "original at")
		assert.Contains(t, PlaceUnprovenError{Journal: "/h/p/x.jsonl", Backup: "/b/x", Cause: "c"}.Error(), "/b/x")
	})
	t.Run("F2 a reported backup still shows", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 5 * time.Second

		text, _, abandonErr := abandonAfterCut(t, r,
			`echo "`+receiptHead+`,\"outcome\":\"failed\",\"published\":true}"; exit 1`)

		assert.NotErrorIs(t, abandonErr, os.ErrClosed)
		assert.Contains(t, text, r.journal+".bak", "the reported backup is named")
		assert.Contains(t, text, "replaced at the path", "the reported publication is named")
		assert.Equal(t, filepath.Base(r.journal)+".bak", filepath.Base(readUnmet(t, r.s.record.Path(r.m.UnmetDir)).Location))
		assert.True(t, strings.Contains(text, "restore it from the backup"))
	})
}
