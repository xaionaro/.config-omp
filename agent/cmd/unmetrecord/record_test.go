package unmetrecord

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// outstanding writes an outstanding episode for journal at version v and returns it.
func outstanding(
	t *testing.T,
	dir string,
	journal string,
	v Version,
) Record {
	t.Helper()
	r := Record{
		Identity: Identity{Generation: 1, Journal: journal, SessionID: "S", Version: v},
		State:    Outstanding, Since: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), Reason: "busy",
		Continuation: ContinuationFailed, Episode: "e1",
	}
	if err := Update(dir, journal, func(*Record) *Record { return &r }); err != nil {
		t.Fatal(err)
	}
	return r
}

// load reads journal's record.
func load(
	t *testing.T,
	dir string,
	journal string,
) *Record {
	t.Helper()
	r, err := read(Path(dir, journal))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReconcileTouchesOnlyTheExactEpisode(t *testing.T) {
	t.Parallel()
	v := Version{Dev: 1, Ino: 2, Size: 150 << 20, ModNs: 3}
	moved := ColdOutcome{Journal: "/h/p/x.jsonl", SessionID: "S", Version: v, Archive: "cold-moved", Location: "/b/x"}
	for name, tc := range map[string]struct {
		outcome  ColdOutcome
		changed  bool
		resolved bool
	}{
		"exact version moved":         {moved, true, true},
		"exact version replaced":      {ColdOutcome{Journal: moved.Journal, SessionID: "S", Version: v, Archive: "cold-replaced", Size: 4 << 20}, true, true},
		"replacement still too large": {ColdOutcome{Journal: moved.Journal, SessionID: "S", Version: v, Archive: "cold-replaced", Size: 101 << 20}, true, false},
		"different version":           {ColdOutcome{Journal: moved.Journal, SessionID: "S", Version: Version{Dev: 1, Ino: 2, Size: 160 << 20, ModNs: 4}, Archive: "cold-moved"}, false, false},
		"different session":           {ColdOutcome{Journal: moved.Journal, SessionID: "T", Version: v, Archive: "cold-moved"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			before := outstanding(t, dir, moved.Journal, v)

			o := tc.outcome
			o.Episode = before.Episode
			changed, err := Reconcile(dir, o, 100<<20)

			if err != nil {
				t.Fatal(err)
			}
			got := load(t, dir, moved.Journal)
			if changed != tc.changed || (got.State == Resolved) != tc.resolved {
				t.Fatalf("changed=%v state=%s, want changed=%v resolved=%v", changed, got.State, tc.changed, tc.resolved)
			}
			if !got.Since.Equal(before.Since) || got.Continuation != before.Continuation {
				t.Fatalf("the episode's sinceUTC and continuation result must survive: %+v", got)
			}
			if !tc.changed && *got != before {
				t.Fatalf("an unmatched outcome must leave the record unchanged: %+v", got)
			}
		})
	}
}

func TestReconcileWithoutARecordWritesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	changed, err := Reconcile(dir, ColdOutcome{Journal: "/h/p/x.jsonl", SessionID: "S"}, 100<<20)

	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := os.Stat(Path(dir, "/h/p/x.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("no record may be created: %v", err)
	}
}

func TestVersionOfReadsTheFileIdentity(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/x"
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := VersionOf(info); v.Ino == 0 || v.Size != 1 {
		t.Fatalf("an os.Stat result must give device and inode: %+v", v)
	}
}

// must fails t on err.
func must(
	t *testing.T,
	err error,
) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRecordKeysStayShortAndExact(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	long := "/h/" + strings.Repeat("p", 194) + "/" + strings.Repeat("j", 57) + ".jsonl"
	other := "/h/" + strings.Repeat("p", 194) + "%" + strings.Repeat("j", 57) + ".jsonl"
	for _, journal := range []string{long, other} {
		must(t, Update(dir, journal, func(*Record) *Record {
			return &Record{Identity: Identity{Journal: journal}, State: Outstanding, Episode: NewEpisode()}
		}))
	}
	for _, journal := range []string{long, other} {
		r, err := read(Path(dir, journal))
		must(t, err)
		if r == nil || r.Identity.Journal != journal {
			t.Fatalf("a valid long path keeps its own record; got %+v", r)
		}
	}
	if n := len(filepath.Base(Path(dir, long))); n >= 80 {
		t.Fatalf("record name is %d bytes", n)
	}
}

func TestReconcileCreatesNothingAndNeverWaits(t *testing.T) {
	t.Parallel()
	absent := filepath.Join(t.TempDir(), "state")
	changed, err := Reconcile(absent, ColdOutcome{Journal: "/h/p/x.jsonl"}, 1)
	must(t, err)
	if _, statErr := os.Stat(absent); changed || !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatal("a cold run without a record must create no state")
	}

	dir := t.TempDir()
	journal := "/h/p/x.jsonl"
	must(t, Update(dir, journal, func(*Record) *Record {
		return &Record{Identity: Identity{Journal: journal, SessionID: "S"}, State: Outstanding, Episode: "e1"}
	}))
	lock, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR, 0)
	must(t, err)
	defer lock.Close()
	must(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	if _, err := Reconcile(dir, ColdOutcome{Journal: journal, SessionID: "S"}, 1); !errors.As(err, &ContentionError{}) {
		t.Fatalf("a held lock is reported, not waited on; got %v", err)
	}
	must(t, unix.Flock(int(lock.Fd()), unix.LOCK_UN))
	if changed, err := Reconcile(dir, ColdOutcome{Journal: journal, SessionID: "S", Episode: "e2"}, 1); err != nil || changed {
		t.Fatalf("a later episode for the same version is not this one: %v %v", changed, err)
	}
	if changed, err := Reconcile(dir, ColdOutcome{Journal: journal, SessionID: "S", Episode: "e1"}, 1); err != nil || !changed {
		t.Fatalf("the captured episode resolves: %v %v", changed, err)
	}
}

func TestReconcileNeedsACapturedEpisode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v := Version{Dev: 1, Ino: 2, Size: 150 << 20, ModNs: 3}
	outstanding(t, dir, "/h/p/x.jsonl", v)

	changed, err := Reconcile(dir, ColdOutcome{Journal: "/h/p/x.jsonl", SessionID: "S", Version: v,
		Archive: "cold-moved"}, 100<<20)

	if err != nil || changed {
		t.Fatalf("changed=%v err=%v: a cold outcome without its captured episode resolves nothing", changed, err)
	}
}

func TestAnUnknownStateIsADecodeError(t *testing.T) {
	t.Parallel()
	for _, data := range []string{
		`{"state":"bogus","episode":"e"}`,
		`{"state":"outstanding","kind":"resolved:bogus","episode":"e"}`,
	} {
		var r Record
		if err := json.Unmarshal([]byte(data), &r); err == nil {
			t.Errorf("%s decoded as %+v", data, r)
		}
	}
	var r Record
	if err := json.Unmarshal([]byte(`{"state":"retired","kind":"resolved:quiet","episode":"e"}`), &r); err != nil ||
		r.State != Retired || r.Kind != KindQuiet {
		t.Fatalf("a known record: %+v %v", r, err)
	}
}
