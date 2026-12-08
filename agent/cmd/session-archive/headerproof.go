package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Header classification by streaming records. omp's loaders take the first value they manage to parse, after an
// optional title slot, as the session header, and they skip malformed or blank lines to find it; no fixed count of
// physical lines bounds where that value starts. recordScan follows the same rule line by line. A line too long to
// parse in the bounded buffer is only scanned for a JSON string spelling of entrySession (a header has
// "type":"session"); the scan over-approximates and never decides a header or a parent.

const (
	// sessionSpellingMax is the length of the longest JSON string spelling of entrySession: its two quotes and a
	// \uHHHH escape for every byte.
	//
	// Example: `"\u0073\u0065\u0073\u0073\u0069\u006f\u006e"` is 44 bytes.
	sessionSpellingMax = len(entrySession)*len(`\u0000`) + 2

	// spellingCarry is how many trailing bytes of one read can start a spelling that the next read completes.
	//
	// Example: a spelling split at a chunk boundary is found in the carried edge.
	spellingCarry = sessionSpellingMax - 1
)

// sessionSpelling matches every JSON string spelling of entrySession: each byte literal or as a \uHHHH escape with
// hex digits of either case, mixed freely.
//
// Example: sessionSpelling.Match([]byte(`"se\u0073sio\u006E"`)) is true.
var sessionSpelling = regexp.MustCompile(sessionSpellingPattern(string(entrySession)))

// sessionSpellingPattern returns the regular expression for every JSON string spelling of the ASCII string s.
//
// Example: sessionSpellingPattern("s") is `"(?:s|\\u0073)"`.
func sessionSpellingPattern(s string) string {
	var b strings.Builder
	b.WriteString(`"`)
	for i := range len(s) {
		b.WriteString(`(?:` + regexp.QuoteMeta(s[i:i+1]) + `|\\u`)
		for _, h := range fmt.Sprintf("%04x", s[i]) {
			b.WriteString(hexDigitPattern(h))
		}
		b.WriteString(`)`)
	}
	b.WriteString(`"`)
	return b.String()
}

// hexDigitPattern matches the lower-case hex digit h in either case.
//
// Example: hexDigitPattern('e') is "[eE]"; hexDigitPattern('7') is "7".
func hexDigitPattern(h rune) string {
	if h < 'a' || h > 'f' {
		return string(h)
	}
	return "[" + string(h) + strings.ToUpper(string(h)) + "]"
}

// spellingScan searches consecutive slices of one byte stream for a session spelling in place; only the last
// spellingCarry bytes are kept, so a spelling that crosses a slice boundary is still found.
//
// Example: var s spellingScan; hit := s.found(head) || s.found(chunk).
type spellingScan struct {
	carry   [spellingCarry]byte
	carried int
	edge    [2 * spellingCarry]byte
}

// found reports a spelling in data or across the boundary from the previous slice, then keeps data's tail.
//
// Example: if s.found(buf[:n]) { return HeaderUncertainError{Path: path} }.
func (s *spellingScan) found(data []byte) bool {
	edge := append(append(s.edge[:0], s.carry[:s.carried]...), data[:min(len(data), spellingCarry)]...)
	if sessionSpelling.Match(edge) || sessionSpelling.Match(data) {
		return true
	}
	tail := data
	if len(data) < spellingCarry {
		tail = edge
	}
	s.carried = copy(s.carry[:], tail[len(tail)-min(len(tail), spellingCarry):])
	return false
}

// recordScan streams the physical lines of one opened file to its first parsed value, counting the bytes read
// against the observed size.
//
// Example: s := recordScan{r: bufio.NewReaderSize(f, headerMaxPrefix), path: p, size: v.Size}; c, err := s.firstRecord().
type recordScan struct {
	r    *bufio.Reader
	path string
	size int64
	read int64
	// undecided is set by a line too long to parse that could be a value: a later header is then not provably first.
	undecided bool
}

// firstRecord classifies by the first value that parses (title slot skipped on line 1): a transcriptClass or
// roleOrdinary, or a HeaderUncertainError when an over-long line leaves it open or the first value is a header the
// Store cannot represent. It returns nil, nil at EOF when no line parsed, for the caller to confirm the version; any read error, and any byte past the observed size, is returned.
//
// Example: c, err := s.firstRecord().
func (s *recordScan) firstRecord() (fileClass, error) {
	for n := 1; ; n++ {
		line, eof, err := s.line()
		if err != nil {
			return nil, err
		}
		if c, done, err := s.decide(line, n == 1); done || err != nil {
			return c, err
		}
		if eof {
			return nil, nil
		}
	}
}

// line returns the next physical line when it fits headerMaxPrefix, or nil after scanning an over-long one
// (overLong); eof reports the end of the file. Bytes past the observed size are a HeaderUncertainError.
//
// Example: line, eof, err := s.line().
func (s *recordScan) line() ([]byte, bool, error) {
	line, err := s.r.ReadSlice('\n')
	s.read += int64(len(line))
	switch {
	case s.read > s.size:
		return nil, false, HeaderUncertainError{Path: s.path}
	case errors.Is(err, bufio.ErrBufferFull):
		eof, err := s.overLong(line)
		return nil, eof, err
	case errors.Is(err, io.EOF):
		return line, true, nil
	case err != nil:
		return nil, false, err
	}
	return line, false, nil
}

// overLong consumes the rest of an over-long line whose first buffer is head: a session spelling in it is a
// HeaderUncertainError; a line whose first non-blank byte could start a JSON value marks the scan undecided.
//
// Example: eof, err := s.overLong(head).
func (s *recordScan) overLong(head []byte) (bool, error) {
	var spell spellingScan
	if !blankLine(head) {
		s.undecided = true
	}
	chunk := head
	for {
		if spell.found(chunk) {
			return false, HeaderUncertainError{Path: s.path}
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			return false, nil
		}
		var err error
		chunk, err = s.r.ReadSlice('\n')
		s.read += int64(len(chunk))
		switch {
		case s.read > s.size:
			return false, HeaderUncertainError{Path: s.path}
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			if spell.found(chunk) {
				return true, HeaderUncertainError{Path: s.path}
			}
			return true, nil
		case err != nil:
			return false, err
		}
	}
}

// decide classifies a line that fits the buffer: done when it parses as a value (a title slot on the first line is
// skipped), with its class; a blank or unparsable line is skipped.
//
// Example: c, done, err := s.decide(line, true).
func (s *recordScan) decide(
	line []byte,
	first bool,
) (fileClass, bool, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, false, nil
	}
	v, err := parseObjectLine(trimmed)
	if err != nil {
		return nil, true, err
	}
	if v == nil {
		return roleOrdinary, true, nil
	}
	if first {
		slot, err := isTitleSlot(v)
		if err != nil || slot {
			return nil, err != nil, err
		}
	}
	c, err := classifyLeadingValue(v)
	switch {
	case err != nil:
		return nil, true, err
	case c == nil:
		return nil, true, HeaderUncertainError{Path: s.path}
	}
	if _, transcript := c.Transcript(); transcript && s.undecided {
		return nil, true, HeaderUncertainError{Path: s.path}
	}
	return c, true, nil
}

// blankLine reports whether b holds only JSON whitespace, so it cannot start a value.
//
// Example: blankLine([]byte(" \t")) is true.
func blankLine(b []byte) bool {
	return len(bytes.TrimLeft(b, jsonWhitespace)) == 0
}
