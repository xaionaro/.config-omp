package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

// The leading value: omp's loaders treat the first value they parse, after an optional title slot, as the session
// header (session-loader.ts: entries[0] must have type "session" and a string id). They recover past malformed and
// blank lines, so the archiver decides from the leading bytes only in the subset every loader agrees on: a complete
// JSON object on the first line, or on the second when the first is a title slot. Anything else is left to the
// negative proof (proveNoHeader). Members are read by exact key, the last duplicate winning, as JSON.parse does.

const (
	// typeKey names an entry's type.
	//
	// Example: {"type":"session"}.
	typeKey = "type"
	// idKey names a session header's id.
	//
	// Example: {"type":"session","id":"01a2..."}.
	idKey = "id"
	// parentSessionKey names the session a header continues or branches from.
	//
	// Example: {"parentSession":"/s/p/a.jsonl"}.
	parentSessionKey = "parentSession"
	// slotVersionKey names a title slot's format version.
	//
	// Example: {"type":"title","v":1}.
	slotVersionKey = "v"
	// slotTitleKey names a title slot's title.
	//
	// Example: {"title":"Fix the archiver"}.
	slotTitleKey = "title"
	// slotUpdatedAtKey names when a title slot was written.
	//
	// Example: {"updatedAt":"2026-12-06T12:00:00Z"}.
	slotUpdatedAtKey = "updatedAt"
	// slotPadKey names a title slot's padding to its fixed width.
	//
	// Example: {"pad":"   "}.
	slotPadKey = "pad"
	// slotSourceKey names who set a title slot's title; it is optional.
	//
	// Example: {"source":"user"}.
	slotSourceKey = "source"
	// slotVersion is the only title slot format version omp reads.
	//
	// Example: {"v":1}.
	slotVersion = 1
	// slotSourceAuto is a title omp generated.
	//
	// Example: {"source":"auto"}.
	slotSourceAuto = "auto"
	// slotSourceUser is a title the user set.
	//
	// Example: {"source":"user"}.
	slotSourceUser = "user"
)

// surrogateEscape matches a \u escape of a UTF-16 surrogate, which JSON.parse keeps as a lone code unit and Go
// replaces, so a string holding one cannot be represented faithfully.
//
// Example: surrogateEscape.Match([]byte(`"\ud800"`)) is true.
var surrogateEscape = regexp.MustCompile(`\\u[dD][89a-fA-F]`)

// leadingValue is one JSON object from a file's leading lines: each member's raw value under its exact key.
//
// Example: v, err := parseObjectLine([]byte(`{"type":"session","id":"01a2"}`)).
type leadingValue map[string]json.RawMessage

// text returns the string value of key, and false when key is absent or is not a JSON string (null included).
//
// Example: typ, isText, err := v.text(typeKey).
func (v leadingValue) text(key string) (string, bool, error) {
	raw := v[key]
	if len(raw) == 0 || raw[0] != '"' {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false, err
	}
	return s, true, nil
}

// parseObjectLine parses line as exactly one JSON object of valid UTF-8; a line that is not one (blank, malformed,
// another kind of value) is nil without error.
//
// Example: v, err := parseObjectLine(line); v == nil means the line establishes no value.
func parseObjectLine(line []byte) (leadingValue, error) {
	trimmed := bytes.TrimLeft(line, jsonWhitespace)
	if !utf8.Valid(line) || len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	var v leadingValue
	switch err := json.Unmarshal(line, &v); {
	case err == nil:
		return v, nil
	case errors.As(err, new(*json.SyntaxError)), errors.As(err, new(*json.UnmarshalTypeError)):
		return nil, nil
	default:
		return nil, err
	}
}

// isTitleSlot reports whether v is an omp title slot (session-title-slot.ts parseTitleSlotObject): type "title",
// v 1, string title, updatedAt and pad, and an optional source of "auto" or "user".
//
// Example: isTitleSlot(v) is true for {"type":"title","v":1,"title":"t","updatedAt":"...","pad":""}.
func isTitleSlot(v leadingValue) (bool, error) {
	var version float64
	if raw := v[slotVersionKey]; len(raw) == 0 || raw[0] == '"' || json.Unmarshal(raw, &version) != nil {
		return false, nil
	}
	if version != slotVersion {
		return false, nil
	}
	for _, key := range []string{typeKey, slotTitleKey, slotUpdatedAtKey, slotPadKey} {
		s, isText, err := v.text(key)
		if err != nil || !isText || (key == typeKey && EntryType(s) != entryTitle) {
			return false, err
		}
	}
	if _, present := v[slotSourceKey]; !present {
		return true, nil
	}
	source, isText, err := v.text(slotSourceKey)
	return isText && (source == slotSourceAuto || source == slotSourceUser), err
}

// decideLeadingValue classifies a file from head, its first bytes (eof: the whole file), when they establish its
// first parsed value: one complete JSON object on the first line, or on the second when the first is a title slot.
// It returns nil when they do not: an incomplete, malformed or blank line, a non-object value, or a session header
// the Store cannot represent faithfully.
//
// Example: c, err := decideLeadingValue(head, eof); c == nil means the negative proof must decide.
func decideLeadingValue(
	head []byte,
	eof bool,
) (fileClass, error) {
	line, rest, found := bytes.Cut(head, []byte{'\n'})
	if !found && !eof {
		return nil, nil
	}
	v, err := parseObjectLine(line)
	if v == nil || err != nil {
		return nil, err
	}
	slot, err := isTitleSlot(v)
	switch {
	case err != nil:
		return nil, err
	case !slot:
		return classifyLeadingValue(v)
	}
	line, _, found = bytes.Cut(rest, []byte{'\n'})
	if !found && !eof {
		return nil, nil
	}
	if v, err = parseObjectLine(line); v == nil || err != nil {
		return nil, err
	}
	return classifyLeadingValue(v)
}

// classifyLeadingValue classifies a file by its established first value: a transcriptClass for a session header
// (type "session", string id), roleOrdinary for any other value, and nil for a header whose id or parentSession
// the Store cannot represent faithfully (an empty id, a surrogate escape).
//
// Example: c, err := classifyLeadingValue(v).
func classifyLeadingValue(v leadingValue) (fileClass, error) {
	typ, isText, err := v.text(typeKey)
	switch {
	case err != nil:
		return nil, err
	case !isText || EntryType(typ) != entrySession:
		return roleOrdinary, nil
	}
	id, isText, err := v.text(idKey)
	switch {
	case err != nil:
		return nil, err
	case !isText:
		return roleOrdinary, nil
	case id == "", surrogateEscape.Match(v[idKey]), surrogateEscape.Match(v[parentSessionKey]):
		return nil, nil
	}
	parent, err := parseParentRef(v[parentSessionKey])
	if err != nil {
		return nil, err
	}
	return transcriptClass{header: transcriptHeader{ID: SessionID(id), Parent: parent}}, nil
}
