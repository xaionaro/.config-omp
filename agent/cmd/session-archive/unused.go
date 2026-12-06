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
	logger.Infof(ctx, "unused: scanning %q for groups idle %v", a.Store.Sessions, minAge)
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
	final, ok, err := a.idleAndNotLive(ctx, g.Key, cutoff)
	if err != nil || !ok {
		return err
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
		if dst, err = a.Mover.Move(src, dst, collisionSuffix); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, final.Members)
	return nil
}

// idleAndNotLive is unused's final check right before the move: it re-lists the group with key and reports it when
// it is still idle before cutoff and not live.
//
// Example: g, ok, err := a.idleAndNotLive(ctx, key, cutoff).
func (a Archiver) idleAndNotLive(
	ctx context.Context,
	key GroupKey,
	cutoff time.Time,
) (Group, bool, error) {
	groups, err := listProjectGroups(key.Project, &key)
	if err != nil {
		return Group{}, false, err
	}
	if len(groups) != 1 {
		return Group{}, false, fmt.Errorf("group %s/%s: %w", key.Project, key.Name, fs.ErrNotExist)
	}
	g := groups[0]
	entries, err := g.Entries()
	if err != nil {
		return Group{}, false, err
	}
	if !newestModTime(entries).Before(cutoff) {
		logger.Infof(ctx, "changed during the run, skipped %v", g.Members)
		return Group{}, false, nil
	}
	why, err := a.Live.GroupLive(ctx, entries)
	if err != nil {
		return Group{}, false, err
	}
	if why != "" {
		logger.Infof(ctx, "skip live %v: %s", g.Members, why)
		return Group{}, false, nil
	}
	return g, true, nil
}
