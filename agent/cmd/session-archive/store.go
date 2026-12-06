package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// headerScanLimit bounds how much of a file is read to recognize a session transcript header.
	//
	// Example: a transcript's `{"type":"session",...}` record lies within its first headerScanLimit bytes.
	headerScanLimit = 16 << 10

	// transcriptSuffix is the extension omp gives session transcripts.
	//
	// Example: ".../<project>/<stem>.jsonl" is a group's main transcript.
	transcriptSuffix = ".jsonl"
)

// Store is a resolved omp sessions root and the backup root that mirrors it.
//
// Example: s, err := NewStore("~/.omp/agent/sessions", "~/tmp/backup/omp-sessions").
type Store struct {
	// Root is the sessions root with symlinks resolved, so its paths match /proc fd links.
	Root string
	// Backup is the absolute backup root; a path P under Root moves to Backup/rel(Root, P).
	Backup string
}

// NewStore resolves root (following symlinks) and backup to absolute paths and refuses roots that contain each
// other.
//
// Example: s, err := NewStore(filepath.Join(home, ".omp/agent/sessions"), filepath.Join(home, "tmp/backup/omp-sessions")).
func NewStore(
	root string,
	backup string,
) (Store, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return Store{}, fmt.Errorf("resolving sessions root %q: %w", root, err)
	}
	resolvedRoot, err = filepath.Abs(resolvedRoot)
	if err != nil {
		return Store{}, err
	}
	resolvedBackup, err := resolveMaybeMissing(backup)
	if err != nil {
		return Store{}, fmt.Errorf("resolving backup root %q: %w", backup, err)
	}
	if pathWithin(resolvedBackup, resolvedRoot) || pathWithin(resolvedRoot, resolvedBackup) {
		return Store{}, fmt.Errorf("sessions root %q and backup root %q contain each other", resolvedRoot, resolvedBackup)
	}
	return Store{Root: resolvedRoot, Backup: resolvedBackup}, nil
}

// resolveMaybeMissing returns path made absolute with symlinks resolved in its longest existing prefix, so a backup
// root that does not exist yet still compares correctly against the sessions root.
//
// Example: resolveMaybeMissing("~/tmp/backup/omp-sessions") before the first move creates it.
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

// BackupPath returns the mirror path under s.Backup for path, which must lie below s.Root.
//
// Example: s.BackupPath(s.Root + "/p/x.jsonl") is s.Backup + "/p/x.jsonl".
func (s Store) BackupPath(path string) (string, error) {
	rel, err := filepath.Rel(s.Root, path)
	if err != nil {
		return "", err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", fmt.Errorf("%q is not below sessions root %q", path, s.Root)
	}
	return filepath.Join(s.Backup, rel), nil
}

// GroupKey identifies one session group: a project directory (direct child of the sessions root) and the stem its
// members share.
//
// Example: GroupKey{Project: "/s/--proj--", Stem: "2026-12-06T10-42-14-474Z_01a2"}.
type GroupKey struct {
	Project string
	Stem    string
}

// MemberKind orders a group's members for moving: the main transcript first, then its artifacts dir, then dotfiles,
// so an interrupted move leaves at most an orphan artifacts dir that a later run moves to the same mirror path.
//
// Example: a group's members sort by MemberKind before moving.
type MemberKind int

const (
	// MemberTranscript is the group's `<stem>.jsonl`.
	//
	// Example: "<project>/<stem>.jsonl".
	MemberTranscript MemberKind = iota
	// MemberArtifacts is the group's `<stem>/` directory holding subagent transcripts and artifacts.
	//
	// Example: "<project>/<stem>/Worker.jsonl" lies in it.
	MemberArtifacts
	// MemberDotfile is an omp sidecar `.<stem>.jsonl.*`, such as a lock or staging file.
	//
	// Example: "<project>/.<stem>.jsonl.lock.os".
	MemberDotfile
	// MemberOther is any other project-dir entry, which forms a group on its own.
	//
	// Example: "<project>/notes.txt".
	MemberOther
)

// groupMember classifies a project-directory entry into the key and kind of the group it belongs to.
//
// Example: groupMember("/s/p", ".x.jsonl.lock.os", false) is ({"/s/p","x"}, MemberDotfile).
func groupMember(
	project string,
	name string,
	isDir bool,
) (GroupKey, MemberKind) {
	switch {
	case isDir:
		return GroupKey{Project: project, Stem: name}, MemberArtifacts
	case strings.HasPrefix(name, ".") && strings.Contains(name, transcriptSuffix+"."):
		stem, _, _ := strings.Cut(strings.TrimPrefix(name, "."), transcriptSuffix+".")
		return GroupKey{Project: project, Stem: stem}, MemberDotfile
	case !strings.HasPrefix(name, ".") && strings.HasSuffix(name, transcriptSuffix):
		return GroupKey{Project: project, Stem: strings.TrimSuffix(name, transcriptSuffix)}, MemberTranscript
	default:
		return GroupKey{Project: project, Stem: "\x00" + name}, MemberOther
	}
}

// Group is one session as stored in a project directory; its members move together and are never split by `unused`.
//
// Example: Group{Key: k, Members: []string{".../x.jsonl", ".../x", ".../.x.jsonl.lock.os"}}.
type Group struct {
	Key GroupKey
	// Members are absolute paths of the group's project-dir entries in move order.
	Members []string
}

// ListGroups returns every session group under s.Root, sorted by project then stem. Top-level non-directories in
// the root are ignored.
//
// Example: groups, err := s.ListGroups().
func (s Store) ListGroups() ([]Group, error) {
	projects, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, err
	}
	var groups []Group
	var errs []error
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		projectGroups, err := listProjectGroups(filepath.Join(s.Root, project.Name()), nil)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		groups = append(groups, projectGroups...)
	}
	return groups, errors.Join(errs...)
}

// GroupOf returns the group holding path, a file anywhere below a project dir of s.Root.
//
// Example: g, err := s.GroupOf(s.Root + "/p/x/Worker.jsonl") returns group x of project p.
func (s Store) GroupOf(path string) (Group, error) {
	rel, err := filepath.Rel(s.Root, path)
	if err != nil {
		return Group{}, err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 2 || parts[0] == ".." {
		return Group{}, fmt.Errorf("%q is not inside a project dir of %q", path, s.Root)
	}
	project := filepath.Join(s.Root, parts[0])
	info, err := os.Lstat(filepath.Join(project, parts[1]))
	if err != nil {
		return Group{}, err
	}
	key, _ := groupMember(project, parts[1], info.IsDir())
	groups, err := listProjectGroups(project, &key)
	if err != nil {
		return Group{}, err
	}
	if len(groups) != 1 {
		return Group{}, fmt.Errorf("group of %q: %w", path, fs.ErrNotExist)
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
	type member struct {
		kind MemberKind
		path string
	}
	byKey := map[GroupKey][]member{}
	for _, e := range entries {
		key, kind := groupMember(project, e.Name(), e.IsDir())
		if only != nil && key != *only {
			continue
		}
		byKey[key] = append(byKey[key], member{kind: kind, path: filepath.Join(project, e.Name())})
	}
	groups := make([]Group, 0, len(byKey))
	for key, members := range byKey {
		sort.Slice(members, func(i, j int) bool {
			if members[i].kind != members[j].kind {
				return members[i].kind < members[j].kind
			}
			return members[i].path < members[j].path
		})
		g := Group{Key: key}
		for _, m := range members {
			g.Members = append(g.Members, m.path)
		}
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key.Stem < groups[j].Key.Stem })
	return groups, nil
}

// Walk visits every file and directory of g (members and everything below them) in lexical order.
//
// Example: err := g.Walk(func(path string, d fs.DirEntry, err error) error { ... }).
func (g Group) Walk(fn fs.WalkDirFunc) error {
	for _, m := range g.Members {
		if err := filepath.WalkDir(m, fn); err != nil {
			return err
		}
	}
	return nil
}

// NewestModTime returns the newest mtime of any file or directory in g.
//
// Example: idle := g.NewestModTime() older than now-168h.
func (g Group) NewestModTime() (time.Time, error) {
	var newest time.Time
	err := g.Walk(func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, err
}

// SessionID is an omp session id as written in a transcript header and used by the session lease.
//
// Example: SessionID("01a1b3e4-a712-7360-b5ec-829e3c86bf29").
type SessionID string

// TranscriptIDs returns the session ids of every transcript in g, nested subagent transcripts included.
//
// Example: ids, err := g.TranscriptIDs() before querying omp session leases.
func (g Group) TranscriptIDs() ([]SessionID, error) {
	var ids []SessionID
	err := g.Walk(func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		id, ok, err := readTranscriptID(path)
		if err != nil {
			return err
		}
		if ok {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// sessionHeader is the `{"type":"session",...}` record that starts an omp transcript (after an optional title slot).
//
// Example: {"type":"session","version":3,"id":"01a1...","cwd":"/src/p"}.
type sessionHeader struct {
	Type string    `json:"type"`
	ID   SessionID `json:"id"`
}

// readTranscriptID reports whether path is a transcript, i.e. its first or second record within its first
// headerScanLimit bytes is a session header with an id, and returns that id.
//
// Example: id, ok, err := readTranscriptID(".../x.jsonl").
func readTranscriptID(path string) (SessionID, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	head, err := io.ReadAll(io.LimitReader(f, headerScanLimit))
	if err != nil {
		return "", false, err
	}
	sc := bufio.NewScanner(bytes.NewReader(head))
	sc.Buffer(make([]byte, 0, headerScanLimit), headerScanLimit)
	for record := 0; record < 2 && sc.Scan(); record++ {
		var h sessionHeader
		if json.Unmarshal(sc.Bytes(), &h) != nil {
			return "", false, nil
		}
		if h.Type == "session" && h.ID != "" {
			return h.ID, true, nil
		}
	}
	return "", false, nil
}
