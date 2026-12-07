package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

// rebind decides whether v, another file now at the journal path, is the writer's journal: only with positive
// evidence, checked once per mismatch, that the generation's own stock process holds it open for writing and that
// it carries this session's header. Otherwise the conflict is reported and the old identity stands.
//
// Example: if m.rebind(ctx, s, v) { s.version = v }.
func (m Maintainer) rebind(
	ctx context.Context,
	s *session,
	v unmetrecord.Version,
) bool {
	held, err := writerHolds(s.gen.Pid(), fileIdentity{Dev: v.Dev, Ino: v.Ino})
	if err == nil && held {
		id, err := headerSession(s.journal)
		if err == nil && SessionID(id) == s.id {
			return true
		}
	}
	if err != nil {
		logger.Warnf(ctx, "omp-hosted: checking the journal's writer: %v", err)
	}
	if !s.conflicted {
		s.conflicted = true
		m.Term.Notice("omp-hosted: the journal file was replaced and its writer is not proven; no cut until it is")
	}
	return false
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
		if err != nil || identityOf(info) != want {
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
) (bool, error) {
	f, err := os.Open(filepath.Join("/proc", strconv.Itoa(pid), "fdinfo", fd))
	if err != nil {
		return false, err
	}
	defer f.Close()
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

// headerSession reads the session ID from journal's first line, its session header.
//
// Example: id, err := headerSession("/h/p/x.jsonl").
func headerSession(journal string) (string, error) {
	f, err := os.Open(journal)
	if err != nil {
		return "", err
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 64<<10).ReadSlice('\n')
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
