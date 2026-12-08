package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// projectReadBatch bounds each directory read of a reached project.
//
// Example: dir.ReadDir(projectReadBatch).
const projectReadBatch = 256

// Ancestry protection: omp writes into a session header the session it continues or branches from (parentSession,
// an absolute transcript path or a bare session id), and readers such as eci-active's caller check follow that chain
// by path. A transcript that a live session reaches through the chain is in use even when its own group is idle, so
// removing its path is blocked until no live or uncertain descendant reaches it. An observation that cannot inspect
// a possible transcript or resolve a reference is an error, never a clear answer.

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
	// ancestryScopeStep is listing a reached descendant's project or group for its open-descriptor scope.
	//
	// Example: AncestryError{Step: ancestryScopeStep, Path: "/s/q", Err: syscall.EACCES}.
	ancestryScopeStep
)

// ancestryIndex is one observation of every transcript below the sessions root (every eligible regular file whose
// header is a session header, whatever its name), keyed by path: each transcript's header id, and the transcripts
// that name a parent by canonical path or by bare id.
//
// Example: x, err := s.observeAncestry(); x.childrenByPath["/s/p/r.jsonl"] is ["/s/q/m.jsonl"].
type ancestryIndex struct {
	ids            map[string]SessionID
	childrenByPath map[string][]string
	childrenByID   map[SessionID][]string
	certified      bool
}

// ancestryCollector is observeAncestry's WalkDir visitor: it records every transcript's header.
//
// Example: filepath.WalkDir(s.Sessions, c.visit).
type ancestryCollector struct {
	store     Store
	headers   map[string]transcriptHeader
	certified bool
}

// visit records path's header when path is a transcript. An entry proven gone before it was opened (the walk's own
// fs.ErrNotExist, or the open's bare not-exist path error) is skipped; any other walk or header failure, a composite
// holding a not-exist included, is an AncestryError that ends the observation.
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
	if !d.Type().IsRegular() {
		return nil
	}
	class, certified, err := c.store.classifyVertex(path)
	c.certified = c.certified || certified
	switch {
	case err == nil:
	case isVanishedOpen(err):
		return nil
	default:
		return AncestryError{Step: ancestryHeaderStep, Path: path, Err: err}
	}
	if h, ok := class.Transcript(); ok {
		c.headers[path] = h
	}
	return nil
}

// isVanishedOpen reports whether err is exactly the open's not-exist path error: the file was gone before it could
// be read. A composite error is a real failure even when it holds one.
//
// Example: if isVanishedOpen(err) { return nil }.
func isVanishedOpen(err error) bool {
	pathErr, ok := err.(*fs.PathError)
	return ok && errors.Is(pathErr.Err, fs.ErrNotExist)
}

// realDir returns dir with every symlink resolved in filesystem order (a component before a following ".."), or ""
// when dir does not exist (fs.ErrNotExist, or ENOTDIR for a file in its path). dirs caches each settled resolution of
// this observation.
//
// Example: real, err := realDir("/home/u/.omp/agent/sessions/p/", dirs).
func realDir(
	dir string,
	dirs map[string]string,
) (string, error) {
	if real, settled := dirs[dir]; settled {
		return real, nil
	}
	real, err := filepath.EvalSymlinks(dir)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		real = ""
	default:
		return "", err
	}
	dirs[dir] = real
	return real, nil
}

// resolvePath returns the indexed transcript that the absolute reference raw names, or "" when it names none: its
// raw directory is resolved by realDir (never cleaned first), and the endpoint must be an indexed regular file, so a
// lexical prefix, a basename match, an escape, a dangling reference and a final-component symlink name nothing.
//
// Example: c.resolvePath("/home/u/.omp/agent/sessions/p/a.jsonl", dirs) is "/mnt/.../sessions/p/a.jsonl".
func (c *ancestryCollector) resolvePath(
	raw string,
	dirs map[string]string,
) (string, error) {
	dir, base := filepath.Split(raw)
	real, err := realDir(dir, dirs)
	if err != nil || real == "" || base == "" {
		return "", err
	}
	endpoint := filepath.Join(real, base)
	if _, indexed := c.headers[endpoint]; !indexed {
		return "", nil
	}
	return endpoint, nil
}

// observeAncestry indexes every transcript below each session root and its parentSession reference: an absolute
// path resolves inside the store (resolvePath), so a store-root alias such as the agent dir's sessions symlink
// resolves; a bare id refers to every transcript with that id (a fork shares its id, and an ambiguous id protects
// every candidate). Any failure to inspect a possible transcript or to resolve a reference is an AncestryError; a
// root that does not exist holds none.
//
// Example: x, err := s.observeAncestry().
func (s Store) observeAncestry() (ancestryIndex, error) {
	c := ancestryCollector{store: s, headers: map[string]transcriptHeader{}}
	for _, r := range s.observedRoots() {
		if err := filepath.WalkDir(r.Dir, c.visit); err != nil {
			return ancestryIndex{}, err
		}
	}
	x := ancestryIndex{
		ids:            make(map[string]SessionID, len(c.headers)),
		childrenByPath: map[string][]string{},
		childrenByID:   map[SessionID][]string{},
		certified:      c.certified,
	}
	dirs := map[string]string{}
	for path, h := range c.headers {
		x.ids[path] = h.ID
		if id, ok := h.Parent.ID(); ok {
			x.childrenByID[id] = append(x.childrenByID[id], path)
		}
		raw, ok := h.Parent.Path()
		if !ok {
			continue
		}
		parent, err := c.resolvePath(raw, dirs)
		if err != nil {
			return ancestryIndex{}, AncestryError{Step: ancestryResolveStep, Path: path, Err: err}
		}
		if parent != "" {
			x.childrenByPath[parent] = append(x.childrenByPath[parent], path)
		}
	}
	return x, nil
}

// reverseWalk is one walk from removed transcripts to everything that reaches them through parentSession.
//
// Example: w := reverseWalk{visited: map[string]struct{}{}}; w.push(children).
type reverseWalk struct {
	visited map[string]struct{}
	stack   []string
}

// push queues every path of children not visited yet.
//
// Example: w.push(x.childrenByPath[p]).
func (w *reverseWalk) push(children []string) {
	for _, c := range children {
		if _, seen := w.visited[c]; !seen {
			w.visited[c] = struct{}{}
			w.stack = append(w.stack, c)
		}
	}
}

// descendants returns every indexed transcript outside removed that reaches a transcript in removed through
// parentSession, in no particular order. One reverse walk starts from every removed transcript (nested members
// included, so a descendant outside the group is reached through any of them): each visited transcript expands its
// path children, and its id's bucket of bare-id children once, so the walk is O(transcripts + references) and ends
// on cycles. A removed transcript the observation did not index is an UnobservedSeedError: it changed or vanished
// since the caller read it.
//
// Example: d, err := x.descendants([]string{"/s/p/r.jsonl", "/s/p/r/Worker.jsonl"}).
func (x ancestryIndex) descendants(removed []string) ([]string, error) {
	w := reverseWalk{visited: make(map[string]struct{}, len(removed))}
	for _, p := range removed {
		if _, indexed := x.ids[p]; !indexed {
			return nil, UnobservedSeedError{Path: p}
		}
	}
	w.push(removed)
	expandedIDs := map[SessionID]struct{}{}
	for len(w.stack) > 0 {
		p := w.stack[len(w.stack)-1]
		w.stack = w.stack[:len(w.stack)-1]
		w.push(x.childrenByPath[p])
		if _, expanded := expandedIDs[x.ids[p]]; !expanded {
			expandedIDs[x.ids[p]] = struct{}{}
			w.push(x.childrenByID[x.ids[p]])
		}
	}
	for _, p := range removed {
		delete(w.visited, p)
	}
	found := make([]string, 0, len(w.visited))
	for p := range w.visited {
		found = append(found, p)
	}
	return found, nil
}

// descendantScope returns, from a fresh observation, the liveness scope of every session that reaches a transcript
// in removed: each reached transcript's indexed id (kept even if its path vanished since; ScopeLive deduplicates),
// and the paths of its whole group, since a session also uses its group's other files; a transcript directly in the
// sessions root contributes its own path. Each reached group's key comes from its observed project entry, and the
// keys are binned by project for reachedGroupPaths.
//
// Example: scope, err := a.descendantScope(transcripts).
func (a Archiver) descendantScope(removed []string) (liveScope, error) {
	x, err := a.Store.observeAncestry()
	if err != nil {
		return liveScope{}, err
	}
	reached, err := x.descendants(removed)
	if err != nil {
		return liveScope{}, err
	}
	scope := liveScope{Certified: x.certified}
	keysByProject := map[string]map[GroupKey]struct{}{}
	for _, d := range reached {
		scope.IDs = append(scope.IDs, x.ids[d])
		key, inProject := a.Store.groupKeyOf(d)
		if !inProject {
			scope.Paths = append(scope.Paths, d)
			continue
		}
		if keysByProject[key.Project] == nil {
			keysByProject[key.Project] = map[GroupKey]struct{}{}
		}
		keysByProject[key.Project][key] = struct{}{}
	}
	for project, keys := range keysByProject {
		paths, err := reachedGroupPaths(project, keys)
		if err != nil {
			return liveScope{}, err
		}
		scope.Paths = append(scope.Paths, paths...)
	}
	return scope, nil
}

// reachedGroupPaths opens project once as a directory (O_DIRECTORY, so nothing else can be opened in its place),
// reads it in bounded batches in directory order (scanProject), and returns every path at or below each entry whose
// group is in keys. A project that vanished has no paths. Every other failure, a failed Close included, is an
// AncestryError naming the project or entry, joined with any earlier one, never a clear scope.
//
// Example: paths, err := reachedGroupPaths("/s/q", keys).
func reachedGroupPaths(
	project string,
	keys map[GroupKey]struct{},
) ([]string, error) {
	dir, err := os.OpenFile(project, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	default:
		return nil, AncestryError{Step: ancestryScopeStep, Path: project, Err: err}
	}
	paths, err := scanProject(dir, project, keys)
	if closeErr := dir.Close(); closeErr != nil {
		err = errors.Join(err, AncestryError{Step: ancestryScopeStep, Path: project, Err: closeErr})
	}
	if err != nil {
		return nil, err
	}
	return paths, nil
}

// scanProject reads the open project dir in bounded batches in directory order and collects the selected entries'
// paths; nothing is sorted and unselected entries are never joined or walked. Each batch is processed even when its
// read also failed, and both failures are returned.
//
// Example: paths, err := scanProject(dir, "/s/q", keys).
func scanProject(
	dir *os.File,
	project string,
	keys map[GroupKey]struct{},
) ([]string, error) {
	var c pathCollector
	for {
		batch, readErr := dir.ReadDir(projectReadBatch)
		collectErr := c.addSelected(project, batch, keys)
		eof := false
		switch {
		case readErr == nil:
		case errors.Is(readErr, io.EOF):
			eof = true
		default:
			return nil, errors.Join(collectErr, AncestryError{Step: ancestryScopeStep, Path: project, Err: readErr})
		}
		if collectErr != nil {
			return nil, collectErr
		}
		if eof {
			return c.paths, nil
		}
	}
}

// pathCollector is the descendant open-descriptor scope's WalkDir visitor: it records every path, skipping only an
// entry proven gone.
//
// Example: filepath.WalkDir(member, c.visit).
type pathCollector struct {
	paths []string
}

// addSelected walks, once each, the entries of batch whose group is in keys.
//
// Example: err := c.addSelected("/s/q", batch, keys).
func (c *pathCollector) addSelected(
	project string,
	batch []fs.DirEntry,
	keys map[GroupKey]struct{},
) error {
	for _, e := range batch {
		key, _ := groupMember(project, e.Name(), e.IsDir())
		if _, reached := keys[key]; !reached {
			continue
		}
		root := filepath.Join(project, e.Name())
		if err := filepath.WalkDir(root, c.visit); err != nil {
			return AncestryError{Step: ancestryScopeStep, Path: root, Err: err}
		}
	}
	return nil
}

// visit records path; an entry that vanished (fs.ErrNotExist) is skipped and the walk goes on, any other failure
// ends it.
//
// Example: filepath.WalkDir(member, c.visit).
func (c *pathCollector) visit(
	path string,
	_ fs.DirEntry,
	err error,
) error {
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
	c.paths = append(c.paths, path)
	return nil
}

// groupKeyOf returns the group key of a path below a project dir of a session root, from its project entry alone
// (groupMember), or false for a path directly in a root or below none.
//
// Example: key, ok := s.groupKeyOf(s.Sessions + "/p/x/Worker.jsonl") is session x of project p.
func (s Store) groupKeyOf(path string) (GroupKey, bool) {
	r, ok := s.rootOf(path)
	if !ok {
		return GroupKey{}, false
	}
	rel := strings.TrimPrefix(path, r.Dir+string(filepath.Separator))
	parts := strings.SplitN(rel, string(filepath.Separator), 3)
	if len(parts) < 2 {
		return GroupKey{}, false
	}
	key, _ := groupMember(filepath.Join(r.Dir, parts[0]), parts[1], len(parts) > 2)
	return key, true
}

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
	case ancestryScopeStep:
		return "listing the open-descriptor scope of"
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

// UnobservedSeedError is a transcript about to be removed that the fresh ancestry observation did not index: it
// changed or vanished since it was read, so what reaches it is unknown.
//
// Example: UnobservedSeedError{Path: "/s/p/r.jsonl"}.
type UnobservedSeedError struct {
	Path string
}

// Error names the path.
//
// Example: `session ancestry unknown: "/s/p/r.jsonl" was not observed as a transcript`.
func (e UnobservedSeedError) Error() string {
	return "session ancestry unknown: " + strconv.Quote(e.Path) + " was not observed as a transcript"
}
