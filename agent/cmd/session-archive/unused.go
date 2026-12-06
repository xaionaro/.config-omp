package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	why, err := a.groupBlocker(ctx, final, cutoff)
	if err != nil || why != "" {
		logSkip(ctx, fmt.Sprint(final.Members), why)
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
		if dst, err = a.Mover.Move(src, dst); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, final.Members)
	return nil
}

// groupBlocker is unused's final check right before the move: why g may not move now (modified since cutoff, live,
// or the ancestor of a live session through parentSession), or "" when it may. The group's transcripts are read
// first: only a group that removes a transcript observes the store's ancestry. Its own and its descendants'
// liveness is one query after that observation, and the group is re-listed last, so a member added or modified
// during the observation or the query keeps it. A session that starts between this check and the move is not
// excluded: omp's lease is a query, not a reservation. The caller logs the reason.
//
// Example: why, err := a.groupBlocker(ctx, g, cutoff).
func (a Archiver) groupBlocker(
	ctx context.Context,
	g Group,
	cutoff time.Time,
) (Reason, error) {
	entries, err := g.Entries()
	if err != nil {
		return "", err
	}
	if !newestModTime(entries).Before(cutoff) {
		return reasonChanged, nil
	}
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
	if !slices.EqualFunc(entries, nowEntries, sameEntryPath) || !newestModTime(nowEntries).Before(cutoff) {
		return reasonChanged, nil
	}
	return "", nil
}

// sameEntryPath reports whether two group entries name the same path.
//
// Example: slices.EqualFunc(before, after, sameEntryPath).
func sameEntryPath(
	a groupEntry,
	b groupEntry,
) bool {
	return a.Path == b.Path
}
