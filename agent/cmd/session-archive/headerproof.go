package main

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Negative header proof. omp's loaders take the first value they manage to parse, after an optional title slot, as
// the session header, and they skip malformed or blank regions to find it; no fixed count of physical lines bounds
// where that value starts. A file whose leading value the bounded read cannot establish is therefore certified
// ordinary only by evidence over all of its bytes: a header has "type":"session", so its bytes hold a JSON string
// spelling of entrySession, and a file whose whole observed extent holds none has no header wherever a loader starts.
// The scan over-approximates (a spelling in a value, a nested object or raw text keeps the uncertainty) and never
// decides a header or a parent.

const (
	// headerProofChunk is how much of the file past the bounded prefix the negative proof reads at a time.
	//
	// Example: a 1.2 MB spill line is scanned in 64 KiB chunks.
	headerProofChunk = 64 << 10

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

// scanRest reads the rest of src, remaining bytes of the observed extent, and reports that it holds no spelling and
// ends exactly there: a byte past the extent (growth, whichever way the reader reports EOF) or an EOF before it
// (shrinking) certifies nothing. A read error is returned before any other conclusion, even when its read also
// delivered bytes.
//
// Example: certified, err := s.scanRest(src, opened.Size-int64(len(head))).
func (s *spellingScan) scanRest(
	src io.Reader,
	remaining int64,
) (bool, error) {
	buf := make([]byte, headerProofChunk)
	for {
		n, err := src.Read(buf[:extentRead(remaining, len(buf))])
		eof := errors.Is(err, io.EOF)
		switch {
		case err != nil && !eof:
			return false, err
		case int64(n) > remaining, s.found(buf[:n]):
			return false, nil
		case eof:
			return int64(n) == remaining, nil
		}
		remaining -= int64(n)
	}
}

// extentRead is how much to ask for next with remaining bytes of the observed extent left: at most size, and one
// byte once none remain, to tell EOF from growth without computing past the extent.
//
// Example: src.Read(buf[:extentRead(remaining, len(buf))]).
func extentRead(
	remaining int64,
	size int,
) int {
	if remaining == 0 {
		return 1
	}
	return int(min(remaining, int64(size)))
}

// proveNoHeader decides a file whose leading value the bounded read could not establish, from head (every byte
// read so far) and then the same descriptor from its cursor: nil when the whole observed extent holds no session
// spelling, ends at EOF and the descriptor is still the opened version; a VersionChangedError when it changed;
// otherwise HeaderUncertainError, or a read error.
//
// Example: return roleOrdinary, proveNoHeader(src, opened, path, head).
func proveNoHeader(
	src headerSource,
	opened fileVersion,
	path string,
	head []byte,
) error {
	remaining := opened.Size - int64(len(head))
	var s spellingScan
	if remaining < 0 || s.found(head) {
		return HeaderUncertainError{Path: path}
	}
	certified, err := s.scanRest(src, remaining)
	switch {
	case err != nil:
		return err
	case !certified:
		return HeaderUncertainError{Path: path}
	}
	info, err := src.Stat()
	if err != nil {
		return err
	}
	now, err := versionOf(path, info)
	if err != nil {
		return err
	}
	if now != opened {
		return VersionChangedError{Path: path}
	}
	return nil
}
