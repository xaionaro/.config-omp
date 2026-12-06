package main

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Ancestry protection: omp writes into a session header the session it continues or branches from (parentSession,
// an absolute transcript path or a bare session id), and readers such as eci-active's caller check follow that chain
// by path. A transcript that a live session reaches through the chain is in use even when its own group is idle, so
// removing its path is blocked until no live or uncertain descendant reaches it. An observation that cannot inspect
// a possible transcript or resolve a reference is an error, never a clear answer.

// ancestryIndex is one observation of every transcript (a *.jsonl regular file with a session header; omp names
// every transcript so) below the sessions root, keyed by path: each transcript's header id, and the transcripts that
// name a parent by canonical path or by bare id.
//
// Example: x, err := s.observeAncestry(); x.childrenByPath["/s/p/r.jsonl"] is ["/s/q/m.jsonl"].
type ancestryIndex struct {
	ids            map[string]SessionID
	childrenByPath map[string][]string
	childrenByID   map[SessionID][]string
}

// ancestryCollector is observeAncestry's WalkDir visitor: it records every transcript's header.
//
// Example: filepath.WalkDir(s.Sessions, c.visit).
type ancestryCollector struct {
	headers map[string]transcriptHeader
}

// visit records path's header when path is a transcript. An entry proven gone (fs.ErrNotExist) is skipped; any
// other walk or header failure is an AncestryError that ends the observation.
//
// Example: filepath.WalkDir(s.Sessions, c.visit).
func (c *ancestryCollector) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return AncestryError{Step: ancestryWalkStep, Path: path, Err: err}
	}
	if !d.Type().IsRegular() || !strings.HasSuffix(path, transcriptSuffix) {
		return nil
	}
	h, err := readTranscriptHeader(path)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return AncestryError{Step: ancestryHeaderStep, Path: path, Err: err}
	}
	if h.ID != "" {
		c.headers[path] = h
	}
	return nil
}

// resolvePath returns the indexed transcript that the absolute reference raw names, or "" when it names none: its
// directory is resolved in filesystem order (symlinks before ".."), and the endpoint must be an indexed regular file,
// so a lexical prefix, a basename match, an escape, a dangling reference and a final-component symlink name nothing.
// dirs caches each settled directory resolution of this observation ("" for a directory that does not exist).
//
// Example: c.resolvePath("/home/u/.omp/agent/sessions/p/a.jsonl", dirs) is "/mnt/.../sessions/p/a.jsonl".
func (c *ancestryCollector) resolvePath(
	raw string,
	dirs map[string]string,
) (string, error) {
	dir, base := filepath.Split(raw)
	real, settled := dirs[dir]
	if !settled {
		resolved, err := filepath.EvalSymlinks(dir)
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			resolved = ""
		default:
			return "", err
		}
		dirs[dir] = resolved
		real = resolved
	}
	if real == "" || base == "" {
		return "", nil
	}
	endpoint := filepath.Join(real, base)
	if _, indexed := c.headers[endpoint]; !indexed {
		return "", nil
	}
	return endpoint, nil
}

// observeAncestry indexes every transcript below s.Sessions and its parentSession reference: an absolute path
// resolves inside the store (resolvePath), so a store-root alias such as the agent dir's sessions symlink resolves; a
// bare id refers to every transcript with that id (a fork shares its id, and an ambiguous id protects every
// candidate). Any failure to inspect a possible transcript or to resolve a reference is an AncestryError.
//
// Example: x, err := s.observeAncestry().
func (s Store) observeAncestry() (ancestryIndex, error) {
	c := ancestryCollector{headers: map[string]transcriptHeader{}}
	if err := filepath.WalkDir(s.Sessions, c.visit); err != nil {
		return ancestryIndex{}, err
	}
	x := ancestryIndex{
		ids:            make(map[string]SessionID, len(c.headers)),
		childrenByPath: map[string][]string{},
		childrenByID:   map[SessionID][]string{},
	}
	dirs := map[string]string{}
	for path, h := range c.headers {
		x.ids[path] = h.ID
		switch {
		case h.Parent.Path != "":
			parent, err := c.resolvePath(h.Parent.Path, dirs)
			if err != nil {
				return ancestryIndex{}, AncestryError{Step: ancestryResolveStep, Path: path, Err: err}
			}
			if parent != "" {
				x.childrenByPath[parent] = append(x.childrenByPath[parent], path)
			}
		case h.Parent.ID != "":
			x.childrenByID[h.Parent.ID] = append(x.childrenByID[h.Parent.ID], path)
		}
	}
	return x, nil
}

// descendants returns, sorted, every indexed transcript outside removed that reaches a transcript in removed through
// parentSession. One reverse walk starts from every removed transcript (nested members included, so a descendant
// outside the group is reached through any of them): each visited transcript expands its path children, and its id's
// bucket of bare-id children once, so the walk is O(transcripts + references) and ends on cycles.
//
// Example: d := x.descendants([]string{"/s/p/r.jsonl", "/s/p/r/Worker.jsonl"}).
func (x ancestryIndex) descendants(removed []string) []string {
	visited := map[string]struct{}{}
	expandedIDs := map[SessionID]struct{}{}
	var stack []string
	for _, p := range removed {
		if _, indexed := x.ids[p]; indexed {
			visited[p] = struct{}{}
			stack = append(stack, p)
		}
	}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		children := x.childrenByPath[p]
		if _, expanded := expandedIDs[x.ids[p]]; !expanded {
			expandedIDs[x.ids[p]] = struct{}{}
			children = append(slices.Clip(children), x.childrenByID[x.ids[p]]...)
		}
		for _, c := range children {
			if _, seen := visited[c]; !seen {
				visited[c] = struct{}{}
				stack = append(stack, c)
			}
		}
	}
	for _, p := range removed {
		delete(visited, p)
	}
	return slices.Sorted(maps.Keys(visited))
}

// descendantScope returns the liveness scope of every live-session candidate that reaches a transcript in removed,
// from a fresh observation: each descendant's id, and every path of its group (a transcript directly in the
// sessions root contributes its own path), since a session also uses its group's other files. A descendant proven
// gone contributes only its id.
//
// Example: scope, err := a.descendantScope(transcripts).
func (a Archiver) descendantScope(removed []string) (liveScope, error) {
	x, err := a.Store.observeAncestry()
	if err != nil {
		return liveScope{}, err
	}
	var scope liveScope
	groups := map[GroupKey]struct{}{}
	for _, d := range x.descendants(removed) {
		scope.IDs = append(scope.IDs, x.ids[d])
		g, err := a.Store.GroupOf(d)
		switch {
		case err == nil:
		case errors.As(err, &NotInProjectError{}):
			scope.Paths = append(scope.Paths, d)
			continue
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			return liveScope{}, err
		}
		if _, seen := groups[g.Key]; seen {
			continue
		}
		groups[g.Key] = struct{}{}
		entries, err := g.Entries()
		switch {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			return liveScope{}, err
		}
		for _, e := range entries {
			scope.Paths = append(scope.Paths, e.Path)
		}
	}
	scope.IDs = slices.Compact(slices.Sorted(slices.Values(scope.IDs)))
	return scope, nil
}

// AncestryStep names the part of an ancestry observation that failed.
//
// Example: ancestryHeaderStep.String() is "reading the header of".
type AncestryStep int

const (
	// ancestryWalkStep is walking the sessions tree.
	//
	// Example: AncestryError{Step: ancestryWalkStep, Path: "/s/p/x", Err: syscall.EACCES}.
	ancestryWalkStep AncestryStep = iota
	// ancestryHeaderStep is reading a possible transcript's header.
	//
	// Example: AncestryError{Step: ancestryHeaderStep, Path: "/s/p/x.jsonl", Err: syscall.EACCES}.
	ancestryHeaderStep
	// ancestryResolveStep is resolving a transcript's parentSession path.
	//
	// Example: AncestryError{Step: ancestryResolveStep, Path: "/s/q/m.jsonl", Err: syscall.EACCES}.
	ancestryResolveStep
)

// String names the step as messages show it.
//
// Example: ancestryWalkStep.String() is "walking".
func (s AncestryStep) String() string {
	switch s {
	case ancestryWalkStep:
		return "walking"
	case ancestryHeaderStep:
		return "reading the header of"
	case ancestryResolveStep:
		return "resolving the parentSession of"
	default:
		return "AncestryStep(" + strconv.Itoa(int(s)) + ")"
	}
}

// AncestryError is an ancestry observation that could not inspect Path: which transcripts a live session reaches is
// unknown, so a removal that depends on it stays this run.
//
// Example: AncestryError{Step: ancestryHeaderStep, Path: "/s/q/m.jsonl", Err: syscall.EACCES}.
type AncestryError struct {
	Step AncestryStep
	Path string
	Err  error
}

// Error names the step, the path and the cause.
//
// Example: `session ancestry unknown: reading the header of "/s/q/m.jsonl": permission denied`.
func (e AncestryError) Error() string {
	return "session ancestry unknown: " + e.Step.String() + " " + strconv.Quote(e.Path) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, syscall.EACCES).
func (e AncestryError) Unwrap() error {
	return e.Err
}
