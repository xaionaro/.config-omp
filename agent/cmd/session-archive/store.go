package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// headerScanLimit is the first transcript header window, excluding a one-byte newline lookahead; a leading record
	// that is still a possible JSON object at its end grows the read to headerMaxPrefix.
	//
	// Example: a transcript's `{"type":"session",...}` record usually lies within its first headerScanLimit bytes.
	headerScanLimit = 16 << 10

	// headerMaxPrefix is the largest leading prefix read to find a header, omp's own session header reader budget.
	//
	// Example: a one-line header of 20 KiB is read in full; one still incomplete at 1 MiB is an uncertainty error.
	headerMaxPrefix = 1 << 20

	// headerRecordLimit is how many leading records compaction treats as the place of the session header (an
	// optional title slot comes first); the archiver's own header classification does not count lines.
	//
	// Example: line 1 title slot, line 2 session header.
	headerRecordLimit = 2

	// transcriptSuffix is the extension omp gives session transcripts.
	//
	// Example: ".../<project>/<stem>.jsonl" is a group's main transcript.
	transcriptSuffix = ".jsonl"

	// sessionsDirName is omp's session store inside the agent dir, mirrored in the backup root.
	//
	// Example: "~/.omp/agent/sessions".
	sessionsDirName = "sessions"

	// hostedSessionsDirName is the session store of omp generations that omp-hosted runs (each project's private
	// --session-dir lies below it), mirrored in the backup root under the same name.
	//
	// Example: "~/.omp/agent/hosted-sessions/--home-u-proj--/<stem>.jsonl".
	hostedSessionsDirName = "hosted-sessions"

	// blobsDirName is omp's content-addressed blob store inside the agent dir, mirrored in the backup root.
	//
	// Example: "~/.omp/agent/blobs/<sha256>.png".
	blobsDirName = "blobs"

	// scratchDirName holds the tool's own temporary copies inside the backup root; a stale sweep empties it.
	//
	// Example: "~/tmp/backup/omp-agent/.session-archive-tmp/copy-123".
	scratchDirName = ".session-archive-tmp"

	// jsonWhitespace is the bytes JSON allows between tokens.
	//
	// Example: bytes.TrimLeft(line, jsonWhitespace).
	jsonWhitespace = " \t\r\n"
)

// parentRefKind says which form of parentSession reference a ParentRef holds.
//
// Example: parentByPath.
type parentRefKind int

const (
	// The zero kind is a header that names no parent session: the zero ParentRef.
	_ parentRefKind = iota
	// parentByPath is an absolute transcript path, kept as written.
	//
	// Example: "/home/u/.omp/agent/sessions/p/<ts>_01a1....jsonl".
	parentByPath
	// parentByID is a bare session ID.
	//
	// Example: "01a1b3e4-a712-7360-b5ec-829e3c86bf29".
	parentByID
)

// Store is the resolved omp agent dir layout and the backup root that mirrors it.
//
// Example: s, err := NewStore("~/.omp/agent", "~/tmp/backup/omp-agent").
type Store struct {
	// AgentDir is the resolved omp agent dir.
	AgentDir string
	// Sessions is the resolved sessions root, so its paths match /proc fd links.
	Sessions string
	// Hosted is the resolved hosted sessions root (hostedSessionsDirName); it may not exist yet.
	Hosted string
	// Blobs is the resolved blob store; it is resolved from AgentDir, never from Sessions, which may be a symlink
	// onto another filesystem.
	Blobs string
	// Backup is the absolute backup root.
	Backup string
	// Unsupported are existing session roots no duty may move anything in (on another filesystem than Backup, or the
	// hosted root nested with the sessions root); every duty reports them.
	Unsupported []UnsupportedRootError
	// Headers, when set, adjudicates content-uncertain headers with the pinned stock build for this run; nil keeps
	// every such file protected.
	Headers *HeaderOracle
	// HeadersErr is why this run has no oracle (setup failed); every content-uncertain header stays protected with it.
	HeadersErr error
	// excluded are the roles (namespaces) of the session roots the duties skip: absent ones (nothing to keep bounded)
	// and Unsupported ones. A role, not a path: a hosted root aliasing the sessions root excludes only hosting.
	excluded []string
	// absent are the session roots that do not exist.
	absent []string
}

// sessionRoot is one session store the archiver keeps bounded: its resolved directory, laid out as omp's sessions
// root (<dir>/<project>/<stem>.jsonl), and the name of its mirror below the backup root.
//
// Example: sessionRoot{Dir: s.Hosted, Namespace: hostedSessionsDirName}.
type sessionRoot struct {
	Dir       string
	Namespace string
}

// roots returns the session roots that exist and can be kept bounded, the only ones a duty moves in: omp's sessions
// root, then the hosted sessions root.
//
// Example: for _, r := range s.roots() { filepath.WalkDir(r.Dir, visit) }.
func (s Store) roots() []sessionRoot {
	all := []sessionRoot{
		{Dir: s.Sessions, Namespace: sessionsDirName},
		{Dir: s.Hosted, Namespace: hostedSessionsDirName},
	}
	return slices.DeleteFunc(all, func(r sessionRoot) bool { return slices.Contains(s.excluded, r.Namespace) })
}

// observedRoots returns every existing session root for safety discovery (ancestry), including those no duty may move
// in: their transcripts still reach movable ones. A root equal to or nested in an earlier one is walked as part of it,
// once.
//
// Example: for _, r := range s.observedRoots() { filepath.WalkDir(r.Dir, visit) }.
func (s Store) observedRoots() []sessionRoot {
	var out []sessionRoot
	for _, r := range []sessionRoot{
		{Dir: s.Sessions, Namespace: sessionsDirName},
		{Dir: s.Hosted, Namespace: hostedSessionsDirName},
	} {
		if slices.Contains(s.absent, r.Dir) || slices.ContainsFunc(out, func(o sessionRoot) bool { return pathWithin(r.Dir, o.Dir) }) {
			continue
		}
		// r holds an earlier root: walking r covers it.
		out = append(slices.DeleteFunc(out, func(o sessionRoot) bool { return pathWithin(o.Dir, r.Dir) }), r)
	}
	return out
}

// rootOf returns the session root path lies strictly below, or false when it lies below none.
//
// Example: r, ok := s.rootOf(s.Hosted + "/p/x.jsonl"); r.Namespace is hostedSessionsDirName.
func (s Store) rootOf(path string) (sessionRoot, bool) {
	for _, r := range s.roots() {
		if path != r.Dir && pathWithin(path, r.Dir) && !s.belowNestedRoot(r, path) {
			return r, true
		}
	}
	return sessionRoot{}, false
}

// NewStore resolves agentDir's sessions root, hosted sessions root and blob store (following symlinks) and the
// backup root, and refuses a backup root that contains, or lies in, any of them or the agent dir.
//
// Example: s, err := NewStore(filepath.Join(home, ".omp/agent"), filepath.Join(home, "tmp/backup/omp-agent")).
func NewStore(
	agentDir string,
	backup string,
) (Store, error) {
	var s Store
	var err error
	if s.AgentDir, err = resolveMaybeMissing(agentDir); err != nil {
		return Store{}, RootError{Root: rootAgentDir, Path: agentDir, Err: err}
	}
	if s.Sessions, err = resolveMaybeMissing(filepath.Join(agentDir, sessionsDirName)); err != nil {
		return Store{}, RootError{Root: rootSessions, Err: err}
	}
	if s.Hosted, err = resolveMaybeMissing(filepath.Join(agentDir, hostedSessionsDirName)); err != nil {
		return Store{}, RootError{Root: rootHosted, Err: err}
	}
	if s.Blobs, err = resolveMaybeMissing(filepath.Join(agentDir, blobsDirName)); err != nil {
		return Store{}, RootError{Root: rootBlobs, Err: err}
	}
	if s.Backup, err = resolveMaybeMissing(backup); err != nil {
		return Store{}, RootError{Root: rootBackup, Path: backup, Err: err}
	}
	for _, dir := range []string{s.AgentDir, s.Sessions, s.Hosted, s.Blobs} {
		if pathWithin(s.Backup, dir) || pathWithin(dir, s.Backup) {
			return Store{}, RootOverlapError{Backup: s.Backup, Dir: dir}
		}
	}
	// A hosted root equal to or nested with the sessions root would be walked twice as two stores.
	if pathWithin(s.Hosted, s.Sessions) || pathWithin(s.Sessions, s.Hosted) {
		s.Unsupported = append(s.Unsupported,
			UnsupportedRootError{Dir: s.Hosted, Err: RootNestingError{Hosted: s.Hosted, Sessions: s.Sessions}})
		s.excluded = append(s.excluded, hostedSessionsDirName)
	}
	// Each existing session root must share the backup's filesystem, so its moves stay atomic renames; an absent root
	// has nothing to move and no device to require.
	for _, r := range []sessionRoot{{Dir: s.Sessions, Namespace: sessionsDirName}, {Dir: s.Hosted, Namespace: hostedSessionsDirName}} {
		dir := r.Dir
		present, err := existingDir(dir)
		if err != nil {
			return Store{}, err
		}
		if !present {
			s.excluded = append(s.excluded, r.Namespace)
			s.absent = append(s.absent, dir)
			continue
		}
		same, err := sameFilesystem(dir, s.Backup)
		if err != nil {
			return Store{}, err
		}
		if !same {
			s.Unsupported = append(s.Unsupported,
				UnsupportedRootError{Dir: dir, Err: RootFilesystemError{Backup: s.Backup, Sessions: dir}})
			s.excluded = append(s.excluded, r.Namespace)
		}
	}
	return s, nil
}

// existingDir reports whether path exists as a directory; an absent path is false, while one that exists but cannot
// be read or is no directory is an error, never treated as absent.
//
// Example: present, err := existingDir(s.Hosted).
func existingDir(path string) (bool, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !info.IsDir():
		return false, &fs.PathError{Op: "stat", Path: path, Err: unix.ENOTDIR}
	default:
		return true, nil
	}
}

// sameFilesystem reports whether a and b, each judged by its longest existing prefix (a root that does not exist
// yet is created inside it), share a device.
//
// Example: same, err := sameFilesystem(s.Sessions, s.Backup).
func sameFilesystem(
	a string,
	b string,
) (bool, error) {
	devA, err := prefixDevice(a)
	if err != nil {
		return false, err
	}
	devB, err := prefixDevice(b)
	if err != nil {
		return false, err
	}
	return devA == devB, nil
}

// prefixDevice returns the st_dev of path's longest existing prefix.
//
// Example: dev, err := prefixDevice("/mnt/nvme0n1/home/u/tmp/backup/omp-agent") before the backup root exists.
func prefixDevice(path string) (uint64, error) {
	for cur := path; ; cur = filepath.Dir(cur) {
		dev, err := deviceOf(cur)
		switch {
		case err == nil:
			return dev, nil
		case errors.Is(err, fs.ErrNotExist) && cur != filepath.Dir(cur):
		default:
			return 0, err
		}
	}
}

// deviceOf returns the st_dev of path.
//
// Example: dev, err := deviceOf("/mnt/nvme0n1/home/u/tmp").
func deviceOf(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return st.Dev, nil
}

// resolveMaybeMissing returns path made absolute with symlinks resolved in its longest existing prefix, so a root
// that does not exist yet still compares correctly against the others.
//
// Example: resolveMaybeMissing("~/tmp/backup/omp-agent") before the first move creates it.
func resolveMaybeMissing(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missing []string
	for cur := abs; ; cur = filepath.Dir(cur) {
		resolved, err := filepath.EvalSymlinks(cur)
		switch {
		case err == nil:
			return filepath.Join(append([]string{resolved}, missing...)...), nil
		case errors.Is(err, fs.ErrNotExist) && cur != filepath.Dir(cur):
			missing = append([]string{filepath.Base(cur)}, missing...)
		default:
			return "", err
		}
	}
}

// pathWithin reports whether path equals dir or lies below it; both must be clean absolute paths.
//
// Example: pathWithin("/a/b/c", "/a/b") is true; pathWithin("/a/bc", "/a/b") is false.
func pathWithin(
	path string,
	dir string,
) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// SessionBackupPath returns the mirror path of path under <backup>/<namespace of its session root>; path must lie
// below a session root.
//
// Example: s.SessionBackupPath(s.Sessions + "/p/x.jsonl") is s.Backup + "/sessions/p/x.jsonl".
func (s Store) SessionBackupPath(path string) (string, error) {
	r, ok := s.rootOf(path)
	if !ok {
		return "", NotBelowSessionsError{Path: path, Sessions: s.Sessions}
	}
	return filepath.Join(s.Backup, r.Namespace, strings.TrimPrefix(path, r.Dir+string(filepath.Separator))), nil
}

// BlobBackupPath returns the backup path of blob-store name name.
//
// Example: s.BlobBackupPath("<sha256>.png") is s.Backup + "/blobs/<sha256>.png".
func (s Store) BlobBackupPath(name string) string {
	return filepath.Join(s.Backup, blobsDirName, name)
}

// Scratch returns the tool's own temp dir inside the backup root.
//
// Example: os.MkdirTemp(s.Scratch(), "copy-*").
func (s Store) Scratch() string {
	return filepath.Join(s.Backup, scratchDirName)
}

// GroupKind tells a session group from a lone entry that belongs to no session.
//
// Example: GroupSession for "<stem>.jsonl" plus "<stem>/".
type GroupKind int

const (
	// GroupSession is a session: main transcript, artifacts dir and omp dotfiles sharing one stem.
	//
	// Example: {"x.jsonl", "x/", ".x.jsonl.lock.os"}.
	GroupSession GroupKind = iota
	// GroupSingle is one project-dir entry that belongs to no session; it moves on its own.
	//
	// Example: "<project>/notes.txt".
	GroupSingle
)

// GroupKey identifies one group in a project dir (a direct child of the sessions root).
//
// Example: GroupKey{Project: "/s/--proj--", Name: "2026-12-06T10-42-14-474Z_01a2", Kind: GroupSession}.
type GroupKey struct {
	Project string
	// Name is the session stem for GroupSession and the entry name for GroupSingle.
	Name string
	Kind GroupKind
}

// MemberKind orders a session's members for moving: the main transcript first, then its artifacts dir, then
// dotfiles, so an interrupted move leaves at most an orphan artifacts dir that a later run moves to the same mirror
// path.
//
// Example: a group's members sort by MemberKind before moving.
type MemberKind int

const (
	// MemberTranscript is the session's `<stem>.jsonl`.
	//
	// Example: "<project>/<stem>.jsonl".
	MemberTranscript MemberKind = iota
	// MemberArtifacts is the session's `<stem>/` directory holding subagent transcripts and artifacts.
	//
	// Example: "<project>/<stem>/Worker.jsonl" lies in it.
	MemberArtifacts
	// MemberDotfile is an omp sidecar `.<stem>.jsonl.*`, such as a lock or staging file.
	//
	// Example: "<project>/.<stem>.jsonl.lock.os".
	MemberDotfile
	// MemberSingle is the only member of a GroupSingle group.
	//
	// Example: "<project>/notes.txt".
	MemberSingle
)

// groupMember classifies a project-directory entry into the key and kind of the group it belongs to.
//
// Example: groupMember("/s/p", ".x.jsonl.lock.os", false) is ({"/s/p", "x", GroupSession}, MemberDotfile).
func groupMember(
	project string,
	name string,
	isDir bool,
) (GroupKey, MemberKind) {
	dotfileInfix := transcriptSuffix + "."
	switch {
	case isDir:
		return GroupKey{Project: project, Name: name, Kind: GroupSession}, MemberArtifacts
	case strings.HasPrefix(name, ".") && strings.Contains(name, dotfileInfix):
		stem, _, _ := strings.Cut(strings.TrimPrefix(name, "."), dotfileInfix)
		return GroupKey{Project: project, Name: stem, Kind: GroupSession}, MemberDotfile
	case !strings.HasPrefix(name, ".") && strings.HasSuffix(name, transcriptSuffix):
		return GroupKey{Project: project, Name: strings.TrimSuffix(name, transcriptSuffix), Kind: GroupSession}, MemberTranscript
	default:
		return GroupKey{Project: project, Name: name, Kind: GroupSingle}, MemberSingle
	}
}

// Group is one session (or lone entry) as stored in a project directory; `unused` moves its members together.
//
// Example: Group{Key: k, Members: []string{".../x.jsonl", ".../x", ".../.x.jsonl.lock.os"}}.
type Group struct {
	Key GroupKey
	// Members are absolute paths of the group's project-dir entries in move order.
	Members []string
}

// ListGroups returns every group under each session root, sorted by root, then project, then name. Top-level
// non-directories in a root are ignored; a hosted root that does not exist yet holds no groups.
//
// Example: groups, err := s.ListGroups().
func (s Store) ListGroups() ([]Group, error) {
	var groups []Group
	var errs []error
	for _, r := range s.roots() {
		projects, err := os.ReadDir(r.Dir)
		switch {
		case err == nil:
		case r.Dir == s.Hosted && errors.Is(err, fs.ErrNotExist):
			continue
		default:
			errs = append(errs, err)
			continue
		}
		for _, project := range projects {
			if !project.IsDir() || s.nestedRoot(r, filepath.Join(r.Dir, project.Name())) {
				continue
			}
			projectGroups, err := listProjectGroups(filepath.Join(r.Dir, project.Name()), nil)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			groups = append(groups, slices.DeleteFunc(projectGroups, s.ambiguousGroup)...)
		}
	}
	return groups, errors.Join(errs...)
}

// GroupOf returns the group holding path, a file anywhere below a project dir of a session root.
//
// Example: g, err := s.GroupOf(s.Sessions + "/p/x/Worker.jsonl") returns session x of project p.
func (s Store) GroupOf(path string) (Group, error) {
	key, ok := s.groupKeyOf(path)
	if !ok {
		return Group{}, NotInProjectError{Path: path, Sessions: s.Sessions}
	}
	return s.RelistGroup(key)
}

// RelistGroup lists the group with key afresh from its project dir; a group that no longer exists is fs.ErrNotExist.
//
// Example: g, err := s.RelistGroup(g.Key) right before the final check.
func (s Store) RelistGroup(key GroupKey) (Group, error) {
	groups, err := listProjectGroups(key.Project, &key)
	if err != nil {
		return Group{}, err
	}
	if len(groups) != 1 || s.ambiguousGroup(groups[0]) {
		return Group{}, GroupGoneError{Name: key.Name, Project: key.Project}
	}
	return groups[0], nil
}

// ambiguousGroup reports whether g, a move unit, holds or lies below a session root nested in the root it was listed
// from: its files belong to neither store unambiguously, so the whole unit stays where it is. Unrelated groups,
// even in the same project, are unaffected.
//
// Example: groups = slices.DeleteFunc(groups, s.ambiguousGroup).
func (s Store) ambiguousGroup(g Group) bool {
	for _, r := range []sessionRoot{{Dir: s.Sessions}, {Dir: s.Hosted}} {
		other := s.Hosted
		if r.Dir == s.Hosted {
			other = s.Sessions
		}
		// Only the root g was listed from decides: a stock root lying inside an excluded hosted root keeps its duty.
		if other == r.Dir || !pathWithin(other, r.Dir) || filepath.Dir(g.Key.Project) != r.Dir {
			continue
		}
		for _, m := range g.Members {
			if pathWithin(other, m) || pathWithin(m, other) {
				return true
			}
		}
	}
	return false
}

// listProjectGroups groups a project directory's entries by GroupKey; with only non-nil, it returns that group alone.
//
// Example: listProjectGroups("/s/p", nil) lists all groups of project p.
func listProjectGroups(
	project string,
	only *GroupKey,
) ([]Group, error) {
	entries, err := os.ReadDir(project)
	if err != nil {
		return nil, err
	}
	byKey := map[GroupKey][]groupMemberPath{}
	for _, e := range entries {
		key, kind := groupMember(project, e.Name(), e.IsDir())
		if only != nil && key != *only {
			continue
		}
		byKey[key] = append(byKey[key], groupMemberPath{Kind: kind, Path: filepath.Join(project, e.Name())})
	}
	groups := make([]Group, 0, len(byKey))
	for key, members := range byKey {
		slices.SortFunc(members, compareMemberPaths)
		g := Group{Key: key}
		for _, m := range members {
			g.Members = append(g.Members, m.Path)
		}
		groups = append(groups, g)
	}
	slices.SortFunc(groups, compareGroups)
	return groups, nil
}

// groupMemberPath is one classified project-dir entry awaiting ordering inside its group.
//
// Example: groupMemberPath{Kind: MemberTranscript, Path: "/s/p/x.jsonl"}.
type groupMemberPath struct {
	Kind MemberKind
	Path string
}

// compareMemberPaths orders members by move order, then path.
//
// Example: slices.SortFunc(members, compareMemberPaths).
func compareMemberPaths(
	a groupMemberPath,
	b groupMemberPath,
) int {
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return strings.Compare(a.Path, b.Path)
}

// compareGroups orders groups by name.
//
// Example: slices.SortFunc(groups, compareGroups).
func compareGroups(
	a Group,
	b Group,
) int {
	return strings.Compare(a.Key.Name, b.Key.Name)
}

// groupEntry is one observed file or directory with the version observed for it: an entry of a group, collected
// once for all per-group checks, or the file `big` found. Its content is read only through openEntry, which opens a
// regular entry only while it is still this version at the open.
//
// Example: groupEntry{Path: "/s/p/x/Worker.jsonl", Version: v}.
type groupEntry struct {
	Path    string
	Version fileVersion
}

// entryCollector accumulates every path a WalkDir visits with its version; no final symlink is followed.
//
// Example: filepath.WalkDir(root, c.visit).
type entryCollector struct {
	entries []groupEntry
}

// visit is the collector's WalkDir visitor.
//
// Example: filepath.WalkDir(member, c.visit).
func (c *entryCollector) visit(
	path string,
	d fs.DirEntry,
	err error,
) error {
	if err != nil {
		return err
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	v, err := versionOf(path, info)
	if err != nil {
		return err
	}
	c.entries = append(c.entries, groupEntry{Path: path, Version: v})
	return nil
}

// Entries returns every file and directory of g (members and everything below them) in lexical order, each with
// its version.
//
// Example: entries, err := g.Entries().
func (g Group) Entries() ([]groupEntry, error) {
	var c entryCollector
	for _, m := range g.Members {
		if err := filepath.WalkDir(m, c.visit); err != nil {
			return nil, err
		}
	}
	return c.entries, nil
}

// newestModTime returns the newest mtime among entries.
//
// Example: idle := newestModTime(entries).Before(cutoff).
func newestModTime(entries []groupEntry) time.Time {
	var newest time.Time
	for _, e := range entries {
		if m := e.Version.ModTime(); m.After(newest) {
			newest = m
		}
	}
	return newest
}

// groupFacts is what one classification of a group's checked snapshot establishes: its liveness scope (every
// transcript ID, nested subagents included, and every path) and its transcripts with their checked versions and
// header IDs, which moving the group removes. Every later decision about the group reads these facts.
//
// Example: facts, err := groupScope(entries).
type groupFacts struct {
	Scope       liveScope
	Transcripts []checkedTranscript
	// Certified reports that a class of the snapshot rests on a stock certificate.
	Certified bool
}

// checkedTranscript is one transcript of a group's checked snapshot: its entry and its header's session ID.
//
// Example: checkedTranscript{Entry: e, ID: "01a2"}.
type checkedTranscript struct {
	Entry groupEntry
	ID    SessionID
}

// paths returns the transcripts' paths.
//
// Example: a.descendantScope(facts.paths()).
func (f groupFacts) paths() []string {
	out := make([]string, 0, len(f.Transcripts))
	for _, t := range f.Transcripts {
		out = append(out, t.Entry.Path)
	}
	return out
}

// groupScope classifies a group's entries once (Store.classifyEntry), each as the version its entry recorded; a
// changed file is a VersionChangedError.
//
// Example: facts, err := a.Store.groupScope(entries).
func (s Store) groupScope(entries []groupEntry) (groupFacts, error) {
	var f groupFacts
	for _, e := range entries {
		f.Scope.Paths = append(f.Scope.Paths, e.Path)
		c, certified, err := s.classifyEntry(e)
		if err != nil {
			return groupFacts{}, err
		}
		f.Certified = f.Certified || certified
		if h, ok := c.Transcript(); ok {
			f.Scope.IDs = append(f.Scope.IDs, h.ID)
			f.Transcripts = append(f.Transcripts, checkedTranscript{Entry: e, ID: h.ID})
		}
	}
	return f, nil
}

// SessionID is an omp session id as written in a transcript header and used by the session lease.
//
// Example: SessionID("01a1b3e4-a712-7360-b5ec-829e3c86bf29").
type SessionID string

// ParentRef is a header's parentSession reference: none (the zero value), an absolute transcript path, or a bare
// session ID, never both; only parseParentRef builds one.
//
// Example: ref.Path() is ("/home/u/.omp/agent/sessions/p/<ts>_01a1....jsonl", true) for a path reference.
type ParentRef struct {
	kind  parentRefKind
	value string
}

// Path returns the referenced transcript path as written, and whether r is a path reference.
//
// Example: if p, ok := ref.Path(); ok { resolve p }.
func (r ParentRef) Path() (string, bool) {
	return r.value, r.kind == parentByPath
}

// ID returns the referenced session ID, and whether r is a bare-ID reference.
//
// Example: if id, ok := ref.ID(); ok { look up id }.
func (r ParentRef) ID() (SessionID, bool) {
	return SessionID(r.value), r.kind == parentByID
}

// parseParentRef interprets a header's raw parentSession: absent, non-string or empty names no parent; an absolute
// path is a path reference, kept as written; a relative pathname (with a separator or the transcript suffix) names
// nothing; any other string is a bare session ID.
//
// Example: parseParentRef(json.RawMessage(`"01a1..."`)) is a bare-ID reference to "01a1...".
func parseParentRef(raw json.RawMessage) (ParentRef, error) {
	if len(raw) == 0 {
		return ParentRef{}, nil
	}
	var parent string
	switch err := json.Unmarshal(raw, &parent); {
	case err == nil:
	case errors.As(err, new(*json.UnmarshalTypeError)):
		// parentSession is optional; a non-string value names no parent and leaves the header valid.
		return ParentRef{}, nil
	default:
		return ParentRef{}, err
	}
	switch {
	case parent == "":
		return ParentRef{}, nil
	case filepath.IsAbs(parent):
		return ParentRef{kind: parentByPath, value: parent}, nil
	case strings.ContainsRune(parent, filepath.Separator), strings.HasSuffix(parent, transcriptSuffix):
		return ParentRef{}, nil
	default:
		return ParentRef{kind: parentByID, value: parent}, nil
	}
}

// transcriptHeader is what a transcript's session header says: the session id, and the session it continues or
// branches from.
//
// Example: transcriptHeader{ID: "01a2...", Parent: ref}.
type transcriptHeader struct {
	ID     SessionID
	Parent ParentRef
}

// headerRecord is the subset of a leading transcript record that identifies a session header.
//
// Example: {"type":"session","id":"01a2...","parentSession":"/s/p/a.jsonl"}.
type headerRecord struct {
	Type          EntryType       `json:"type"`
	ID            SessionID       `json:"id"`
	ParentSession json.RawMessage `json:"parentSession"`
}

// isSessionHeader reports whether r is a transcript's session header.
//
// Example: {"type":"session","id":"01a2..."} is a header.
func (r headerRecord) isSessionHeader() bool {
	return r.Type == entrySession && r.ID != ""
}

// headerSource is an opened file read for its header: its bytes from the start, and its stat to confirm that a
// negative proof read the opened version.
//
// Example: an *os.File from openEntry.
type headerSource interface {
	io.Reader

	// Stat returns the file info of the same descriptor the bytes come from.
	//
	// Example: info, err := src.Stat(); v, err := versionOf(path, info).
	Stat() (fs.FileInfo, error)
}

// readHeader classifies src, the opened file path at version opened: a transcriptClass when its first parsed value,
// after an optional title slot, is a session header, roleOrdinary when the leading bytes establish another first
// value (decideLeadingValue); otherwise record recovery decides (recoverHeader), falling back to the proof that no
// session spelling occurs anywhere in the observed file. The
// read starts at headerScanLimit and grows, continuing the same read, to headerMaxPrefix while the leading value is
// not established. Otherwise the result is a HeaderUncertainError, a VersionChangedError or the read error; a nil
// error always comes with a class. Production code reaches it only through classifyOpened.
//
// Example: c, err := readHeader(f, v, ".../x.jsonl"); h, ok := c.Transcript().
func readHeader(
	src headerSource,
	opened fileVersion,
	path string,
) (fileClass, error) {
	var head []byte
	for _, limit := range []int{headerScanLimit, headerMaxPrefix} {
		// One byte of lookahead distinguishes a newline at the boundary from a line that continues past it.
		var eof bool
		var err error
		if head, eof, err = readPrefix(src, head, limit+1); err != nil {
			return nil, err
		}
		if int64(len(head)) > opened.Size || eof && int64(len(head)) != opened.Size {
			return nil, ExtentMismatchError{Path: path}
		}
		if eof {
			c, err := decideLeadingValue(head, eof)
			if c != nil || err != nil {
				if err != nil {
					return nil, err
				}
				if err := confirmVersion(src, opened, path); err != nil {
					return nil, err
				}
				return c, nil
			}
			return recoverHeader(src, opened, path, head, true)
		}
		c, err := decideLeadingValue(head, eof)
		switch {
		case err != nil:
			return nil, err
		case c != nil:
			return c, checkedDecision(src, opened, path, int64(len(head)), eof)
		}
	}
	return recoverHeader(src, opened, path, head, false)
}

// readPrefix continues reading r into head until head holds n bytes or r reports EOF; eof reports that EOF. Any
// other error is returned, also when its read delivered bytes; io.ReadFull would drop such an error on an exact fill,
// and io.ErrUnexpectedEOF from r is an error, not EOF.
//
// Example: head, eof, err := readPrefix(f, head, headerScanLimit+1).
func readPrefix(
	r io.Reader,
	head []byte,
	n int,
) ([]byte, bool, error) {
	head = slices.Grow(head, n-len(head))
	for len(head) < n {
		read, err := r.Read(head[len(head):n])
		head = head[:len(head)+read]
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return head, true, nil
		default:
			return head, false, err
		}
	}
	return head, false, nil
}

// HeaderUncertainError is a file at Version whose content leaves its header undecided: its leading value could not
// be established and the negative proof could not rule out a session header (a session spelling occurs). Whether it
// is a transcript, and what it names as its parent, is unknown; only content uncertainty is reported this way, never
// an I/O, extent or version failure, so it is the one input the stock header oracle may adjudicate.
//
// Example: HeaderUncertainError{Path: "/s/p/x.jsonl", Version: v}.
type HeaderUncertainError struct {
	Path    string
	Version fileVersion
}

// ExtentMismatchError is a file whose bytes read do not match its observed size: a byte past it, or an EOF before
// it. It is never adjudicated and never classifies.
//
// Example: ExtentMismatchError{Path: "/s/p/x.jsonl"}.
type ExtentMismatchError struct {
	Path string
}

// Error names the path.
//
// Example: `"/s/p/x.jsonl": bytes read differ from the observed size`.
func (e ExtentMismatchError) Error() string {
	return strconv.Quote(e.Path) + ": bytes read differ from the observed size"
}

// Error names the path.
//
// Example: `"/s/p/x.jsonl": possible session header not decidable from its observed bytes`.
func (e HeaderUncertainError) Error() string {
	return strconv.Quote(e.Path) + ": possible session header not decidable from its observed bytes"
}

// RootKind names a root the store resolves.
//
// Example: rootBackup.String() is "backup root".
type RootKind int

const (
	// rootAgentDir is the -agent-dir root.
	//
	// Example: RootError{Root: rootAgentDir, Path: "/a", Err: err}.
	rootAgentDir RootKind = iota
	// rootSessions is the sessions root inside the agent dir.
	//
	// Example: RootError{Root: rootSessions, Err: err}.
	rootSessions
	// rootBlobs is the blob store inside the agent dir.
	//
	// Example: RootError{Root: rootBlobs, Err: err}.
	rootBlobs
	// rootBackup is the -backup root.
	//
	// Example: RootError{Root: rootBackup, Path: "/b", Err: err}.
	rootBackup
	// rootHosted is the hosted sessions root inside the agent dir.
	//
	// Example: RootError{Root: rootHosted, Err: err}.
	rootHosted
)

// String names the root as messages show it.
//
// Example: rootSessions.String() is "sessions root".
func (k RootKind) String() string {
	switch k {
	case rootAgentDir:
		return "agent dir"
	case rootSessions:
		return "sessions root"
	case rootHosted:
		return "hosted sessions root"
	case rootBlobs:
		return "blob store"
	case rootBackup:
		return "backup root"
	default:
		return "RootKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// RootError is a root that does not resolve: Root names it, Path is the given path (empty when derived from the
// agent dir), Err is the cause.
//
// Example: RootError{Root: rootBackup, Path: "/b", Err: fs.ErrPermission}.
type RootError struct {
	Root RootKind
	Path string
	Err  error
}

// Error formats the root, its path and the cause.
//
// Example: `resolving backup root "/b": permission denied`.
func (e RootError) Error() string {
	if e.Path == "" {
		return "resolving " + e.Root.String() + ": " + e.Err.Error()
	}
	return "resolving " + e.Root.String() + " " + strconv.Quote(e.Path) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrNotExist).
func (e RootError) Unwrap() error {
	return e.Err
}

// UnsupportedRootError is an existing session root the duties skip, with why.
//
// Example: UnsupportedRootError{Dir: "/a/hosted-sessions", Err: RootFilesystemError{...}}.
type UnsupportedRootError struct {
	Dir string
	Err error
}

// Error names the root and the cause.
//
// Example: `session root "/a/hosted-sessions" is not kept bounded: ...`.
func (e UnsupportedRootError) Error() string {
	return "session root " + strconv.Quote(e.Dir) + " is not kept bounded: " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.As(err, &RootFilesystemError{}).
func (e UnsupportedRootError) Unwrap() error {
	return e.Err
}

// RootNestingError is a hosted sessions root equal to or nested with omp's sessions root.
//
// Example: RootNestingError{Hosted: "/s/hosted", Sessions: "/s"}.
type RootNestingError struct {
	Hosted   string
	Sessions string
}

// Error names both roots.
//
// Example: `hosted sessions root "/s/hosted" and sessions root "/s" contain each other`.
func (e RootNestingError) Error() string {
	return "hosted sessions root " + strconv.Quote(e.Hosted) + " and sessions root " + strconv.Quote(e.Sessions) +
		" contain each other"
}

// HostedDeviceError is an absent hosted sessions root that would be created on another filesystem than the backup
// root, so its journals could not be moved by atomic rename.
//
// Example: HostedDeviceError{Hosted: "/a/hosted-sessions", Backup: "/b"}.
type HostedDeviceError struct {
	Hosted string
	Backup string
}

// Error names both roots and the remedy.
//
// Example: `hosted sessions root "/a/hosted-sessions" would be created off the backup filesystem "/b"; ...`.
func (e HostedDeviceError) Error() string {
	return "hosted sessions root " + strconv.Quote(e.Hosted) + " would be created off the backup filesystem " +
		strconv.Quote(e.Backup) + "; provision it as a symlink to a directory on that filesystem (install.sh does)"
}

// HostedRoot returns the hosted sessions root for hosting: it must not be unsupported and, when it does not exist
// yet, must be created on the backup's filesystem.
//
// Example: root, err := s.HostedRoot().
func (s Store) HostedRoot() (string, error) {
	for _, e := range s.Unsupported {
		if e.Dir == s.Hosted {
			return "", e
		}
	}
	same, err := sameFilesystem(s.Hosted, s.Backup)
	if err != nil {
		return "", err
	}
	if !same {
		return "", HostedDeviceError{Hosted: s.Hosted, Backup: s.Backup}
	}
	return s.Hosted, nil
}

// RootOverlapError is a backup root and Dir (agent dir, sessions root or blob store) that contain each other.
//
// Example: RootOverlapError{Backup: "/a/backup", Dir: "/a"}.
type RootOverlapError struct {
	Backup string
	Dir    string
}

// Error names both roots.
//
// Example: `backup root "/a/backup" and "/a" contain each other`.
func (e RootOverlapError) Error() string {
	return "backup root " + strconv.Quote(e.Backup) + " and " + strconv.Quote(e.Dir) + " contain each other"
}

// RootFilesystemError is a backup root on another filesystem than the sessions root.
//
// Example: RootFilesystemError{Backup: "/proc/b", Sessions: "/s"}.
type RootFilesystemError struct {
	Backup   string
	Sessions string
}

// Error names both roots and why they must share a filesystem.
//
// Example: `backup root "/proc/b" is not on the sessions root's filesystem "/s"; session moves must stay atomic renames`.
func (e RootFilesystemError) Error() string {
	return "backup root " + strconv.Quote(e.Backup) + " is not on the sessions root's filesystem " +
		strconv.Quote(e.Sessions) + "; session moves must stay atomic renames"
}

// NotBelowSessionsError is a Path that is not below the Sessions root, so it has no backup path.
//
// Example: NotBelowSessionsError{Path: "/x", Sessions: "/s"}.
type NotBelowSessionsError struct {
	Path     string
	Sessions string
}

// Error names the path and the sessions root.
//
// Example: `"/x" is not below sessions root "/s"`.
func (e NotBelowSessionsError) Error() string {
	return strconv.Quote(e.Path) + " is not below sessions root " + strconv.Quote(e.Sessions)
}

// NotInProjectError is a Path that is not inside a project dir of the Sessions root, e.g. a file directly in it,
// so it belongs to no group.
//
// Example: NotInProjectError{Path: "/s/x.jsonl", Sessions: "/s"}.
type NotInProjectError struct {
	Path     string
	Sessions string
}

// Error names the path and the sessions root.
//
// Example: `"/s/x.jsonl" is not inside a project dir of "/s"`.
func (e NotInProjectError) Error() string {
	return strconv.Quote(e.Path) + " is not inside a project dir of " + strconv.Quote(e.Sessions)
}

// GroupGoneError is a group that is no longer listed in its project dir; it wraps fs.ErrNotExist, so the run reads
// it as a vanished item.
//
// Example: GroupGoneError{Name: "2026-12-06T10-42-14-474Z_01a2", Project: "/s/p"}.
type GroupGoneError struct {
	Name    string
	Project string
}

// Error names the group and its project.
//
// Example: `group x in "/s/p": file does not exist`.
func (e GroupGoneError) Error() string {
	return "group " + e.Name + " in " + strconv.Quote(e.Project) + ": " + fs.ErrNotExist.Error()
}

// Unwrap returns fs.ErrNotExist.
//
// Example: errors.Is(err, fs.ErrNotExist).
func (e GroupGoneError) Unwrap() error {
	return fs.ErrNotExist
}

// walkRoot walks r like filepath.WalkDir but skips the other session root when it is nested in r: files below it
// belong to neither store unambiguously, so no duty moves them through r.
//
// Example: err := s.walkRoot(r, finder.visit).
func (s Store) walkRoot(
	r sessionRoot,
	visit fs.WalkDirFunc,
) error {
	return filepath.WalkDir(r.Dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && s.nestedRoot(r, path) {
			return filepath.SkipDir
		}
		return visit(path, d, err)
	})
}

// nestedRoot reports whether path is the other configured session root, strictly below walk root r.
//
// Example: if s.nestedRoot(r, dir) { skip it }.
func (s Store) nestedRoot(
	r sessionRoot,
	path string,
) bool {
	return path != r.Dir && (path == s.Sessions || path == s.Hosted)
}

// belowNestedRoot reports whether path lies in the other configured session root, which is nested strictly inside
// r: such a file belongs to r's store ambiguously and is never r's to move or map.
//
// Example: if s.belowNestedRoot(r, path) { not r's }.
func (s Store) belowNestedRoot(
	r sessionRoot,
	path string,
) bool {
	for _, other := range []string{s.Sessions, s.Hosted} {
		if other != r.Dir && pathWithin(other, r.Dir) && pathWithin(path, other) {
			return true
		}
	}
	return false
}

// classifyEntry is the shared Store classifier for an observed entry: classifyEntry, then the stock oracle for a
// content-uncertain header (settle); certified reports that the class rests on a stock certificate.
//
// Example: c, certified, err := a.Store.classifyEntry(e).
func (s Store) classifyEntry(e groupEntry) (fileClass, bool, error) {
	c, err := classifyEntry(e)
	return s.settle(c, err)
}

// classifyVertex is the shared Store classifier for an ancestry vertex: classifyVertex, then settle.
//
// Example: c, certified, err := s.classifyVertex("/s/q/m.txt").
func (s Store) classifyVertex(path string) (fileClass, bool, error) {
	c, err := classifyVertex(path)
	return s.settle(c, err)
}

// settle turns exactly a content HeaderUncertainError (not one joined with any other failure) into roleOrdinary when
// the run's stock oracle certifies the file's exact version as having no header. When it does not, or there is no
// oracle, the uncertainty stays, joined with the reason as its diagnostic; every other result is returned unchanged.
//
// Example: c, certified, err = s.settle(c, err).
func (s Store) settle(
	c fileClass,
	err error,
) (fileClass, bool, error) {
	u, ok := err.(HeaderUncertainError)
	switch {
	case !ok:
		return c, false, err
	case s.Headers == nil:
		if s.HeadersErr != nil {
			return c, false, errors.Join(err, OracleError{Path: u.Path, Err: s.HeadersErr})
		}
		return c, false, err
	}
	ordinary, why := s.Headers.ordinary(u)
	if ordinary {
		return roleOrdinary, true, nil
	}
	return c, false, errors.Join(err, OracleError{Path: u.Path, Err: why})
}
