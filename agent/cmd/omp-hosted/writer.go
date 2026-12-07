package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/facebookincubator/go-belt/tool/logger"
	"golang.org/x/sys/unix"

	"omp.local/unmetrecord"
)

// liveIdentity is the writer identity an attachment binds to: the one the extension observed live in its Hello
// frame, or, while the generation still runs, the journal read now. A journal not yet materialized, or a frame
// queued after the exit without its own observation, stays pending (zero) and authorizes nothing.
//
// Example: s.version = m.liveIdentity(s, hello).
func (m Maintainer) liveIdentity(
	s *session,
	hello ControlMessage,
) unmetrecord.Version {
	if id, ok := parseFileID(hello.FileID); ok {
		return unmetrecord.Version{Dev: id.Dev, Ino: id.Ino}
	}
	select {
	case <-s.gen.Exited():
		return unmetrecord.Version{}
	default:
	}
	info, err := os.Stat(s.journal)
	if err != nil || !info.Mode().IsRegular() {
		return unmetrecord.Version{}
	}
	return unmetrecord.VersionOf(info)
}

// parseFileID reads the extension's "dev:ino" file identity.
//
// Example: id, ok := parseFileID("2049:12").
func parseFileID(text string) (fileIdentity, bool) {
	dev, ino, found := strings.Cut(text, ":")
	if !found {
		return fileIdentity{}, false
	}
	d, err := strconv.ParseUint(dev, 10, 64)
	if err != nil {
		return fileIdentity{}, false
	}
	i, err := strconv.ParseUint(ino, 10, 64)
	if err != nil || i == 0 {
		return fileIdentity{}, false
	}
	return fileIdentity{Dev: d, Ino: i}, true
}

// bindWriter decides, on a fresh sample naming branch leaf leaf, whether the regular file now at the journal path is
// the writer's journal: the identity already bound, or, checked once per mismatch or first materialization, a file
// the generation's own stock process holds open for writing that carries this session's header and the sampled
// leaf. A proved file becomes the bound identity; otherwise a replaced writer is reported once, the old identity
// stands and nothing is decided.
//
// Example: if !m.bindWriter(ctx, s, status.LeafID) { no decision }.
func (m Maintainer) bindWriter(
	ctx context.Context,
	s *session,
	leaf EntryID,
) bool {
	info, err := os.Lstat(s.journal)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	v := unmetrecord.VersionOf(info)
	if sameFile(v, s.version) {
		return true
	}
	proved, err := m.provesWriter(s, v, leaf)
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: checking the journal's writer: %v", err)
	}
	if proved {
		s.version, s.conflicted = v, false
		return true
	}
	if s.version.Ino != 0 && !s.conflicted {
		s.conflicted = true
		m.Term.Notice("omp-hosted: the journal file was replaced and its writer is not proven; no cut until it is")
	}
	return false
}

// provesWriter reports positive evidence that v, the file at the journal path, is the generation's journal: its own
// stock process holds v open for writing, and v carries this session's header and the sampled branch leaf. Path
// strings, file events and read-only or foreign descriptors prove nothing.
//
// Example: proved, err := m.provesWriter(s, v, status.LeafID).
func (m Maintainer) provesWriter(
	s *session,
	v unmetrecord.Version,
	leaf EntryID,
) (bool, error) {
	if leaf == "" {
		return false, nil
	}
	held, err := writerHolds(s.gen.Pid(), fileIdentity{Dev: v.Dev, Ino: v.Ino})
	if err != nil || !held {
		return false, err
	}
	return fileCarries(s.journal, v, s.id, leaf)
}

// fileCarries reports whether journal is still the file v and carries session id's header and an entry leaf.
//
// Example: ok, err := fileCarries("/h/p/x.jsonl", v, "S", "a1b2").
func fileCarries(
	journal string,
	v unmetrecord.Version,
	id SessionID,
	leaf EntryID,
) (_ bool, _err error) {
	f, err := os.OpenFile(journal, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !sameFile(unmetrecord.VersionOf(info), v) {
		return false, nil
	}
	header, err := sessionHeader(f)
	if err != nil || SessionID(header) != id {
		return false, err
	}
	return scanAfter(journal, 0,
		// visit stops at the sampled leaf's entry.
		func(e journalEntry) bool { return e.ID == leaf },
	)
}

// writerHolds reports whether process pid has a descriptor open for writing on the file want, read from
// /proc/<pid>/fd and its fdinfo access flags.
//
// Example: held, err := writerHolds(g.Pid(), fileIdentity{Dev: 2049, Ino: 12}).
func writerHolds(
	pid int,
	want fileIdentity,
) (bool, error) {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The descriptor closed since the listing: the expected race, and no writer.
			continue
		case err != nil:
			return false, err
		case identityOf(info) != want:
			continue
		}
		writable, err := fdWritable(pid, e.Name())
		if err != nil {
			return false, err
		}
		if writable {
			return true, nil
		}
	}
	return false, nil
}

// fdWritable reads descriptor fd's access mode from /proc/<pid>/fdinfo.
//
// Example: ok, err := fdWritable(123, "4").
func fdWritable(
	pid int,
	fd string,
) (_ bool, _err error) {
	f, err := os.Open(filepath.Join("/proc", strconv.Itoa(pid), "fdinfo", fd))
	if errors.Is(err, fs.ErrNotExist) {
		// The descriptor closed since it was matched: no writer.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		if text, ok := strings.CutPrefix(scan.Text(), "flags:"); ok {
			flags, err := strconv.ParseUint(strings.TrimSpace(text), 8, 64)
			if err != nil {
				return false, err
			}
			mode := flags & unix.O_ACCMODE
			return mode == unix.O_WRONLY || mode == unix.O_RDWR, nil
		}
	}
	return false, errors.Join(scan.Err(), FdInfoError{Fd: fd})
}

// FdInfoError is an fdinfo file without its flags line.
//
// Example: FdInfoError{Fd: "4"}.
type FdInfoError struct {
	Fd string
}

// Error names the descriptor.
//
// Example: "fdinfo of descriptor 4 has no flags".
func (e FdInfoError) Error() string {
	return "fdinfo of descriptor " + e.Fd + " has no flags"
}

// sessionHeader reads the session ID from a journal's first line, its session header; another first entry has none.
//
// Example: id, err := sessionHeader(f).
func sessionHeader(r io.Reader) (string, error) {
	line, err := bufio.NewReaderSize(r, 64<<10).ReadSlice('\n')
	if err != nil {
		return "", err
	}
	var h struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(line, &h); err != nil {
		return "", err
	}
	if h.Type != "session" {
		return "", nil
	}
	return h.ID, nil
}
