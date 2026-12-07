package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"omp.local/unmetrecord"
)

// headerLine is a journal's session header line for session id.
func headerLine(id string) string {
	return `{"type":"session","id":"` + id + `"}` + "\n"
}

// entryLine is a message entry id under parent ("" for a root).
func entryLine(
	id string,
	parent string,
) string {
	p := "null"
	if parent != "" {
		p = `"` + parent + `"`
	}
	return `{"type":"message","id":"` + id + `","parentId":` + p + `}` + "\n"
}

// writeJournal writes a journal of session id holding lines after its header, grown to size.
func writeJournal(
	t *testing.T,
	path string,
	id string,
	size int64,
	lines ...string,
) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(headerLine(id)+strings.Join(lines, "")), 0o600))
	require.NoError(t, os.Truncate(path, size))
}

// appendEntry appends line on a line of its own after whatever the journal holds; it runs on the fake's goroutine.
func appendEntry(
	path string,
	line string,
) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return
	}
	_, _ = f.WriteString("\n" + line)
	_ = f.Close()
}

// markPlacements points the rig's archiver at one that logs every place call's arguments, then reports the
// journal unchanged; it returns the log.
func (r *cutRig) markPlacements(t *testing.T) string {
	t.Helper()
	marker := filepath.Join(r.dir, "placed")
	archive := filepath.Join(r.dir, "archive-marked")
	writeExecutable(t, archive, "#!/bin/sh\n[ \"$1\" = place ] && echo \"$*\" >> "+marker+"\nexec "+
		unchangedArchive(t, t.TempDir())+" \"$@\"\n")
	r.m.Host.Archive = archive
	return marker
}

// placements returns the place calls logged at marker.
func placements(
	t *testing.T,
	marker string,
) []string {
	t.Helper()
	data, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// argOf returns the value after flag in a logged place call.
func argOf(
	call string,
	flag string,
) string {
	fields := strings.Fields(call)
	for i, f := range fields {
		if f == flag && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// exit lets generation 1 end on its own.
func (r *cutRig) exit(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "close"), nil, 0o600))
	<-r.s.gen.Exited()
}

// drainAndPlace runs the ordinary-exit route after the generation exited and asserts no successor started.
func (r *cutRig) drainAndPlace(t *testing.T) {
	t.Helper()
	first := r.s.gen
	w, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer w.Close()
	if r.m.drainAfterExit(context.Background(), r.s, w) {
		r.m.placeAfterExit(context.Background(), r.s, nil)
	}
	assert.Same(t, first, r.s.gen, "placement after exit never starts stock")
}

// next takes the next control event, failing after a bound instead of hanging.
func (r *cutRig) next(t *testing.T) ControlMessage {
	t.Helper()
	select {
	case msg := <-r.m.Control.Events():
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no control event")
		return ControlMessage{}
	}
}

// queued waits until n events wait in the control queue: the reader goroutines delivered them in that order.
func (r *cutRig) queued(
	t *testing.T,
	n int,
) {
	t.Helper()
	require.Eventually(t, func() bool { return len(r.m.Control.events) == n }, 5*time.Second, 2*time.Millisecond)
}

// hold makes the generation itself open path for appending: the writer descriptor stock would hold.
func (r *cutRig) hold(
	t *testing.T,
	path string,
) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "hold"), []byte(path), 0o600))
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(r.dir, "held")); return err == nil },
		5*time.Second, 5*time.Millisecond)
}

// sampleAndDecide makes the journal's current size known and acts on the fake's answer to that request.
func (r *cutRig) sampleAndDecide(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	r.m.evaluate(ctx, r.s)
	require.NotZero(t, r.s.seq, "an oversize journal asks for a sample")
	r.settled(t, r.m.onMessage(ctx, r.s, nil, r.next(t)))
}

// settled checks a decision's error: before any signal it must be nil; after the signal it belongs to the
// handoff, which these row 1–2 checks do not judge.
func (r *cutRig) settled(
	t *testing.T,
	err error,
) {
	t.Helper()
	if !r.termed() {
		require.NoError(t, err)
	}
}

// writeFrame sends one control line on conn.
func writeFrame(
	t *testing.T,
	conn net.Conn,
	m ControlMessage,
) {
	t.Helper()
	line, err := json.Marshal(m)
	require.NoError(t, err)
	_, err = conn.Write(append(line, '\n'))
	require.NoError(t, err)
}

// otherProject is a sibling project directory under the same hosted root as the rig's store.
func otherProject(
	t *testing.T,
	r *cutRig,
) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(r.dir), "other-project")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return dir
}

func TestRow1ExactStreamThroughEOF(t *testing.T) {
	t.Parallel()
	// replaced runs stream A replaced on the real socket by B for the same generation: A's closure is queued before
	// B's Hello, which names B's own eligible journal; end then finishes B's stream (or not) before stock exits.
	replaced := func(t *testing.T, end func(r *cutRig, b net.Conn)) (calls []string, other string) {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := r.markPlacements(t)
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		other = filepath.Join(r.dir, "b.jsonl")
		writeJournal(t, other, "T", maintenanceSize+1)
		b, err := net.Dial("unix", r.m.Control.Path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		r.queued(t, 1) // A's closure, ahead of anything of B's
		writeFrame(t, b, ControlMessage{Op: OpHello, Generation: 1, SessionFile: other, SessionID: "T",
			FileID: fileID(t, other)})
		r.queued(t, 2)
		end(r, b)
		r.exit(t)

		r.drainAndPlace(t)

		return placements(t, marker), other
	}
	t.Run("A-01_B-04_C-03", func(t *testing.T) {
		t.Parallel()
		calls, other := replaced(t, func(r *cutRig, b net.Conn) {
			require.NoError(t, b.Close())
			r.queued(t, 3)
		})
		require.Len(t, calls, 1, "exactly one placement")
		assert.Equal(t, other, argOf(calls[0], "-path"), "for B's journal, never A's")
		assert.Equal(t, "T", argOf(calls[0], "-session"))
	})
	t.Run("A-02_B-04_C-03", func(t *testing.T) {
		t.Parallel()
		calls, _ := replaced(t, func(*cutRig, net.Conn) {})
		assert.Empty(t, calls, "A's EOF is no end of B's accepted stream; without B's own EOF nothing is placed")
	})
}

func TestRow1AnAbnormalStreamEndPlacesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	run := func(t *testing.T, end func(b net.Conn)) []string {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := r.markPlacements(t)
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		other := filepath.Join(r.dir, "b.jsonl")
		writeJournal(t, other, "T", maintenanceSize+1)
		b, err := net.Dial("unix", r.m.Control.Path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		r.queued(t, 1)
		writeFrame(t, b, ControlMessage{Op: OpHello, Generation: 1, SessionFile: other, SessionID: "T",
			FileID: fileID(t, other)})
		r.queued(t, 2)
		require.NoError(t, r.m.onMessage(ctx, r.s, w, r.next(t)))
		require.NoError(t, r.m.onMessage(ctx, r.s, w, r.next(t)))
		require.Equal(t, other, r.s.journal, "B's stream is the current one")
		end(b)
		r.queued(t, 1)
		r.exit(t)

		r.drainAndPlace(t)

		return placements(t, marker)
	}
	t.Run("C-04", func(t *testing.T) {
		t.Parallel()
		broken := run(t, func(b net.Conn) {
			// One frame past the reader's limit ends the scanner with an error, not at the stream's end.
			_, err := b.Write([]byte(strings.Repeat("x", 1<<20+1)))
			require.NoError(t, err)
		})
		assert.Empty(t, broken, "an abnormal stream end does not authorize place")
		clean := run(t, func(b net.Conn) { require.NoError(t, b.Close()) })
		assert.Len(t, clean, 1, "the same Hello followed by a clean EOF places once")
	})
}

func TestRow1AStaleEpochHelloCannotReattach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("C-01", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		a := r.s.conn
		other := filepath.Join(r.dir, "b.jsonl")
		writeJournal(t, other, "T", int64(len(headerLine("T"))))
		b, err := net.Dial("unix", r.m.Control.Path)
		require.NoError(t, err)
		defer b.Close()
		require.NoError(t, r.m.onMessage(ctx, r.s, w, r.next(t))) // A's closure
		writeFrame(t, b, ControlMessage{Op: OpHello, Generation: 1, SessionFile: other, SessionID: "T",
			FileID: fileID(t, other)})
		require.NoError(t, r.m.onMessage(ctx, r.s, w, r.next(t)))
		current := r.s.conn

		require.NoError(t, r.m.onMessage(ctx, r.s, w, ControlMessage{Op: OpHello, Generation: 1, Conn: a,
			SessionFile: r.journal, SessionID: "S"}))

		assert.Equal(t, current, r.s.conn, "the old stream's late Hello cannot reattach it")
		assert.Equal(t, other, r.s.journal)
		require.NoError(t, os.Truncate(other, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		require.NotZero(t, r.s.seq)
		require.NoError(t, b.SetReadDeadline(time.Now().Add(5*time.Second)))
		var req ControlMessage
		require.NoError(t, json.NewDecoder(b).Decode(&req))
		assert.Equal(t, OpStatus, req.Op, "the next status request goes to B")
	})
}

func TestRow1ASessionChangeOnTheSameStreamOwnsItsRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// rig answers as session S until switched, then as T, on the same journal and stream.
	rig := func(t *testing.T, busy bool) (*cutRig, *atomic.Bool) {
		t.Helper()
		switched := &atomic.Bool{}
		r := newCutRig(t, fakeState{busy: busy, answer: func(_ int, m *ControlMessage) {
			if switched.Load() {
				m.SessionID = "T"
			}
		}})
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		return r, switched
	}
	hello := func(r *cutRig) ControlMessage {
		return ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: r.journal, SessionID: "T",
			FileID: fileID(t, r.journal)}
	}
	t.Run("A-03_B-02", func(t *testing.T) {
		t.Parallel()
		r, switched := rig(t, true)
		r.m.evaluate(ctx, r.s)
		old := r.next(t)
		require.Equal(t, SessionID("S"), old.SessionID)
		switched.Store(true)
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, hello(r)))

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, old))

		assert.Nil(t, r.s.record, "S's delayed answer authorizes nothing for T")
		require.NotZero(t, r.s.seq, "T gets its own status request")
		assert.NotEqual(t, old.Seq, r.s.seq)
		fresh := r.next(t)
		require.Equal(t, SessionID("T"), fresh.SessionID)
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, fresh))
		require.NotNil(t, r.s.record, "T's own answer is acted on")
		assert.Equal(t, unmetrecord.SessionID("T"), r.s.record.Identity.SessionID)
		r.assertUntouched(t)
	})
	t.Run("B-03", func(t *testing.T) {
		t.Parallel()
		r, switched := rig(t, true)
		r.sampleAndDecide(t)
		require.NotNil(t, r.s.record, "S's oversize wait is durable")
		first := r.s.record.Episode
		switched.Store(true)

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, hello(r)))
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, r.next(t)))

		require.NotNil(t, r.s.record)
		assert.Equal(t, unmetrecord.SessionID("T"), r.s.record.Identity.SessionID, "the new wait belongs to T")
		assert.NotEqual(t, first, r.s.record.Episode, "in an episode of its own, not S's")
		got := readUnmet(t, r.s.record.Path(r.m.UnmetDir))
		assert.Equal(t, unmetrecord.SessionID("T"), got.Identity.SessionID)
		assert.Equal(t, r.s.record.Episode, got.Episode)
	})
	t.Run("C-02", func(t *testing.T) {
		t.Parallel()
		r, switched := rig(t, false)
		r.m.evaluate(ctx, r.s)
		old := r.next(t)
		switched.Store(true)
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, hello(r)))

		r.settled(t, r.m.onMessage(ctx, r.s, nil, old))

		assert.False(t, r.termed(), "S's pending answer cannot authorize a signal")
		r.settled(t, r.m.onMessage(ctx, r.s, nil, r.next(t)))
		assert.True(t, r.termed(), "an exact fresh T answer makes the same eligible cut")
	})
}

func TestRow1AnExpiredRequestKeepsItsWakeOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("B-01", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		first := r.s.seq
		require.NotZero(t, first)
		r.next(t) // its answer is withheld from the maintainer
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 1, Conn: r.s.conn}))

		r.m.statusExpired(ctx, r.s)

		require.Greater(t, r.s.seq, first, "the change heard while it was pending asks exactly once more")
		assert.Equal(t, r.s.seq, r.next(t).Seq, "that new request reached the bridge")
		r.m.statusExpired(ctx, r.s)
		assert.Zero(t, r.s.seq, "with no further change there is no third request")
		r.assertUntouched(t)
	})
}

func TestRow1AQueuedFirstHelloPlacesOnlyItsLiveIdentity(t *testing.T) {
	t.Parallel()
	// unattached is a rig whose stock exits before the host consumed any Hello.
	unattached := func(t *testing.T) (*cutRig, string, StreamEpoch, string) {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := r.markPlacements(t)
		a := r.s.conn
		r.s.journal, r.s.id, r.s.version, r.s.conn = "", "", unmetrecord.Version{}, 0
		return r, marker, a, filepath.Join(r.dir, "f.jsonl")
	}
	t.Run("A-04_B-05_C-05", func(t *testing.T) {
		t.Parallel()
		r, marker, a, first := unattached(t)
		writeJournal(t, first, "F", maintenanceSize+1)
		r.m.Control.events <- ControlMessage{Op: OpHello, Generation: 1, Conn: a, SessionFile: first, SessionID: "F",
			FileID: fileID(t, first)}
		r.m.Control.events <- ControlMessage{Op: OpClosed, Conn: a, CleanEOF: true}
		r.exit(t)

		r.drainAndPlace(t)

		calls := placements(t, marker)
		require.Len(t, calls, 1, "the live-observed identity is placed once")
		assert.Equal(t, first, argOf(calls[0], "-path"))
	})
	t.Run("A-04_B-05_C-13", func(t *testing.T) {
		t.Parallel()
		r, marker, a, first := unattached(t)
		r.m.Control.events <- ControlMessage{Op: OpHello, Generation: 1, Conn: a, SessionFile: first, SessionID: "F"}
		r.m.Control.events <- ControlMessage{Op: OpClosed, Conn: a, CleanEOF: true}
		r.exit(t)
		writeJournal(t, first, "F", maintenanceSize+1) // materialized only after the exit

		r.drainAndPlace(t)

		assert.Empty(t, placements(t, marker), "a pathname-only post-exit file is never placed")
	})
	t.Run("C-05", func(t *testing.T) {
		t.Parallel()
		r, marker, a, first := unattached(t)
		writeJournal(t, first, "F", maintenanceSize+1)
		r.m.Control.events <- ControlMessage{Op: OpHello, Generation: 1, Conn: a, SessionFile: first, SessionID: "F",
			FileID: fileID(t, first)}
		r.exit(t)

		r.drainAndPlace(t)

		assert.Empty(t, placements(t, marker), "the Hello alone, without its stream's end, places nothing")
	})
}

func TestRow2TheCanonicalProjectFileBoundsEveryAction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("A-05_C-09", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{})
		defer func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		}()
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		target := filepath.Join(otherProject(t, r), "y.jsonl")
		writeJournal(t, target, "O", maintenanceSize+1)
		alias := filepath.Join(r.dir, "alias.jsonl")
		require.NoError(t, os.Symlink(target, alias))

		r.m.attach(ctx, r.s, w, ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: alias,
			SessionID: "O", FileID: fileID(t, target)})
		r.m.evaluate(ctx, r.s)

		assert.True(t, r.s.foreign, "an alias of another project's journal is outside")
		assert.Zero(t, r.s.seq, "no live maintenance of the alias")
		out, err := os.ReadFile(filepath.Join(r.dir, "term.out"))
		require.NoError(t, err)
		assert.Contains(t, string(out), "outside the hosted store")
		r.m.attach(ctx, r.s, w, ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: r.journal,
			SessionID: "S", FileID: fileID(t, r.journal)})
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		assert.NotZero(t, r.s.seq, "maintenance resumes on the canonical journal")
	})
	// finalSwap cuts a settled oversize session whose journal, at the final sample, may become an alias of the same
	// inode moved into another project.
	finalSwap := func(t *testing.T, swap bool) *cutRig {
		t.Helper()
		var rig atomic.Pointer[cutRig]
		r := newCutRig(t, fakeState{answer: func(n int, _ *ControlMessage) {
			r := rig.Load()
			if n != 3 || !swap {
				return
			}
			moved := filepath.Join(filepath.Dir(r.dir), "other-project", "x.jsonl")
			_ = os.MkdirAll(filepath.Dir(moved), 0o700)
			_ = os.Rename(r.journal, moved)
			_ = os.Symlink(moved, r.journal)
		}})
		rig.Store(r)
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.sampleAndDecide(t)
		return r
	}
	t.Run("A-06_B-07_C-09", func(t *testing.T) {
		t.Parallel()
		r := finalSwap(t, true)
		r.assertUntouched(t)
		assert.True(t, finalSwap(t, false).termed(), "the canonical regular journal reaches the live cut")
	})
	// exitAlias drains a final Hello and its clean EOF for an eligible journal that, by placement, may be an alias of
	// its own inode moved outside the project.
	exitAlias := func(t *testing.T, alias bool) []string {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := r.markPlacements(t)
		other := filepath.Join(r.dir, "b.jsonl")
		writeJournal(t, other, "T", maintenanceSize+1)
		r.m.Control.events <- ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn, SessionFile: other,
			SessionID: "T", FileID: fileID(t, other)}
		r.m.Control.events <- ControlMessage{Op: OpClosed, Conn: r.s.conn, CleanEOF: true}
		r.exit(t)
		if alias {
			moved := filepath.Join(otherProject(t, r), "b.jsonl")
			require.NoError(t, os.Rename(other, moved))
			require.NoError(t, os.Symlink(moved, other))
		}
		r.drainAndPlace(t)
		return placements(t, marker)
	}
	t.Run("A-07_B-08_C-10", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, exitAlias(t, true), "no place for an alias, even of the eligible inode")
		assert.Len(t, exitAlias(t, false), 1, "the canonical project journal is placed once")
	})
}

func TestRow2OnlyAProvedWriterAuthorizesACut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// materialize switches to a journal by a Hello without a file identity; another writer created the file after
	// the Hello was sent and before the host consumed it. held makes the generation itself hold it writable.
	materialize := func(t *testing.T, held bool) *cutRig {
		t.Helper()
		var journal atomic.Pointer[string]
		r := newCutRig(t, fakeState{answer: func(_ int, m *ControlMessage) {
			if j := journal.Load(); j != nil {
				m.SessionFile, m.SessionID = *j, "Y"
			}
		}})
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		y := filepath.Join(r.dir, "y.jsonl")
		nativeJournal(t, y, "Y", maintenanceSize+1, entryLine("p", ""))
		journal.Store(&y)

		require.NoError(t, r.m.onMessage(ctx, r.s, w, ControlMessage{Op: OpHello, Generation: 1, Conn: r.s.conn,
			SessionFile: y, SessionID: "Y"}))

		require.Equal(t, y, r.s.journal)
		require.Zero(t, r.s.version.Ino, "a Hello that observed no file binds no identity")
		if held {
			r.hold(t, y)
		}
		r.sampleAndDecide(t)
		return r
	}
	t.Run("A-08_B-12_C-12", func(t *testing.T) {
		t.Parallel()
		r := materialize(t, false)
		r.assertUntouched(t)
		assert.Zero(t, r.s.version.Ino, "the pathname and its echo never bind the writer")
		assert.True(t, materialize(t, true).termed(), "a proved first materialization authorizes the cut")
	})
	// replace swaps a native titled journal in at the authorized path, held writable by the generation itself.
	replace := func(t *testing.T, lines ...string) *cutRig {
		t.Helper()
		r := newCutRig(t, fakeState{})
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		nativeJournal(t, r.journal+".new", "S", maintenanceSize+1, lines...)
		require.NoError(t, os.Rename(r.journal+".new", r.journal))
		r.hold(t, r.journal)
		r.sampleAndDecide(t)
		return r
	}
	t.Run("A-09_B-11_C-11", func(t *testing.T) {
		t.Parallel()
		r := replace(t, entryLine("q", ""))
		r.assertUntouched(t)
		assert.True(t, replace(t, entryLine("p", "")).termed(), "the sampled branch on the held file authorizes it")
	})
}

func TestRowTitleTheStockHeaderFollowsItsTitleSlot(t *testing.T) {
	t.Parallel()
	native := nativeLines(t, "S")
	for name, tc := range map[string]struct {
		lines string
		want  string
	}{
		"R-title/native titled journal":   {native, "S"},
		"R-title/header only":             {headerLine("S"), "S"},
		"R-title/wrong header":            {nativeLines(t, "X"), "X"},
		"R-title/generic title lookalike": {`{"type":"title","title":"t"}` + "\n" + headerLine("S"), ""},
		"R-title/two title slots":         {strings.SplitAfter(native, "\n")[0] + native, ""},
		"R-title/empty id":                {headerLine(""), ""},
		"R-title/surrogate id":            {`{"type":"session","id":"\ud800"}` + "\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id, err := sessionHeader(strings.NewReader(tc.lines + entryLine("p", "")))
			require.NoError(t, err)
			assert.Equal(t, tc.want, id)
		})
	}
}

// nativeLines are stock 19.4.8's leading title slot and session header, as recorded, for session id.
func nativeLines(
	t *testing.T,
	id string,
) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "e2e1-stock-19.4.8.jsonl"))
	require.NoError(t, err)
	lines := strings.SplitAfterN(string(data), "\n", 3)
	require.Len(t, lines, 3)
	return lines[0] + strings.Replace(lines[1], "01a251ba-803a-7641-8783-bd040221df8a", id, 1)
}

// nativeJournal writes a stock-shaped journal of session id, title slot first, holding lines, grown to size.
func nativeJournal(
	t *testing.T,
	path string,
	id string,
	size int64,
	lines ...string,
) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(nativeLines(t, id)+strings.Join(lines, "")), 0o600))
	require.NoError(t, os.Truncate(path, size))
}

// unmetRecords reads every unmet-bound record in dir.
func unmetRecords(
	t *testing.T,
	dir string,
) []UnmetBound {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	require.NoError(t, err)
	var out []UnmetBound
	for _, p := range paths {
		out = append(out, readUnmet(t, p))
	}
	return out
}

func TestRow2EverySampleMustNameTheCurrentAttachment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for id, stale := range map[string]func(r *cutRig, m *ControlMessage){
		"A-10_B-09_C-07/path":    func(r *cutRig, m *ControlMessage) { m.SessionFile = filepath.Join(r.dir, "old.jsonl") },
		"A-10_B-09_C-07/session": func(_ *cutRig, m *ControlMessage) { m.SessionID = "R" },
		"A-10_B-09/stream":       func(r *cutRig, m *ControlMessage) { m.Conn = r.s.conn - 1 },
		"A-10_B-09/generation":   func(_ *cutRig, m *ControlMessage) { m.Generation = 2 },
		"A-10_B-09_C-07/current": nil,
	} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t, fakeState{})
			r.m.Budget = 2 * time.Second
			t.Cleanup(func() {
				if r.s.gen != nil {
					_ = r.s.gen.Retire(ctx)
				}
			})
			require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
			r.m.evaluate(ctx, r.s)
			initial := r.next(t)
			if stale != nil {
				stale(r, &initial)
			}

			r.settled(t, r.m.onMessage(ctx, r.s, nil, initial))

			if stale == nil {
				assert.True(t, r.termed(), "three current samples cut")
				return
			}
			r.assertUntouched(t)
		})
	}
}

func TestRow2TheBusyCeilingCutsOnlyAnAdvancingBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// ceiling cuts a busy session at 200 MiB whose before and sealed samples name P; the final names Q under parent.
	ceiling := func(t *testing.T, parent string) *cutRig {
		t.Helper()
		var rig atomic.Pointer[cutRig]
		r := newCutRig(t, fakeState{busy: true, answer: func(n int, m *ControlMessage) {
			m.LeafID = "P"
			if n == 3 {
				appendEntry(rig.Load().journal, entryLine("Q", parent))
				m.LeafID = "Q"
			}
		}})
		rig.Store(r)
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		writeJournal(t, r.journal, "S", ceilingSize, entryLine("o", ""), entryLine("P", "o"))
		r.sampleAndDecide(t)
		return r
	}
	t.Run("A-11_B-10_C-06", func(t *testing.T) {
		t.Parallel()
		r := ceiling(t, "o")
		r.assertUntouched(t)
		assert.True(t, ceiling(t, "P").termed(), "a descendant of P can still be cut at the ceiling")
	})
	t.Run("A-15", func(t *testing.T) {
		t.Parallel()
		r := newCutRig(t, fakeState{busy: true, answer: func(n int, m *ControlMessage) {
			m.LeafID = "C"
			if n == 1 {
				m.LeafID = "P"
			}
		}})
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		writeJournal(t, r.journal, "S", ceilingSize, entryLine("o", ""), entryLine("P", "o"))
		r.m.evaluate(ctx, r.s)
		before := r.next(t)
		require.Equal(t, EntryID("P"), before.LeafID)
		appendEntry(r.journal, entryLine("C", "P"))
		r.m.evaluate(ctx, r.s) // the write event is seen before the queued P answer

		r.settled(t, r.m.onMessage(ctx, r.s, nil, before))

		assert.True(t, r.termed(), "C is P's descendant: one cut proceeds")
	})
}

func TestRow2ThePinnedStockIsCheckedBeforeTheSignal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// pinned cuts a settled session; at the final sample the selected stock changes in place, or its path is
	// atomically replaced.
	pinned := func(t *testing.T, inPlace bool) *cutRig {
		t.Helper()
		var rig atomic.Pointer[cutRig]
		r := newCutRig(t, fakeState{answer: func(n int, _ *ControlMessage) {
			if n != 3 {
				return
			}
			stock := rig.Load().m.Host.Stock
			if inPlace {
				f, err := os.OpenFile(stock, os.O_APPEND|os.O_WRONLY, 0)
				if err == nil {
					_, _ = f.WriteString("\n")
					_ = f.Close()
				}
				return
			}
			data, _ := os.ReadFile(stock)
			_ = os.WriteFile(stock+".new", data, 0o700)
			_ = os.Rename(stock+".new", stock)
		}})
		rig.Store(r)
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.sampleAndDecide(t)
		return r
	}
	t.Run("A-12_B-06_C-08", func(t *testing.T) {
		t.Parallel()
		r := pinned(t, true)
		r.assertUntouched(t)
		assert.True(t, pinned(t, false).termed(), "an unchanged pinned file is not rejected for a path replacement")
	})
}

func TestRow2TheStoppedJournalIsCheckedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// stopped cuts a settled session on a native titled journal; its stop may rewrite the file in place, keeping
	// path and inode, as another session's journal.
	stopped := func(t *testing.T, header string) (*cutRig, unmetrecord.Version, []string) {
		t.Helper()
		scratch := t.TempDir()
		onTerm := filepath.Join(scratch, "onterm")
		r := newCutRig(t, fakeState{termScript: "sh " + onTerm + "; "})
		marker := r.markPlacements(t)
		r.m.Budget = 2 * time.Second
		t.Cleanup(func() {
			if r.s.gen != nil {
				_ = r.s.gen.Retire(ctx)
			}
		})
		require.NoError(t, os.WriteFile(r.journal, []byte(nativeLines(t, "S")), 0o600))
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		script := ""
		if header != "S" {
			other := filepath.Join(scratch, "other")
			require.NoError(t, os.WriteFile(other, []byte(nativeLines(t, header)), 0o600))
			script = "cat " + other + " > " + r.journal + "\n"
		}
		require.NoError(t, os.WriteFile(onTerm, []byte(script), 0o600))
		prior := r.s.version
		r.sampleAndDecide(t)
		require.True(t, r.termed())
		return r, prior, placements(t, marker)
	}
	t.Run("A-13_B-13_C-14", func(t *testing.T) {
		t.Parallel()
		r, prior, calls := stopped(t, "X")
		assert.Empty(t, calls, "a stopped file of another session is not placed")
		records := unmetRecords(t, r.m.UnmetDir)
		require.Len(t, records, 1, "the conflict is durable")
		assert.Equal(t, [2]uint64{prior.Dev, prior.Ino},
			[2]uint64{records[0].Identity.Version.Dev, records[0].Identity.Version.Ino},
			"against the prior authorized identity")

		r, _, calls = stopped(t, "S")
		require.Len(t, calls, 1, "the native titled journal of this session is placed")
		info, err := os.Lstat(r.journal)
		require.NoError(t, err)
		expect := argOf(calls[0], "-expect")
		assert.Equal(t, unmetrecord.VersionOf(info).String(), expect, "one checked stopped version drives the argv")
		records = unmetRecords(t, r.m.UnmetDir)
		require.Len(t, records, 1, "the guarded refusal is recorded")
		assert.Equal(t, expect, records[0].Identity.Version.String(), "and the same version drives the record")
	})
	t.Run("B-13", func(t *testing.T) {
		t.Parallel()
		fifo := filepath.Join(t.TempDir(), "x.jsonl")
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		info, err := os.Lstat(fifo)
		require.NoError(t, err)
		s := &session{journal: fifo, id: "S", version: unmetrecord.VersionOf(info)}
		done := make(chan error, 1)
		go func() {
			_, err := stoppedTarget(s)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorAs(t, err, &StoppedTargetError{}, "a non-regular file is no stopped journal")
		case <-time.After(5 * time.Second):
			t.Fatal("the stopped check waited on a non-regular file's I/O")
		}
	})
	// exitSwap exits a native titled session over the bound; swap puts another, larger inode at the path before
	// the stopped capture.
	exitSwap := func(t *testing.T, swap bool) (*cutRig, unmetrecord.Version, []string) {
		t.Helper()
		r := newCutRig(t, fakeState{})
		marker := r.markPlacements(t)
		require.NoError(t, os.WriteFile(r.journal, []byte(nativeLines(t, "S")), 0o600))
		require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
		r.m.evaluate(ctx, r.s)
		prior := r.s.version
		r.exit(t)
		if swap {
			nativeJournal(t, r.journal+".new", "S", maintenanceSize+2048)
			require.NoError(t, os.Rename(r.journal+".new", r.journal))
		}
		r.m.placeAfterExit(ctx, r.s, nil)
		return r, prior, placements(t, marker)
	}
	t.Run("A-14_B-14_C-14", func(t *testing.T) {
		t.Parallel()
		r, prior, calls := exitSwap(t, true)
		assert.Empty(t, calls, "no place for a substituted inode")
		require.NotNil(t, r.s.record, "the conflict is recorded")
		got := readUnmet(t, r.s.record.Path(r.m.UnmetDir))
		assert.Equal(t, prior, got.Identity.Version, "the last authorized identity, never the replacement's stat")
		assert.Equal(t, prior.Size, got.EntrySize, "nor its size")
		assert.Equal(t, prior.Size, got.CurrentSize)

		r, _, calls = exitSwap(t, false)
		require.Len(t, calls, 1, "the native titled journal is placed")
		expect := argOf(calls[0], "-expect")
		info, err := os.Lstat(r.journal)
		require.NoError(t, err)
		assert.Equal(t, unmetrecord.VersionOf(info).String(), expect)
		require.NotNil(t, r.s.record, "the guarded refusal is recorded")
		got = readUnmet(t, r.s.record.Path(r.m.UnmetDir))
		assert.Equal(t, expect, got.Identity.Version.String(), "-expect is the durable status version")
	})
}
