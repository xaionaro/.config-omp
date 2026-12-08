package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	// refusalTempPrefix starts the temp file a memo is written to before its rename; SweepStale removes stale ones.
	//
	// Example: <backup>/big-refusals/.refusal-123.
	refusalTempPrefix = ".refusal-"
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

// rememberedRefusal returns the reason a content refusal of exactly t's version was recorded, or "" when none was
// (no memo, or one for another version). A memo that cannot be read or parsed is a cache miss: it is diagnosed in
// the log and never blocks the gate or the still-over report.
//
// Example: why := a.rememberedRefusal(ctx, t).
func (a Archiver) rememberedRefusal(
	ctx context.Context,
	t bigTarget,
) Reason {
	memo := a.refusalPath(t.Entry.Path)
	data, err := readMemo(memo)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	var r bigRefusal
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err != nil {
		logger.Warnf(ctx, "ignoring unusable refusal memo %s of %s: %v", memo, t.Entry.Path, err)
		return ""
	}
	if r.Path != t.Entry.Path || r.Version != refusalVersion(t.Entry.Version) {
		return ""
	}
	return r.Reason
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
	tmp, err := os.CreateTemp(dir, refusalTempPrefix+"*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	if err := os.Rename(tmp.Name(), a.refusalPath(t.Entry.Path)); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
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

// logDryRun reports what a real run would do with t, writing nothing: an oversized file that is not a transcript
// would move; a transcript (one without a remembered refusal: archiveBig reports those first, before any blob
// scan) would be replaced only if its compaction verifies, and otherwise stay in place.
//
// Example: a.logDryRun(ctx, t, backup, n).
func (a Archiver) logDryRun(
	ctx context.Context,
	t bigTarget,
	backup string,
	blobs int,
) {
	if _, transcript := t.Class.Transcript(); !transcript {
		logger.Infof(ctx, "would archive %s (%d bytes) to %s, preserving %d blob names", t.Entry.Path,
			t.Entry.Version.Size, backup, blobs)
		return
	}
	logger.Infof(ctx, "would replace %s (%d bytes) only if its compaction verifies (original to %s); otherwise it "+
		"stays in place", t.Entry.Path, t.Entry.Version.Size, backup)
}

// readMemo reads a memo through openRegular: a symlink, FIFO or other non-regular memo is an error (a cache miss
// for the caller), and the open never waits for a FIFO writer.
//
// Example: data, err := readMemo(a.refusalPath(path)).
func readMemo(path string) (_ []byte, _err error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer closeJoin(&_err, f)
	return io.ReadAll(f)
}
