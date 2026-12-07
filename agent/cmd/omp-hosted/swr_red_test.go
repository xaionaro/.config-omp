package main

import (
	"context"
	"os"
	"os/exec"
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
			defer func() {
				if r.s.gen != nil {
					_ = r.s.gen.Retire(ctx)
				}
			}()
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
			r.m.placeAfterExit(ctx, r.s, nil)

			assert.NoFileExists(t, marker, "the archiver ran on another project's journal")
		})
	}
}

func TestSWRRow1NestedReadinessWakeIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t, fakeState{busyFrom: 1})
	defer func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(ctx)
		}
	}()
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
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		<-r.m.Control.Events() // the fake's answer to evaluate's request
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
		writeJournal(t, other, "T", maintenanceSize+1)
		for _, f := range frames(r, other) {
			r.m.Control.events <- f
		}
		require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
		<-r.s.gen.Exited()
		first := r.s.gen
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()

		if r.m.drainAfterExit(ctx, r.s, w) {
			r.m.placeAfterExit(ctx, r.s, nil)
		}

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
				{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other, SessionID: "T", FileID: fileID(t, other)},
				{Op: OpClosed, Conn: r.s.conn, CleanEOF: true},
			}
		})
		assert.True(t, placed)
		assert.Equal(t, "switched.jsonl", filepath.Base(journal))
	})
	t.Run("without the stream's exact EOF nothing is placed", func(t *testing.T) {
		t.Parallel()
		placed, _ := place(t, func(r *cutRig, other string) []ControlMessage {
			return []ControlMessage{
				{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other, SessionID: "T", FileID: fileID(t, other)},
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

// fileID is path's identity as the extension reports it in a Hello.
func fileID(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	id := identityOf(info)
	return strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10)
}

func TestSWRRow2OnlyAHeldWritableDescriptorProvesTheWriter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	journal := filepath.Join(dir, "x.jsonl")
	require.NoError(t, os.WriteFile(journal, []byte("{}\n"), 0o600))
	other := filepath.Join(dir, "y.jsonl")
	require.NoError(t, os.WriteFile(other, nil, 0o600))
	info, err := os.Stat(journal)
	require.NoError(t, err)
	want := identityOf(info)
	for name, tc := range map[string]struct {
		redirect string
		held     bool
	}{
		"open for append":      {"3>>" + journal, true},
		"open read-only":       {"3<" + journal, false},
		"writing another file": {"3>>" + other, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("sh", "-c", "exec "+tc.redirect+" sleep 30")
			require.NoError(t, cmd.Start())
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			require.Eventually(t, func() bool {
				comm, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "comm"))
				return err == nil && string(comm) == "sleep\n"
			}, 5*time.Second, 5*time.Millisecond, "the redirect is in place once sh has exec'd sleep")

			held, err := writerHolds(cmd.Process.Pid, want)

			require.NoError(t, err)
			assert.Equal(t, tc.held, held)
		})
	}
}

func TestSWRRow1AMissingHelloIsReportedAndTheSessionRunsOn(t *testing.T) {
	t.Parallel()
	r := newCutRig(t, fakeState{})
	defer func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	}()
	silent := filepath.Join(r.dir, "silent")
	// A stock that never loads the extension's bridge and ends on its own.
	writeExecutable(t, silent, "#!/bin/sh\ncase \"$*\" in\n*--version*) echo 19.4.8; exit 0;;\nesac\nsleep 1\nexit 3\n")
	m := r.m
	m.Host.Stock = silent
	m.HelloTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	code, err := m.Run(ctx)

	require.NoError(t, err)
	assert.Equal(t, 3, code, "the session ran to its own end, never signalled")
	out, err := os.ReadFile(filepath.Join(r.dir, "term.out"))
	require.NoError(t, err)
	assert.Contains(t, string(out), "bridge did not report", "the missing bridge is reported")
}

func TestSWRRow3AccountingIsReadOnTheStoppedBranch(t *testing.T) {
	t.Parallel()
	journal := journalWith(t,
		`{"type":"session","version":3,"id":"S"}`,
		`{"type":"mode_change","id":"g0","parentId":null,"mode":"goal","data":{"goal":{"id":"G","status":"active","tokensUsed":5}}}`,
		`{"type":"mode_change","id":"a","parentId":"g0","mode":"goal","data":{"goal":{"id":"G","status":"active","tokensUsed":10,"timeUsedSeconds":2.5,"tokenBudget":100}}}`,
		`{"type":"mode_change","id":"b","parentId":"g0","mode":"goal","data":{"goal":{"id":"G","status":"active","tokensUsed":99}}}`,
		`{"type":"message","id":"x","parentId":"a","message":{"role":"user"}}`,
	)

	info, err := os.Stat(journal)
	require.NoError(t, err)
	stopped, err := StoppedBranch(journal, identityOf(info), info.Size(), "S", "x", "G")

	require.NoError(t, err)
	assert.Equal(t, EntryID("x"), stopped.Leaf)
	assert.Equal(t, GoalAccounting{TokensUsed: "10", TimeUsedSeconds: "2.5", TokenBudget: "100"}, stopped.Accounting,
		"the stopped branch's newest record, not a sibling's or the latest line")
	_, err = StoppedBranch(journal, identityOf(info), info.Size(), "S", "x", "other")
	assert.ErrorAs(t, err, &StoppedBranchError{}, "another goal has no accounting here")
}
