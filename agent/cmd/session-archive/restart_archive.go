package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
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

// BackupPathError is a backup directory that does not resolve to itself below the resolved backup root: a symlink
// on the way could make a placement land elsewhere, even in the stock store.
//
// Example: BackupPathError{Dir: "/b/restarts/p", Resolved: "/s/p"}.
type BackupPathError struct {
	Dir      string
	Resolved string
}

// Error names the directory and where it resolves.
//
// Example: "backup dir /b/restarts/p resolves to /s/p, outside the backup root".
func (e BackupPathError) Error() string {
	return "backup dir " + e.Dir + " resolves to " + e.Resolved + ", outside the backup root"
}

// backupDir returns the directory parts below the backup root only when it resolves, symlink-free, to the same place
// below the resolved backup root; with create it is made first, without, a missing dir is returned unchecked.
//
// Example: dir, err := a.backupDir(true, restartsDirName, "--p--").
func (a Archiver) backupDir(
	create bool,
	parts ...string,
) (string, error) {
	dir := filepath.Join(append([]string{a.Store.Backup}, parts...)...)
	if _, err := os.Lstat(dir); !create && errors.Is(err, fs.ErrNotExist) {
		return dir, nil
	}
	if err := os.MkdirAll(a.Store.Backup, backupDirPerm); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(a.Store.Backup)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, backupDirPerm); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if want := filepath.Join(append([]string{root}, parts...)...); resolved != want {
		return "", BackupPathError{Dir: dir, Resolved: resolved}
	}
	return dir, nil
}

// restartUnit returns the version-unique archive unit of group g: its name is the stem plus a digest of every
// entry's relative path, type, size, mtime and inode, so a change anywhere in the group is another version.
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
		_, _ = fmt.Fprintf(h, "%s\x00%o\x00%d\x00%d\x00%d\x00%d\n", rel, v.Mode&syscall.S_IFMT, v.Size,
			v.ModTime().UnixNano(), v.Dev, v.Ino)
	}
	parent, err := a.backupDir(false, restartsDirName, filepath.Base(g.Key.Project))
	if err != nil {
		return "", err
	}
	key := hex.EncodeToString(h.Sum(nil))[:restartKeyHexLen]
	return filepath.Join(parent, strings.TrimSuffix(g.Key.Name, transcriptSuffix)+"@"+key), nil
}

// archiveOrReuse returns the published unit of the checked group: an existing unit of this version is reused only
// when it holds exactly the group's checked bytes (never merged into or replaced), and its blobs are preserved and
// verified; otherwise archiveGroup publishes a new one.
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
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return "", restartFailure(g.Members[0], restartStepGuard, why, err)
	}
	if _, err := a.backupDir(true, restartsDirName, filepath.Base(g.Key.Project)); err != nil {
		return "", err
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
// regular files under dir reference: a hash the blob store no longer holds, or a backup name (existing or just
// placed) whose bytes do not hash to it, is a BlobVerifyError. It never overwrites an existing backup name.
//
// Example: err := a.preserveBlobsVerified(staged).
func (a Archiver) preserveBlobsVerified(dir string) error {
	var files []groupEntry
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		v, err := statVersion(path)
		files = append(files, groupEntry{Path: path, Version: v})
		return err
	})
	if err != nil {
		return err
	}
	refs, err := blobRefs(files)
	if err != nil || len(refs) == 0 {
		return err
	}
	names, err := blobStoreNames(a.Store.Blobs)
	if err != nil {
		return BlobError{Step: listingBlobsStep, Err: err}
	}
	for _, h := range slices.Sorted(func(yield func(BlobHash) bool) {
		for h := range refs {
			if !yield(h) {
				return
			}
		}
	}) {
		if len(names[h]) == 0 {
			return BlobVerifyError{Hash: h, Problem: "missing from the blob store"}
		}
		for _, name := range names[h] {
			dst := a.Store.BlobBackupPath(name)
			if err := a.Mover.PreserveBlob(filepath.Join(a.Store.Blobs, name), dst); err != nil {
				return BlobError{Step: preservingBlobStep, Name: name, Err: err}
			}
			got, err := fileSHA256(dst)
			if err != nil {
				return err
			}
			if got != h {
				return BlobVerifyError{Hash: h, Problem: "backup copy " + dst + " has other bytes"}
			}
		}
	}
	return nil
}
