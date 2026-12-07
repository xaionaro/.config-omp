// Package unmetrecord is the one durable unmet-bound record shared by its two writers: omp-hosted, which opens and
// updates an episode while it watches a live hosted journal, and session-archive, which reconciles that episode when
// its guarded cold archival commits for the exact same journal version. A record is keyed by the canonical journal
// path; every read-compare-write holds the records directory's lock, so the writers never lose each other's update,
// and an episode is only ever updated by its own identity, never overwritten by an older one.
package unmetrecord

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// recordSuffix ends a record's file name.
	//
	// Example: "h%p%x.jsonl.unmet.json".
	recordSuffix = ".unmet.json"

	// dirInState is the records' directory below the user's state directory.
	//
	// Example: ~/.local/state/omp-hosted/unmet.
	dirInState = "omp-hosted/unmet"

	// lockName is the records directory's lock file.
	//
	// Example: ~/.local/state/omp-hosted/unmet/.lock.
	lockName = ".lock"

	// dirPerm is the records directory's mode.
	//
	// Example: 0o700.
	dirPerm = 0o700

	// filePerm is a record's and the lock's mode.
	//
	// Example: 0o600.
	filePerm = 0o600
)

// State is where a record stands.
//
// Example: Outstanding.
type State string

const (
	// Outstanding is a bound not met yet.
	//
	// Example: a busy active goal at 150 MiB.
	Outstanding State = "outstanding"
	// Resolved is a bound met by a proven outcome.
	//
	// Example: placed at 4 MiB.
	Resolved State = "resolved"
	// Retired is a watch that ended without a claim about the bound (a session switch).
	//
	// Example: the user switched to another session.
	Retired State = "retired"
)

// Kind names how an episode ended or was last attempted.
//
// Example: KindRestart.
type Kind string

const (
	// KindQuiet is a cut at a quiet point.
	//
	// Example: "resolved:quiet".
	KindQuiet Kind = "resolved:quiet"
	// KindCeiling is the forced cut at the ceiling.
	//
	// Example: "resolved:ceiling".
	KindCeiling Kind = "resolved:ceiling"
	// KindRestart is a generation that exited, after which the stopped journal was archived (by the host or cold).
	//
	// Example: "resolved:restart".
	KindRestart Kind = "resolved:restart"
	// KindGoalLeft is a goal that left, after which the base route bounded the journal.
	//
	// Example: "resolved:goal-left".
	KindGoalLeft Kind = "resolved:goal-left"
)

// Version is a file version: device, inode, size and modification time.
//
// Example: Version{Dev: 2049, Ino: 12, Size: 157286400, ModNs: 1765000000000000000}.
type Version struct {
	Dev   uint64 `json:"dev"`
	Ino   uint64 `json:"ino"`
	Size  int64  `json:"size"`
	ModNs int64  `json:"modNs"`
}

// VersionOf returns info's version.
//
// Example: v := VersionOf(info).
func VersionOf(info os.FileInfo) Version {
	v := Version{Size: info.Size(), ModNs: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		v.Dev, v.Ino = st.Dev, st.Ino
	}
	return v
}

// Identity binds a record to one generation's journal, session, native goal and the journal version its latest
// evidence saw.
//
// Example: Identity{Generation: 2, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"}.
type Identity struct {
	Generation int     `json:"generation"`
	Journal    string  `json:"journal"`
	SessionID  string  `json:"sessionId"`
	GoalID     string  `json:"goalId"`
	Version    Version `json:"version"`
}

// Record is one journal's unmet-bound episode.
//
// Example: Record{Identity: id, State: Outstanding, Since: now, Reason: "session busy"}.
type Record struct {
	Identity    Identity  `json:"identity"`
	State       State     `json:"state"`
	Since       time.Time `json:"sinceUTC"`
	EntrySize   int64     `json:"entrySize"`
	CurrentSize int64     `json:"currentSize"`
	Reason      string    `json:"reason"`
	Kind        Kind      `json:"kind,omitempty"`
	// Archive is the last archive outcome, as its owner names it.
	Archive string `json:"archive"`
	// Location is where the archive outcome left the original, when known.
	Location     string `json:"location,omitempty"`
	Continuation string `json:"continuation,omitempty"`
}

// Dir returns the records' directory: $XDG_STATE_HOME/omp-hosted/unmet, else ~/.local/state/omp-hosted/unmet.
//
// Example: dir, err := Dir().
func Dir() (string, error) {
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		return filepath.Join(state, dirInState), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", dirInState), nil
}

// Path returns journal's record file in dir, named after the journal's whole path, so equal base names in different
// project stores never share a record.
//
// Example: path := Path(dir, "/h/p/x.jsonl").
func Path(
	dir string,
	journal string,
) string {
	return filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(journal, "/"), "/", "%")+recordSuffix)
}

// Update runs change on journal's current record (nil when there is none) while holding dir's lock and writes the
// record it returns atomically; a nil result writes nothing.
//
// Example: err := Update(dir, journal, func(cur *Record) *Record { ... }).
func Update(
	dir string,
	journal string,
	change func(cur *Record) *Record,
) (_err error) {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return err
	}
	defer func() { _err = errors.Join(_err, lock.Close()) }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	cur, err := read(Path(dir, journal))
	if err != nil {
		return err
	}
	next := change(cur)
	if next == nil {
		return nil
	}
	return write(Path(dir, journal), next)
}

// read returns the record at path, or nil when there is none.
//
// Example: r, err := read(path).
func read(path string) (*Record, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// write replaces the record at path atomically: a private temp file beside it renamed over it.
//
// Example: err := write(path, r).
func write(
	path string,
	r *Record,
) (_err error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() {
		if _err != nil {
			_err = errors.Join(_err, os.Remove(tmp.Name()))
		}
	}()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ColdOutcome is a guarded cold archival that committed for one exact journal version.
//
// Example: ColdOutcome{Journal: p, SessionID: "S", Version: v, Archive: "cold-moved", Location: dst, Size: 0}.
type ColdOutcome struct {
	Journal   string
	SessionID string
	// Version is the checked pre-publication version of the journal the archival acted on.
	Version Version
	// Archive names the outcome: "cold-moved" or "cold-replaced".
	Archive  string
	Location string
	// Size is the journal's size at its path afterwards; zero when it moved away.
	Size int64
}

// Reconcile records a committed cold archival on the matching episode only: the record must exist, still be
// outstanding or retired, and name the same journal, session ID and journal version; it resolves when the journal
// moved away or its replacement is within limit. Anything else leaves the record untouched. It reports whether it
// changed the record.
//
// Example: changed, err := Reconcile(dir, outcome, 100<<20).
func Reconcile(
	dir string,
	o ColdOutcome,
	limit int64,
) (bool, error) {
	changed := false
	err := Update(dir, o.Journal, func(cur *Record) *Record {
		if cur == nil || cur.State == Resolved || cur.Identity.Journal != o.Journal ||
			cur.Identity.SessionID != o.SessionID || cur.Identity.Version != o.Version {
			return nil
		}
		next := *cur
		next.Kind, next.Archive, next.Location, next.CurrentSize = KindRestart, o.Archive, o.Location, o.Size
		if o.Size <= limit {
			next.State = Resolved
		}
		changed = true
		return &next
	})
	return changed, err
}
