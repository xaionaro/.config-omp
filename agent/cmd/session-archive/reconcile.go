package main

import (
	"context"

	"github.com/facebookincubator/go-belt/tool/logger"
	"omp.local/unmetrecord"
)

// Cold reconciliation of omp-hosted's unmet-bound records: when a guarded archival commits for a transcript, the
// episode recorded for that exact journal, session and checked version is updated with the actual cold outcome. A
// different version, a skip or a dry run touches nothing, and a reconciliation failure is reported on its own,
// never as a failure of the archival that already committed.

const (
	// coldMoved names a cold archival that moved the journal to backup.
	//
	// Example: "cold-moved".
	coldMoved = "cold-moved"

	// coldReplaced names a cold archival that replaced the journal by a verified candidate.
	//
	// Example: "cold-replaced".
	coldReplaced = "cold-replaced"
)

// recordVersion converts a checked file version to the record's form.
//
// Example: v := recordVersion(t.Entry.Version).
func recordVersion(v fileVersion) unmetrecord.Version {
	return unmetrecord.Version{Dev: v.Dev, Ino: v.Ino, Size: v.Size, ModNs: v.ModTime().UnixNano()}
}

// captureEpisode reads, before an archival's final guard, the episode of journal's unmet-bound record; "" when
// journal is not a hosted journal (only omp-hosted keeps episodes, and only for its own store), when there is no
// record (nothing will be written then) or when it cannot be read, which is logged.
//
// Example: episode := a.captureEpisode(ctx, t.Entry.Path).
func (a Archiver) captureEpisode(
	ctx context.Context,
	journal string,
) string {
	if a.UnmetDir == "" {
		return ""
	}
	if r, ok := a.Store.rootOf(journal); !ok || r.Namespace != hostedSessionsDirName {
		return ""
	}
	episode, _, err := unmetrecord.EpisodeOf(a.UnmetDir, journal)
	if err != nil {
		logger.Errorf(ctx, "reading the unmet-bound record of %s: %v", journal, err)
	}
	return episode
}

// reconcileUnmet records the committed cold outcome o on its matching episode, if there is one; it logs, and never
// returns, a failure, since the archival itself has committed.
//
// Example: a.reconcileUnmet(ctx, unmetrecord.ColdOutcome{...}).
func (a Archiver) reconcileUnmet(
	ctx context.Context,
	o unmetrecord.ColdOutcome,
) {
	if a.UnmetDir == "" || o.SessionID == "" || o.Episode == "" {
		return
	}
	changed, err := unmetrecord.Reconcile(a.UnmetDir, o, a.BigLimit)
	switch {
	case err != nil:
		logger.Errorf(ctx, "reconciling the unmet-bound record of %s after %s: %v", o.Journal, o.Archive, err)
	case changed:
		logger.Infof(ctx, "recorded %s of %s on its unmet-bound record", o.Archive, o.Journal)
	}
}
