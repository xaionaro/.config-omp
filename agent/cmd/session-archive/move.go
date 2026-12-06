package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// collisionSuffixLayout formats the UTC suffix appended to a destination that already exists.
	//
	// Example: "x.jsonl" collides and becomes "x.jsonl.20261206T111201Z".
	collisionSuffixLayout = "20060102T150405Z"

	// backupDirPerm is the mode of directories created under the backup root.
	//
	// Example: <backup>/<project>/ is created 0700.
	backupDirPerm = 0o700
)

// Mover moves session paths into the backup root without ever overwriting anything.
//
// Example: dst, err := Mover{RunTime: time.Now()}.Move(src, dst).
type Mover struct {
	// RunTime stamps collision suffixes; one run uses one time.
	RunTime time.Time
}

// Move moves src (file or directory tree) to dst, creating dst's parents. The rename is atomic and no-clobber
// (renameat2 RENAME_NOREPLACE); when dst exists it retries once at dst plus a UTC timestamp suffix. Across
// filesystems (EXDEV) it copies with O_EXCL, keeping mode and mtime, fsyncs, checks sizes and removes the source.
// It returns the destination actually used.
//
// Example: dst, err := m.Move("/s/p/x.jsonl", "/b/p/x.jsonl").
func (m Mover) Move(
	src string,
	dst string,
) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), backupDirPerm); err != nil {
		return "", err
	}
	err := renameNoReplace(src, dst)
	if errors.Is(err, unix.EEXIST) {
		dst = suffixed(dst, m.RunTime)
		err = renameNoReplace(src, dst)
	}
	switch {
	case err == nil:
		return dst, nil
	case errors.Is(err, unix.EXDEV):
	default:
		return "", fmt.Errorf("moving %q to %q: %w", src, dst, err)
	}

	// The backup root is on another filesystem: copy, then remove the source only after a complete copy.
	if err := copyTree(src, dst); err != nil {
		return "", fmt.Errorf("copying %q to %q: %w", src, dst, err)
	}
	return dst, os.RemoveAll(src)
}

// suffixed returns path with "." and now's UTC timestamp appended.
//
// Example: suffixed("/b/x.jsonl", t) is "/b/x.jsonl.20261206T111201Z".
func suffixed(
	path string,
	now time.Time,
) string {
	return path + "." + now.UTC().Format(collisionSuffixLayout)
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

// copyTree copies a regular file or directory tree from src to a new dst, keeping modes and modification times;
// other file types are rejected.
//
// Example: copyTree("/s/p/x", "/b/p/x") before removing the source.
func copyTree(
	src string,
	dst string,
) error {
	var dirs []string
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}

		switch {
		case d.IsDir():
			dirs = append(dirs, path)
			return os.Mkdir(target, info.Mode().Perm())
		case info.Mode().IsRegular():
			return copyFile(path, target)
		default:
			return fmt.Errorf("unsupported file type at %q", path)
		}
	})
	if err != nil {
		return err
	}

	// Directory mtimes change as children are created, so restore them last, deepest first.
	for i := len(dirs) - 1; i >= 0; i-- {
		info, err := os.Lstat(dirs[i])
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, dirs[i])
		if err != nil {
			return err
		}
		if err := os.Chtimes(filepath.Join(dst, rel), time.Time{}, info.ModTime()); err != nil {
			return err
		}
	}
	return nil
}

// copyFile copies regular file src to a newly created dst (O_EXCL) with src's permission bits and mtime, fsyncs it
// and checks the copied size against src.
//
// Example: err := copyFile("/s/x.jsonl", "/b/x.jsonl").
func copyFile(
	src string,
	dst string,
) (_err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); _err == nil {
			_err = cerr
		}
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
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
