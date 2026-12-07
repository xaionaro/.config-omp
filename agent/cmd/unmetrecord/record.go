// Package unmetrecord is the one durable unmet-bound record shared by its two writers: omp-hosted, which opens and
// updates an episode while it watches a live hosted journal, and session-archive, which reconciles that episode when
// its guarded cold archival commits for the exact same journal version. A record is keyed by the canonical journal
// path; every read-compare-write holds the records directory's lock, so the writers never lose each other's update,
// and an episode is only ever updated by its own identity, never overwritten by an older one.
package unmetrecord

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

// State is where a record stands: a closed set, written as its JSON name.
//
// Example: Outstanding.
type State uint8

const (
	// The zero State is no state; it is never written.
	_ State = iota
	// Outstanding is a bound not met yet.
	//
	// Example: a busy active goal at 150 MiB.
	Outstanding
	// Resolved is a bound met by a proven outcome.
	//
	// Example: placed at 4 MiB.
	Resolved
	// Retired is a watch that ended without a claim about the bound (a session switch).
	//
	// Example: the user switched to another session.
	Retired
)

// Kind names how an episode ended or was last attempted: a closed set, written as its JSON name; the zero Kind is
// none and is omitted.
//
// Example: KindRestart.
type Kind uint8

const (
	// KindNone is no resolution kind.
	//
	// Example: an outstanding record.
	KindNone Kind = iota
	// KindQuiet is a cut at a quiet point.
	//
	// Example: "resolved:quiet".
	KindQuiet
	// KindCeiling is the forced cut at the ceiling.
	//
	// Example: "resolved:ceiling".
	KindCeiling
	// KindRestart is a generation that exited, after which the stopped journal was archived (by the host or cold).
	//
	// Example: "resolved:restart".
	KindRestart
	// KindGoalLeft is a goal that left, after which the base route bounded the journal.
	//
	// Example: "resolved:goal-left".
	KindGoalLeft
)

// Continuation is what became of the goal after a goal cut: a closed set, written as its JSON name; the zero
// Continuation is none and is omitted.
//
// Example: ContinuationGated.
type Continuation uint8

const (
	// ContinuationNone is no goal continuation attempted.
	//
	// Example: a restart resolution.
	ContinuationNone Continuation = iota
	// ContinuationAdmitted is the same goal's first native continuation turn started on the resumed branch. It
	// claims no provider success.
	//
	// Example: "admitted".
	ContinuationAdmitted
	// ContinuationGated is the same goal resumed into stock's budget gate, with no run claimed.
	//
	// Example: "gated".
	ContinuationGated
	// ContinuationFailed is an activation that failed or stayed ambiguous; it is never retried.
	//
	// Example: "failed".
	ContinuationFailed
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

// Generation numbers a hosted session's stock generations from 1.
//
// Example: Generation(2) is the first successor.
type Generation int

// SessionID is stock's session ID, as its journal header names it.
//
// Example: SessionID("01a2b3c4-...").
type SessionID string

// GoalID is stock's native goal ID; empty is no goal.
//
// Example: GoalID("g-1").
type GoalID string

// Identity binds a record to one generation's journal, session, native goal and the journal version its latest
// evidence saw.
//
// Example: Identity{Generation: 2, Journal: "/h/p/x.jsonl", SessionID: "S", GoalID: "G"}.
type Identity struct {
	Generation Generation `json:"generation"`
	Journal    string     `json:"journal"`
	SessionID  SessionID  `json:"sessionId"`
	GoalID     GoalID     `json:"goalId"`
	Version    Version    `json:"version"`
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
	Location string `json:"location,omitempty"`
	// Continuation is what became of the goal after a goal cut; ContinuationNone is omitted.
	Continuation Continuation `json:"continuation,omitempty"`
	// Episode tells this record's episode from an earlier or later one for the same journal and version; a random
	// nonce set when the episode began.
	Episode string `json:"episode"`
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

// Path returns journal's record file in dir, named by the SHA-256 of the journal's whole path: a fixed length
// however long the path, and equal base names in different project stores never share a record. The record
// itself names the full path, which every read checks.
//
// Example: path := Path(dir, "/h/p/x.jsonl").
func Path(
	dir string,
	journal string,
) string {
	sum := sha256.Sum256([]byte(journal))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+recordSuffix)
}

// NewEpisode returns a fresh episode nonce.
//
// Example: r.Episode = NewEpisode().
func NewEpisode() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails on Linux.
	return hex.EncodeToString(b[:])
}

// Update runs change on journal's current record (nil when there is none) while holding dir's lock and writes the
// record it returns atomically; a nil result writes nothing. The lock is tried once: a held lock is a
// ContentionError, never a wait.
//
// Example: err := Update(dir, journal, func(cur *Record) *Record { ... }).
func Update(
	dir string,
	journal string,
	change func(cur *Record) *Record,
) error {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	return update(dir, journal, change)
}

// update is Update in an existing dir.
//
// Example: err := update(dir, journal, change).
func update(
	dir string,
	journal string,
	change func(cur *Record) *Record,
) (_err error) {
	// A child forked while the lock descriptor is open would hold the lock until its exec closes it, and the
	// nonblocking attempt below would see that as contention: no fork in this process while it is open.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	lock, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return err
	}
	defer func() { _err = errors.Join(_err, lock.Close()) }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ContentionError{Dir: dir}
		}
		return err
	}
	cur, err := read(Path(dir, journal))
	if err != nil {
		return err
	}
	if cur != nil && cur.Identity.Journal != journal {
		return ForeignRecordError{Journal: journal, Recorded: cur.Identity.Journal}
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

// ColdArchivePrefix begins the archive name of every cold outcome ("cold-moved", "cold-replaced").
//
// Example: strings.HasPrefix(r.Archive, ColdArchivePrefix).
const ColdArchivePrefix = "cold-"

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
	// Episode, when set, is the record episode captured before the archival's final guard.
	Episode string
}

// Reconcile records a committed cold archival on the matching episode only: the record must exist, still be
// outstanding or retired, and name the same journal, session ID, journal version and captured episode (an empty capture matches nothing);
// without a record it creates nothing, not even the directory or its lock; it resolves when the journal
// moved away or its replacement is within limit. Anything else leaves the record untouched. It reports whether it
// changed the record.
//
// Example: changed, err := Reconcile(dir, outcome, 100<<20).
func Reconcile(
	dir string,
	o ColdOutcome,
	limit int64,
) (bool, error) {
	if _, err := os.Stat(Path(dir, o.Journal)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	changed := false
	err := update(dir, o.Journal, func(cur *Record) *Record {
		if cur == nil || (cur.State != Outstanding && cur.State != Retired) || cur.Identity.Journal != o.Journal ||
			cur.Identity.SessionID != SessionID(o.SessionID) || cur.Identity.Version != o.Version ||
			o.Episode == "" || cur.Episode != o.Episode {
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

// ContentionError is a record update that found dir's lock held: the update did not happen and can be retried.
//
// Example: ContentionError{Dir: "/s/omp-hosted/unmet"}.
type ContentionError struct {
	Dir string
}

// Error names the directory.
//
// Example: `unmet records in "/s/u" are being updated by another process`.
func (e ContentionError) Error() string {
	return "unmet records in " + strconv.Quote(e.Dir) + " are being updated by another process"
}

// ForeignRecordError is a record file that names another journal than the one it was read for.
//
// Example: ForeignRecordError{Journal: "/h/p/x.jsonl", Recorded: "/h/q/x.jsonl"}.
type ForeignRecordError struct {
	Journal  string
	Recorded string
}

// Error names both journals.
//
// Example: `the record for "/h/p/x.jsonl" names "/h/q/x.jsonl"`.
func (e ForeignRecordError) Error() string {
	return "the record for " + strconv.Quote(e.Journal) + " names " + strconv.Quote(e.Recorded)
}

// EpisodeOf reads journal's current record without locking or creating anything and returns its episode; found is
// false without a record.
//
// Example: episode, found, err := EpisodeOf(dir, journal).
func EpisodeOf(
	dir string,
	journal string,
) (string, bool, error) {
	r, err := read(Path(dir, journal))
	if err != nil || r == nil {
		return "", false, err
	}
	if r.Identity.Journal != journal {
		return "", false, ForeignRecordError{Journal: journal, Recorded: r.Identity.Journal}
	}
	return r.Episode, true, nil
}

// String writes v as dev:ino:size:mtime-ns, the form placement receipts carry.
//
// Example: Version{Dev: 2049, Ino: 12, Size: 4, ModNs: 5}.String() is "2049:12:4:5".
func (v Version) String() string {
	return strconv.FormatUint(v.Dev, 10) + ":" + strconv.FormatUint(v.Ino, 10) + ":" +
		strconv.FormatInt(v.Size, 10) + ":" + strconv.FormatInt(v.ModNs, 10)
}

// ParseVersion reads a Version written by String; anything else is a VersionTextError.
//
// Example: v, err := ParseVersion("2049:12:4:5").
func ParseVersion(text string) (Version, error) {
	parts := strings.Split(text, ":")
	if len(parts) != 4 {
		return Version{}, VersionTextError{Text: text}
	}
	dev, errDev := strconv.ParseUint(parts[0], 10, 64)
	ino, errIno := strconv.ParseUint(parts[1], 10, 64)
	size, errSize := strconv.ParseInt(parts[2], 10, 64)
	mod, errMod := strconv.ParseInt(parts[3], 10, 64)
	if errors.Join(errDev, errIno, errSize, errMod) != nil || ino == 0 {
		return Version{}, VersionTextError{Text: text}
	}
	return Version{Dev: dev, Ino: ino, Size: size, ModNs: mod}, nil
}

// VersionTextError is text that is no dev:ino:size:mtime-ns version.
//
// Example: VersionTextError{Text: "12:"}.
type VersionTextError struct {
	Text string
}

// Error quotes the text.
//
// Example: `not a file version: "12:"`.
func (e VersionTextError) Error() string {
	return "not a file version: " + strconv.Quote(e.Text)
}

// stateNames are the states' JSON names.
//
// Example: stateNames[Outstanding] is "outstanding".
var stateNames = map[State]string{Outstanding: "outstanding", Resolved: "resolved", Retired: "retired"}

// kindNames are the kinds' JSON names.
//
// Example: kindNames[KindRestart] is "resolved:restart".
var kindNames = map[Kind]string{
	KindNone: "", KindQuiet: "resolved:quiet", KindCeiling: "resolved:ceiling", KindRestart: "resolved:restart",
	KindGoalLeft: "resolved:goal-left",
}

// continuationNames are the continuations' JSON names.
//
// Example: continuationNames[ContinuationGated] is "gated".
var continuationNames = map[Continuation]string{
	ContinuationNone: "", ContinuationAdmitted: "admitted", ContinuationGated: "gated", ContinuationFailed: "failed",
}

// String returns c's JSON name; ContinuationNone is "".
//
// Example: ContinuationAdmitted.String() is "admitted".
func (c Continuation) String() string {
	return continuationNames[c]
}

// MarshalText writes c's JSON name; a continuation outside the set is an UnknownValueError.
//
// Example: json.Marshal(ContinuationFailed) is `"failed"`.
func (c Continuation) MarshalText() ([]byte, error) {
	name, ok := continuationNames[c]
	if !ok {
		return nil, UnknownValueError{Kind: "continuation", Value: strconv.Itoa(int(c))}
	}
	return []byte(name), nil
}

// UnmarshalText reads a continuation's JSON name; any other is an UnknownValueError.
//
// Example: json.Unmarshal([]byte(`"gated"`), &c) sets ContinuationGated.
func (c *Continuation) UnmarshalText(text []byte) error {
	for continuation, name := range continuationNames {
		if name == string(text) {
			*c = continuation
			return nil
		}
	}
	return UnknownValueError{Kind: "continuation", Value: string(text)}
}

// String returns s's JSON name.
//
// Example: Outstanding.String() is "outstanding".
func (s State) String() string {
	return stateNames[s]
}

// MarshalText writes s's JSON name; a state outside the set is an UnknownValueError.
//
// Example: json.Marshal(Retired) is `"retired"`.
func (s State) MarshalText() ([]byte, error) {
	name, ok := stateNames[s]
	if !ok {
		return nil, UnknownValueError{Kind: "state", Value: strconv.Itoa(int(s))}
	}
	return []byte(name), nil
}

// UnmarshalText reads a state's JSON name; any other is an UnknownValueError.
//
// Example: json.Unmarshal([]byte(`"retired"`), &s) sets Retired.
func (s *State) UnmarshalText(text []byte) error {
	for state, name := range stateNames {
		if name == string(text) {
			*s = state
			return nil
		}
	}
	return UnknownValueError{Kind: "state", Value: string(text)}
}

// String returns k's JSON name; KindNone is "".
//
// Example: KindRestart.String() is "resolved:restart".
func (k Kind) String() string {
	return kindNames[k]
}

// MarshalText writes k's JSON name; a kind outside the set is an UnknownValueError.
//
// Example: json.Marshal(KindQuiet) is `"resolved:quiet"`.
func (k Kind) MarshalText() ([]byte, error) {
	name, ok := kindNames[k]
	if !ok {
		return nil, UnknownValueError{Kind: "kind", Value: strconv.Itoa(int(k))}
	}
	return []byte(name), nil
}

// UnmarshalText reads a kind's JSON name; any other is an UnknownValueError.
//
// Example: json.Unmarshal([]byte(`"resolved:quiet"`), &k) sets KindQuiet.
func (k *Kind) UnmarshalText(text []byte) error {
	for kind, name := range kindNames {
		if name == string(text) {
			*k = kind
			return nil
		}
	}
	return UnknownValueError{Kind: "kind", Value: string(text)}
}

// UnknownValueError is a record value outside its closed set.
//
// Example: UnknownValueError{Kind: "state", Value: "bogus"}.
type UnknownValueError struct {
	Kind  string
	Value string
}

// Error names the set and the value.
//
// Example: `unknown state "bogus"`.
func (e UnknownValueError) Error() string {
	return "unknown " + e.Kind + " " + strconv.Quote(e.Value)
}
