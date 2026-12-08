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

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

// The frozen RG-1 rows of local://transcript-step2-f12swr.md, one subtest per row ID; rows that share a setup reuse
// its observations. Rows already closed by TestF1RefusalEpisodesAreKeptPerAttachment keep that test.

// holdSuccessor makes the current successor generation hold path open for appending: a real writer descriptor.
func (f *f1Rig) holdSuccessor(
	t *testing.T,
	path string,
) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "hold-succ"), []byte(path), 0o600))
	pid := strconv.Itoa(f.s.gen.Pid())
	require.Eventually(t, func() bool {
		for _, l := range f.lines(t, "held-succ") {
			if l == pid {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "the successor holds the file")
}

// returnBare sends the current generation's Hello for A without an observed file identity.
func (f *f1Rig) returnBare(
	t *testing.T,
	w *fsnotify.Watcher,
) {
	t.Helper()
	f.target.Store(&f1Target{gen: f.s.gen.Number, file: f.journal, id: "S"})
	require.NoError(t, f.m.onMessage(context.Background(), f.s, w, ControlMessage{Op: OpHello,
		Generation: f.s.gen.Number, Conn: f.s.conn, SessionFile: f.journal, SessionID: "S"}))
}

// awayFromA refuses A (holding the sampled leaf) at size, switches to a small B and returns A's refusal row.
func awayFromA(
	t *testing.T,
	size int64,
	modes ...string,
) (*f1Rig, *fsnotify.Watcher, unmetrecord.Version, UnmetBound) {
	t.Helper()
	f := newF1Rig(t, size, modes...)
	writeJournal(t, f.journal, "S", size, entryLine("p", ""))
	w, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	stopped := f.refuseA(t)
	refused := f.recordOf(t, f.journal)
	require.Equal(t, UnmetOutstanding, refused.State)
	b := filepath.Join(f.dir, "b.jsonl")
	writeJournal(t, b, "B", int64(len(headerLine("B"))))
	f.switchTo(t, w, b, "B")
	return f, w, stopped, refused
}

// replaceA renames a new inode carrying A's header and the sampled leaf into A's path at size.
func (f *f1Rig) replaceA(
	t *testing.T,
	size int64,
) unmetrecord.Version {
	t.Helper()
	writeJournal(t, f.journal+".new", "S", size, entryLine("p", ""))
	require.NoError(t, os.Rename(f.journal+".new", f.journal))
	info, err := os.Lstat(f.journal)
	require.NoError(t, err)
	return unmetrecord.VersionOf(info)
}

// coldReconcile commits the cold owner's exact archival of row, leaving size at the path.
func (f *f1Rig) coldReconcile(
	t *testing.T,
	row UnmetBound,
	size int64,
) {
	t.Helper()
	changed, err := unmetrecord.Reconcile(f.m.UnmetDir, unmetrecord.ColdOutcome{Journal: row.Identity.Journal,
		SessionID: string(row.Identity.SessionID), Version: row.Identity.Version, Archive: "cold-replaced",
		Location: "/cold/a", Size: size, Episode: row.Episode}, maintenanceSize)
	require.NoError(t, err)
	require.True(t, changed)
}

// assertRetiredAt asserts got is row retired with its old version, archive and backup intact.
func assertRetiredAt(
	t *testing.T,
	row UnmetBound,
	got UnmetBound,
) {
	t.Helper()
	assert.Equal(t, row.Episode, got.Episode)
	assert.Equal(t, UnmetRetired, got.State)
	assert.Equal(t, row.Identity.Version, got.Identity.Version, "the old full version")
	assert.Equal(t, row.Archive, got.Archive)
	assert.Equal(t, row.Location, got.Location)
}

// warnings counts the terminal's busy-wait warnings.
func (f *f1Rig) warnings(t *testing.T) int {
	t.Helper()
	out, err := os.ReadFile(filepath.Join(f.dir, "term.out"))
	require.NoError(t, err)
	return strings.Count(string(out), unmetBaseWarning)
}

func TestRefusalEpisodeProvedWriterBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("E01", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1)
		f.m.evaluate(ctx, f.s)
		old := f.next(t)
		b, err := net.Dial("unix", f.m.Control.Path)
		require.NoError(t, err)
		defer b.Close()
		writeFrame(t, b, ControlMessage{Op: OpHello, Generation: 1, SessionFile: f.journal, SessionID: "S",
			FileID: fileID(t, f.journal)})
		// The new stream is a live extension: it answers every status request as an idle sample, so a decision
		// the old reply wrongly authorized would run to its signal.
		go func() {
			scanner := bufio.NewScanner(b)
			jobs := 0
			for scanner.Scan() {
				var req ControlMessage
				if json.Unmarshal(scanner.Bytes(), &req) != nil || req.Op != OpStatus {
					continue
				}
				line, _ := json.Marshal(ControlMessage{Op: OpStatus, Seq: req.Seq, Generation: 1,
					SessionFile: f.journal, SessionID: "S", Goal: "inactive", Idle: true, Jobs: &jobs, LeafID: "p"})
				_, _ = b.Write(append(line, '\n'))
			}
		}()
		hello := f.next(t)
		for hello.Op != OpHello {
			hello = f.next(t)
		}
		require.NoError(t, f.m.onMessage(ctx, f.s, nil, hello))
		require.Equal(t, hello.Conn, f.s.conn, "the new epoch is adopted")

		f.settled(t, f.m.onMessage(ctx, f.s, nil, old))

		assert.False(t, f.termed(), "the old connection's reply decides nothing")
		assert.Empty(t, unmetRecords(t, f.m.UnmetDir), "nor writes a record")
	})
	t.Run("E02", func(t *testing.T) {
		t.Parallel()
		f, _, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		got := f.recordOf(t, f.journal)
		assert.Equal(t, refused.Record, got.Record, "A's exact row stays outstanding while away")
	})
	t.Run("E03", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1)
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		f.m.evaluate(ctx, f.s)
		f.dispatchPendingBusy(t)
		require.Equal(t, UnmetOutstanding, f.recordOf(t, f.journal).State, "a busy wait")
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", int64(len(headerLine("B"))))
		f.switchTo(t, w, b, "B")
		assert.Equal(t, UnmetRetired, f.recordOf(t, f.journal).State, "A's busy watch retires")
	})
	t.Run("E06_V1", func(t *testing.T) {
		t.Parallel()
		f, w, stopped, refused := awayFromA(t, maintenanceSize+1, "refuse", "refuse")
		successor := f.s.gen
		f.returnBare(t, w)
		assert.Equal(t, refused.Record, f.recordOf(t, f.journal).Record, "E06: no change to the old row")
		assert.Nil(t, f.s.record, "E06: nor activation of its handle")
		f.ready(t)
		assert.Len(t, f.placementsOf(t, f.journal), 1, "E06: no cut authorized")

		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.holdSuccessor(t, f.journal)
		drain(w)
		f.ready(t)

		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		got := f.recordOf(t, f.journal)
		assert.Equal(t, refused.Episode, got.Episode, "V1: the same episode")
		assert.Equal(t, refused.Location, got.Location, "V1: and backup")
		assert.Equal(t, UnmetOutstanding, got.State, "V1: no retirement")
		assert.Equal(t, unmetrecord.VersionOf(info), got.Identity.Version, "V1: the proved fresh full version")
		assert.Len(t, f.placementsOf(t, f.journal), 1, "V1: only the initial placement")
		assert.Zero(t, f.signalsTo(t, successor))
	})
	t.Run("X1_E10", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		require.NoError(t, os.Truncate(f.journal, maintenanceSize))
		f.switchTo(t, w, f.journal, "S")
		assertRetiredAt(t, refused, f.recordOf(t, f.journal))

		before := f.warnings(t)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.fsEvent(t, w)
		f.dispatchPendingBusy(t)
		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "E10: a distinct new busy episode")
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Empty(t, got.Location, "E10: no old backup claim")
		assert.Equal(t, before+1, f.warnings(t), "E10: one new warning")
	})
	t.Run("X2_E10", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.Add(f.dir))
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize))
		f.fsEvent(t, w)
		assertRetiredAt(t, refused, f.recordOf(t, f.journal))

		before := f.warnings(t)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.fsEvent(t, w)
		f.dispatchPendingBusy(t)
		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "E10: a distinct new busy episode")
		assert.Empty(t, got.Location)
		assert.Equal(t, before+1, f.warnings(t), "E10: one new warning")
	})
	t.Run("X3_E10", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1)
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.Add(f.dir))
		f.m.evaluate(ctx, f.s)
		f.dispatchPendingBusy(t)
		busy := f.recordOf(t, f.journal)
		require.Equal(t, UnmetOutstanding, busy.State)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize))
		f.fsEvent(t, w)
		assertRetiredAt(t, busy, f.recordOf(t, f.journal))

		before := f.warnings(t)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.fsEvent(t, w)
		f.dispatchPendingBusy(t)
		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, busy.Episode, got.Episode, "E10: a distinct new busy episode")
		assert.Equal(t, before+1, f.warnings(t), "E10: one new warning")
	})
	t.Run("E13", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		writeJournal(t, f.journal, "S", maintenanceSize+1, entryLine("p", ""))
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		f.replaceA(t, maintenanceSize+28)
		f.holdSuccessor(t, f.journal)
		// The old row's retirement and the new report are written in one dispatch; the new episode replaces the
		// row file, so only the outcome is observed: the new writer's own report, borrowing nothing.
		require.NoError(t, f.m.onMessage(ctx, f.s, nil, ControlMessage{Op: OpChanged, Generation: f.s.gen.Number,
			Conn: f.s.conn}))
		f.dispatchPendingBusy(t)

		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "the new writer's own report")
		assert.Empty(t, got.Location, "with no old backup claim")
	})
	t.Run("E15", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse", "refuse")
		stopped := f.refuseA(t)
		successor := f.s.gen
		got := f.recordOf(t, f.journal)
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Equal(t, PlaceNotCompactable.String(), got.Archive)
		assert.Equal(t, f.journal+".bak", got.Location)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)
		f.ready(t)
		assert.Len(t, f.placementsOf(t, f.journal), 1, "the fixed checkpoint holds")
		assert.Zero(t, f.signalsTo(t, successor))
	})
	t.Run("E16c", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse", "other", "refuse")
		stopped := f.refuseA(t)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
		f.successorAfter(t, 2, f.s.gen.Number+1, f.journal, "S")
		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)
		calls := f.placementsOf(t, f.journal)
		require.Len(t, calls, 2)
		second, err := unmetrecord.ParseVersion(argOf(calls[1], "-expect"))
		require.NoError(t, err)
		successor := f.s.gen
		require.Equal(t, GenerationNumber(3), successor.Number, "the second refusal's successor said Hello")
		f.target.Store(&f1Target{gen: successor.Number, file: f.journal, id: "S"})
		got := f.recordOf(t, f.journal)
		assert.Equal(t, f.journal+".other", got.Location, "the new refusal's backup")
		assert.Equal(t, second, got.Identity.Version)

		require.NoError(t, os.Truncate(f.journal, second.Size+maintenanceSize-1))
		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)
		f.ready(t)
		assert.Zero(t, f.signalsTo(t, successor), "its own checkpoint holds")
		assert.Len(t, f.placementsOf(t, f.journal), 2, "no third placement")
	})
	t.Run("E17", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		f.coldReconcile(t, refused, maintenanceSize+1)
		cold := f.recordOf(t, f.journal)
		handle := f.s.record
		require.NotNil(t, handle)

		v := refused.Identity.Version
		v.Size++
		_ = handle.Grow(f.m.UnmetDir, v)
		_ = handle.Retire(f.m.UnmetDir, "host")
		_ = handle.Resolve(f.m.UnmetDir, Resolution{Kind: ResolvedQuiet, Archive: PlaceFailed})

		assert.Equal(t, cold.Record, f.recordOf(t, f.journal).Record, "the cold tuple is unchanged")
	})
	t.Run("E18", func(t *testing.T) {
		t.Parallel()
		f := newF1RigWith(t, "exit 0; ", maintenanceSize+1)
		f.m.evaluate(ctx, f.s)
		f.dispatchPendingBusy(t)
		stale := f.s.record
		require.NotNil(t, stale)
		stale.Identity.Generation = 7
		f.exit(t)

		f.m.placeAfterExit(ctx, f.s, nil)

		assert.Empty(t, f.restoreLaunches(t), "no automatic restore")
		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, stale.Episode, got.Episode, "the ordinary exit does not borrow the stale episode")
		assert.NotEqual(t, GenerationNumber(7), GenerationNumber(got.Identity.Generation))
	})
	t.Run("V2a_V2c", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		f.returnBare(t, w)
		replacement := f.replaceA(t, maintenanceSize+28)
		f.holdSuccessor(t, f.journal)

		require.NoError(t, f.m.onMessage(ctx, f.s, nil, ControlMessage{Op: OpChanged, Generation: f.s.gen.Number,
			Conn: f.s.conn}))
		f.dispatchPendingBusy(t)

		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "V2c: a fresh replacement episode")
		assert.Equal(t, replacement.Ino, got.Identity.Version.Ino, "V2c: on the replacement")
		assert.Empty(t, got.Location, "V2c: no borrowed backup")
		assert.Len(t, f.placementsOf(t, f.journal), 1)
	})
	t.Run("V2b_V2c", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		replacement := f.replaceA(t, int64(len(headerLine("S"))+len(entryLine("p", ""))))
		f.coldReconcile(t, refused, replacement.Size)
		cold := f.recordOf(t, f.journal)
		f.returnBare(t, w)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.holdSuccessor(t, f.journal)
		assert.Equal(t, cold.Record, f.recordOf(t, f.journal).Record, "V2b: the cold tuple stands")

		require.NoError(t, f.m.onMessage(ctx, f.s, nil, ControlMessage{Op: OpChanged, Generation: f.s.gen.Number,
			Conn: f.s.conn}))
		f.dispatchPendingBusy(t)

		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "V2c: a genuinely new busy episode")
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Empty(t, got.Location)
	})
	t.Run("V2d", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		writeJournal(t, f.journal, "S", maintenanceSize+1, entryLine("p", ""))
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.Add(f.dir))
		stopped := f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		drain(w)
		replacement := f.replaceA(t, stopped.Size+maintenanceSize/2)
		f.fsEvent(t, w)
		assert.Equal(t, refused.Record, f.recordOf(t, f.journal).Record, "the watch alone changes no episode")

		f.holdSuccessor(t, f.journal)
		f.ready(t)
		f.dispatchPendingBusy(t)

		got := f.recordOf(t, f.journal)
		assert.Equal(t, replacement.Ino, got.Identity.Version.Ino, "the proved new inode is sampled and processed")
		assert.NotEqual(t, refused.Episode, got.Episode)
	})
	t.Run("V3", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		require.NoError(t, os.Truncate(f.journal, refused.Identity.Version.Size+maintenanceSize))
		f.m.evaluate(ctx, f.s)
		require.NotZero(t, f.s.seq, "a status is pending")
		pending := f.next(t)
		// The row's version before the shrink: the growth evaluate recorded.
		before := f.recordOf(t, f.journal)
		require.NoError(t, os.Truncate(f.journal, maintenanceSize))

		f.settled(t, f.m.onMessage(ctx, f.s, nil, pending))

		assertRetiredAt(t, before, f.recordOf(t, f.journal))
		assert.Len(t, f.placementsOf(t, f.journal), 1, "no cut")
	})
	t.Run("V4a", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		f.coldReconcile(t, refused, refused.Identity.Version.Size)
		cold := f.recordOf(t, f.journal)

		f.switchTo(t, w, f.journal, "S")

		assert.Nil(t, f.s.record, "no reattachment of a cold-settled row")
		assert.Equal(t, cold.Record, f.recordOf(t, f.journal).Record, "its tuple is unchanged")
	})
	t.Run("V4b", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		superseding, err := EnterUnmetBound(f.m.UnmetDir, JournalIdentity{Generation: 9, Journal: f.journal,
			SessionID: "S", Version: refused.Identity.Version}, time.Now().UTC(), maintenanceSize+1, "later")
		require.NoError(t, err)

		f.switchTo(t, w, f.journal, "S")
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		drain(w)
		f.m.evaluate(ctx, f.s)

		assert.Nil(t, f.s.record, "no reattachment of a superseded episode")
		assert.Equal(t, superseding.Record, f.recordOf(t, f.journal).Record, "the superseding row is not rewritten")
	})
	t.Run("V4c", func(t *testing.T) {
		t.Parallel()
		f, w, _, refused := awayFromA(t, maintenanceSize+1, "refuse")
		// The parked row cannot be read: a non-stale store failure at the positive same-file observation.
		row := unmetrecord.Path(f.m.UnmetDir, canonicalJournal(f.journal))
		require.NoError(t, os.Chmod(row, 0))
		t.Cleanup(func() { _ = os.Chmod(row, 0o600) })

		f.switchTo(t, w, f.journal, "S")
		require.NoError(t, f.m.onMessage(ctx, f.s, nil, ControlMessage{Op: OpClosed, Conn: f.s.conn}))

		assert.Len(t, f.placementsOf(t, f.journal), 1, "no cut")
		require.NoError(t, os.Chmod(row, 0o600))
		assert.Equal(t, refused.Record, f.recordOf(t, f.journal).Record, "no overwrite")
		f.switchTo(t, w, filepath.Join(f.dir, "b.jsonl"), "B")
		f.switchTo(t, w, f.journal, "S")
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.m.evaluate(ctx, f.s)
		got := f.recordOf(t, f.journal)
		assert.Equal(t, refused.Episode, got.Episode, "the exact live episode resumes")
		assert.Equal(t, int64(maintenanceSize+28), got.Identity.Version.Size)
	})
	t.Run("V4d", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse", "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, os.MkdirAll(f.m.UnmetDir, 0o700))
		require.NoError(t, os.Chmod(f.m.UnmetDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(f.m.UnmetDir, 0o700) })
		stopped := f.refuseA(t)
		require.NoError(t, os.Chmod(f.m.UnmetDir, 0o700))
		require.Empty(t, unmetRecords(t, f.m.UnmetDir), "no durable handle was established")
		successor := f.s.gen
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", int64(len(headerLine("B"))))
		f.switchTo(t, w, b, "B")
		f.switchTo(t, w, f.journal, "S")
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)
		f.ready(t)

		assert.Zero(t, f.signalsTo(t, successor), "no rearm because the record is absent")
		assert.Len(t, f.placementsOf(t, f.journal), 1)
	})
}
