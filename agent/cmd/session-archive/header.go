package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const (
	// headerLines is how many leading journal lines hold the session header: an optional title slot, then the header.
	//
	// Example: readSessionHeader reads at most headerLines lines.
	headerLines = 2
)

// sessionHeader is the part of a session header entry callers read.
//
// Example: {"type":"session","id":"01b0…","cwd":"/p","parentSession":"/b/x.jsonl","forkTrigger":"linked"}.
type sessionHeader struct {
	Type          EntryType `json:"type"`
	ID            SessionID `json:"id"`
	Cwd           string    `json:"cwd"`
	ParentSession string    `json:"parentSession"`
	ForkTrigger   string    `json:"forkTrigger"`
}

// errNoSessionHeader is a journal whose logical first entry is not a session header.
//
// Example: errors.Is(err, errNoSessionHeader).
var errNoSessionHeader = errors.New("no session header")

// readSessionHeader reads the session header from r, the start of a journal the caller opened as its checked
// version: a first line is skipped only when it is stock's title slot (isTitleSlotLine), and the next line must be the
// session header. Each line is bounded by headerMaxPrefix; read errors propagate.
//
// Example: h, err := readSessionHeader(f).
func readSessionHeader(r io.Reader) (sessionHeader, error) {
	br := bufio.NewReaderSize(r, headerMaxPrefix)
	for n := range headerLines {
		line, err := br.ReadSlice('\n')
		if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
			if errors.Is(err, io.EOF) {
				return sessionHeader{}, errNoSessionHeader
			}
			return sessionHeader{}, err
		}
		if n == 0 && isTitleSlotLine(line) {
			continue
		}
		var h sessionHeader
		if err := json.Unmarshal(line, &h); err != nil {
			return sessionHeader{}, errors.Join(errNoSessionHeader, err)
		}
		if h.Type != entrySession {
			return sessionHeader{}, errNoSessionHeader
		}
		return h, nil
	}
	return sessionHeader{}, errNoSessionHeader
}

// isTitleSlotLine reports whether line is a title slot by isTitleSlot (stock's parseTitleSlotObject predicate); an
// unparsable line is not one.
//
// Example: isTitleSlotLine([]byte(`{"type":"title","v":1,"title":"","updatedAt":"","pad":""}`)) is true.
func isTitleSlotLine(line []byte) bool {
	v, err := parseObjectLine(bytes.TrimSuffix(line, []byte("\n")))
	if v == nil || err != nil {
		return false
	}
	slot, err := isTitleSlot(v)
	return slot && err == nil
}

// entryHeader reads the session header of e's file, opened only while it is e's checked version, so the header and
// every decision on that version describe the same journal.
//
// Example: h, err := entryHeader(mainEntry).
func entryHeader(e groupEntry) (_ sessionHeader, _err error) {
	f, err := openEntry(e)
	if err != nil {
		return sessionHeader{}, err
	}
	defer closeJoin(&_err, f)
	return readSessionHeader(f)
}
