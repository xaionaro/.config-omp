package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// bigLimit is the size above which `big` archives a transcript or shrink backup.
	//
	// Example: a 150 MiB transcript exceeds bigLimit.
	bigLimit = 100 << 20

	// activeWindow skips files modified this recently; it matches omp gc's own active-session window.
	//
	// Example: a transcript written 2 minutes ago is left alone.
	activeWindow = 5 * time.Minute

	// staleTempAge is how old an own candidate temp file must be before a run removes it as abandoned.
	//
	// Example: a ".x.jsonl.session-archive-1.tmp" from a crash two hours ago is removed.
	staleTempAge = time.Hour

	// candidateMarker is in the name of every candidate temp file `big` writes beside a transcript.
	//
	// Example: ".x.jsonl.session-archive-123.tmp".
	candidateMarker = ".session-archive-"

	// candidateSuffix ends every candidate temp file name.
	//
	// Example: ".x.jsonl.session-archive-123.tmp".
	candidateSuffix = ".tmp"

	// shrinkBackupMarker and shrinkBackupSuffix identify omp-shrinker backups `<transcript>.shrink-<n>.bak`, which omp
	// never opens.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupMarker = ".shrink-"

	// shrinkBackupSuffix ends every omp-shrinker backup name.
	//
	// Example: "x.jsonl.shrink-1764000000.bak".
	shrinkBackupSuffix = ".bak"
)

// bigKind is what `big` does with an oversized file.
//
// Example: bigTranscript files get a compacted replacement when possible.
type bigKind int

const (
	// bigTranscript is a session transcript: compact and replace it, or move it.
	//
	// Example: "<project>/<stem>.jsonl" of 400 MiB.
	bigTranscript bigKind = iota
	// bigShrinkBackup is an omp-shrinker backup: always move it, never compact it.
	//
	// Example: "<project>/<stem>.jsonl.shrink-1.bak".
	bigShrinkBackup
)

// bigTarget is one oversized file found by `big`.
//
// Example: bigTarget{Path: "/s/p/x.jsonl", Kind: bigTranscript}.
type bigTarget struct {
	Path string
	Kind bigKind
}

// fileSnapshot identifies a file version; any change between planning and publishing aborts the publish.
//
// Example: s0 != s1 means the transcript was appended to.
type fileSnapshot struct {
	Dev   uint64
	Inode uint64
	Size  int64
	MTime time.Time
}

// snapshotOf stats path into a fileSnapshot.
//
// Example: s0, err := snapshotOf("/s/p/x.jsonl").
func snapshotOf(path string) (fileSnapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileSnapshot{}, fmt.Errorf("stat %q: no syscall.Stat_t", path)
	}
	return fileSnapshot{Dev: st.Dev, Inode: st.Ino, Size: info.Size(), MTime: info.ModTime()}, nil
}

// Big archives every oversized transcript and shrink backup under the sessions root. A transcript whose group is
// not live is replaced by a verified tail-keep compaction (<10 MiB) with the original moved to the backup root;
// when no verified candidate exists it is only moved.
//
// Example: err := a.Big(ctx).
func (a Archiver) Big(ctx context.Context) error {
	var errs []error
	if !a.DryRun {
		errs = append(errs, a.removeStaleCandidates(ctx))
	}
	targets, err := a.findBigTargets()
	if err != nil {
		errs = append(errs, err)
	}
	for _, t := range targets {
		err := a.archiveBig(ctx, t)
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			logger.Debugf(ctx, "%q disappeared during the run: %v", t.Path, err)
		default:
			errs = append(errs, fmt.Errorf("%q: %w", t.Path, err))
		}
	}
	return errors.Join(errs...)
}

// findBigTargets lists regular files larger than bigLimit inside project dirs that are transcripts or shrink
// backups; other files, such as a large non-transcript .jsonl, are ignored.
//
// Example: targets, err := a.findBigTargets().
func (a Archiver) findBigTargets() ([]bigTarget, error) {
	var targets []bigTarget
	err := filepath.WalkDir(a.Store.Root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
		if !d.Type().IsRegular() || filepath.Dir(path) == a.Store.Root {
			return nil
		}
		info, err := d.Info()
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
		if info.Size() <= bigLimit {
			return nil
		}

		name := d.Name()
		if strings.Contains(name, shrinkBackupMarker) && strings.HasSuffix(name, shrinkBackupSuffix) {
			targets = append(targets, bigTarget{Path: path, Kind: bigShrinkBackup})
			return nil
		}
		_, ok, err := readTranscriptID(path)
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
		if ok {
			targets = append(targets, bigTarget{Path: path, Kind: bigTranscript})
		}
		return nil
	})
	return targets, err
}

// archiveBig handles one oversized file: skips it while in use or recently modified, otherwise replaces or moves it.
//
// Example: err := a.archiveBig(ctx, bigTarget{Path: p, Kind: bigTranscript}).
func (a Archiver) archiveBig(
	ctx context.Context,
	t bigTarget,
) error {
	s0, err := snapshotOf(t.Path)
	if err != nil {
		return err
	}
	if a.Now.Sub(s0.MTime) < activeWindow {
		a.report("skip active %s: modified within %v", t.Path, activeWindow)
		return nil
	}
	live, why, err := a.bigLive(ctx, t)
	if err != nil || live {
		if live {
			a.report("skip live %s: %s", t.Path, why)
		}
		return err
	}
	backup, err := a.Store.BackupPath(t.Path)
	if err != nil {
		return err
	}
	if a.DryRun {
		a.report("would archive %s (%d bytes) to %s", t.Path, s0.Size, backup)
		return nil
	}

	if t.Kind == bigTranscript {
		candidate, err := a.buildCandidate(ctx, t.Path)
		switch {
		case err == nil:
			return a.publishCandidate(ctx, t, s0, candidate, backup)
		case errors.Is(err, fs.ErrNotExist):
			return err
		default:
			logger.Warnf(ctx, "no replacement for %q, moving it only: %v", t.Path, err)
		}
	}

	unchanged, err := a.unchangedAndIdle(ctx, t, s0)
	if err != nil || !unchanged {
		return err
	}
	dst, err := a.Mover.Move(t.Path, backup)
	if err != nil {
		return err
	}
	a.report("moved %s -> %s", t.Path, dst)
	return nil
}

// bigLive reports whether t is in use: its whole group for a transcript, only open descriptors for a shrink
// backup, which omp never opens or leases.
//
// Example: live, why, err := a.bigLive(ctx, t).
func (a Archiver) bigLive(
	ctx context.Context,
	t bigTarget,
) (bool, string, error) {
	switch t.Kind {
	case bigTranscript:
		g, err := a.Store.GroupOf(t.Path)
		if err != nil {
			return false, "", err
		}
		return a.Live.GroupLive(ctx, g)
	case bigShrinkBackup:
		busy, err := fileOpen(t.Path)
		return busy, "file is open", err
	default:
		return false, "", fmt.Errorf("unknown big target kind %d", t.Kind)
	}
}

// unchangedAndIdle re-checks, right before publishing, that t still matches s0 and is not live; when it is not, the
// file is skipped this run.
//
// Example: ok, err := a.unchangedAndIdle(ctx, t, s0).
func (a Archiver) unchangedAndIdle(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
) (bool, error) {
	live, why, err := a.bigLive(ctx, t)
	if err != nil {
		return false, err
	}
	if live {
		a.report("skip live %s: %s", t.Path, why)
		return false, nil
	}
	s1, err := snapshotOf(t.Path)
	if err != nil {
		return false, err
	}
	if s1 != s0 {
		logger.Warnf(ctx, "skipping %q: it changed during the run", t.Path)
		return false, nil
	}
	return true, nil
}

// buildCandidate writes the tail-keep compaction of transcript path into a new temp file beside it and verifies
// with omp that it resumes identically; it returns the temp path, removing the temp file on failure.
//
// Example: candidate, err := a.buildCandidate(ctx, "/s/p/x.jsonl").
func (a Archiver) buildCandidate(
	ctx context.Context,
	path string,
) (_ string, _err error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+candidateMarker+"*"+candidateSuffix)
	if err != nil {
		return "", err
	}
	defer func() {
		if _err != nil {
			_err = errors.Join(_err, os.Remove(tmp.Name()))
		}
	}()
	err = writeCandidate(src, tmp)
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chtimes(tmp.Name(), time.Time{}, info.ModTime())
	}
	if err != nil {
		return "", err
	}

	if err := a.Verifier.Verify(ctx, path, tmp.Name()); err != nil {
		return "", fmt.Errorf("resume verification: %w", err)
	}
	return tmp.Name(), nil
}

// publishCandidate replaces transcript t with candidate after re-checking it: the original inode is first linked
// (no-clobber) at backup, then candidate is renamed over the original path. The candidate is removed when the
// publish does not happen.
//
// Example: err := a.publishCandidate(ctx, t, s0, "/s/p/.x.jsonl.session-archive-1.tmp", "/b/p/x.jsonl").
func (a Archiver) publishCandidate(
	ctx context.Context,
	t bigTarget,
	s0 fileSnapshot,
	candidate string,
	backup string,
) (_err error) {
	published := false
	defer func() {
		if !published {
			_err = errors.Join(_err, os.Remove(candidate))
		}
	}()

	unchanged, err := a.unchangedAndIdle(ctx, t, s0)
	if err != nil || !unchanged {
		return err
	}
	dst, err := a.linkToBackup(t.Path, backup)
	if err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	if err := os.Rename(candidate, t.Path); err != nil {
		return err
	}
	published = true
	if err := syncDir(filepath.Dir(t.Path)); err != nil {
		return err
	}
	info, err := os.Stat(t.Path)
	if err != nil {
		return err
	}
	a.report("replaced %s (%d -> %d bytes), original at %s", t.Path, s0.Size, info.Size(), dst)
	return nil
}

// linkToBackup makes the backup path a second name of src without overwriting anything: a hard link, retried once
// at a timestamp-suffixed name on collision, or a verified copy when the backup root is another filesystem.
//
// Example: dst, err := a.linkToBackup("/s/p/x.jsonl", "/b/p/x.jsonl").
func (a Archiver) linkToBackup(
	src string,
	dst string,
) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), backupDirPerm); err != nil {
		return "", err
	}
	err := os.Link(src, dst)
	if errors.Is(err, fs.ErrExist) {
		dst = suffixed(dst, a.Now)
		err = os.Link(src, dst)
	}
	switch {
	case err == nil:
		return dst, nil
	case errors.Is(err, syscall.EXDEV):
		return dst, copyFile(src, dst)
	default:
		return "", err
	}
}

// removeStaleCandidates removes own candidate temp files older than staleTempAge left by an interrupted run.
//
// Example: err := a.removeStaleCandidates(ctx).
func (a Archiver) removeStaleCandidates(ctx context.Context) error {
	var errs []error
	err := filepath.WalkDir(a.Store.Root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
		name := d.Name()
		if !d.Type().IsRegular() || !strings.HasPrefix(name, ".") || !strings.Contains(name, candidateMarker) ||
			!strings.HasSuffix(name, candidateSuffix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if a.Now.Sub(info.ModTime()) < staleTempAge {
			return nil
		}
		logger.Debugf(ctx, "removing stale candidate %q", path)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		return nil
	})
	return errors.Join(append(errs, err)...)
}
