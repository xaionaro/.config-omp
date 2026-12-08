package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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

// refusedRig cuts a settled oversize session whose archiver refuses with a guarded not_compactable receipt and
// restores it in a successor; the fake extension then answers as that successor. It returns the rig, its placement
// log and the refused stopped version.
func refusedRig(t *testing.T) (*cutRig, string, unmetrecord.Version) {
	t.Helper()
	ctx := context.Background()
	var rig atomic.Pointer[cutRig]
	r := newCutRig(t, fakeState{answer: func(_ int, m *ControlMessage) {
		if rig.Load().termed() {
			m.Generation = 2
		}
	}})
	rig.Store(r)
	marker := r.markPlacements(t)
	r.m.Budget = 3 * time.Second
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(ctx)
		}
	})
	require.NoError(t, os.Truncate(r.journal, maintenanceSize+1))
	first := r.s.gen
	r.sampleAndDecide(t)
	require.True(t, r.termed())
	require.NotSame(t, first, r.s.gen, "the refusal's successor took over once")
	calls := placements(t, marker)
	require.Len(t, calls, 1)
	stopped, err := unmetrecord.ParseVersion(argOf(calls[0], "-expect"))
	require.NoError(t, err)
	return r, marker, stopped
}

// assertStillRefused checks that the refusal stands: one guarded placement, the same successor running and the
// bound outstanding.
func assertStillRefused(
	t *testing.T,
	r *cutRig,
	marker string,
	successor *Generation,
) {
	t.Helper()
	assert.Len(t, placements(t, marker), 1, "no second signal or placement")
	assert.Same(t, successor, r.s.gen, "the same successor keeps working")
	select {
	case <-successor.Exited():
		t.Fatal("the successor was stopped")
	default:
	}
	records := unmetRecords(t, r.m.UnmetDir)
	require.Len(t, records, 1)
	assert.NotEqual(t, UnmetResolved, records[0].State, "the bound stays outstanding")
	assert.NotEmpty(t, records[0].Location, "with its guarded backup")
}

// dispatchPending acts on the answer to a pending status request, if one was sent.
func (r *cutRig) dispatchPending(t *testing.T) {
	t.Helper()
	if r.s.seq == 0 {
		return
	}
	r.settled(t, r.m.onMessage(context.Background(), r.s, nil, r.next(t)))
}

func TestF1AGuardedRefusalWaitsForGrowth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("F1/successor readiness on the same journal", func(t *testing.T) {
		t.Parallel()
		r, marker, _ := refusedRig(t)
		successor := r.s.gen

		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 2, Conn: r.s.conn}))
		r.dispatchPending(t)

		assertStillRefused(t, r, marker, successor)
	})
	t.Run("F1/growth of 100 MiB minus one byte", func(t *testing.T) {
		t.Parallel()
		r, marker, stopped := refusedRig(t)
		successor := r.s.gen
		require.NoError(t, os.Truncate(r.journal, stopped.Size+maintenanceSize-1))

		r.m.evaluate(ctx, r.s)
		r.dispatchPending(t)
		require.NoError(t, r.m.onMessage(ctx, r.s, nil, ControlMessage{Op: OpChanged, Generation: 2, Conn: r.s.conn}))
		r.dispatchPending(t)

		assertStillRefused(t, r, marker, successor)
	})
	t.Run("F1/growth of exactly 100 MiB", func(t *testing.T) {
		t.Parallel()
		r, marker, stopped := refusedRig(t)
		require.NoError(t, os.Truncate(r.journal, stopped.Size+maintenanceSize))

		r.m.evaluate(ctx, r.s)
		r.dispatchPending(t)

		calls := placements(t, marker)
		require.Len(t, calls, 2, "one new eligible attempt")
		assert.Equal(t, r.journal, argOf(calls[1], "-path"))
	})
	t.Run("F1/native exit is placed only", func(t *testing.T) {
		t.Parallel()
		r, marker, _ := refusedRig(t)
		successor := r.s.gen
		require.NoError(t, syscall.Kill(successor.Pid(), syscall.SIGKILL))
		<-successor.Exited()

		r.m.placeAfterExit(ctx, r.s, nil)

		calls := placements(t, marker)
		require.Len(t, calls, 2, "the exit gets its guarded placement")
		assert.True(t, strings.Contains(calls[1], r.journal))
		assert.Same(t, successor, r.s.gen, "and no relaunch")
	})
}

// f1Target is whom the fake extension answers as: the generation and the attachment it reports.
type f1Target struct {
	gen  GenerationNumber
	file string
	id   SessionID
}

// f1Rig is a cut rig with a scripted archiver: each place call takes the next mode from modes ("refuse": a guarded
// not_compactable with backup $p.bak; "other": the same with backup $p.other; "place": publish a small replacement
// and receipt it; "nobackup": an unchanged not_compactable without a backup; "conflict": a settled conflict naming
// the request, without a backup). The fake extension answers as the current target. Its stock logs every launch
// and every retirement signal a launched generation gets.
type f1Rig struct {
	*cutRig
	target atomic.Pointer[f1Target]
	marker string
}

// newF1Rig starts the rig with the archiver modes, journal A at size.
func newF1Rig(
	t *testing.T,
	size int64,
	modes ...string,
) *f1Rig {
	t.Helper()
	return newF1RigWith(t, "", size, modes...)
}

// newF1RigWith is newF1Rig whose first generation runs termScript in its TERM trap; "exit 0; " keeps the cut rig's
// own successor Hello from ever being sent, so only a launched successor can report.
func newF1RigWith(
	t *testing.T,
	termScript string,
	size int64,
	modes ...string,
) *f1Rig {
	t.Helper()
	f := &f1Rig{}
	f.cutRig = newCutRig(t, fakeState{termScript: termScript, answer: func(_ int, m *ControlMessage) {
		if c := f.target.Load(); c != nil {
			m.Generation, m.SessionFile, m.SessionID = c.gen, c.file, c.id
		}
	}})
	r := f.cutRig
	r.m.Budget = 3 * time.Second
	t.Cleanup(func() {
		if r.s.gen != nil {
			_ = r.s.gen.Retire(context.Background())
		}
	})
	d := r.dir
	stock := filepath.Join(d, "stock-f1")
	writeExecutable(t, stock, "#!/bin/sh\ncase \"$*\" in\n"+
		"*goal.continuationModes*) echo '{\"key\":\"goal.continuationModes\",\"value\":[\"interactive\",\"rpc\"]}'; exit 0;;\n"+
		"*extensionHandlers.modeControl*) echo '{\"key\":\"extensionHandlers.modeControl\",\"value\":true}'; exit 0;;\n"+
		"esac\necho \"$*\" >> "+d+"/launches\ntrap 'echo $$ >> "+d+"/successor-terms; exit 0' TERM\n"+
		"while :; do if [ -f "+d+"/hold-succ ] && [ -z \"$h\" ]; then exec 3>>\"$(cat "+d+"/hold-succ)\"; h=1; "+
		"echo $$ >> "+d+"/held-succ; fi; sleep 0.05; done\n")
	r.m.Host.Stock = stock
	f.marker = filepath.Join(d, "placed")
	require.NoError(t, os.WriteFile(filepath.Join(d, "modes"), []byte(strings.Join(modes, "\n")+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(d, "replacement"), []byte(headerLine("S")), 0o600))
	archive := filepath.Join(d, "archive-f1")
	refuse := func(backup string) string {
		return "echo \"place -path $p -expect $e\" >> " + f.marker + "; " +
			"echo \"{\\\"outcome\\\":\\\"not_compactable\\\",\\\"refusal\\\":\\\"irreducible\\\",\\\"published\\\":false," +
			"\\\"unchanged\\\":true,\\\"backup\\\":\\\"" + backup + "\\\",\\\"path\\\":\\\"$p\\\",\\\"session\\\":\\\"$s\\\"," +
			"\\\"checked\\\":\\\"$e\\\"}\"; exit 3;;\n"
	}
	writeExecutable(t, archive, "#!/bin/sh\n"+archiveArgs+
		"n=$(cat "+d+"/count 2>/dev/null || echo 0); n=$((n+1)); echo $n > "+d+"/count\n"+
		"mode=$(sed -n \"${n}p\" "+d+"/modes)\n"+
		"case \"$mode\" in\n"+
		"place) cp "+d+"/replacement \"$p.new\"; mv \"$p.new\" \"$p\"; "+
		"res=\"$(stat -c %d:%i:%s \"$p\"):$(date -r \"$p\" +%s%N)\"; sz=$(stat -c %s \"$p\"); "+
		"echo \"place -path $p -expect $e\" >> "+f.marker+"; "+
		"echo \"{\\\"outcome\\\":\\\"placed\\\",\\\"published\\\":true,\\\"unchanged\\\":false,\\\"backup\\\":\\\"$p.bak\\\","+
		"\\\"path\\\":\\\"$p\\\",\\\"session\\\":\\\"$s\\\",\\\"checked\\\":\\\"$e\\\",\\\"result\\\":\\\"$res\\\",\\\"size\\\":$sz}\"; exit 0;;\n"+
		"nobackup) echo \"place -path $p -expect $e\" >> "+f.marker+"; "+
		"echo \"{\\\"outcome\\\":\\\"not_compactable\\\",\\\"refusal\\\":\\\"irreducible\\\",\\\"published\\\":false,"+
		"\\\"unchanged\\\":true,\\\"path\\\":\\\"$p\\\",\\\"session\\\":\\\"$s\\\",\\\"checked\\\":\\\"$e\\\"}\"; exit 3;;\n"+
		"conflict) echo \"place -path $p -expect $e\" >> "+f.marker+"; "+
		"echo \"{\\\"outcome\\\":\\\"conflict\\\",\\\"reason\\\":\\\"live: held\\\",\\\"published\\\":false,"+
		"\\\"path\\\":\\\"$p\\\",\\\"session\\\":\\\"$s\\\",\\\"checked\\\":\\\"$e\\\"}\"; exit 4;;\n"+
		"conflict-backup) echo \"place -path $p -expect $e\" >> "+f.marker+"; "+
		"echo \"{\\\"outcome\\\":\\\"conflict\\\",\\\"reason\\\":\\\"live: held\\\",\\\"published\\\":false,"+
		"\\\"backup\\\":\\\"$p.cbak\\\",\\\"path\\\":\\\"$p\\\",\\\"session\\\":\\\"$s\\\",\\\"checked\\\":\\\"$e\\\"}\"; exit 4;;\n"+
		"other) "+refuse("$p.other")+
		"*) "+refuse("$p.bak")+
		"esac\n")
	r.m.Host.Archive = archive
	require.NoError(t, os.Truncate(r.journal, size))
	return f
}

// lines reads the rig file name's lines; none when it does not exist.
func (f *f1Rig) lines(
	t *testing.T,
	name string,
) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, name))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// restoreLaunches returns the stock launches that restore a journal: successors.
func (f *f1Rig) restoreLaunches(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, l := range f.lines(t, "launches") {
		if strings.Contains(l, restoreFlag) {
			out = append(out, l)
		}
	}
	return out
}

// signalsTo counts the retirement signals generation g's process logged. The host signals synchronously and
// waits for the signalled family to settle, and the trap logs before it exits, so once the host's dispatch returned
// every signal it sent is logged: that return is the barrier.
func (f *f1Rig) signalsTo(
	t *testing.T,
	g *Generation,
) int {
	t.Helper()
	n := 0
	for _, l := range f.lines(t, "successor-terms") {
		if l == strconv.Itoa(g.Pid()) {
			n++
		}
	}
	return n
}

// successorOnLaunch plays a launched successor's extension: once stock logged a --restore launch, generation gen
// reports file and id with the file identity at the path then. Without a launch there is no Hello.
func (f *f1Rig) successorOnLaunch(
	gen GenerationNumber,
	file string,
	id SessionID,
) {
	conn := f.s.conn
	launches := filepath.Join(f.dir, "launches")
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(launches); err == nil && strings.Contains(string(data), restoreFlag) {
				hello := ControlMessage{Op: OpHello, Generation: gen, Conn: conn, SessionFile: file, SessionID: id}
				if info, err := os.Stat(file); err == nil {
					v := identityOf(info)
					hello.FileID = strconv.FormatUint(v.Dev, 10) + ":" + strconv.FormatUint(v.Ino, 10)
				}
				f.m.Control.events <- hello
				return
			}
		}
	}()
}

// fsEvent waits for the real watch event naming the current journal and hands it to the host's watch dispatch.
func (f *f1Rig) fsEvent(
	t *testing.T,
	w *fsnotify.Watcher,
) {
	t.Helper()
	for deadline := time.After(5 * time.Second); ; {
		select {
		case ev := <-w.Events:
			if ev.Name == f.s.journal {
				f.m.onWatchEvent(context.Background(), f.s, ev)
				return
			}
		case <-deadline:
			t.Fatal("no watch event for the journal")
		}
	}
}

// drain discards queued watch events.
func drain(w *fsnotify.Watcher) {
	for {
		select {
		case <-w.Events:
		default:
			return
		}
	}
}

// placementsOf returns the logged place calls for journal.
func (f *f1Rig) placementsOf(
	t *testing.T,
	journal string,
) []string {
	t.Helper()
	var out []string
	for _, c := range placements(t, f.marker) {
		if argOf(c, "-path") == journal {
			out = append(out, c)
		}
	}
	return out
}

// successorAfter plays a successor's extension: once the n-th place call is logged, generation gen reports file and
// id with the file identity at the path then.
func (f *f1Rig) successorAfter(
	t *testing.T,
	n int,
	gen GenerationNumber,
	file string,
	id SessionID,
) {
	t.Helper()
	conn := f.s.conn
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(f.marker); err == nil && strings.Count(string(data), "\n") >= n {
				hello := ControlMessage{Op: OpHello, Generation: gen, Conn: conn, SessionFile: file, SessionID: id}
				if info, err := os.Stat(file); err == nil {
					v := identityOf(info)
					hello.FileID = strconv.FormatUint(v.Dev, 10) + ":" + strconv.FormatUint(v.Ino, 10)
				}
				f.m.Control.events <- hello
				return
			}
		}
	}()
}

// refuseA cuts journal A (the rig's) into its guarded refusal and the rig's own generation-2 successor.
func (f *f1Rig) refuseA(t *testing.T) unmetrecord.Version {
	t.Helper()
	first := f.s.gen
	f.sampleAndDecide(t)
	require.True(t, f.termed())
	require.NotSame(t, first, f.s.gen, "the refusal's successor took over")
	calls := f.placementsOf(t, f.journal)
	require.Len(t, calls, 1)
	stopped, err := unmetrecord.ParseVersion(argOf(calls[0], "-expect"))
	require.NoError(t, err)
	f.target.Store(&f1Target{gen: f.s.gen.Number, file: f.journal, id: "S"})
	return stopped
}

// switchTo sends the current generation's session_switch Hello for file and id, as stock does.
func (f *f1Rig) switchTo(
	t *testing.T,
	w *fsnotify.Watcher,
	file string,
	id SessionID,
) {
	t.Helper()
	f.target.Store(&f1Target{gen: f.s.gen.Number, file: file, id: id})
	require.NoError(t, f.m.onMessage(context.Background(), f.s, w, ControlMessage{Op: OpHello,
		Generation: f.s.gen.Number, Conn: f.s.conn, SessionFile: file, SessionID: id, FileID: fileID(t, file)}))
}

// ready delivers a readiness change and acts on the status it asks for, if any.
func (f *f1Rig) ready(t *testing.T) {
	t.Helper()
	require.NoError(t, f.m.onMessage(context.Background(), f.s, nil,
		ControlMessage{Op: OpChanged, Generation: f.s.gen.Number, Conn: f.s.conn}))
	f.dispatchPending(t)
}

// recordOf reads journal's durable unmet-bound record.
func (f *f1Rig) recordOf(
	t *testing.T,
	journal string,
) UnmetBound {
	t.Helper()
	return readUnmet(t, unmetrecord.Path(f.m.UnmetDir, canonicalJournal(journal)))
}

func TestF1RefusalEpisodesAreKeptPerAttachment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// switched refuses A above the ceiling, switches A→B→A on the same successor and returns the rig, the refused
	// stopped version, A's refusal record and a watcher of A's directory.
	switched := func(t *testing.T, modes ...string) (*f1Rig, unmetrecord.Version, UnmetBound, *fsnotify.Watcher) {
		t.Helper()
		f := newF1Rig(t, ceilingSize+1, modes...)
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		stopped := f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		require.Equal(t, UnmetOutstanding, refused.State)
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", int64(len(headerLine("B"))))
		f.switchTo(t, w, b, "B")
		f.switchTo(t, w, f.journal, "S")
		drain(w)
		return f, stopped, refused, w
	}
	t.Run("FA-01_FA-02_FA-03_FA-04_FA-05_FC-2", func(t *testing.T) {
		t.Parallel()
		f, stopped, refused, w := switched(t, "refuse", "refuse")
		successor := f.s.gen
		assert.Equal(t, UnmetOutstanding, f.recordOf(t, f.journal).State, "FA-01: A's record is not retired")

		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.fsEvent(t, w)

		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		got := f.recordOf(t, f.journal)
		assert.Equal(t, unmetrecord.VersionOf(info), got.Identity.Version, "FA-02: the append updates A's record")
		assert.Equal(t, refused.Episode, got.Episode, "FC-2: the original episode")
		assert.Equal(t, f.journal+".bak", got.Location, "FA-03: the refusal receipt's exact backup")
		assert.Equal(t, UnmetOutstanding, got.State)
		f.dispatchPending(t)
		f.ready(t)
		assert.Zero(t, f.signalsTo(t, successor), "FA-04: no retirement signal above the ceiling below the increment")
		assert.Len(t, f.placementsOf(t, f.journal), 1)

		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
		f.fsEvent(t, w)
		f.dispatchPending(t)

		calls := f.placementsOf(t, f.journal)
		require.Len(t, calls, 2, "FA-05: exactly one new attempt at the threshold")
		info, err = os.Lstat(f.journal)
		require.NoError(t, err)
		assert.Equal(t, unmetrecord.VersionOf(info).String(), argOf(calls[1], "-expect"),
			"FA-05: for exactly the grown stopped version")
	})
	t.Run("FA-03/backup control", func(t *testing.T) {
		t.Parallel()
		f, _, _, _ := switched(t, "other")
		assert.Equal(t, f.journal+".other", f.recordOf(t, f.journal).Location, "the backup is the receipt's, not a default")
	})
	t.Run("FA-06_FC-3", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, ceilingSize+1, "refuse", "refuse", "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		stopped := f.refuseA(t)
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", maintenanceSize+1)
		f.switchTo(t, w, b, "B")
		f.successorAfter(t, 2, f.s.gen.Number+1, b, "B")
		f.dispatchPending(t)
		require.Len(t, f.placementsOf(t, b), 1, "B is refused on its own")
		require.Equal(t, b, f.s.journal, "B's successor took over")
		f.switchTo(t, w, f.journal, "S")
		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		require.Equal(t, stopped, unmetrecord.VersionOf(info), "A is the untouched refused file itself")
		successor := f.s.gen
		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)
		f.ready(t)

		assert.Zero(t, f.signalsTo(t, successor), "FA-06: B's refusal does not rearm untouched A")
		assert.Len(t, f.placementsOf(t, f.journal), 1)
		drain(w)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.fsEvent(t, w)
		f.dispatchPending(t)
		f.ready(t)
		assert.Len(t, f.placementsOf(t, f.journal), 1, "FC-3: nor does A's growth below the increment")
		drain(w)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
		f.fsEvent(t, w)
		f.dispatchPending(t)
		assert.Len(t, f.placementsOf(t, f.journal), 2, "FC-3: one A attempt at exactly +100 MiB")
	})
	t.Run("FA-07_FB-1_FB-2", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse", "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		require.NoError(t, w.Add(f.dir))
		stopped := f.refuseA(t)
		successor := f.s.gen
		aside := f.journal + ".aside"
		drain(w)
		require.NoError(t, os.Rename(f.journal, aside))
		writeJournal(t, f.journal, "S", int64(len(headerLine("S"))))
		f.fsEvent(t, w)
		require.NoError(t, os.Rename(aside, f.journal))
		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		require.Equal(t, stopped, unmetrecord.VersionOf(info), "the original is back unchanged")
		drain(w)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize-1))
		f.fsEvent(t, w)
		f.dispatchPending(t)
		f.ready(t)

		assert.Zero(t, f.signalsTo(t, successor), "FA-07/FB-1: no retirement signal at N−1 after a path event")
		assert.Len(t, f.placementsOf(t, f.journal), 1, "FB-2: a path event did not rearm the refusal")
		assert.Same(t, successor, f.s.gen)
	})
	t.Run("FA-08", func(t *testing.T) {
		t.Parallel()
		// The predecessor's trap exits before the cut rig's own successor Hello can fire: a Hello now only follows a
		// logged launch, so the dispatch's return is the barrier for every launch attempt.
		f := newF1RigWith(t, "exit 0; ", maintenanceSize+1, "nobackup")
		f.successorOnLaunch(2, f.journal, "S")
		f.m.evaluate(ctx, f.s)
		require.NotZero(t, f.s.seq)
		err := f.m.onMessage(ctx, f.s, nil, f.next(t))
		require.Len(t, f.placementsOf(t, f.journal), 1)
		assert.ErrorAs(t, err, &PlaceUnprovenError{}, "a not_compactable receipt without a backup is unproven")
		assert.Empty(t, f.restoreLaunches(t), "no successor launch is attempted without a backup")
	})
	t.Run("FC-1", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse", "place")
		stopped := f.refuseA(t)
		require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
		f.successorAfter(t, 2, f.s.gen.Number+1, f.journal, "S")

		f.m.evaluate(ctx, f.s)
		f.dispatchPending(t)

		require.Len(t, f.placementsOf(t, f.journal), 2)
		got := f.recordOf(t, f.journal)
		assert.Equal(t, UnmetResolved, got.State, "the refusal is resolved by the verified replacement")
		assert.Equal(t, PlacePlaced.String(), got.Archive)
	})
	t.Run("RG-1/replacement while away", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", int64(len(headerLine("B"))))
		f.switchTo(t, w, b, "B")
		// While away, another file for the same session takes A's path.
		writeJournal(t, f.journal+".new", "S", int64(len(headerLine("S"))))
		require.NoError(t, os.Rename(f.journal+".new", f.journal))
		f.switchTo(t, w, f.journal, "S")

		got := f.recordOf(t, f.journal)
		assertRetiredAt(t, refused, got)
		// The replacement grows past the bound while busy: a wait of its own.
		f.target.Store(&f1Target{gen: f.s.gen.Number, file: f.journal, id: "S"})
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.m.evaluate(ctx, f.s)
		f.dispatchPendingBusy(t)
		got = f.recordOf(t, f.journal)
		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		assert.NotEqual(t, refused.Episode, got.Episode, "a new outstanding episode")
		assert.Equal(t, UnmetOutstanding, got.State)
		assert.Equal(t, unmetrecord.VersionOf(info), got.Identity.Version, "for the replacement")
		assert.Empty(t, got.Location, "without the old file's backup")
	})
	t.Run("RG-1/cold archival while away", func(t *testing.T) {
		t.Parallel()
		f := newF1Rig(t, maintenanceSize+1, "refuse")
		w, err := fsnotify.NewWatcher()
		require.NoError(t, err)
		defer w.Close()
		f.refuseA(t)
		refused := f.recordOf(t, f.journal)
		b := filepath.Join(f.dir, "b.jsonl")
		writeJournal(t, b, "B", int64(len(headerLine("B"))))
		f.switchTo(t, w, b, "B")
		// The cold owner archives A's exact refused version and puts a small bounded file in its place.
		writeJournal(t, f.journal+".new", "S", int64(len(headerLine("S"))))
		require.NoError(t, os.Rename(f.journal+".new", f.journal))
		info, err := os.Lstat(f.journal)
		require.NoError(t, err)
		changed, err := unmetrecord.Reconcile(f.m.UnmetDir, unmetrecord.ColdOutcome{Journal: refused.Identity.Journal,
			SessionID: "S", Version: refused.Identity.Version, Archive: "cold-replaced", Location: "/cold/a",
			Size: info.Size(), Episode: refused.Episode}, maintenanceSize)
		require.NoError(t, err)
		require.True(t, changed)
		cold := f.recordOf(t, f.journal)
		f.switchTo(t, w, f.journal, "S")
		assert.Equal(t, cold.Record, f.recordOf(t, f.journal).Record, "the cold tuple remains unchanged at return")
		f.target.Store(&f1Target{gen: f.s.gen.Number, file: f.journal, id: "S"})
		require.NoError(t, os.Truncate(f.journal, maintenanceSize+28))
		f.m.evaluate(ctx, f.s)
		f.dispatchPendingBusy(t)

		got := f.recordOf(t, f.journal)
		assert.NotEqual(t, refused.Episode, got.Episode, "the regrowth is reported as a new episode")
		assert.Equal(t, UnmetOutstanding, got.State)
		info, err = os.Lstat(f.journal)
		require.NoError(t, err)
		assert.Equal(t, unmetrecord.VersionOf(info), got.Identity.Version)
		assert.Empty(t, got.Location)
	})
	for name, mode := range map[string]string{"RG-2/no backup": "conflict", "RG-2/own backup": "conflict-backup"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newF1Rig(t, maintenanceSize+1, "refuse", mode)
			stopped := f.refuseA(t)
			refused := f.recordOf(t, f.journal)
			require.NoError(t, os.Truncate(f.journal, stopped.Size+maintenanceSize))
			f.m.evaluate(ctx, f.s)
			f.dispatchPending(t)
			calls := f.placementsOf(t, f.journal)
			require.Len(t, calls, 2)

			got := f.recordOf(t, f.journal)
			assert.Equal(t, UnmetOutstanding, got.State)
			assert.Equal(t, PlaceConflict.String(), got.Archive)
			assert.Equal(t, argOf(calls[1], "-expect"), got.Identity.Version.String(), "the attempt's checked version")
			assert.Equal(t, unmetrecord.ContinuationNone, got.Continuation)
			want := ""
			if mode == "conflict-backup" {
				want = f.journal + ".cbak"
			}
			assert.Equal(t, want, got.Location, "exactly the conflict's own reported backup")
			assert.NotEqual(t, refused.Episode, got.Episode, "this attempt's own episode")
		})
	}
}

// dispatchPendingBusy answers a pending status request as a running turn and acts on it.
func (f *f1Rig) dispatchPendingBusy(t *testing.T) {
	t.Helper()
	if f.s.seq == 0 {
		return
	}
	msg := f.next(t)
	msg.Idle = false
	f.settled(t, f.m.onMessage(context.Background(), f.s, nil, msg))
}
