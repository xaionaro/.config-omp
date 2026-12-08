package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/facebookincubator/go-belt/tool/logger"
	"golang.org/x/sys/unix"

	"omp.local/unmetrecord"
)

// liveIdentity is the writer identity an attachment binds to: the one the extension observed live in its Hello
// frame. A Hello without one (a journal not yet materialized when the extension reported it, or a frame queued
// after the exit) stays pending (zero) and authorizes nothing: a file found at the path later is bound only by
// bindWriter's positive writer proof, never by a pathname stat.
//
// Example: s.version = liveIdentity(hello).
func liveIdentity(hello ControlMessage) unmetrecord.Version {
	id, ok := parseFileID(hello.FileID)
	if !ok {
		return unmetrecord.Version{}
	}
	return unmetrecord.Version{Dev: id.Dev, Ino: id.Ino}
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

// provedWriterVersion decides, on a fresh sample naming branch leaf leaf, whether the regular file now at the journal path is
// the writer's journal, and returns its full stat for observeWriter: the identity already bound, or, checked once per
// mismatch or first materialization, a file the generation's own stock process holds open for writing that carries
// this session's header and the sampled leaf. Otherwise a replaced writer is reported once, the old identity stands
// and nothing is decided.
//
// Example: if v, ok := m.provedWriterVersion(ctx, s, status.LeafID); ok { m.observeWriter(ctx, s, v) }.
func (m Maintainer) provedWriterVersion(
	ctx context.Context,
	s *session,
	leaf EntryID,
) (unmetrecord.Version, bool) {
	info, err := os.Lstat(s.journal)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Not materialized yet: nothing to bind.
		return unmetrecord.Version{}, false
	case err != nil:
		logger.Warnf(ctx, "omp-hosted: reading the journal for its writer: %v", err)
		return unmetrecord.Version{}, false
	case !info.Mode().IsRegular():
		return unmetrecord.Version{}, false
	}
	v := unmetrecord.VersionOf(info)
	if sameFile(v, s.version) {
		return v, true
	}
	proved, err := m.provesWriter(s, v, leaf)
	if err != nil {
		// A failed check is no proof, whatever it observed before failing.
		logger.Warnf(ctx, "omp-hosted: checking the journal's writer: %v", err)
		proved = false
	}
	if proved {
		s.conflicted = false
		return v, true
	}
	if s.version.Ino != 0 && !s.conflicted {
		s.conflicted = true
		m.Term.Notice("omp-hosted: the journal file was replaced and its writer is not proven; no cut until it is")
	}
	return unmetrecord.Version{}, false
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

// fileCarries reports whether journal is still the file v and carries session id's header and an entry leaf, all
// read through one descriptor anchored to v. Any error makes the answer false.
//
// Example: ok, err := fileCarries("/h/p/x.jsonl", v, "S", "a1b2").
func fileCarries(
	journal string,
	v unmetrecord.Version,
	id SessionID,
	leaf EntryID,
) (_ok bool, _err error) {
	f, err := os.OpenFile(journal, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer func() {
		if err := f.Close(); err != nil {
			_ok, _err = false, errors.Join(_err, err)
		}
	}()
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
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return hasEntry(f, leaf)
}

// hasEntry reports whether r, a journal read from its start, holds an entry with ID leaf.
//
// Example: found, err := hasEntry(f, "a1b2").
func hasEntry(
	r io.Reader,
	leaf EntryID,
) (bool, error) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		var e journalEntry
		if json.Unmarshal(line, &e) == nil && e.ID == leaf {
			return true, nil
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return false, nil
		default:
			return false, err
		}
	}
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

const (
	// headerLineLimit bounds one leading line read for the title slot or the session header.
	//
	// Example: a 70 KiB first line establishes no header.
	headerLineLimit = 64 << 10
	// titleSlotVersion is the only title slot format version the pinned stock writes and reads.
	//
	// Example: {"type":"title","v":1,...}.
	titleSlotVersion = 1
)

// headerSurrogateEscape matches a \u escape of a UTF-16 surrogate, which JSON.parse keeps as a lone code unit and Go
// replaces, so an id holding one cannot be compared faithfully.
//
// Example: headerSurrogateEscape.Match([]byte(`"\ud800"`)) is true.
var headerSurrogateEscape = regexp.MustCompile(`\\u[dD][89a-fA-F]`)

// leadingObject is one JSON object from a journal's leading lines: each member's raw value under its exact key, the
// last duplicate winning as in JSON.parse.
//
// Example: o, ok := parseLeadingObject(line).
type leadingObject map[string]json.RawMessage

// text returns the string value of key, and false when key is absent or not a JSON string.
//
// Example: typ, ok := o.text("type").
func (o leadingObject) text(key string) (string, bool) {
	raw := o[key]
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// isTitleSlot reports whether o is the pinned stock's title slot (session-title-slot.ts): type "title", v 1, string
// title, updatedAt and pad, and an optional source of "auto" or "user". A generic {"type":"title"} is not one.
//
// Example: isTitleSlot(o) is true for {"type":"title","v":1,"title":"t","updatedAt":"...","pad":""}.
func (o leadingObject) isTitleSlot() bool {
	var version float64
	if raw := o["v"]; len(raw) == 0 || raw[0] == '"' || json.Unmarshal(raw, &version) != nil ||
		version != titleSlotVersion {
		return false
	}
	for _, key := range []string{"type", "title", "updatedAt", "pad"} {
		s, ok := o.text(key)
		if !ok || (key == "type" && s != "title") {
			return false
		}
	}
	if _, present := o["source"]; !present {
		return true
	}
	source, ok := o.text("source")
	return ok && (source == "auto" || source == "user")
}

// parseLeadingObject parses line as exactly one JSON object of valid UTF-8; anything else is not one.
//
// Example: o, ok := parseLeadingObject([]byte(`{"type":"session","id":"S"}`)).
func parseLeadingObject(line []byte) (leadingObject, bool) {
	trimmed := bytes.TrimLeft(line, " \t\r\n")
	if !utf8.Valid(line) || len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var o leadingObject
	if json.Unmarshal(line, &o) != nil {
		return nil, false
	}
	return o, true
}

// sessionHeader reads the session ID from a journal's session header: its first parsed value, after the pinned
// stock's title slot when one leads, as stock's loader reads it. A journal whose leading lines establish no header
// of type "session" with a nonempty, faithfully comparable string id (an incomplete or overlong line, a generic
// lookalike, another first entry) has none: "".
//
// Example: id, err := sessionHeader(f).
func sessionHeader(r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, headerLineLimit)
	o, err := readLeadingObject(br)
	if o == nil || err != nil {
		return "", err
	}
	if o.isTitleSlot() {
		if o, err = readLeadingObject(br); o == nil || err != nil {
			return "", err
		}
	}
	typ, ok := o.text("type")
	if !ok || typ != "session" {
		return "", nil
	}
	id, ok := o.text("id")
	if !ok || id == "" || headerSurrogateEscape.Match(o["id"]) {
		return "", nil
	}
	return id, nil
}

// readLeadingObject reads the next complete leading line from br as one JSON object; nil when the line is not one,
// is incomplete or exceeds headerLineLimit.
//
// Example: o, err := readLeadingObject(br).
func readLeadingObject(br *bufio.Reader) (leadingObject, error) {
	line, err := br.ReadSlice('\n')
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, bufio.ErrBufferFull):
		return nil, nil
	default:
		return nil, err
	}
	o, _ := parseLeadingObject(line)
	return o, nil
}
