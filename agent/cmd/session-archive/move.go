package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// collisionSuffixLayout formats the UTC suffix of the second candidate destination for session paths.
	//
	// Example: "x.jsonl" collides and becomes "x.jsonl.20261206T111201Z".
	collisionSuffixLayout = "20060102T150405Z"

	// backupDirPerm is the mode of directories created under the backup root.
	//
	// Example: <backup>/sessions/<project>/ is created 0700.
	backupDirPerm = 0o700

	// privateFilePerm is the mode of the tool's own private files.
	//
	// Example: the run lock and gate copies are created 0600.
	privateFilePerm = 0o600

	// copyTempPattern names a cross-filesystem blob copy's temp file in the scratch dir.
	//
	// Example: "<backup>/.session-archive-tmp/copy-123".
	copyTempPattern = "copy-*"
)

// CollisionPolicy says what an already existing destination means.
//
// Example: collisionSuffix for session paths, collisionPreserved for blobs.
type CollisionPolicy int

const (
	// collisionSuffix places session paths: it tries dst, then dst.<UTC timestamp>; a directory onto an existing
	// directory merges instead. Both names taken is an error and the source stays. Session paths never leave their
	// filesystem: EXDEV is an error.
	//
	// Example: a second archive of "p/x.jsonl" lands at "p/x.jsonl.20261206T111201Z".
	collisionSuffix CollisionPolicy = iota
	// collisionPreserved places content-addressed blobs: an existing dst already holds the same bytes, so it is
	// success with no new name. Across filesystems the blob is copied and its sha256 checked against its name.
	//
	// Example: a blob preserved by an earlier group needs no new name.
	collisionPreserved
	// collisionUnique places a version-unique unit (a whole archived group): only dst, never merged, suffixed or
	// replaced; an existing dst is a CollisionError and the source stays.
	//
	// Example: a second restart archive of the same session version is refused.
	collisionUnique
)

// placeOp is the kind of placement: moving the source away, or giving it a second name.
//
// Example: placeMove for a session group, placeLink for a blob.
type placeOp int

const (
	// placeMove moves the source; it is gone on success.
	//
	// Example: Mover.Move.
	placeMove placeOp = iota
	// placeLink keeps the source and adds dst as a hard link, or for a blob a verified copy.
	//
	// Example: Mover.Link.
	placeLink
)

// FileSystem performs the same-filesystem placement primitives; tests substitute it to exercise the
// cross-filesystem path deterministically.
//
// Example: osFileSystem{}.RenameNoReplace(src, dst).
type FileSystem interface {
	// RenameNoReplace renames src to dst atomically, failing with EEXIST instead of replacing dst.
	//
	// Example: err := fsys.RenameNoReplace("/s/x", "/b/x").
	RenameNoReplace(
		src string,
		dst string,
	) error
	// Link makes dst a hard link of src, failing with EEXIST when dst exists.
	//
	// Example: err := fsys.Link("/s/x", "/b/x").
	Link(
		src string,
		dst string,
	) error
	// SyncDir makes the renames and links in directory dir durable.
	//
	// Example: err := fsys.SyncDir("/h/p").
	SyncDir(dir string) error
}

// osFileSystem is the real FileSystem: renameat2(RENAME_NOREPLACE) and link(2).
//
// Example: Mover{FS: osFileSystem{}}.
type osFileSystem struct{}

// RenameNoReplace implements FileSystem with renameat2(RENAME_NOREPLACE).
//
// Example: err := osFileSystem{}.RenameNoReplace("/s/x", "/b/x").
func (osFileSystem) RenameNoReplace(
	src string,
	dst string,
) error {
	return renameNoReplace(src, dst)
}

// Link implements FileSystem with link(2).
//
// Example: err := osFileSystem{}.Link("/s/x", "/b/x").
func (osFileSystem) Link(
	src string,
	dst string,
) error {
	return os.Link(src, dst)
}

// SyncDir implements FileSystem with fsync(2) of the directory.
//
// Example: err := osFileSystem{}.SyncDir("/h/p").
func (osFileSystem) SyncDir(dir string) error {
	return syncDir(dir)
}

// renameNoReplace renames src to dst atomically, failing with EEXIST instead of replacing an existing dst.
//
// Example: err := renameNoReplace("/s/x", "/b/x").
func renameNoReplace(
	src string,
	dst string,
) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}

// Mover is the single owner of placing paths into the backup root; it never overwrites anything.
//
// Example: dst, err := Mover{FS: osFileSystem{}, RunTime: now, Scratch: s.Scratch()}.Move(src, dst).
type Mover struct {
	FS FileSystem
	// RunTime names the suffixed collision candidate; one run uses one time.
	RunTime time.Time
	// Scratch holds cross-filesystem blob copy temps; it is on the backup filesystem.
	Scratch string
}

// Move moves session path src (file or tree) to dst under the session rules (collisionSuffix) and returns the
// destination used. A single rename either happens or leaves the source untouched. A directory moved onto an
// existing directory merges child by child; a failed merge leaves the children already placed at the destination
// and the rest in the source, all restorable, and a later run completes it.
//
// Example: dst, err := m.Move("/s/p/x.jsonl", "/b/sessions/p/x.jsonl").
func (m Mover) Move(
	src string,
	dst string,
) (string, error) {
	return m.place(placeMove, src, dst, collisionSuffix)
}

// Link gives session file src a second name dst under the session rules (a hard link on the same filesystem) and
// returns the destination used; src stays.
//
// Example: dst, err := m.Link("/s/p/x.jsonl", "/b/sessions/p/x.jsonl").
func (m Mover) Link(
	src string,
	dst string,
) (string, error) {
	return m.place(placeLink, src, dst, collisionSuffix)
}

// PreserveBlob gives blob file src the content-addressed name dst (collisionPreserved): a hard link, or across
// filesystems a sha256-verified copy; an existing dst is already preserved. src stays.
//
// Example: err := m.PreserveBlob("/root/.omp/agent/blobs/<h>", "/b/blobs/<h>").
func (m Mover) PreserveBlob(
	src string,
	dst string,
) error {
	_, err := m.place(placeLink, src, dst, collisionPreserved)
	return err
}

// PublishUnit moves the staged unit src (a directory holding one complete group) to dst as one rename
// (collisionUnique) and returns dst; an existing dst is a CollisionError. The parent sync after the rename goes
// through m.FS; when it fails, dst is still returned with the error, since the unit is already placed.
//
// Example: dst, err := m.PublishUnit("/b/.session-archive-tmp/restart-1/unit", "/b/restarts/p/x@0123456789abcdef").
func (m Mover) PublishUnit(
	src string,
	dst string,
) (string, error) {
	return m.place(placeMove, src, dst, collisionUnique)
}

// candidates lists the destinations policy allows for dst, in order.
//
// Example: m.candidates("/b/x", collisionSuffix) is ["/b/x", "/b/x.20261206T111201Z"].
func (m Mover) candidates(
	dst string,
	policy CollisionPolicy,
) ([]string, error) {
	switch policy {
	case collisionSuffix:
		return []string{dst, dst + "." + m.RunTime.UTC().Format(collisionSuffixLayout)}, nil
	case collisionPreserved, collisionUnique:
		return []string{dst}, nil
	default:
		return nil, UnknownValueError{Kind: collisionPolicyEnum, Value: int(policy)}
	}
}

// place is the one placement routine behind Move, Link and PreserveBlob: it tries each candidate destination in
// order until one is placed.
//
// Example: dst, err := m.place(placeMove, src, dst, collisionSuffix).
func (m Mover) place(
	op placeOp,
	src string,
	dst string,
	policy CollisionPolicy,
) (string, error) {
	cands, err := m.candidates(dst, policy)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), backupDirPerm); err != nil {
		return "", err
	}
	for i, cand := range cands {
		placed, err := m.placeAt(op, src, cand, policy, i == 0)
		if err != nil || placed != "" {
			return placed, err
		}
	}
	return "", CollisionError{Src: src, Candidates: cands}
}

// placeAt places src at one candidate: the same-filesystem primitive; on collision a directory merge (first
// candidate of a move) or, for blobs, success; across filesystems a verified blob copy. It returns the destination
// used, or "" with no error when the candidate is taken and the next one should be tried.
//
// Example: placed, err := m.placeAt(placeMove, src, cand, collisionSuffix, true).
func (m Mover) placeAt(
	op placeOp,
	src string,
	cand string,
	policy CollisionPolicy,
	first bool,
) (string, error) {
	err := m.direct(op, src, cand)
	switch {
	case err == nil && policy == collisionUnique:
		return cand, m.FS.SyncDir(filepath.Dir(cand))
	case err == nil:
		return cand, syncDir(filepath.Dir(cand))
	case errors.Is(err, unix.EEXIST) && policy == collisionPreserved:
		return cand, nil
	case errors.Is(err, unix.EEXIST) && first && op == placeMove && policy == collisionSuffix:
		return m.mergeIfDirs(src, cand)
	case errors.Is(err, unix.EEXIST):
		return "", nil
	case errors.Is(err, unix.EXDEV) && policy == collisionPreserved && op == placeLink:
		return m.copyBlob(src, cand)
	default:
		return "", PlacementError{Step: placingStep, Src: src, Dst: cand, Err: err}
	}
}

// mergeIfDirs merges directory src into existing directory dst and returns dst; when either is not a directory it
// returns "" so the caller tries the next candidate.
//
// Example: placed, err := m.mergeIfDirs("/s/p/x", "/b/sessions/p/x").
func (m Mover) mergeIfDirs(
	src string,
	dst string,
) (string, error) {
	merge, err := bothDirs(src, dst)
	if err != nil || !merge {
		return "", err
	}
	return dst, m.merge(src, dst)
}

// bothDirs reports whether a and b are both directories (not symlinks); a missing path means no, any other stat
// failure is an error so a merge is never skipped silently.
//
// Example: merge, err := bothDirs("/s/p/x", "/b/sessions/p/x").
func bothDirs(
	a string,
	b string,
) (bool, error) {
	for _, p := range []string{a, b} {
		info, err := os.Lstat(p)
		switch {
		case err == nil && info.IsDir():
		case err == nil, errors.Is(err, fs.ErrNotExist):
			return false, nil
		default:
			return false, err
		}
	}
	return true, nil
}

// merge moves every child of directory src into existing directory dst by the session rules, then removes the
// emptied src with rmdir (a child that appeared meanwhile makes that fail; the next run continues), gives dst src's
// mode and mtime, and fsyncs dst and src's parent.
//
// Example: err := m.merge("/s/p/x", "/b/sessions/p/x").
func (m Mover) merge(
	src string,
	dst string,
) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	children, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, c := range children {
		if _, err := m.Move(filepath.Join(src, c.Name()), filepath.Join(dst, c.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(src); err != nil {
		return err
	}
	if err := os.Chmod(dst, info.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chtimes(dst, time.Time{}, info.ModTime()); err != nil {
		return err
	}
	return errors.Join(syncDir(dst), syncDir(filepath.Dir(src)))
}

// direct runs op's same-filesystem primitive.
//
// Example: err := m.direct(placeLink, src, dst).
func (m Mover) direct(
	op placeOp,
	src string,
	dst string,
) error {
	switch op {
	case placeMove:
		return m.FS.RenameNoReplace(src, dst)
	case placeLink:
		return m.FS.Link(src, dst)
	default:
		return UnknownValueError{Kind: placeOpEnum, Value: int(op)}
	}
}

// copyBlob copies blob file src into a fresh scratch temp, checks its sha256 against the hash dst's name carries,
// and publishes it at dst with RENAME_NOREPLACE (an existing dst is already preserved). The temp is removed on any
// outcome.
//
// Example: dst, err := m.copyBlob("/root/.omp/agent/blobs/<h>", "/b/blobs/<h>").
func (m Mover) copyBlob(
	src string,
	dst string,
) (_ string, _err error) {
	want, ok := blobNameHash(filepath.Base(dst))
	if !ok {
		return "", BlobNameError{Name: filepath.Base(dst)}
	}
	if err := os.MkdirAll(m.Scratch, backupDirPerm); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(m.Scratch, copyTempPattern)
	if err != nil {
		return "", err
	}
	defer removeJoin(&_err, tmp.Name())
	got, err := copyFile(src, tmp)
	closeJoin(&err, tmp)
	if err != nil {
		return "", PlacementError{Step: copyingStep, Src: src, Err: err}
	}
	if got != want {
		return "", BlobDigestError{Src: src, Got: got}
	}
	err = renameNoReplace(tmp.Name(), dst)
	switch {
	case err == nil:
		return dst, syncDir(filepath.Dir(dst))
	case errors.Is(err, unix.EEXIST):
		return dst, nil
	default:
		return "", PlacementError{Step: publishingStep, Src: src, Dst: dst, Err: err}
	}
}

// copyFile copies regular file src into the open, empty file out, gives out src's permission bits and mtime, fsyncs
// it, checks the copied size against src and returns the copy's sha256. The caller closes out. src is opened without
// following a final symlink or blocking (openRegular), and its size and mtime come from that descriptor.
//
// Example: sum, err := copyFile("/root/.omp/agent/blobs/<h>", tmp).
func copyFile(
	src string,
	out *os.File,
) (_ BlobHash, _err error) {
	in, v, err := openRegular(src)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, in)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		return "", err
	}
	if n != v.Size {
		return "", ShortCopyError{Src: src, Copied: n, Want: v.Size}
	}
	if err := out.Chmod(fs.FileMode(v.Mode).Perm()); err != nil {
		return "", err
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	return BlobHash(hex.EncodeToString(h.Sum(nil))), os.Chtimes(out.Name(), time.Time{}, v.ModTime())
}

// syncDir fsyncs directory dir so renames and links in it are durable; O_DIRECTORY refuses anything else.
//
// Example: err := syncDir(filepath.Dir(path)) after rename(tmp, path).
func syncDir(dir string) (_err error) {
	d, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, d)
	return d.Sync()
}

// closeJoin closes c and joins its error into *errp only when Close failed, so a successful Close leaves *errp
// as it was; use it deferred so no Close error is dropped.
//
// Example: defer closeJoin(&_err, f).
func closeJoin(
	errp *error,
	c io.Closer,
) {
	if err := c.Close(); err != nil {
		*errp = errors.Join(*errp, err)
	}
}

// removeJoin removes an own temp path (file or tree) and joins a failure into *errp with its cause kept; a
// successful removal leaves *errp as it was. A path that is already gone counts as removed: a published candidate
// was renamed over its transcript, and an empty path names no temp.
//
// Example: defer removeJoin(&_err, scratchDir).
func removeJoin(
	errp *error,
	path string,
) {
	if err := os.RemoveAll(path); err != nil {
		*errp = errors.Join(*errp, err)
	}
}

// PlacementStep names a placement step.
//
// Example: copyingStep.String() is "copying".
type PlacementStep int

const (
	// placingStep is renaming or linking src at a destination.
	//
	// Example: PlacementError{Step: placingStep, Src: "/s/a", Dst: "/b/a", Err: err}.
	placingStep PlacementStep = iota
	// copyingStep is copying a blob into a scratch temp.
	//
	// Example: PlacementError{Step: copyingStep, Src: "/s/<h>", Err: err}.
	copyingStep
	// publishingStep is renaming the verified copy to its destination.
	//
	// Example: PlacementError{Step: publishingStep, Src: "/s/<h>", Dst: "/b/blobs/<h>", Err: err}.
	publishingStep
)

// String names the step as messages show it.
//
// Example: publishingStep.String() is "publishing copy of".
func (o PlacementStep) String() string {
	switch o {
	case placingStep:
		return "placing"
	case copyingStep:
		return "copying"
	case publishingStep:
		return "publishing copy of"
	default:
		return "PlacementStep(" + strconv.Itoa(int(o)) + ")"
	}
}

// PlacementError reports a failed placement step of Src: Step names it, Dst is its destination (empty for
// copyingStep), Err is the cause.
//
// Example: PlacementError{Step: placingStep, Src: "/s/p/a.jsonl", Dst: "/b/sessions/p/a.jsonl", Err: unix.EACCES}.
type PlacementError struct {
	Step PlacementStep
	Src  string
	Dst  string
	Err  error
}

// Error formats the step, the paths and the cause.
//
// Example: `placing "/s/a" at "/b/a": permission denied`.
func (e PlacementError) Error() string {
	switch e.Step {
	case placingStep, publishingStep:
		return e.Step.String() + " " + strconv.Quote(e.Src) + " at " + strconv.Quote(e.Dst) + ": " + e.Err.Error()
	case copyingStep:
		return e.Step.String() + " " + strconv.Quote(e.Src) + ": " + e.Err.Error()
	default:
		return e.Step.String() + " " + strconv.Quote(e.Src) + ": " + e.Err.Error()
	}
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, unix.EACCES).
func (e PlacementError) Unwrap() error {
	return e.Err
}

// CollisionError reports that every candidate destination of Src exists; it wraps fs.ErrExist.
//
// Example: CollisionError{Src: "/s/p/a.jsonl", Candidates: []string{"/b/a.jsonl", "/b/a.jsonl.20261206T111201Z"}}.
type CollisionError struct {
	Src        string
	Candidates []string
}

// Error names the source and the taken destinations.
//
// Example: `placing "/s/a": every destination [/b/a /b/a.x] exists: file already exists`.
func (e CollisionError) Error() string {
	return "placing " + strconv.Quote(e.Src) + ": every destination [" + strings.Join(e.Candidates, " ") +
		"] exists: " + fs.ErrExist.Error()
}

// Unwrap returns fs.ErrExist.
//
// Example: errors.Is(err, fs.ErrExist).
func (e CollisionError) Unwrap() error {
	return fs.ErrExist
}

// BlobNameError is a blob-store name that carries no sha256, so its copy cannot be verified.
//
// Example: BlobNameError{Name: "notes.txt"}.
type BlobNameError struct {
	Name string
}

// Error names the blob.
//
// Example: `blob name "notes.txt" has no sha256`.
func (e BlobNameError) Error() string {
	return "blob name " + strconv.Quote(e.Name) + " has no sha256"
}

// BlobDigestError is a blob copy whose sha256 Got differs from its name.
//
// Example: BlobDigestError{Src: "/s/blobs/<h>", Got: "<other>"}.
type BlobDigestError struct {
	Src string
	Got BlobHash
}

// Error names the source and the digest it copied to.
//
// Example: `copy of blob "/s/blobs/<h>" has sha256 <other>`.
func (e BlobDigestError) Error() string {
	return "copy of blob " + strconv.Quote(e.Src) + " has sha256 " + string(e.Got)
}

// ShortCopyError is a copy of Src that wrote Copied bytes where Src had Want.
//
// Example: ShortCopyError{Src: "/s/blobs/<h>", Copied: 10, Want: 12}.
type ShortCopyError struct {
	Src    string
	Copied int64
	Want   int64
}

// Error names the source and both sizes.
//
// Example: `copied 10 bytes of "/s/blobs/<h>", expected 12`.
func (e ShortCopyError) Error() string {
	return "copied " + strconv.FormatInt(e.Copied, 10) + " bytes of " + strconv.Quote(e.Src) + ", expected " +
		strconv.FormatInt(e.Want, 10)
}
