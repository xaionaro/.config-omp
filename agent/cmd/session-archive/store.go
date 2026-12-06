package main

import (
	"bytes"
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

	// headerRecordLimit is how many leading records may hold the session header (an optional title slot comes first).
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
	// Blobs is the resolved blob store; it is resolved from AgentDir, never from Sessions, which may be a symlink
	// onto another filesystem.
	Blobs string
	// Backup is the absolute backup root.
	Backup string
}

// NewStore resolves agentDir's sessions root and blob store (following symlinks) and the backup root, and refuses a
// backup root that contains, or lies in, the agent dir, the sessions root or the blob store.
//
// Example: s, err := NewStore(filepath.Join(home, ".omp/agent"), filepath.Join(home, "tmp/backup/omp-agent")).
func NewStore(
	agentDir string,
	backup string,
) (Store, error) {
	var s Store
	var err error
	if s.AgentDir, err = resolveExisting(agentDir); err != nil {
		return Store{}, RootError{Root: rootAgentDir, Path: agentDir, Err: err}
	}
	if s.Sessions, err = resolveExisting(filepath.Join(agentDir, sessionsDirName)); err != nil {
		return Store{}, RootError{Root: rootSessions, Err: err}
	}
	if s.Blobs, err = resolveMaybeMissing(filepath.Join(agentDir, blobsDirName)); err != nil {
		return Store{}, RootError{Root: rootBlobs, Err: err}
	}
	if s.Backup, err = resolveMaybeMissing(backup); err != nil {
		return Store{}, RootError{Root: rootBackup, Path: backup, Err: err}
	}
	for _, dir := range []string{s.AgentDir, s.Sessions, s.Blobs} {
		if pathWithin(s.Backup, dir) || pathWithin(dir, s.Backup) {
			return Store{}, RootOverlapError{Backup: s.Backup, Dir: dir}
		}
	}
	same, err := sameFilesystem(s.Sessions, s.Backup)
	if err != nil {
		return Store{}, err
	}
	if !same {
		return Store{}, RootFilesystemError{Backup: s.Backup, Sessions: s.Sessions}
	}
	return s, nil
}

// sameFilesystem reports whether path and maybeMissing (judged by its longest existing prefix) share a device.
//
// Example: same, err := sameFilesystem(s.Sessions, s.Backup).
func sameFilesystem(
	path string,
	maybeMissing string,
) (bool, error) {
	a, err := deviceOf(path)
	if err != nil {
		return false, err
	}
	for cur := maybeMissing; ; cur = filepath.Dir(cur) {
		b, err := deviceOf(cur)
		switch {
		case err == nil:
			return a == b, nil
		case errors.Is(err, fs.ErrNotExist) && cur != filepath.Dir(cur):
		default:
			return false, err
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

// resolveExisting returns path absolute with symlinks resolved; path must exist.
//
// Example: resolveExisting("~/.omp/agent/sessions") is "/mnt/nvme0n1/home/u/.omp/agent/sessions".
func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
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

// SessionBackupPath returns the mirror path under <backup>/sessions for path, which must lie below s.Sessions.
//
// Example: s.SessionBackupPath(s.Sessions + "/p/x.jsonl") is s.Backup + "/sessions/p/x.jsonl".
func (s Store) SessionBackupPath(path string) (string, error) {
	if path == s.Sessions || !pathWithin(path, s.Sessions) {
		return "", NotBelowSessionsError{Path: path, Sessions: s.Sessions}
	}
	return filepath.Join(s.Backup, sessionsDirName, strings.TrimPrefix(path, s.Sessions+string(filepath.Separator))), nil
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

// ListGroups returns every group under s.Sessions, sorted by project then name. Top-level non-directories in the
// sessions root are ignored.
//
// Example: groups, err := s.ListGroups().
func (s Store) ListGroups() ([]Group, error) {
	projects, err := os.ReadDir(s.Sessions)
	if err != nil {
		return nil, err
	}
	var groups []Group
	var errs []error
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		projectGroups, err := listProjectGroups(filepath.Join(s.Sessions, project.Name()), nil)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		groups = append(groups, projectGroups...)
	}
	return groups, errors.Join(errs...)
}

// GroupOf returns the group holding path, a file anywhere below a project dir of s.Sessions.
//
// Example: g, err := s.GroupOf(s.Sessions + "/p/x/Worker.jsonl") returns session x of project p.
func (s Store) GroupOf(path string) (Group, error) {
	rel, err := filepath.Rel(s.Sessions, path)
	if err != nil {
		return Group{}, err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 || parts[0] == ".." {
		return Group{}, NotInProjectError{Path: path, Sessions: s.Sessions}
	}
	project := filepath.Join(s.Sessions, parts[0])
	info, err := os.Lstat(filepath.Join(project, parts[1]))
	if err != nil {
		return Group{}, err
	}
	key, _ := groupMember(project, parts[1], info.IsDir())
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
	if len(groups) != 1 {
		return Group{}, GroupGoneError{Name: key.Name, Project: key.Project}
	}
	return groups[0], nil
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

// groupEntry is one file or directory inside a group, as collected once for all per-group checks.
//
// Example: groupEntry{Path: "/s/p/x/Worker.jsonl", Info: info}.
type groupEntry struct {
	Path string
	Info fs.FileInfo
}

// entryCollector accumulates every path a WalkDir visits.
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
	c.entries = append(c.entries, groupEntry{Path: path, Info: info})
	return nil
}

// Entries returns every file and directory of g (members and everything below them) in lexical order.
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
		if e.Info.ModTime().After(newest) {
			newest = e.Info.ModTime()
		}
	}
	return newest
}

// groupScope returns the liveness scope of a group's entries (every transcript ID, nested subagents included, and
// every path) and the transcript paths among them, which moving the group removes. Every eligible regular file is
// classified by its header (isSessionFileName), whatever its name.
//
// Example: scope, transcripts, err := groupScope(entries).
func groupScope(entries []groupEntry) (liveScope, []string, error) {
	var scope liveScope
	var transcripts []string
	for _, e := range entries {
		scope.Paths = append(scope.Paths, e.Path)
		if !e.Info.Mode().IsRegular() || !isSessionFileName(filepath.Base(e.Path)) {
			continue
		}
		h, err := readTranscriptHeader(e.Path)
		if err != nil {
			return liveScope{}, nil, err
		}
		if h.ID != "" {
			scope.IDs = append(scope.IDs, h.ID)
			transcripts = append(transcripts, e.Path)
		}
	}
	return scope, transcripts, nil
}

// isSessionFileName reports whether a regular file named name may be a transcript: every file except the
// archiver's own candidate temps and omp-shrinker backups, whose roles are known by name.
//
// Example: isSessionFileName("Worker.jsonl") and isSessionFileName("notes.txt") are true;
// isSessionFileName("x.jsonl.shrink-1.bak") is false.
func isSessionFileName(name string) bool {
	return !isCandidateName(name) && !isShrinkBackupName(name)
}

// pathCollector is memberPaths' WalkDir visitor: it records every path, skipping only an entry proven gone.
//
// Example: filepath.WalkDir(member, c.visit).
type pathCollector struct {
	paths []string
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

// memberPaths returns every path at or below members, for an open-descriptor check: a member or entry that
// vanished is left out while the surviving ones are kept.
//
// Example: paths, err := memberPaths(g.Members).
func memberPaths(members []string) ([]string, error) {
	var c pathCollector
	for _, m := range members {
		if err := filepath.WalkDir(m, c.visit); err != nil {
			return nil, err
		}
	}
	return c.paths, nil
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

// readTranscriptHeader returns the session header of transcript path, or a zero header if none of its first
// headerRecordLimit complete records is a session header. A record is complete at its LF or at true EOF. The read
// starts at headerScanLimit and grows, continuing the same read, to headerMaxPrefix only while undecided: a leading
// record is still a possible JSON object at the end of what was read, or fewer than headerRecordLimit records were
// read and the file may go on. A JSON syntax or type error in a complete record, or a leading record that can no
// longer be a JSON object, is a normal non-transcript result. Still undecided at headerMaxPrefix is a
// HeaderUncertainError; any other error is returned.
//
// Example: h, err := readTranscriptHeader(".../x.jsonl"); h.ID == "" means not a transcript.
func readTranscriptHeader(path string) (_ transcriptHeader, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return transcriptHeader{}, err
	}
	defer closeJoin(&_err, f)

	var head []byte
	for _, limit := range []int{headerScanLimit, headerMaxPrefix} {
		// One byte of lookahead distinguishes a newline at the boundary from a record that continues past it.
		var eof bool
		if head, eof, err = readPrefix(f, head, limit+1); err != nil {
			return transcriptHeader{}, err
		}
		h, decided, err := scanHeaderRecords(head, eof)
		if err != nil || decided {
			return h, err
		}
	}
	return transcriptHeader{}, HeaderUncertainError{Path: path}
}

// readPrefix continues reading r into head until head holds n bytes or r ends; eof reports that r ended.
//
// Example: head, eof, err := readPrefix(f, head, headerScanLimit+1).
func readPrefix(
	r io.Reader,
	head []byte,
	n int,
) (_ []byte, eof bool, _ error) {
	head = slices.Grow(head, n-len(head))
	read, err := io.ReadFull(r, head[len(head):n])
	head = head[:len(head)+read]
	switch {
	case err == nil:
		return head, false, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return head, true, nil
	default:
		return head, false, err
	}
}

// scanHeaderRecords decides from the bytes read so far whether they hold a session header; decided is false when
// more bytes could change the answer: a leading record continues past them and may still be a JSON object, or they
// end exactly after a complete record while fewer than headerRecordLimit records were read and EOF is unproved.
//
// Example: h, decided, err := scanHeaderRecords(head, eof).
func scanHeaderRecords(
	head []byte,
	eof bool,
) (_ transcriptHeader, decided bool, _ error) {
	// The head is already bounded and in memory, so it is split into records directly; a line scanner would apply
	// the bound a second time and add an error of its own.
	rest := head
	for range headerRecordLimit {
		if len(rest) == 0 {
			return transcriptHeader{}, eof, nil
		}
		line, next, terminated := bytes.Cut(rest, []byte{'\n'})
		if !terminated && !eof {
			may, err := jsonObjectMayContinue(line)
			return transcriptHeader{}, !may, err
		}
		rest = next
		var rec headerRecord
		switch err := json.Unmarshal(line, &rec); {
		case err == nil:
		case errors.As(err, new(*json.SyntaxError)), errors.As(err, new(*json.UnmarshalTypeError)):
			return transcriptHeader{}, true, nil
		default:
			return transcriptHeader{}, true, err
		}
		if !rec.isSessionHeader() {
			continue
		}
		parent, err := parseParentRef(rec.ParentSession)
		return transcriptHeader{ID: rec.ID, Parent: parent}, true, err
	}
	return transcriptHeader{}, true, nil
}

// jsonObjectMayContinue reports whether prefix can still be the start of exactly one JSON object followed only by
// whitespace: its first non-whitespace byte is "{" (or it is all whitespace), and decoding it, numbers kept as
// literals, meets no syntax error or second value before its end. A decoder failure other than a syntax error or
// the prefix's end is returned.
//
// Example: jsonObjectMayContinue([]byte(`{"type":"sess`)) is true; jsonObjectMayContinue([]byte(`"long`)) is false.
func jsonObjectMayContinue(prefix []byte) (bool, error) {
	trimmed := bytes.TrimLeft(prefix, jsonWhitespace)
	if len(trimmed) == 0 {
		return true, nil
	}
	if trimmed[0] != '{' {
		return false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	depth := 0
	for first := true; ; first = false {
		tok, err := dec.Token()
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			// The prefix ended inside or right after the object: more bytes may complete the record.
			return true, nil
		case errors.As(err, new(*json.SyntaxError)):
			return false, nil
		default:
			return false, err
		}
		switch {
		case !first && depth == 0:
			return false, nil
		case tok == json.Delim('{'), tok == json.Delim('['):
			depth++
		case tok == json.Delim('}'), tok == json.Delim(']'):
			depth--
		}
	}
}

// HeaderUncertainError is a transcript whose leading record is still a possibly valid session header at
// headerMaxPrefix: whether it is a transcript, and what it names as its parent, is unknown.
//
// Example: HeaderUncertainError{Path: "/s/p/x.jsonl"}.
type HeaderUncertainError struct {
	Path string
}

// Error names the path and the limit.
//
// Example: `"/s/p/x.jsonl": leading record still incomplete at 1048576 bytes`.
func (e HeaderUncertainError) Error() string {
	return strconv.Quote(e.Path) + ": leading record still incomplete at " + strconv.Itoa(headerMaxPrefix) + " bytes"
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
