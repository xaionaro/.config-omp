package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	// restartKeyHexLen is how many hex digits of the group digest name a restart unit.
	//
	// Example: "x@0123456789abcdef".
	restartKeyHexLen = 16
)

// DirPathError is a directory on the way to a placement that is not a real directory (a symlink or other file):
// following it could make the placement, or a directory created for it, land outside its store.
//
// Example: DirPathError{Dir: "/b/restarts", Mode: fs.ModeSymlink}.
type DirPathError struct {
	Dir  string
	Mode fs.FileMode
}

// Error names the directory and what it is instead.
//
// Example: "/b/restarts is not a real directory (L---------)".
func (e DirPathError) Error() string {
	return e.Dir + " is not a real directory (" + e.Mode.String() + ")"
}

// canonicalDir returns root/parts... after checking, component by component from root, that every existing one is
// a real directory (no symlink) before anything is created: with create the missing components are made one by one
// with perm; without, the path is returned as soon as one is missing. root itself (the configured store root) may
// be reached through symlinks.
//
// Example: dir, err := canonicalDir(a.Store.Backup, backupDirPerm, true, restartsDirName, "--p--").
func canonicalDir(
	root string,
	perm fs.FileMode,
	create bool,
	parts ...string,
) (string, error) {
	if create {
		if err := os.MkdirAll(root, perm); err != nil {
			return "", err
		}
	}
	dir := root
	for _, p := range parts {
		dir = filepath.Join(dir, p)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if !create {
				return filepath.Join(append([]string{root}, parts...)...), nil
			}
			if err := os.Mkdir(dir, perm); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
			info, err = os.Lstat(dir)
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", DirPathError{Dir: dir, Mode: info.Mode()}
		}
	}
	return dir, nil
}

// backupDir is canonicalDir below the backup root.
//
// Example: dir, err := a.backupDir(true, restartsDirName, "--p--").
func (a Archiver) backupDir(
	create bool,
	parts ...string,
) (string, error) {
	return canonicalDir(a.Store.Backup, backupDirPerm, create, parts...)
}

// restartUnit returns the version-unique archive unit of group g: its name is the stem plus a digest of every
// entry's relative path, type, size, mtime, ctime and inode, so a change anywhere in the group is another version.
//
// Example: unit, err := a.restartUnit(g, entries) is "<backup>/restarts/--p--/x@0123456789abcdef".
func (a Archiver) restartUnit(
	g Group,
	entries []groupEntry,
) (string, error) {
	h := sha256.New()
	for _, e := range entries {
		rel, err := filepath.Rel(g.Key.Project, e.Path)
		if err != nil {
			return "", err
		}
		v := e.Version
		_, _ = fmt.Fprintf(h, "%s\x00%o\x00%d\x00%d\x00%d\x00%d\x00%d\n", rel, v.Mode&syscall.S_IFMT, v.Size,
			v.ModTime().UnixNano(), v.Ctim.Nano(), v.Dev, v.Ino)
	}
	parent, err := a.backupDir(false, restartsDirName, filepath.Base(g.Key.Project))
	if err != nil {
		return "", err
	}
	key := hex.EncodeToString(h.Sum(nil))[:restartKeyHexLen]
	return filepath.Join(parent, strings.TrimSuffix(g.Key.Name, transcriptSuffix)+"@"+key), nil
}

// archiveOrReuse returns the published unit of the checked group: an existing unit of this version is reused only
// when it holds exactly the group's checked bytes (never merged into or replaced), its blobs are preserved and
// verified, the final guard (groupBlocker) still passes and its parent dir syncs, the same barriers a fresh unit
// passes; otherwise archiveGroup publishes a new one. A reused unit whose sync fails is returned with a PlacedError.
//
// Example: unit, err := a.archiveOrReuse(ctx, g, entries, facts, work, unit).
func (a Archiver) archiveOrReuse(
	ctx context.Context,
	g Group,
	entries []groupEntry,
	facts groupFacts,
	work string,
	unit string,
) (string, error) {
	_, err := os.Lstat(unit)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return a.archiveGroup(ctx, g, entries, facts, work, unit)
	case err != nil:
		return "", err
	}
	if err := sameGroupBytes(unit, g, entries); err != nil {
		return "", err
	}
	if err := a.preserveBlobsVerified(unit); err != nil {
		return "", err
	}
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return "", restartFailure(g.Members[0], restartStepGuard, why, err)
	}
	if err := a.Mover.FS.SyncDir(filepath.Dir(unit)); err != nil {
		return unit, PlacedError{Path: unit, Err: err}
	}
	return unit, nil
}

// ArchiveMismatchError is an existing restart unit that is not exactly the checked group.
//
// Example: ArchiveMismatchError{Unit: u, Rel: "x/Worker.jsonl"}.
type ArchiveMismatchError struct {
	Unit string
	Rel  string
}

// Error names the unit and the differing member.
//
// Example: "archive /b/restarts/p/x@ab differs from the stopped group at x/Worker.jsonl".
func (e ArchiveMismatchError) Error() string {
	return "archive " + e.Unit + " differs from the stopped group at " + e.Rel
}

// sameGroupBytes checks unit holds exactly the group's checked entries: the same relative tree, each directory a
// directory and each regular file the checked source's bytes (read only while the source is its checked version).
//
// Example: err := sameGroupBytes(unit, g, entries).
func sameGroupBytes(
	unit string,
	g Group,
	entries []groupEntry,
) error {
	want := map[string]groupEntry{}
	for _, e := range entries {
		rel, err := filepath.Rel(g.Key.Project, e.Path)
		if err != nil {
			return err
		}
		want[rel] = e
	}
	var got []string
	// The walk lists every path below unit relative to it.
	err := filepath.WalkDir(unit, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == unit {
			return err
		}
		rel, err := filepath.Rel(unit, path)
		got = append(got, rel)
		return err
	})
	if err != nil {
		return err
	}
	if len(got) != len(want) {
		return ArchiveMismatchError{Unit: unit, Rel: "(member set)"}
	}
	for _, rel := range got {
		e, ok := want[rel]
		if !ok {
			return ArchiveMismatchError{Unit: unit, Rel: rel}
		}
		if err := sameEntryBytes(e, filepath.Join(unit, rel)); err != nil {
			return errors.Join(err, ArchiveMismatchError{Unit: unit, Rel: rel})
		}
	}
	return nil
}

// sameEntryBytes checks archived is the same kind as e and, for a regular file, holds e's checked bytes.
//
// Example: err := sameEntryBytes(e, "/b/restarts/p/x@ab/x.jsonl").
func sameEntryBytes(
	e groupEntry,
	archived string,
) error {
	info, err := os.Lstat(archived)
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.FileMode(0).Type() && !info.IsDir() || info.IsDir() != (e.Version.Mode&syscall.S_IFMT == syscall.S_IFDIR) {
		return ArchiveMismatchError{Unit: archived, Rel: "(type)"}
	}
	if info.IsDir() {
		return nil
	}
	src, err := entrySHA256(e)
	if err != nil {
		return err
	}
	dst, err := fileSHA256(archived)
	if err != nil {
		return err
	}
	if src != dst {
		return ArchiveMismatchError{Unit: archived, Rel: "(bytes)"}
	}
	return nil
}

// entrySHA256 hashes e's file, opened only while it is its checked version.
//
// Example: sum, err := entrySHA256(e).
func entrySHA256(e groupEntry) (_ BlobHash, _err error) {
	f, err := openEntry(e)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	return readerSHA256(f)
}

// archiveGroup stages a byte-verified copy of the whole checked group under work, preserves and verifies every blob
// the staged files reference, then, right before publishing, rechecks that the group is still stopped and still
// its snapshot (groupBlocker), and publishes the staged unit at unit as one version-unique rename. A committed
// rename whose sync fails returns the unit with a PlacedError.
//
// Example: dir, err := a.archiveGroup(ctx, g, entries, facts, work, unit).
func (a Archiver) archiveGroup(
	ctx context.Context,
	g Group,
	entries []groupEntry,
	facts groupFacts,
	work string,
	unit string,
) (string, error) {
	staged := filepath.Join(work, "unit")
	if err := os.Mkdir(staged, backupDirPerm); err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		rel, err := filepath.Rel(g.Key.Project, e.Path)
		if err != nil {
			return "", err
		}
		dst := filepath.Join(staged, rel)
		switch {
		case e.Version.Mode&syscall.S_IFMT == syscall.S_IFDIR:
			if err := os.MkdirAll(dst, backupDirPerm); err != nil {
				return "", err
			}
			dirs = append(dirs, dst)
		case e.Version.IsRegular():
			if err := stageVerified(e, dst); err != nil {
				return "", err
			}
		default:
			return "", RestartError{Path: e.Path, Step: restartStepArchive, Reason: "not a regular file or directory"}
		}
	}
	for _, d := range append(dirs, staged) {
		if err := syncDir(d); err != nil {
			return "", err
		}
	}
	if err := a.preserveBlobsVerified(staged); err != nil {
		return "", err
	}
	if _, err := a.backupDir(true, restartsDirName, filepath.Base(g.Key.Project)); err != nil {
		return "", err
	}
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return "", restartFailure(g.Members[0], restartStepGuard, why, err)
	}
	published, err := a.Mover.PublishUnit(staged, unit)
	switch {
	case published != "" && err != nil:
		return published, PlacedError{Path: published, Err: err}
	case err != nil:
		return "", err
	}
	return published, nil
}

// stageVerified copies e's file to dst and verifies the copy: the source is still e's checked file afterwards
// (stillChecked, the identity adopt's backup copy also requires), and dst read back hashes like the bytes copied.
//
// Example: err := stageVerified(e, "/b/.session-archive-tmp/restart-1/unit/x.jsonl").
func stageVerified(
	e groupEntry,
	dst string,
) error {
	if err := os.MkdirAll(filepath.Dir(dst), backupDirPerm); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFilePerm)
	if err != nil {
		return err
	}
	sum, err := copyFile(e.Path, out)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	if ok, err := stillChecked(e.Path, e.Version); err != nil || !ok {
		return errors.Join(err, RestartError{Path: e.Path, Step: restartStepGuard, Reason: reasonChanged})
	}
	staged, err := fileSHA256(dst)
	if err != nil {
		return err
	}
	if staged != sum {
		return RestartError{Path: e.Path, Step: restartStepArchive, Reason: Reason("staged copy " + dst + " differs")}
	}
	return nil
}

// BlobVerifyError is a referenced blob the backup does not hold with its exact bytes.
//
// Example: BlobVerifyError{Hash: h, Problem: "missing from the blob store"}.
type BlobVerifyError struct {
	Hash    BlobHash
	Problem string
}

// Error names the blob and the problem.
//
// Example: "blob 5ac1…: backup copy has other bytes".
func (e BlobVerifyError) Error() string {
	return "blob " + string(e.Hash) + ": " + e.Problem
}

// preserveBlobsVerified makes the backup hold, under every blob-store name, the exact bytes of every blob the
// regular files under dir reference, inside the checked backup custody (canonicalDir <backup>/blobs). A hash whose
// bare name (the one stock reads) the blob store does not hold, a blob-store copy whose bytes do not hash to its name (checked before any backup name
// is made), or a backup name that is not a regular file with those bytes is a BlobVerifyError. It never overwrites
// an existing backup name.
//
// Example: err := a.preserveBlobsVerified(staged).
func (a Archiver) preserveBlobsVerified(dir string) error {
	var files []groupEntry
	// collect lists every regular file under dir with its version for blobRefs.
	collect := func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		v, err := statVersion(path)
		files = append(files, groupEntry{Path: path, Version: v})
		return err
	}
	if err := filepath.WalkDir(dir, collect); err != nil {
		return err
	}
	refs, err := blobRefs(files)
	if err != nil || len(refs) == 0 {
		return err
	}
	if _, err := a.backupDir(true, blobsDirName); err != nil {
		return err
	}
	names, err := blobStoreNames(a.Store.Blobs)
	if err != nil {
		return BlobError{Step: listingBlobsStep, Err: err}
	}
	for _, h := range slices.Sorted(maps.Keys(refs)) {
		if !slices.Contains(names[h], string(h)) {
			return BlobVerifyError{Hash: h, Problem: "bare blob missing from the blob store (stock reads only that name)"}
		}
		for _, name := range names[h] {
			if err := a.preserveBlobName(h, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// preserveBlobName places blob-store name (of hash h) in the backup only after its source hashes to h, then accepts
// the backup name only as a regular file, opened without following a symlink, that hashes to h.
//
// Example: err := a.preserveBlobName(h, h+".png").
func (a Archiver) preserveBlobName(
	h BlobHash,
	name string,
) error {
	src := filepath.Join(a.Store.Blobs, name)
	dst := a.Store.BlobBackupPath(name)
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		got, err := noFollowSHA256(src)
		if err != nil {
			return errors.Join(err, BlobVerifyError{Hash: h, Problem: "blob store copy " + src + " unreadable"})
		}
		if got != h {
			return BlobVerifyError{Hash: h, Problem: "blob store copy " + src + " has other bytes"}
		}
		if err := a.Mover.PreserveBlob(src, dst); err != nil {
			return BlobError{Step: preservingBlobStep, Name: name, Err: err}
		}
	}
	got, err := noFollowSHA256(dst)
	if err != nil {
		return errors.Join(err, BlobVerifyError{Hash: h, Problem: "backup copy " + dst + " is not a readable regular file"})
	}
	if got != h {
		return BlobVerifyError{Hash: h, Problem: "backup copy " + dst + " has other bytes"}
	}
	return nil
}

// NotRegularError is a path that is not a regular file where one is required.
//
// Example: NotRegularError{Path: "/b/blobs/h", Mode: fs.ModeNamedPipe}.
type NotRegularError struct {
	Path string
	Mode fs.FileMode
}

// Error names the path and its type.
//
// Example: "/b/blobs/h is not a regular file (p---------)".
func (e NotRegularError) Error() string {
	return e.Path + " is not a regular file (" + e.Mode.String() + ")"
}

// noFollowSHA256 hashes path, refusing a symlink (O_NOFOLLOW) or any non-regular file (checked on the open file).
//
// Example: sum, err := noFollowSHA256("/b/blobs/h").
func noFollowSHA256(path string) (_ BlobHash, _err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", NotRegularError{Path: path, Mode: info.Mode()}
	}
	return readerSHA256(f)
}
