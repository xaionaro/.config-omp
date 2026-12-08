package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// fileVersion identifies one version of a path's file: device, inode, full mode and type, size, and exact mtime and
// ctime. Equal versions are this tool's witness that nothing replaced or rewrote the file between two observations;
// an in-place rewrite that restores size and mtime still moves the ctime.
//
// Example: v0 != v1 means the file changed since v0 was taken.
type fileVersion struct {
	Dev  uint64
	Ino  uint64
	Mode uint32
	Size int64
	Mtim syscall.Timespec
	Ctim syscall.Timespec
}

// ModTime returns the version's mtime.
//
// Example: a.Now.Sub(v.ModTime()) < activeWindow.
func (v fileVersion) ModTime() time.Time {
	return time.Unix(v.Mtim.Unix())
}

// IsRegular reports whether the version is a regular file.
//
// Example: v.IsRegular() is false for a directory or symlink.
func (v fileVersion) IsRegular() bool {
	return v.Mode&syscall.S_IFMT == syscall.S_IFREG
}

// versionOf converts path's stat result into a fileVersion; a result without syscall.Stat_t is a StatTypeError,
// since its absence is no witness of equality.
//
// Example: v, err := versionOf(path, info).
func versionOf(
	path string,
	info fs.FileInfo,
) (fileVersion, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileVersion{}, StatTypeError{Path: path}
	}
	return fileVersion{Dev: st.Dev, Ino: st.Ino, Mode: st.Mode, Size: st.Size, Mtim: st.Mtim, Ctim: st.Ctim}, nil
}

// statVersion returns the version of path itself, a final symlink not followed.
//
// Example: v, err := statVersion("/s/p/x.jsonl").
func statVersion(path string) (fileVersion, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileVersion{}, err
	}
	return versionOf(path, info)
}

// stillChecked reports whether path is still the file of checked version v by inode, device, size, mtime and ctime,
// the identity a checked copy rechecks after reading: a writer that rewrote or replaced it changes one of them.
//
// Example: if ok, err := stillChecked(e.Path, e.Version); !ok { the copy is not of the checked bytes }.
func stillChecked(
	path string,
	v fileVersion,
) (bool, error) {
	after, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	st, ok := after.Sys().(*syscall.Stat_t)
	return ok && st.Ino == v.Ino && st.Dev == v.Dev && after.Size() == v.Size && after.ModTime().Equal(v.ModTime()) &&
		st.Ctim == v.Ctim, nil
}

const (
	// shrinkBackupMarker is in every omp-shrinker backup name `<transcript>.shrink-<n>.bak`; omp never opens those.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupMarker = ".shrink-"

	// shrinkBackupSuffix ends every omp-shrinker backup name.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupSuffix = ".bak"
)

// fileRole is a non-transcript classification for this tool: what it does with a file it will not treat as a
// transcript, decided by type and name for the reserved roles and by content for roleOrdinary.
//
// Example: roleShrinkBackup for "x.jsonl.shrink-1.bak".
type fileRole int

const (
	// roleNonRegular is a directory, symlink or other non-regular file.
	//
	// Example: "<project>/<stem>/".
	roleNonRegular fileRole = iota
	// roleCandidate is the archiver's own candidate temp file, never a session file.
	//
	// Example: ".x.jsonl.session-archive-1.tmp".
	roleCandidate
	// roleShrinkBackup is an omp-shrinker backup, which omp never opens or leases.
	//
	// Example: "x.jsonl.shrink-1.bak".
	roleShrinkBackup
	// roleOrdinary is a regular file whose content was read and holds no session header, whatever its name.
	//
	// Example: "<stem>/changes.jsonl", "<stem>/local/7.log" holding a spilled output.
	roleOrdinary
)

// fileClass is the Store's one final classification of a store file, shared by ancestry, group scope and `big`:
// exactly one alternative, a fileRole or a transcriptClass, which only a parsed session header yields.
//
// Example: c, err := classifyEntry(e); h, ok := c.Transcript().
type fileClass interface {
	// Transcript returns the session header when the file is a transcript.
	//
	// Example: if h, ok := c.Transcript(); ok { ids = append(ids, h.ID) }.
	Transcript() (transcriptHeader, bool)
}

// Transcript reports that a file with a role is no transcript.
//
// Example: roleOrdinary.Transcript() is (transcriptHeader{}, false).
func (r fileRole) Transcript() (transcriptHeader, bool) {
	return transcriptHeader{}, false
}

// transcriptClass classifies a file as a transcript; classifyOpened builds it only from a parsed header, which always
// has an id, and its zero value claims no transcript.
//
// Example: transcriptClass{header: *h}.
type transcriptClass struct {
	header transcriptHeader
}

// Transcript returns the file's session header.
//
// Example: h, ok := c.Transcript().
func (c transcriptClass) Transcript() (transcriptHeader, bool) {
	return c.header, c.header.ID != ""
}

// isShrinkBackupName reports whether name is an omp-shrinker backup name.
//
// Example: isShrinkBackupName("x.jsonl.shrink-1.bak") is true.
func isShrinkBackupName(name string) bool {
	return strings.Contains(name, shrinkBackupMarker) && strings.HasSuffix(name, shrinkBackupSuffix)
}

// reservedRole returns the role a file has before any read, by its type and name, or false when its content
// decides; the candidate rule takes precedence over the shrink rule.
//
// Example: reservedRole(true, "x.jsonl.shrink-1.bak") is (roleShrinkBackup, true).
func reservedRole(
	regular bool,
	name string,
) (fileRole, bool) {
	switch {
	case !regular:
		return roleNonRegular, true
	case isCandidateName(name):
		return roleCandidate, true
	case isShrinkBackupName(name):
		return roleShrinkBackup, true
	default:
		return 0, false
	}
}

// classifyEntry classifies an observed entry; its recorded version is the type witness, and a file whose content
// decides is opened only if it is still that version at the open (openEntry).
//
// Example: c, err := classifyEntry(groupEntry{Path: "/s/q/m.txt", Version: v}).
func classifyEntry(e groupEntry) (fileClass, error) {
	if role, reserved := reservedRole(e.Version.IsRegular(), filepath.Base(e.Path)); reserved {
		return role, nil
	}
	f, err := openEntry(e)
	if err != nil {
		return nil, err
	}
	return classifyOpened(f, e.Version, e.Path)
}

// classifyVertex classifies an ancestry vertex, a file the sessions walk saw as regular; its content is read only if
// the opened file is regular (openRegular).
//
// Example: c, err := classifyVertex("/s/q/m.txt").
func classifyVertex(path string) (fileClass, error) {
	if role, reserved := reservedRole(true, filepath.Base(path)); reserved {
		return role, nil
	}
	f, v, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	return classifyOpened(f, v, path)
}

// classifyOpened classifies the opened regular file path, at version opened (readHeader), and closes it exactly
// once. A change detected while reading is returned bare when the Close succeeds and as the Close failure when it
// fails, like openEntry; any other failure is joined with a Close failure, and a Close failure after a successful
// classification is returned. Uncertain reads and I/O errors are errors, never an ordinary file.
//
// Example: c, err := classifyOpened(f, v, "/s/q/m.txt").
func classifyOpened(
	f *os.File,
	opened fileVersion,
	path string,
) (fileClass, error) {
	c, err := readHeader(f, opened, path)
	closeErr := f.Close()
	// Only a bare change is the caller's normal skip, so its type is asserted exactly, not matched in a chain.
	_, changed := err.(VersionChangedError)
	switch {
	case closeErr == nil:
		return c, err
	case changed:
		return nil, closeErr
	default:
		return nil, errors.Join(err, closeErr)
	}
}

// openEntry opens e.Path for reading when e records a regular file and the opened descriptor is still e.Version; a
// non-regular witness is a NonRegularError without any open. The check holds at the open only: it does not lock the
// content, and a later replacement of the path is caught by the callers' own final comparison. The open never
// follows a final symlink and does not wait for a FIFO writer (openNoFollow). On a mismatch the descriptor is closed
// at once and the result is the bare VersionChangedError, or the Close failure if closing failed.
//
// Example: f, err := openEntry(e); defer f.Close().
func openEntry(e groupEntry) (*os.File, error) {
	if !e.Version.IsRegular() {
		return nil, NonRegularError{Path: e.Path, Mode: e.Version.Mode}
	}
	f, v, err := openNoFollow(e.Path)
	if err != nil {
		return nil, err
	}
	if v == e.Version {
		return f, nil
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return nil, VersionChangedError{Path: e.Path}
}

// openRegular opens path for reading when it is a regular file at the open, for a read whose path has no recorded
// version (an ancestry vertex, a clone or blob copy source), and returns the descriptor's version. Anything else is
// closed at once and is a NonRegularError, joined with the Close failure if closing failed.
//
// Example: in, v, err := openRegular("/s/p/x.jsonl").
func openRegular(path string) (*os.File, fileVersion, error) {
	f, v, err := openNoFollow(path)
	if err != nil {
		return nil, fileVersion{}, err
	}
	if v.IsRegular() {
		return f, v, nil
	}
	err = NonRegularError{Path: path, Mode: v.Mode}
	closeJoin(&err, f)
	return nil, fileVersion{}, err
}

// openNoFollow opens path read-only without following a final symlink (ELOOP) and returns the descriptor's own
// version from one fstat at the open; nothing stats or reopens the path. O_NONBLOCK keeps the open itself from
// waiting for a FIFO writer (fifo(7)); it has no effect on reads of a regular file (open(2)) and does not make other
// filesystem operations non-blocking. Go's os.OpenFile also puts the descriptor into non-blocking mode for its
// poller. A failed fstat closes the descriptor, joining a Close failure.
//
// Example: f, v, err := openNoFollow("/s/p/x.jsonl").
func openNoFollow(path string) (*os.File, fileVersion, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fileVersion{}, err
	}
	info, err := f.Stat()
	if err != nil {
		closeJoin(&err, f)
		return nil, fileVersion{}, err
	}
	v, err := versionOf(path, info)
	if err != nil {
		closeJoin(&err, f)
		return nil, fileVersion{}, err
	}
	return f, v, nil
}

// StatTypeError is a file whose stat result carries no syscall.Stat_t, so its version cannot be compared.
//
// Example: StatTypeError{Path: "/s/p/x.jsonl"}.
type StatTypeError struct {
	Path string
}

// Error names the path.
//
// Example: `stat "/s/p/x.jsonl": no syscall.Stat_t`.
func (e StatTypeError) Error() string {
	return "stat " + strconv.Quote(e.Path) + ": no syscall.Stat_t"
}

// NonRegularError is a path read as a regular file that is not one, such as a FIFO or device swapped in.
//
// Example: NonRegularError{Path: "/s/p/x.jsonl", Mode: syscall.S_IFIFO | 0o600}.
type NonRegularError struct {
	Path string
	Mode uint32
}

// Error names the path and its mode in octal.
//
// Example: `"/s/p/x.jsonl" is not a regular file (mode 10600)`.
func (e NonRegularError) Error() string {
	return strconv.Quote(e.Path) + " is not a regular file (mode " + strconv.FormatUint(uint64(e.Mode), 8) + ")"
}

// UnknownClassError is a fileClass alternative a consumer does not handle, a programming error.
//
// Example: UnknownClassError{Path: "/s/p/x.jsonl"}.
type UnknownClassError struct {
	Path string
}

// Error names the path.
//
// Example: `unknown file class of "/s/p/x.jsonl"`.
func (e UnknownClassError) Error() string {
	return "unknown file class of " + strconv.Quote(e.Path)
}

// VersionChangedError is a file that is no longer the version a decision was taken on.
//
// Example: VersionChangedError{Path: "/s/p/b.bin"}.
type VersionChangedError struct {
	Path string
}

// Error names the path.
//
// Example: `"/s/p/b.bin" changed since it was observed`.
func (e VersionChangedError) Error() string {
	return strconv.Quote(e.Path) + " changed since it was observed"
}

// asChanged turns a bare VersionChangedError into reasonChanged, the skip of a file that changed under a decision;
// any other error, a composite holding a change included, is returned as is, since it reports a real failure too.
//
// Example: why, err := asChanged(err).
func asChanged(err error) (Reason, error) {
	if _, changed := err.(VersionChangedError); changed {
		return reasonChanged, nil
	}
	return "", err
}
