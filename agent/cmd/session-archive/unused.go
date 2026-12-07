package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
	"omp.local/unmetrecord"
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
	logger.Infof(ctx, "unused: scanning %q and %q for groups idle %v", a.Store.Sessions, a.Store.Hosted, a.MinAge)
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
	n, err := a.preserveBlobs(ctx, entries)
	switch why, err := asChanged(err); {
	case err != nil:
		return err
	case why != "":
		logSkip(ctx, fmt.Sprint(g.Members), why)
		return nil
	}
	// What a move would commit is captured from the checked snapshot before the final guard; nothing is read again
	// after it.
	journals, why, err := a.checkedJournals(ctx, g, entries)
	switch {
	case err != nil:
		return err
	case why != "":
		logSkip(ctx, fmt.Sprint(g.Members), why)
		return nil
	}
	why, err = a.groupBlocker(ctx, g, entries)
	switch {
	case err != nil:
		return err
	case why != "":
		logSkip(ctx, fmt.Sprint(g.Members), why)
		return nil
	}
	if a.DryRun {
		logger.Infof(ctx, "would move %v to %q, preserving %d blob names", g.Members, a.Store.Backup, n)
		return nil
	}
	// The guarded moves run back to back; their records are updated after the loop, also after a partial success.
	var committed []unmetrecord.ColdOutcome
	defer func() {
		for _, o := range committed {
			a.reconcileUnmet(ctx, o)
		}
	}()
	for _, src := range g.Members {
		dst, err := a.Store.SessionBackupPath(src)
		if err != nil {
			return err
		}
		if dst, err = a.Mover.Move(src, dst); err != nil {
			return err
		}
		logger.Infof(ctx, "moved %s -> %s", src, dst)
		if o, ok := journals[src]; ok {
			o.Location = dst
			committed = append(committed, o)
		}
	}
	logger.Infof(ctx, "preserved %d blob names for %v", n, g.Members)
	return nil
}

// checkedJournals returns, for each member of g that is a transcript in the checked snapshot entries and has an
// unmet-bound record, the cold outcome its move commits: session ID, checked version and the record's episode.
// A member that changed since the snapshot is reasonChanged for the whole group; members without a record write
// nothing.
//
// Example: journals, why, err := a.checkedJournals(ctx, g, entries).
func (a Archiver) checkedJournals(
	ctx context.Context,
	g Group,
	entries []groupEntry,
) (map[string]unmetrecord.ColdOutcome, Reason, error) {
	if a.UnmetDir == "" {
		return nil, "", nil
	}
	members := make(map[string]struct{}, len(g.Members))
	for _, m := range g.Members {
		members[m] = struct{}{}
	}
	journals := make(map[string]unmetrecord.ColdOutcome)
	for _, e := range entries {
		if _, member := members[e.Path]; !member {
			continue
		}
		class, err := classifyEntry(e)
		if why, err := asChanged(err); err != nil || why != "" {
			return nil, why, err
		}
		header, transcript := class.Transcript()
		if !transcript {
			continue
		}
		if episode := a.captureEpisode(ctx, e.Path); episode != "" {
			journals[e.Path] = unmetrecord.ColdOutcome{Journal: e.Path, SessionID: string(header.ID),
				Version: recordVersion(e.Version), Archive: coldMoved, Episode: episode}
		}
	}
	return journals, "", nil
}

// groupBlocker is unused's final check right before the move: why g, whose checked snapshot is entries, may not move
// now (live, the ancestor of a live session through parentSession, or changed since entries), or "" when it may.
// Only a group that removes a transcript observes the store's ancestry. Its own and its descendants' liveness is one
// query after that observation; the group is re-listed last, and its member order and every entry's path and
// version must equal the snapshot, so a replacement, rewrite or new member during the observation or the query
// keeps it. A session that starts between this check and the move is not excluded: omp's lease is a query, not a
// reservation.
//
// Example: why, err := a.groupBlocker(ctx, g, entries).
func (a Archiver) groupBlocker(
	ctx context.Context,
	g Group,
	entries []groupEntry,
) (Reason, error) {
	target, transcripts, err := groupScope(entries)
	if err != nil {
		return asChanged(err)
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
	if !slices.Equal(g.Members, now.Members) || !slices.Equal(entries, nowEntries) {
		return reasonChanged, nil
	}
	return "", nil
}
