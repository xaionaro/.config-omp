package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// defaultMinAge is how long a session group must stay unmodified before `unused` moves it; a week leaves room to
	// resume recent sessions.
	//
	// Example: -min-age 168h.
	defaultMinAge = 7 * 24 * time.Hour
)

// Unused moves every group that is not live and whose newest file or directory mtime is older than a.MinAge to the
// mirrored path under the backup root, keeping the group together. An invalid config (Validate) is an error. A liveness
// failure returns at once; a group-local failure skips that group.
//
// Example: err := a.Unused(ctx).
func (a Archiver) Unused(ctx context.Context) error {
	if err := a.Validate(); err != nil {
		return err
	}
	logger.Infof(ctx, "unused: scanning %q for groups idle %v", a.Store.Sessions, a.MinAge)
	groups, err := a.Store.ListGroups()
	errs := []error{err}
	cutoff := a.Now.Add(-a.MinAge)
	for _, g := range groups {
		err := keepItemError(ctx, fmt.Sprint(g.Members), a.archiveUnusedGroup(ctx, g, cutoff))
		errs = append(errs, err)
		if errors.As(err, &LivenessError{}) {
			break
		}
	}
	return errors.Join(errs...)
}

// archiveUnusedGroup moves g when it is idle since cutoff and not live. The group's entries are read once, and that
// snapshot drives everything: the age filter, blob preparation, the transcripts whose removal needs the ancestry
// check, and the one final liveness query (groupBlocker). The group is then re-listed once, and g moves only if every
// entry is still the version that was checked; nothing is scanned after that comparison.
//
// Example: err := a.archiveUnusedGroup(ctx, g, now.Add(-defaultMinAge)).
func (a Archiver) archiveUnusedGroup(
	ctx context.Context,
	g Group,
	cutoff time.Time,
) error {
	entries, err := g.Entries()
	if err != nil {
		return err
	}
	if !newestModTime(entries).Before(cutoff) {
		return nil
	}
	n, err := a.preserveBlobs(ctx, g.Members)
	if err != nil {
		return err
	}
	why, err := a.groupBlocker(ctx, g, entries)
	if err != nil || why != "" {
		logSkip(ctx, fmt.Sprint(g.Members), why)
		return err
	}
	if a.DryRun {
		logger.Infof(ctx, "would move %v to %q, preserving %d blob names", g.Members, a.Store.Backup, n)
		return nil
	}
	for _, src := range g.Members {
		dst, err := a.Store.SessionBackupPath(src)
		if err != nil {
			return err
		}
		if dst, err = a.Mover.Move(src, dst); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, g.Members)
	return nil
}

// groupBlocker is unused's final check right before the move: why g, whose checked snapshot is entries, may not move
// now (live, the ancestor of a live session through parentSession, or changed since entries), or "" when it may.
// Only a group that removes a transcript observes the store's ancestry. Its own and its descendants' liveness is one
// query after that observation; the group is re-listed last and every entry must be the same version (identity,
// type, size, mtime and ctime), so a replacement or a new member during the observation or the query keeps it. A
// session that starts between this check and the move is not excluded: omp's lease is a query, not a reservation.
//
// Example: why, err := a.groupBlocker(ctx, g, entries).
func (a Archiver) groupBlocker(
	ctx context.Context,
	g Group,
	entries []groupEntry,
) (Reason, error) {
	target, transcripts, err := groupScope(entries)
	if err != nil {
		return "", err
	}
	var descendants liveScope
	if len(transcripts) > 0 {
		if descendants, err = a.descendantScope(transcripts); err != nil {
			return "", err
		}
	}
	why, err := a.Live.ScopeLive(ctx, target, descendants)
	if err != nil || why != "" {
		return why, err
	}
	now, err := a.Store.RelistGroup(g.Key)
	if err != nil {
		return "", err
	}
	nowEntries, err := now.Entries()
	if err != nil {
		return "", err
	}
	if !slices.Equal(g.Members, now.Members) || !slices.EqualFunc(entries, nowEntries, sameEntryVersion) {
		return reasonChanged, nil
	}
	return "", nil
}

// sameEntryVersion reports whether two group entries are the same version of the same path: same file (device and
// inode), type and permissions, size, mtime and, where the stat exposes it, change time, which an in-place rewrite
// that restores the mtime still moves.
//
// Example: slices.EqualFunc(before, after, sameEntryVersion).
func sameEntryVersion(
	a groupEntry,
	b groupEntry,
) bool {
	if a.Path != b.Path || !os.SameFile(a.Info, b.Info) || a.Info.Mode() != b.Info.Mode() {
		return false
	}
	if a.Info.Size() != b.Info.Size() || !a.Info.ModTime().Equal(b.Info.ModTime()) {
		return false
	}
	as, aok := a.Info.Sys().(*syscall.Stat_t)
	bs, bok := b.Info.Sys().(*syscall.Stat_t)
	return aok == bok && (!aok || as.Ctim == bs.Ctim)
}
