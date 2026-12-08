package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/facebookincubator/go-belt/tool/logger"
)

const (
	// adoptHeaderLines is how many leading journal lines adopt reads for the session header (title slot, header).
	//
	// Example: a journal starting {"type":"title"...} then {"type":"session"...} finds its header on line 2.
	adoptHeaderLines = 2

	// hostedDirPerm is the mode of a hosted project dir adopt creates, matching omp-hosted's private session dir.
	//
	// Example: os.MkdirAll(project, hostedDirPerm).
	hostedDirPerm = 0o700
)

// AdoptError is why adopt refused to move a stock session into the hosted store; nothing was moved.
//
// Example: AdoptError{Path: p, Reason: "live: lease held"}.
type AdoptError struct {
	Path   string
	Reason Reason
}

// Error implements error.
//
// Example: "adopt /s/p/x.jsonl: live: lease held".
func (e AdoptError) Error() string {
	return fmt.Sprintf("adopt %s: %s", e.Path, e.Reason)
}

// Adopt moves the stopped stock session whose main transcript is path, with its whole group (artifacts dir with
// subagent transcripts, dotfiles), into the hosted project dir of cwd, and returns the journal's hosted path for
// `omp-hosted run --resume`. Before moving, every regular file of the group gets a hard-linked second name in the
// backup mirror (<backup>/sessions/<rel>), so the original bytes stay recoverable whatever the hosted session later
// does to its journal. It refuses, moving nothing, unless path is a top-level transcript of omp's sessions root whose
// header cwd is cwd, no live omp leases the group (or a descendant) and no process holds any of its files open, and
// the group is unchanged since it was checked. Members move by renameat2(RENAME_NOREPLACE), main transcript first, so
// nothing in the hosted store is overwritten; each move is atomic, and an interrupted adopt leaves the rest in the
// stock store, all restorable.
//
// Example: hosted, err := a.Adopt(ctx, "/s/--home-u-p--/x.jsonl", "/home/u/p").
func (a Archiver) Adopt(
	ctx context.Context,
	path string,
	cwd string,
) (string, error) {
	if err := a.Validate(); err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if r, ok := a.Store.rootOf(path); !ok || r.Namespace != sessionsDirName {
		return "", AdoptError{Path: path, Reason: "not in omp's sessions root " + Reason(a.Store.Sessions)}
	}
	g, err := a.Store.GroupOf(path)
	if err != nil {
		return "", err
	}
	if g.Key.Kind != GroupSession || len(g.Members) == 0 || g.Members[0] != path {
		return "", AdoptError{Path: path, Reason: "not a session's main transcript"}
	}
	headerCwd, err := journalCwd(path)
	if err != nil {
		return "", err
	}
	if !sameDir(headerCwd, cwd) {
		return "", AdoptError{Path: path, Reason: Reason("session cwd " + headerCwd + " is not " + cwd)}
	}

	entries, err := g.Entries()
	if err != nil {
		return "", err
	}
	facts, err := groupScope(entries)
	if why, err := asChanged(err); err != nil || why != "" {
		return "", errors.Join(err, adoptRefusal(path, why))
	}
	// The hosted dir is keyed by cwd as given, the same text omp-hosted passes to hosted-dir (Go's os.Getwd prefers
	// $PWD, which may spell a symlinked path differently from the resolved cwd stock recorded in the header).
	project := a.Store.HostedProjectDir(cwd)
	targets := make([]string, len(g.Members))
	for i, m := range g.Members {
		targets[i] = filepath.Join(project, filepath.Base(m))
		if _, err := os.Lstat(targets[i]); !errors.Is(err, fs.ErrNotExist) {
			return "", errors.Join(err, AdoptError{Path: path, Reason: Reason("hosted target exists: " + targets[i])})
		}
	}
	if a.DryRun {
		logger.Infof(ctx, "would back up and adopt %v into %q", g.Members, project)
		return targets[0], nil
	}

	// The final guard runs before the backup links: a link changes each file's ctime, which the guard's unchanged
	// check would read as a change. backupGroup then rechecks inode, size and mtime against the checked snapshot.
	why, err := a.groupBlocker(ctx, g, entries, facts)
	if err != nil || why != "" {
		return "", errors.Join(err, adoptRefusal(path, why))
	}
	if err := a.backupGroup(ctx, entries); err != nil {
		return "", err
	}
	if err := os.MkdirAll(project, hostedDirPerm); err != nil {
		return "", err
	}
	for i, m := range g.Members {
		if err := a.Mover.FS.RenameNoReplace(m, targets[i]); err != nil {
			return "", fmt.Errorf("adopt %s -> %s: %w", m, targets[i], err)
		}
		logger.Infof(ctx, "adopted %s -> %s", m, targets[i])
	}
	return targets[0], errors.Join(a.Mover.FS.SyncDir(project), a.Mover.FS.SyncDir(g.Key.Project))
}

// backupGroup gives every regular file of entries a hard-linked name in the backup mirror (Mover.Link, never
// overwriting) and checks each link names the checked inode.
//
// Example: err := a.backupGroup(ctx, entries).
func (a Archiver) backupGroup(
	ctx context.Context,
	entries []groupEntry,
) error {
	for _, e := range entries {
		info, err := os.Lstat(e.Path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		dst, err := a.Store.SessionBackupPath(e.Path)
		if err != nil {
			return err
		}
		if dst, err = a.backupCopy(e, dst); err != nil {
			return err
		}
		logger.Debugf(ctx, "backed up %s -> %s", e.Path, dst)
	}
	return nil
}

// backupCopy copies e's file into a scratch temp, moves it to dst (Mover.Move, never overwriting) and returns the
// destination used. A copy, not a hard link: a stale writer's later append to the adopted inode must not reach the
// backup. The source must still be e's checked inode, size and mtime after the copy (copyFile checks the copied
// size), so the backup holds exactly the guarded bytes.
//
// Example: dst, err := a.backupCopy(e, "/b/sessions/p/x.jsonl").
func (a Archiver) backupCopy(
	e groupEntry,
	dst string,
) (_ string, _err error) {
	if err := os.MkdirAll(a.Store.Scratch(), backupDirPerm); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(a.Store.Scratch(), "adopt-*")
	if err != nil {
		return "", err
	}
	placed := false
	defer func() {
		_err = errors.Join(_err, tmp.Close())
		if !placed {
			_err = errors.Join(_err, os.Remove(tmp.Name()))
		}
	}()
	if _, err := copyFile(e.Path, tmp); err != nil {
		return "", err
	}
	after, err := os.Lstat(e.Path)
	if err != nil {
		return "", err
	}
	st, ok := after.Sys().(*syscall.Stat_t)
	if !ok || st.Ino != e.Version.Ino || uint64(st.Dev) != e.Version.Dev ||
		after.Size() != e.Version.Size || !after.ModTime().Equal(e.Version.ModTime()) {
		return "", AdoptError{Path: e.Path, Reason: reasonChanged}
	}
	if dst, err = a.Mover.Move(tmp.Name(), dst); err != nil {
		return "", err
	}
	placed = true
	return dst, nil
}

// adoptRefusal wraps a non-empty skip reason as an AdoptError, or returns nil.
//
// Example: errors.Join(err, adoptRefusal(path, why)).
func adoptRefusal(
	path string,
	why Reason,
) error {
	if why == "" {
		return nil
	}
	return AdoptError{Path: path, Reason: why}
}

// journalCwd returns the cwd of the session header among path's leading lines.
//
// Example: cwd, err := journalCwd("/s/p/x.jsonl").
func journalCwd(path string) (_ string, _err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	r := bufio.NewReaderSize(f, headerMaxPrefix)
	for range adoptHeaderLines {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return "", fmt.Errorf("read header of %s: %w", path, err)
		}
		var h struct {
			Type EntryType `json:"type"`
			Cwd  string    `json:"cwd"`
		}
		if err := json.Unmarshal(line, &h); err != nil {
			return "", fmt.Errorf("parse header of %s: %w", path, err)
		}
		if h.Type == entrySession && h.Cwd != "" {
			return h.Cwd, nil
		}
	}
	return "", AdoptError{Path: path, Reason: "no session header with cwd"}
}

// sameDir reports whether a and b name the same directory after resolving symlinks (falling back to cleaned text
// for a path that does not resolve).
//
// Example: sameDir("/home/u/p", "/mnt/nvme0n1/home/u/p") is true when /home is a symlink there.
func sameDir(
	a string,
	b string,
) bool {
	return resolvedOrClean(a) == resolvedOrClean(b)
}

// resolvedOrClean returns path with symlinks resolved, or cleaned when it does not resolve.
//
// Example: resolvedOrClean("/home/u/p").
func resolvedOrClean(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// runAdopt waits a bounded time for the run lock (so no archive duty moves the group meanwhile), adopts the stock
// session path into cwd's hosted dir and prints its hosted journal path to out.
//
// Example: err := runAdopt(ctx, roots, "/s/p/x.jsonl", "/home/u/p", false, time.Minute, os.Stdout).
func runAdopt(
	ctx context.Context,
	roots storeFlags,
	path string,
	cwd string,
	dryRun bool,
	lockWait time.Duration,
	out io.Writer,
) (_err error) {
	lock, err := AcquireRunLockWait(ctx, os.Getenv("XDG_RUNTIME_DIR"), lockWait)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, lock)

	store, err := NewStore(*roots.AgentDir, *roots.Backup)
	if err != nil {
		return err
	}
	if _, err := store.HostedRoot(); err != nil {
		return err
	}
	hosted, err := newArchiver(store, ompBinary, dryRun, defaultMinAge).Adopt(ctx, path, cwd)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, hosted)
	return err
}
