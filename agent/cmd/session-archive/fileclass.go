package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

// fileRole is what a store file is to this tool, by type and name; an eligible file is classified further by its
// header (fileClass.Transcript).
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
	// roleEligible is every other regular file: a transcript if its header says so, whatever its name, else an
	// ordinary file.
	//
	// Example: "x.jsonl", "notes.txt", "m.txt" holding a session header.
	roleEligible
)

// fileClass is the Store's one classification of a store file, shared by ancestry, group scope and `big`. Only an
// eligible file carries a header, and it is a transcript exactly when that header has an id, so no transcript tag
// can exist without its header.
//
// Example: c, err := classifyFile(path, true, &v); h, ok := c.Transcript().
type fileClass struct {
	role   fileRole
	header transcriptHeader
}

// Transcript returns the session header when the file is a transcript.
//
// Example: if h, ok := c.Transcript(); ok { ids = append(ids, h.ID) }.
func (c fileClass) Transcript() (transcriptHeader, bool) {
	return c.header, c.role == roleEligible && c.header.ID != ""
}

// roleOf classifies a file by its type and name alone; the candidate rule takes precedence over the shrink rule.
//
// Example: roleOf(true, "x.jsonl.shrink-1.bak") is roleShrinkBackup.
func roleOf(
	regular bool,
	name string,
) fileRole {
	switch {
	case !regular:
		return roleNonRegular
	case isCandidateName(name):
		return roleCandidate
	case isShrinkBackupName(name):
		return roleShrinkBackup
	default:
		return roleEligible
	}
}

// classifyFile classifies path, a regular file when regular is true. An eligible file is opened and its header read
// by the bounded header decision (readHeader); with want, the opened file must still be that version first, else a
// VersionChangedError, never ordinary content. Uncertain reads and I/O errors, a vanished file included, are errors.
//
// Example: c, err := classifyFile("/s/q/m.txt", true, nil).
func classifyFile(
	path string,
	regular bool,
	want *fileVersion,
) (_ fileClass, _err error) {
	role := roleOf(regular, filepath.Base(path))
	if role != roleEligible {
		return fileClass{role: role}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fileClass{}, err
	}
	defer closeJoin(&_err, f)
	if want != nil {
		info, err := f.Stat()
		if err != nil {
			return fileClass{}, err
		}
		got, err := versionOf(path, info)
		if err != nil {
			return fileClass{}, err
		}
		if got != *want {
			return fileClass{}, VersionChangedError{Path: path}
		}
	}
	h, err := readHeader(f, path)
	if err != nil {
		return fileClass{}, err
	}
	return fileClass{role: role, header: h}, nil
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

// asChanged turns a VersionChangedError into reasonChanged, the skip of a file that changed under a decision; any
// other error is returned as is.
//
// Example: why, err := asChanged(err).
func asChanged(err error) (Reason, error) {
	if errors.As(err, &VersionChangedError{}) {
		return reasonChanged, nil
	}
	return "", err
}
