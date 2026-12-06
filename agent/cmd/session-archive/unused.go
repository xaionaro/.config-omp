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

// Unused moves every session group that is not live and whose newest file or directory mtime is older than minAge
// to the mirrored path under the backup root, keeping the group together.
//
// Example: err := a.Unused(ctx, defaultMinAge).
func (a Archiver) Unused(
	ctx context.Context,
	minAge time.Duration,
) error {
	groups, err := a.Store.ListGroups()
	errs := []error{err}
	cutoff := a.Now.Add(-minAge)
	for _, g := range groups {
		err := a.archiveUnusedGroup(ctx, g, cutoff)
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			logger.Debugf(ctx, "group %s/%s changed during the run: %v", g.Key.Project, g.Key.Stem, err)
		default:
			errs = append(errs, fmt.Errorf("group %v: %w", g.Members, err))
		}
	}
	return errors.Join(errs...)
}

// archiveUnusedGroup moves g's members in move order when g is idle since cutoff and not live.
//
// Example: err := a.archiveUnusedGroup(ctx, g, now.Add(-defaultMinAge)).
func (a Archiver) archiveUnusedGroup(
	ctx context.Context,
	g Group,
	cutoff time.Time,
) error {
	newest, err := g.NewestModTime()
	if err != nil {
		return err
	}
	if !newest.Before(cutoff) {
		return nil
	}
	live, why, err := a.Live.GroupLive(ctx, g)
	if err != nil {
		return err
	}
	if live {
		a.report("skip live %v: %s", g.Members, why)
		return nil
	}

	for _, src := range g.Members {
		dst, err := a.Store.BackupPath(src)
		if err != nil {
			return err
		}
		if a.DryRun {
			a.report("would move %s -> %s", src, dst)
			continue
		}
		dst, err = a.Mover.Move(src, dst)
		if err != nil {
			return err
		}
		a.report("moved %s -> %s", src, dst)
	}
	return nil
}
