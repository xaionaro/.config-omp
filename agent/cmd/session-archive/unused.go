package main

import (
	"context"
	"errors"
	"fmt"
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

// Unused moves every group that is not live and whose newest file or directory mtime is older than minAge to the
// mirrored path under the backup root, keeping the group together. A liveness failure returns at once; a
// group-local failure skips that group.
//
// Example: err := a.Unused(ctx, defaultMinAge).
func (a Archiver) Unused(
	ctx context.Context,
	minAge time.Duration,
) error {
	logger.Infof(ctx, "unused: scanning %q for groups idle %v", a.Store.Sessions, minAge)
	groups, err := a.Store.ListGroups()
	errs := []error{err}
	cutoff := a.Now.Add(-minAge)
	for _, g := range groups {
		stop, keep := classifyItemError(ctx, fmt.Sprint(g.Members), a.archiveUnusedGroup(ctx, g, cutoff))
		errs = append(errs, keep)
		if stop {
			break
		}
	}
	return errors.Join(errs...)
}

// archiveUnusedGroup moves g when it is idle since cutoff and not live. Order: age filter, preserve the group's
// blobs, re-list the group, then the final check (still idle, not live) and at once the move of every member.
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
	final, err := a.Store.RelistGroup(g.Key)
	if err != nil {
		return err
	}
	why, err := a.notIdleOrLive(ctx, final, cutoff)
	if err != nil {
		return err
	}
	if why != "" {
		logger.Infof(ctx, "skip %v: %s", final.Members, why)
		return nil
	}
	if a.DryRun {
		logger.Infof(ctx, "would move %v to %q, preserving %d blob names", final.Members, a.Store.Backup, n)
		return nil
	}
	for _, src := range final.Members {
		dst, err := a.Store.SessionBackupPath(src)
		if err != nil {
			return err
		}
		if dst, err = a.Mover.Move(src, dst); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, final.Members)
	return nil
}

// notIdleOrLive is unused's final check right before the move: it returns why g may not move now (modified since
// cutoff, or live), or "" when it may.
//
// Example: why, err := a.notIdleOrLive(ctx, g, cutoff).
func (a Archiver) notIdleOrLive(
	ctx context.Context,
	g Group,
	cutoff time.Time,
) (string, error) {
	entries, err := g.Entries()
	if err != nil {
		return "", err
	}
	if !newestModTime(entries).Before(cutoff) {
		return "changed during the run", nil
	}
	why, err := a.Live.GroupLive(ctx, entries)
	if err != nil || why == "" {
		return "", err
	}
	return "live: " + why, nil
}
