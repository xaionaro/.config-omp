package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// bigRefusalsDirName is the backup-root dir where `big` remembers transcript versions it could not replace for
	// a deterministic reason, so an unchanged version is not gated again.
	//
	// Example: <backup>/big-refusals/<sha256 of the path>.json.
	bigRefusalsDirName = "big-refusals"
)

// bigRefusal is one remembered deterministic refusal: the transcript, the exact version refused and why.
//
// Example: {"path":"/s/p/x.jsonl","version":"42:7:105908712:1796719486000000000:1796719486000000000","reason":"..."}.
type bigRefusal struct {
	Path    string `json:"path"`
	Version string `json:"version"`
	Reason  Reason `json:"reason"`
}

// refusalVersion writes v's full identity (device, inode, size, mtime, ctime): any rewrite, append or replacement
// changes it.
//
// Example: refusalVersion(v) is "42:7:105908712:1796719486000000000:1796719486000000000".
func refusalVersion(v fileVersion) string {
	return fmt.Sprintf("%d:%d:%d:%d:%d", v.Dev, v.Ino, v.Size, v.Mtim.Nano(), v.Ctim.Nano())
}

// refusalPath returns the memo file of transcript path.
//
// Example: p := a.refusalPath("/s/p/x.jsonl").
func (a Archiver) refusalPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(a.Store.Backup, bigRefusalsDirName, hex.EncodeToString(sum[:])+".json")
}

// rememberedRefusal returns the reason a deterministic refusal of exactly t's version was recorded, or "" when none
// was (no memo, or one for another version). A memo that cannot be read or parsed is an error.
//
// Example: why, err := a.rememberedRefusal(t).
func (a Archiver) rememberedRefusal(t bigTarget) (Reason, error) {
	data, err := os.ReadFile(a.refusalPath(t.Entry.Path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var r bigRefusal
	if err := json.Unmarshal(data, &r); err != nil {
		return "", err
	}
	if r.Path != t.Entry.Path || r.Version != refusalVersion(t.Entry.Version) {
		return "", nil
	}
	return r.Reason, nil
}

// rememberRefusal records a deterministic refusal of t's version (replacing an older memo of the path). A failure
// only costs a repeated gate next run, so it is logged, not returned.
//
// Example: a.rememberRefusal(ctx, t, "gate: resumed differently").
func (a Archiver) rememberRefusal(
	ctx context.Context,
	t bigTarget,
	why Reason,
) {
	if err := a.writeRefusal(t, why); err != nil {
		logger.Warnf(ctx, "remembering the refusal of %s: %v", t.Entry.Path, err)
	}
}

// writeRefusal writes the memo of t's refused version atomically (temp file, rename) inside the checked backup
// custody.
//
// Example: err := a.writeRefusal(t, why).
func (a Archiver) writeRefusal(
	t bigTarget,
	why Reason,
) error {
	dir, err := a.backupDir(true, bigRefusalsDirName)
	if err != nil {
		return err
	}
	data, err := json.Marshal(bigRefusal{Path: t.Entry.Path, Version: refusalVersion(t.Entry.Version), Reason: why})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".refusal-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return os.Rename(tmp.Name(), a.refusalPath(t.Entry.Path))
}

// logKept reports a transcript `big` leaves in place, still over the limit, and why.
//
// Example: a.logKept(ctx, t, "no compaction point").
func (a Archiver) logKept(
	ctx context.Context,
	t bigTarget,
	why Reason,
) {
	logger.Warnf(ctx, "kept %s in place, still over %d bytes (%d bytes): %s", t.Entry.Path, a.BigLimit,
		t.Entry.Version.Size, why)
}
