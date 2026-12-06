package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

	// copyTempPattern names a cross-filesystem copy's temp dir in the scratch dir.
	//
	// Example: "<backup>/.session-archive-tmp/copy-123".
	copyTempPattern = "copy-*"

	// copyPayloadName is the copied file or tree inside a copy temp dir.
	//
	// Example: "<backup>/.session-archive-tmp/copy-123/payload".
	copyPayloadName = "payload"

	// blobHashLength is the hex length of the sha256 that names a content-addressed blob.
	//
	// Example: "<64 hex>.png" holds bytes whose sha256 is the 64 hex digits.
	blobHashLength = sha256.Size * 2
)

// CollisionPolicy says what an already existing destination means.
//
// Example: collisionSuffix for session paths, collisionPreserved for blobs.
type CollisionPolicy int

const (
	// collisionSuffix tries dst, then dst.<UTC timestamp>; both taken is an error and the source stays.
	//
	// Example: a second archive of "p/x.jsonl" lands at "p/x.jsonl.20261206T111201Z".
	collisionSuffix CollisionPolicy = iota
	// collisionPreserved treats an existing dst as already preserved: content-addressed names hold equal bytes.
	//
	// Example: a blob preserved by an earlier group needs no new name.
	collisionPreserved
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
	// placeLink keeps the source and adds dst as a hard link or verified copy.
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
// Example: dst, err := Mover{FS: osFileSystem{}, RunTime: now, Scratch: s.Scratch()}.Move(src, dst, collisionSuffix).
type Mover struct {
	FS FileSystem
	// RunTime names the suffixed collision candidate; one run uses one time.
	RunTime time.Time
	// Scratch holds cross-filesystem copy temps; it is on the backup filesystem.
	Scratch string
}

// Move moves src (file or tree) to dst under policy and returns the destination used; the source is gone on success
// and untouched on failure.
//
// Example: dst, err := m.Move("/s/p/x.jsonl", "/b/sessions/p/x.jsonl", collisionSuffix).
func (m Mover) Move(
	src string,
	dst string,
	policy CollisionPolicy,
) (string, error) {
	return m.place(placeMove, src, dst, policy)
}

// Link gives regular file src a second name dst under policy (a hard link, or a verified copy across filesystems)
// and returns the destination used; src stays.
//
// Example: dst, err := m.Link("/s/p/x.jsonl", "/b/sessions/p/x.jsonl", collisionSuffix).
func (m Mover) Link(
	src string,
	dst string,
	policy CollisionPolicy,
) (string, error) {
	return m.place(placeLink, src, dst, policy)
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
	case collisionPreserved:
		return []string{dst}, nil
	default:
		return nil, fmt.Errorf("unknown collision policy %d", policy)
	}
}

// place is the one placement routine behind Move and Link: the same-filesystem primitive at each candidate, then a
// verified copy published with RENAME_NOREPLACE when the backup is on another filesystem.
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
	for _, cand := range cands {
		err := m.direct(op, src, cand)
		switch {
		case err == nil:
			return cand, syncDir(filepath.Dir(cand))
		case errors.Is(err, unix.EEXIST) && policy == collisionPreserved:
			return cand, nil
		case errors.Is(err, unix.EEXIST):
			continue
		case errors.Is(err, unix.EXDEV):
			return m.placeByCopy(op, src, cands, policy)
		default:
			return "", fmt.Errorf("placing %q at %q: %w", src, cand, err)
		}
	}
	return "", fmt.Errorf("placing %q: every destination %v exists: %w", src, cands, fs.ErrExist)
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
		return fmt.Errorf("unknown placement %d", op)
	}
}

// placeByCopy copies src into a fresh scratch temp, verifies it (size, and for collisionPreserved the sha256 named
// by dst), publishes it at the first free candidate with RENAME_NOREPLACE, and for a move then removes the source.
// The temp is removed on any outcome.
//
// Example: dst, err := m.placeByCopy(placeMove, src, cands, collisionSuffix).
func (m Mover) placeByCopy(
	op placeOp,
	src string,
	cands []string,
	policy CollisionPolicy,
) (_ string, _err error) {
	if err := os.MkdirAll(m.Scratch, backupDirPerm); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(m.Scratch, copyTempPattern)
	if err != nil {
		return "", err
	}
	defer func() {
		_err = errors.Join(_err, os.RemoveAll(tmpDir))
	}()
	payload := filepath.Join(tmpDir, copyPayloadName)
	if err := copyTree(src, payload); err != nil {
		return "", fmt.Errorf("copying %q: %w", src, err)
	}
	if policy == collisionPreserved {
		if err := checkBlobHash(payload, filepath.Base(cands[0])); err != nil {
			return "", err
		}
	}

	for _, cand := range cands {
		err := renameNoReplace(payload, cand)
		switch {
		case err == nil:
			if err := syncDir(filepath.Dir(cand)); err != nil {
				return "", err
			}
			if op == placeMove {
				return cand, os.RemoveAll(src)
			}
			return cand, nil
		case errors.Is(err, unix.EEXIST) && policy == collisionPreserved:
			return cand, nil
		case errors.Is(err, unix.EEXIST):
			continue
		default:
			return "", fmt.Errorf("publishing copy of %q at %q: %w", src, cand, err)
		}
	}
	return "", fmt.Errorf("placing %q: every destination %v exists: %w", src, cands, fs.ErrExist)
}

// checkBlobHash verifies that file's sha256 equals the hash that names blob name.
//
// Example: err := checkBlobHash(copyPath, "<sha256>.png").
func checkBlobHash(
	file string,
	name string,
) (_err error) {
	if len(name) < blobHashLength {
		return fmt.Errorf("blob name %q has no sha256", name)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, f.Close())
	}()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, name[:blobHashLength]) {
		return fmt.Errorf("copy of blob %q has sha256 %s", name, got)
	}
	return nil
}

// treeCopier copies a file tree visited by WalkDir, recording directories to restore their mtimes afterwards.
//
// Example: filepath.WalkDir(src, c.visit).
type treeCopier struct {
	src  string
	dst  string
	dirs []string
}

// visit copies one visited path: directories are created, regular files copied, anything else rejected.
//
// Example: filepath.WalkDir(src, c.visit).
func (c *treeCopier) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(c.src, path)
	if err != nil {
		return err
	}
	target := filepath.Join(c.dst, rel)
	info, err := d.Info()
	if err != nil {
		return err
	}
	switch {
	case d.IsDir():
		c.dirs = append(c.dirs, rel)
		return os.Mkdir(target, info.Mode().Perm())
	case info.Mode().IsRegular():
		return copyFile(path, target)
	default:
		return fmt.Errorf("unsupported file type at %q", path)
	}
}

// copyTree copies a regular file or directory tree from src to a new dst, keeping modes and modification times;
// other file types are rejected.
//
// Example: copyTree("/s/p/x", "/b/.session-archive-tmp/copy-1/payload").
func copyTree(
	src string,
	dst string,
) error {
	c := treeCopier{src: src, dst: dst}
	if err := filepath.WalkDir(src, c.visit); err != nil {
		return err
	}
	// Directory mtimes change as children are created, so restore them last, deepest first.
	for i := len(c.dirs) - 1; i >= 0; i-- {
		info, err := os.Lstat(filepath.Join(src, c.dirs[i]))
		if err != nil {
			return err
		}
		if err := os.Chtimes(filepath.Join(dst, c.dirs[i]), time.Time{}, info.ModTime()); err != nil {
			return err
		}
	}
	return nil
}

// copyFile copies regular file src to a newly created dst (O_EXCL) with src's permission bits and mtime, fsyncs it
// and checks the copied size against src.
//
// Example: err := copyFile("/s/x.jsonl", "/b/.session-archive-tmp/copy-1/payload").
func copyFile(
	src string,
	dst string,
) (_err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, in.Close())
	}()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, out.Close())
	}()

	n, err := io.Copy(out, in)
	if err != nil {
		return err
	}
	if n != info.Size() {
		return fmt.Errorf("copied %d bytes of %q, expected %d", n, src, info.Size())
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return os.Chtimes(dst, time.Time{}, info.ModTime())
}

// syncDir fsyncs directory dir so renames and links in it are durable.
//
// Example: err := syncDir(filepath.Dir(path)) after rename(tmp, path).
func syncDir(dir string) (_err error) {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() {
		_err = errors.Join(_err, d.Close())
	}()
	return d.Sync()
}
