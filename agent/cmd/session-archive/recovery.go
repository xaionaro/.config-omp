package main

import (
	"errors"
	"io"
	"unicode/utf8"
)

// Record recovery. When the bounded leading window cannot establish the first value, omp's loaders still skip
// malformed records to the first one that parses. recoverHeader follows that only where a skip is provable: a
// physical line whose first non-blank byte is ASCII that cannot start a JSON value, and a record whose string runs
// into a raw LF before the record closes (JSON strings cannot hold one, so it cannot be a multiline record). A
// record that closes within headerMaxPrefix is decoded on its own, so junk after it on the same line does not matter.
// Anything else (non-ASCII starts, possible multiline values, invalid UTF-8, nesting past the parser's limit, an
// over-long record, a decode error) is no negative evidence: the scan falls back to the spelling proof over every
// byte of the observed extent, as before.

const (
	// recoveryChunk is how much recoverHeader reads at a time past the leading window.
	//
	// Example: an 80 KiB prose line is crossed in 4 KiB reads.
	recoveryChunk = 4 << 10

	// recoveryMaxDepth is the deepest nesting recoverHeader decodes itself; Go's decoder refuses deeper input, which
	// is a parser limit, not evidence.
	//
	// Example: a record nested 10,001 deep falls back.
	recoveryMaxDepth = 10000
)

// recordOutcome is what recoverHeader made of one record that starts with '{'.
//
// Example: recordComplete.
type recordOutcome int

const (
	// recordComplete is a record that closed and decoded as an object.
	//
	// Example: {"type":"session","id":"H"}.
	recordComplete recordOutcome = iota
	// recordMalformed is a record whose string ran into a raw LF: provably not a record.
	//
	// Example: {"type":"session","cwd":"/x <LF>.
	recordMalformed
	// recordAmbiguous is anything recovery cannot decide; the spelling proof decides instead.
	//
	// Example: a record nested past recoveryMaxDepth.
	recordAmbiguous
)

// recoveryReader yields the leading window and then the rest of the file in recoveryChunk reads, counting bytes
// against the observed size and scanning every byte for a session spelling.
//
// Example: r := recoveryReader{pending: head, src: f, size: v.Size, path: p}.
type recoveryReader struct {
	pending []byte
	src     io.Reader
	buf     []byte
	size    int64
	read    int64
	path    string
	eof     bool
	spell   spellingScan
	spelled bool
}

// fill makes pending hold the next bytes: first the leading window, then reads from src. A read error is returned
// even when its read delivered bytes; a byte past the observed size is an ExtentMismatchError.
//
// Example: if err := r.fill(); err != nil { return err }.
func (r *recoveryReader) fill() error {
	if r.eof {
		return nil
	}
	if r.pending != nil {
		r.read += int64(len(r.pending))
	} else {
		if r.buf == nil {
			r.buf = make([]byte, recoveryChunk)
		}
		n, err := r.src.Read(r.buf)
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			r.eof = true
		default:
			return err
		}
		r.pending = r.buf[:n]
		r.read += int64(n)
	}
	if r.read > r.size {
		return ExtentMismatchError{Path: r.path}
	}
	if r.spell.found(r.pending) {
		r.spelled = true
	}
	return nil
}

// next returns the next byte; ok is false at EOF.
//
// Example: b, ok, err := r.next().
func (r *recoveryReader) next() (byte, bool, error) {
	for len(r.pending) == 0 {
		if r.eof {
			return 0, false, nil
		}
		r.pending = nil
		if err := r.fill(); err != nil {
			return 0, false, err
		}
		if len(r.pending) == 0 && r.eof {
			return 0, false, nil
		}
	}
	b := r.pending[0]
	r.pending = r.pending[1:]
	return b, true, nil
}

// recoverHeader decides a file whose leading window did not establish its first value, from head (every byte read
// so far; headEOF: the leading read already reached EOF) and then src: the first record that closes decides it (a title slot only as the first record on line 1);
// a file whose every line is provably no record is ordinary at a stable EOF of the observed version. An ambiguity
// falls back to the spelling proof over the whole observed extent. Read errors, a byte past the extent and a version
// change never classify.
//
// Example: c, err := recoverHeader(f, v, path, head, false).
func recoverHeader(
	src headerSource,
	opened fileVersion,
	path string,
	head []byte,
	headEOF bool,
) (fileClass, error) {
	r := &recoveryReader{pending: head, src: src, size: opened.Size, path: path}
	if err := r.fill(); err != nil {
		return nil, err
	}
	// An EOF the leading read already saw is known: no further read may contradict it.
	r.eof = headEOF
	c, ambiguous, err := r.firstRecord()
	switch {
	case err != nil:
		return nil, err
	case c != nil:
		return c, checkedDecision(src, opened, path, r.read, r.eof)
	case ambiguous:
		if err := r.drain(); err != nil {
			return nil, err
		}
		if r.read != opened.Size {
			return nil, ExtentMismatchError{Path: path}
		}
		if r.spelled {
			return nil, uncertainOrChanged(src, opened, path)
		}
	}
	if r.read != opened.Size {
		return nil, ExtentMismatchError{Path: path}
	}
	return roleOrdinary, confirmVersion(src, opened, path)
}

// firstRecord walks physical lines to the first record that closes and classifies it; ambiguous reports a case
// recovery cannot decide. It returns nil, false, nil at EOF when no line holds a record.
//
// Example: c, ambiguous, err := r.firstRecord().
func (r *recoveryReader) firstRecord() (fileClass, bool, error) {
	line, atStart, slotAllowed := 1, true, true
	for {
		b, ok, err := r.next()
		switch {
		case err != nil:
			return nil, false, err
		case !ok:
			return nil, false, nil
		case b == '\n':
			line, atStart = line+1, true
			continue
		case !atStart, b == ' ', b == '\t', b == '\r':
			continue
		case b == '{':
		case b < utf8.RuneSelf && !jsonValueStart(b):
			atStart = false
			continue
		default:
			return nil, true, nil
		}
		startLine := line
		v, outcome, err := r.record(&line)
		switch {
		case err != nil:
			return nil, false, err
		case outcome == recordAmbiguous:
			return nil, true, nil
		case outcome == recordMalformed:
			atStart, slotAllowed = true, false
			continue
		}
		atStart = false
		if slotAllowed && startLine == 1 {
			slot, err := isTitleSlot(v)
			if err != nil {
				return nil, false, err
			}
			if slot {
				slotAllowed = false
				continue
			}
		}
		c, err := classifyLeadingValue(v)
		if err != nil {
			return nil, false, err
		}
		if c == nil {
			return nil, true, nil
		}
		return c, false, nil
	}
}

// record reads one record after its opening '{' and reports whether it closed (decoded as v), ran a string into a
// raw LF on its first line (malformed; the LF is consumed and counted in line), or is ambiguous. A candidate that
// already crossed a line before such an LF is ambiguous: a failed multiline candidate never consumes a line that
// could hold an independent header.
//
// Example: v, outcome, err := r.record(&line).
func (r *recoveryReader) record(line *int) (leadingValue, recordOutcome, error) {
	rec := []byte{'{'}
	depth, inString, escaped, spanned := 1, false, false, false
	for {
		b, ok, err := r.next()
		if err != nil || !ok {
			return nil, recordAmbiguous, err
		}
		if b == '\n' {
			*line++
			switch {
			case inString && spanned:
				// The candidate already crossed lines: one of them may hold an independent header.
				return nil, recordAmbiguous, nil
			case inString:
				return nil, recordMalformed, nil
			}
			spanned = true
		}
		rec = append(rec, b)
		if len(rec) > headerMaxPrefix {
			return nil, recordAmbiguous, nil
		}
		switch {
		case inString && escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case inString && b == '"':
			inString = false
		case inString && b < 0x20:
			return nil, recordAmbiguous, nil
		case inString:
		case b == '"':
			inString = true
		case b == '{', b == '[':
			if depth++; depth > recoveryMaxDepth {
				return nil, recordAmbiguous, nil
			}
		case b == '}', b == ']':
			if depth--; depth == 0 {
				return closedRecord(rec)
			}
		}
	}
}

// closedRecord decodes a record that closed: valid UTF-8 and a decoded object, or ambiguous.
//
// Example: v, outcome, err := closedRecord([]byte(`{"type":"session","id":"H"}`)).
func closedRecord(rec []byte) (leadingValue, recordOutcome, error) {
	if !utf8.Valid(rec) {
		return nil, recordAmbiguous, nil
	}
	v, err := parseObjectLine(rec)
	if v == nil || err != nil {
		return nil, recordAmbiguous, err
	}
	return v, recordComplete, nil
}

// drain reads the rest of the observed extent through the spelling scan.
//
// Example: err := r.drain().
func (r *recoveryReader) drain() error {
	for {
		r.pending = nil
		if r.eof {
			return nil
		}
		if err := r.fill(); err != nil {
			return err
		}
	}
}

// jsonValueStart reports whether the ASCII byte b can begin a JSON value.
//
// Example: jsonValueStart('{') is true; jsonValueStart('R') is false.
func jsonValueStart(b byte) bool {
	switch {
	case b == '{', b == '[', b == '"', b == '-', b >= '0' && b <= '9', b == 't', b == 'f', b == 'n':
		return true
	}
	return false
}

// confirmVersion checks that src, read to its end, is still the opened version.
//
// Example: err := confirmVersion(f, v, path).
func confirmVersion(
	src headerSource,
	opened fileVersion,
	path string,
) error {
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

// checkedDecision validates a decision taken after read bytes of the file: no byte past the observed size, an
// observed EOF exactly at it, and the descriptor still the opened version.
//
// Example: return c, checkedDecision(src, opened, path, int64(len(head)), eof).
func checkedDecision(
	src headerSource,
	opened fileVersion,
	path string,
	read int64,
	eof bool,
) error {
	if read > opened.Size || eof && read != opened.Size {
		return ExtentMismatchError{Path: path}
	}
	return confirmVersion(src, opened, path)
}

// uncertainOrChanged is the content uncertainty of a file read to its end: a HeaderUncertainError for its opened
// version when the descriptor is still that version, the version failure otherwise.
//
// Example: return nil, uncertainOrChanged(src, opened, path).
func uncertainOrChanged(
	src headerSource,
	opened fileVersion,
	path string,
) error {
	if err := confirmVersion(src, opened, path); err != nil {
		return err
	}
	return HeaderUncertainError{Path: path, Version: opened}
}
