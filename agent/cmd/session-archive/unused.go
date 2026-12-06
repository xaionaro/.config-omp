package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	logger.Debugf(ctx, "unused: scanning %q for groups idle %v", a.Store.Sessions, minAge)
	groups, err := a.Store.ListGroups()
	errs := []error{err}
	cutoff := a.Now.Add(-minAge)
	for _, g := range groups {
		err := a.archiveUnusedGroup(ctx, g, cutoff)
		switch {
		case err == nil:
		case errors.Is(err, errLivenessUnknown):
			return errors.Join(append(errs, err)...)
		case errors.Is(err, fs.ErrNotExist):
			logger.Infof(ctx, "changed during the run, skipped %v: %v", g.Members, err)
		default:
			logger.Errorf(ctx, "archiving %v: %v", g.Members, err)
			errs = append(errs, fmt.Errorf("group %v: %w", g.Members, err))
		}
	}
	return errors.Join(errs...)
}

// archiveUnusedGroup moves g's members in move order when g is idle since cutoff and not live, after preserving the
// blobs they reference.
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
	why, err := a.Live.GroupLive(ctx, entries)
	if err != nil {
		return err
	}
	if why != "" {
		logger.Infof(ctx, "skip live %v: %s", g.Members, why)
		return nil
	}
	n, err := a.preserveBlobs(ctx, g.Members)
	if err != nil {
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
		if dst, err = a.Mover.Move(src, dst, collisionSuffix); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, g.Members)
	return nil
}
