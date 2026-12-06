package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Ancestry protection: omp writes into a session header the session it continues or branches from (parentSession,
// an absolute transcript path or a bare session id), and readers such as eci-active's caller check follow that chain
// by path. A transcript that a live session reaches through the chain is in use even when its own group is idle, so
// removing its path is blocked until no live or uncertain descendant reaches it.

// ancestryIndex is one observation of every transcript (a *.jsonl file with a session header) below the sessions
// root: each transcript's header id and the indexed transcripts its parentSession resolves to.
//
// Example: x, err := s.observeAncestry(); x.parents["/s/q/m.jsonl"] is ["/s/p/r.jsonl"].
type ancestryIndex struct {
	ids     map[string]SessionID
	parents map[string][]string
}

// ancestryCollector is observeAncestry's WalkDir visitor: it records every transcript's header.
//
// Example: filepath.WalkDir(s.Sessions, c.visit).
type ancestryCollector struct {
	headers map[string]transcriptHeader
}

// visit records path's header when path is a transcript. An entry that vanishes or cannot be read is skipped: the
// listing and the finder report it as that item's error, and its ancestry stays unknown to this observation.
//
// Example: filepath.WalkDir(s.Sessions, c.visit).
func (c *ancestryCollector) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, transcriptSuffix) {
		return nil
	}
	h, err := readTranscriptHeader(path)
	if err != nil || h.ID == "" {
		return nil
	}
	c.headers[path] = h
	return nil
}

// observeAncestry indexes every transcript below s.Sessions and resolves each parentSession inside the store: an
// absolute path through its directory's real path (so a store-root alias such as the agent dir's sessions symlink
// resolves, and a path outside the store resolves to nothing), a bare id to every transcript with that id (a fork
// shares its id, and an ambiguous id protects every candidate).
//
// Example: x, err := s.observeAncestry().
func (s Store) observeAncestry() (ancestryIndex, error) {
	c := ancestryCollector{headers: map[string]transcriptHeader{}}
	if err := filepath.WalkDir(s.Sessions, c.visit); err != nil {
		return ancestryIndex{}, err
	}
	x := ancestryIndex{ids: map[string]SessionID{}, parents: map[string][]string{}}
	byID := map[SessionID][]string{}
	for path, h := range c.headers {
		x.ids[path] = h.ID
		byID[h.ID] = append(byID[h.ID], path)
	}
	realDirs := map[string]string{}
	for path, h := range c.headers {
		x.parents[path] = c.resolveParent(h.Parent, byID, realDirs)
	}
	return x, nil
}

// resolveParent returns the indexed transcripts parent names; realDirs caches each directory's real path.
//
// Example: c.resolveParent("/home/u/.omp/agent/sessions/p/a.jsonl", byID, realDirs) is ["/mnt/.../p/a.jsonl"].
func (c *ancestryCollector) resolveParent(
	parent string,
	byID map[SessionID][]string,
	realDirs map[string]string,
) []string {
	switch {
	case parent == "":
		return nil
	case filepath.IsAbs(parent):
		dir := filepath.Dir(filepath.Clean(parent))
		real, ok := realDirs[dir]
		if !ok {
			// An unresolvable directory names no indexed transcript; "" is cached so it is resolved once.
			real, _ = filepath.EvalSymlinks(dir)
			realDirs[dir] = real
		}
		if real == "" {
			return nil
		}
		if _, ok := c.headers[filepath.Join(real, filepath.Base(parent))]; !ok {
			return nil
		}
		return []string{filepath.Join(real, filepath.Base(parent))}
	default:
		return byID[SessionID(parent)]
	}
}

// descendants returns, sorted, every indexed transcript outside removed whose parentSession chain reaches an indexed
// transcript inside removed. The walk keeps a visited set, so a cycle ends.
//
// Example: d := x.descendants(map[string]struct{}{"/s/p/r.jsonl": {}}).
func (x ancestryIndex) descendants(removed map[string]struct{}) []string {
	var found []string
	for path := range x.ids {
		if _, inside := removed[path]; inside {
			continue
		}
		if x.reaches(path, removed) {
			found = append(found, path)
		}
	}
	slices.Sort(found)
	return found
}

// reaches reports whether an ancestor of path is in removed.
//
// Example: x.reaches("/s/q/leaf.jsonl", removed).
func (x ancestryIndex) reaches(
	path string,
	removed map[string]struct{},
) bool {
	visited := map[string]struct{}{path: {}}
	stack := slices.Clone(x.parents[path])
	for len(stack) > 0 {
		ancestor := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, inside := removed[ancestor]; inside {
			return true
		}
		if _, seen := visited[ancestor]; seen {
			continue
		}
		visited[ancestor] = struct{}{}
		stack = append(stack, x.parents[ancestor]...)
	}
	return false
}

// liveDescendant is the ancestry part of a final check before removing paths: from a fresh observation it returns
// why a live or uncertain session (lease held or unknown, or its transcript open) reaches a transcript among removed
// through parentSession, or "" when none does. A liveness failure is a LivenessError, as in GroupLive. It narrows,
// but cannot close, the window in which a new descendant starts between this check and the move: omp's lease is a
// query, not a reservation.
//
// Example: why, err := a.liveDescendant(ctx, []string{"/s/p/r.jsonl"}).
func (a Archiver) liveDescendant(
	ctx context.Context,
	removed []string,
) (Reason, error) {
	x, err := a.Store.observeAncestry()
	if err != nil {
		return "", err
	}
	set := make(map[string]struct{}, len(removed))
	for _, p := range removed {
		set[p] = struct{}{}
	}
	var entries []groupEntry
	for _, d := range x.descendants(set) {
		info, err := os.Lstat(d)
		switch {
		case err == nil:
			entries = append(entries, groupEntry{Path: d, Info: info})
		case errors.Is(err, fs.ErrNotExist):
			// A descendant that vanished since the observation is not live.
		default:
			return "", err
		}
	}
	if len(entries) == 0 {
		return "", nil
	}
	why, err := a.Live.GroupLive(ctx, entries)
	if err != nil || why == "" {
		return why, err
	}
	return "ancestor of a live session: " + why, nil
}
