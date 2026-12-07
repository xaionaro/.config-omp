package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

func TestSWRRow2ExitNeverPlacesAForeignJournal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, foreign := range map[string]func(t *testing.T, r *cutRig) string{
		"outside the hosted store": func(t *testing.T, _ *cutRig) string {
			return filepath.Join(t.TempDir(), "other.jsonl")
		},
		"another project under the same hosted root": func(t *testing.T, r *cutRig) string {
			dir := filepath.Join(r.m.Host.SessionDir, "..", "other-project")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			return filepath.Join(dir, "other.jsonl")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			defer func() { _ = r.s.gen.Retire(ctx) }()
			marker := filepath.Join(r.dir, "placed")
			writeExecutable(t, r.m.Host.Archive, "#!/bin/sh\ntouch "+marker+"\nexit 1\n")
			other := foreign(t, r)
			require.NoError(t, os.WriteFile(other, nil, 0o600))
			require.NoError(t, os.Truncate(other, maintenanceSize+1))
			w, err := fsnotify.NewWatcher()
			require.NoError(t, err)
			defer w.Close()

			r.m.attach(ctx, r.s, w, ControlMessage{Op: OpHello, Generation: 1, SessionFile: other, SessionID: "F",
				Conn: r.s.conn})
			r.m.observe(r.s)
			r.m.placeAfterExit(ctx, r.s, nil)

			assert.NoFileExists(t, marker, "the archiver ran on another project's journal")
		})
	}
}

func TestSWRRow1NestedReadinessWakeIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t, fakeState{busyFrom: 1})
	defer func() { _ = r.s.gen.Retire(ctx) }()
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	r.m.evaluate(ctx, r.s)
	seq := r.s.seq
	require.NotZero(t, seq)
	jobs := 0
	status := ControlMessage{Op: OpStatus, Seq: seq, Generation: 1, SessionFile: r.journal, SessionID: "S",
		Goal: "inactive", Idle: true, Jobs: &jobs, Conn: r.s.conn, LeafID: "p"}
	<-r.m.Control.Events() // the fake's busy answer to evaluate's request
	go func() { r.m.Control.events <- ControlMessage{Op: OpChanged, Generation: 1, Conn: r.s.conn} }()

	require.NoError(t, r.m.onMessage(ctx, r.s, nil, status))

	assert.NotZero(t, r.s.seq, "the wake heard during the aborted cut is sampled again")
}

func TestSWRRow1BridgeHealthAndOrderedExit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("a nested sample's lost stream is reported, never cut", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() { _ = r.s.gen.Retire(ctx) }()
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.Control.events <- ControlMessage{Op: OpClosed, Conn: r.s.conn}

		_, err := r.m.sample(ctx, r.s)

		require.Error(t, err)
		require.NotNil(t, r.s.record, "the lost bridge is reported")
		assert.Contains(t, r.s.record.Reason, unmetReasonBridge)
		r.assertUntouched(t)
	})
	place := func(t *testing.T, frames func(r *cutRig, other string) []ControlMessage) (placed bool, journal string) {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := filepath.Join(r.dir, "placed")
		writeExecutable(t, r.m.Host.Archive, "#!/bin/sh\n[ \"$1\" = place ] && echo \"$*\" >> "+marker+"\nexec "+unchangedArchive(t, t.TempDir())+
			" \"$@\"\n")
		other := filepath.Join(r.dir, "switched.jsonl")
		require.NoError(t, os.WriteFile(other, nil, 0o600))
		require.NoError(t, os.Truncate(other, maintenanceSize+1))
		for _, f := range frames(r, other) {
			r.m.Control.events <- f
		}
		require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
		<-r.s.gen.Exited()
		first := r.s.gen
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()

		r.m.drainAfterExit(ctx, r.s, w)
		r.m.placeAfterExit(ctx, r.s, nil)

		assert.Same(t, first, r.s.gen, "placement after exit never starts stock")
		data, err := os.ReadFile(marker)
		if os.IsNotExist(err) {
			return false, r.s.journal
		}
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(data), "\n"), "placed once: %s", data)
		return true, r.s.journal
	}
	t.Run("a queued final switch then its exact EOF places the switched journal once", func(t *testing.T) {
		t.Parallel()
		placed, journal := place(t, func(r *cutRig, other string) []ControlMessage {
			return []ControlMessage{
				{Op: OpClosed, Conn: r.s.conn - 1}, // an older stream's EOF proves nothing
				{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other, SessionID: "T"},
				{Op: OpClosed, Conn: r.s.conn},
			}
		})
		assert.True(t, placed)
		assert.Equal(t, "switched.jsonl", filepath.Base(journal))
	})
	t.Run("without the stream's exact EOF nothing is placed", func(t *testing.T) {
		t.Parallel()
		placed, _ := place(t, func(r *cutRig, other string) []ControlMessage {
			return []ControlMessage{
				{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other, SessionID: "T"},
				{Op: OpClosed, Conn: r.s.conn + 7},
			}
		})
		assert.False(t, placed, "a switch whose stream never ended in order is no proof")
	})
}

func TestSWRRow5ColdOutcomeSurvivesHostReason(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v := unmetrecord.Version{Dev: 1, Ino: 2, Size: maintenanceSize + 40, ModNs: 3}
	j := "/h/p/x.jsonl"
	u, err := EnterUnmetBound(dir, JournalIdentity{Generation: 1, Journal: j, SessionID: "S", Version: v},
		time.Now().UTC(), v.Size, "busy")
	require.NoError(t, err)
	n := int64(maintenanceSize + 1)
	changed, err := unmetrecord.Reconcile(dir, unmetrecord.ColdOutcome{Journal: j, SessionID: "S", Version: v,
		Archive: "cold-replaced", Location: "/b/x", Episode: u.Episode, Size: n}, maintenanceSize)
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = u.SetReason(dir, "bridge disconnected")

	require.NoError(t, err)
	require.True(t, changed)
	got := readUnmet(t, u.Path(dir))
	assert.Equal(t, "bridge disconnected", got.Reason)
	assert.Equal(t, "cold-replaced", got.Archive, "the cold result survives a host reason update")
	assert.Equal(t, "/b/x", got.Location)
	assert.Equal(t, n, got.CurrentSize)
}
