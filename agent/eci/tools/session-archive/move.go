package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// movePath moves src (file or directory tree) to dst, creating dst's parent.
// It refuses to overwrite an existing dst, and falls back to copy-then-remove
// when src and dst are on different filesystems (EXDEV).
//
// Example: movePath("/s/p/a.jsonl", "/b/sessions/p/a.jsonl").
func movePath(src, dst string) error {
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("destination %q already exists or is unreadable: %v", dst, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}

	err := os.Rename(src, dst)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EXDEV):
	default:
		return err
	}

	if err := copyTree(src, dst); err != nil {
		return fmt.Errorf("copying %q to %q: %w", src, dst, err)
	}
	return os.RemoveAll(src)
}

// copyTree copies a regular file or directory tree from src to dst,
// preserving modes and modification times; other file types are rejected.
//
// Example: copyTree("/s/p/a", "/b/p/a") before removing the source.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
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
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode().IsRegular():
			if err := copyFile(path, target, info.Mode().Perm()); err != nil {
				return err
			}
			return os.Chtimes(target, info.ModTime(), info.ModTime())
		default:
			return fmt.Errorf("unsupported file type at %q", path)
		}
	})
}

// copyFile copies one regular file's bytes to a newly created dst and syncs it.
//
// Example: copyFile("/s/a.jsonl", "/b/a.jsonl", 0o600).
func copyFile(src, dst string, perm fs.FileMode) (_err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); _err == nil {
			_err = cerr
		}
	}()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}
