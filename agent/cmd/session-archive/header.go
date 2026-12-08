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
	// Example: checkedCwd reads at most headerLines lines.
	headerLines = 2
)

// HeaderCwdError is a journal whose checked version has no session header with a cwd where one must be: its first
// line (after a title slot) does not decode as a header (Err holds the decode cause), is not a session header, or
// that header has no cwd.
//
// Example: HeaderCwdError{Path: "/s/p/x.jsonl", Problem: "first entry is not a session header"}.
type HeaderCwdError struct {
	Path    string
	Problem string
	Err     error
}

// Error names the journal, the problem and any decode cause.
//
// Example: "/s/p/x.jsonl: undecodable session header: json: cannot unmarshal number into ... cwd of type string".
func (e HeaderCwdError) Error() string {
	msg := e.Path + ": " + e.Problem
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// Unwrap returns the decode cause.
//
// Example: errors.As(err, new(*json.UnmarshalTypeError)).
func (e HeaderCwdError) Unwrap() error {
	return e.Err
}

// cwdHeader is the only part of a session header checkedCwd validates; other fields (parentSession, for one) are
// lineage, read elsewhere and never a reason to reject the cwd.
//
// Example: {"type":"session","cwd":"/home/u/p"}.
type cwdHeader struct {
	Type EntryType `json:"type"`
	Cwd  string    `json:"cwd"`
}

// checkedCwd returns the session header cwd of e's file, opened only while it is e's checked version (openEntry):
// within the first headerLines lines, each bounded by headerMaxPrefix, a first line is skipped only when it is
// stock's title slot (isTitleSlotLine), and the next must be a session header with a cwd. Read errors propagate.
// Restart reads the cwd through it.
//
// Example: cwd, err := checkedCwd(mainEntry).
func checkedCwd(e groupEntry) (_ string, _err error) {
	f, err := openEntry(e)
	if err != nil {
		return "", err
	}
	defer closeJoin(&_err, f)
	r := bufio.NewReaderSize(f, headerMaxPrefix)
	for n := range headerLines {
		line, err := r.ReadSlice('\n')
		switch {
		case err == nil, errors.Is(err, io.EOF) && len(line) > 0:
		case errors.Is(err, io.EOF):
			return "", HeaderCwdError{Path: e.Path, Problem: "no session header"}
		default:
			return "", err
		}
		if n == 0 && isTitleSlotLine(line) {
			continue
		}
		var h cwdHeader
		if err := json.Unmarshal(line, &h); err != nil {
			return "", HeaderCwdError{Path: e.Path, Problem: "undecodable session header", Err: err}
		}
		if h.Type != entrySession {
			return "", HeaderCwdError{Path: e.Path, Problem: "first entry is not a session header"}
		}
		if h.Cwd == "" {
			return "", HeaderCwdError{Path: e.Path, Problem: "session header has no cwd"}
		}
		return h.Cwd, nil
	}
	return "", HeaderCwdError{Path: e.Path, Problem: "no session header"}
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
