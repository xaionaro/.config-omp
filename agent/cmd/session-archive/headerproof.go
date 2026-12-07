package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Negative header proof: a record still open at headerMaxPrefix cannot be decoded within the bound, but it can still
// be proved not to be a session header. A valid header has "type":"session", so its bytes contain a JSON string
// spelling of entrySession; a header window without any such spelling holds no header. The scan over-approximates
// (a spelling in a value, a nested object or raw text proves nothing and keeps the uncertainty) and never decides a
// header or a parent.

const (
	// headerProofChunk is how much of the rest of a header window the negative proof reads at a time.
	//
	// Example: a 1.2 MB spill line is scanned in 64 KiB chunks.
	headerProofChunk = 64 << 10

	// sessionSpellingMax is the length of the longest JSON string spelling of entrySession: its two quotes and a
	// \uHHHH escape for every byte.
	//
	// Example: `"\u0073\u0065\u0073\u0073\u0069\u006f\u006e"` is 44 bytes.
	sessionSpellingMax = len(entrySession)*len(`\u0000`) + 2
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

// headerTail is the still undecided part of a header window: the buffered bytes from the start of its unresolved
// record, and how many records, that one included, may still hold the header.
//
// Example: headerTail{Bytes: head[17:], Records: 1} after a decided title record.
type headerTail struct {
	Bytes   []byte
	Records int
}

// headerProof scans the rest of a header window for a session spelling, one record at a time, keeping only the end
// of the current record that a spelling crossing the next chunk could start in.
//
// Example: p := headerProof{records: 2, window: make([]byte, 0, headerProofChunk+sessionSpellingMax)}.
type headerProof struct {
	records int
	window  []byte
}

// feed scans data and reports a spelling found; a spelling never crosses an LF, and every LF ends one window
// record. It stops once no record remains.
//
// Example: if p.feed(chunk) { return HeaderUncertainError{Path: path} }.
func (p *headerProof) feed(data []byte) bool {
	for p.records > 0 && len(data) > 0 {
		seg, _, lf := bytes.Cut(data[:min(len(data), headerProofChunk)], []byte{'\n'})
		p.window = append(p.window, seg...)
		if sessionSpelling.Match(p.window) {
			return true
		}
		data = data[len(seg):]
		if lf {
			data = data[1:]
			p.records--
			p.window = p.window[:0]
			continue
		}
		keep := min(len(p.window), sessionSpellingMax-1)
		p.window = append(p.window[:0], p.window[len(p.window)-keep:]...)
	}
	return false
}

// feedStream feeds r, the rest of the opened file, until the window is exhausted, at most limit bytes: the
// observed size left plus one lookahead byte. It reports the window proved free of a spelling: no spelling and every
// record ended at its LF or at true EOF. Reading the lookahead byte means the file grew past its observed size, which
// proves nothing; a read error is returned.
//
// Example: proved, err := p.feedStream(f, remaining+1).
func (p *headerProof) feedStream(
	r io.Reader,
	limit int64,
) (bool, error) {
	buf := make([]byte, headerProofChunk)
	var read int64
	for p.records > 0 {
		if read == limit {
			return false, nil
		}
		n, err := r.Read(buf[:min(int64(len(buf)), limit-read)])
		read += int64(n)
		if p.feed(buf[:n]) {
			return false, nil
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return read < limit, nil
		default:
			return false, err
		}
	}
	return true, nil
}

// proveNoHeader decides a header window still undecided at headerMaxPrefix: nil when the rest of the window, tail
// and then src from its cursor (consumed bytes already read), holds no session spelling and the descriptor is still
// the opened version; a VersionChangedError when it changed; otherwise HeaderUncertainError, or a read error.
//
// Example: return nil, proveNoHeader(src, opened, path, len(head), tail).
func proveNoHeader(
	src headerSource,
	opened fileVersion,
	path string,
	consumed int,
	tail headerTail,
) error {
	remaining := opened.Size - int64(consumed)
	if remaining < 0 {
		return HeaderUncertainError{Path: path}
	}
	p := headerProof{records: tail.Records, window: make([]byte, 0, headerProofChunk+sessionSpellingMax)}
	if p.feed(tail.Bytes) {
		return HeaderUncertainError{Path: path}
	}
	proved, err := p.feedStream(src, remaining+1)
	switch {
	case err != nil:
		return err
	case !proved:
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
