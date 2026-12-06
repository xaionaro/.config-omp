package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
)

// Tail-keep compaction replaced per-string truncation: truncation rewrote compaction summaries, ids and provider
// replay payloads, so omp resumed a different context; tail-keep keeps every byte omp's resume reads.

const (
	// compactLimit is the size a compacted replacement transcript must stay below.
	//
	// Example: a 12 MiB candidate is discarded and the original is moved without replacement.
	compactLimit = 10 << 20

	// lineReadBuffer is the read buffer for line-by-line scans of large files.
	//
	// Example: bufio.NewReaderSize(f, lineReadBuffer).
	lineReadBuffer = 1 << 20

	// parentIDKey is the top-level JSON key compaction relinks.
	//
	// Example: {"id":"b","parentId":"a"}.
	parentIDKey = "parentId"

	// jsonNull is the JSON null literal.
	//
	// Example: the first kept state entry gets "parentId":null.
	jsonNull = "null"
)

// EntryID is the id of one transcript entry, referenced by parentId and compaction fields.
//
// Example: EntryID("2501bb78").
type EntryID string

// EntryType is a transcript entry's "type".
//
// Example: EntryType("model_change").
type EntryType string

const (
	// entrySession is the transcript header.
	//
	// Example: {"type":"session","id":"01a2..."}.
	entrySession EntryType = "session"
	// entryTitle is the title slot or a title record.
	//
	// Example: {"type":"title","title":"t"}.
	entryTitle EntryType = "title"
	// entryCompaction is a context compaction with its summary and kept-entry ids.
	//
	// Example: {"type":"compaction","summary":"...","firstKeptEntryId":"9f"}.
	entryCompaction EntryType = "compaction"
	// entryMessage is a conversation message.
	//
	// Example: {"type":"message","message":{"role":"user"}}.
	entryMessage EntryType = "message"
	// entryCustomMessage is an extension-injected conversation message.
	//
	// Example: {"type":"custom_message"}.
	entryCustomMessage EntryType = "custom_message"
	// entryBranchSummary summarizes an abandoned branch.
	//
	// Example: {"type":"branch_summary"}.
	entryBranchSummary EntryType = "branch_summary"
	// entryModelUsage records token usage.
	//
	// Example: {"type":"model_usage"}.
	entryModelUsage EntryType = "model_usage"
	// entryLabel labels an entry.
	//
	// Example: {"type":"label"}.
	entryLabel EntryType = "label"
)

// carriesState reports whether an entry of type t restores session state (model, thinking level, mode, extension
// state) and so must survive from before the retained start; conversation content and records omp rebuilds do not.
//
// Example: carriesState("model_change") is true; carriesState("message") is false.
func carriesState(t EntryType) bool {
	switch t {
	case entryMessage, entryCustomMessage, entryCompaction, entryBranchSummary, entryModelUsage, entryLabel,
		entryTitle, entrySession:
		return false
	default:
		return true
	}
}

// NotCompactableProblem names why a transcript's structure admits no tail-keep candidate.
//
// Example: noSummaryProblem.
type NotCompactableProblem int

const (
	// noHeaderProblem is no session header within headerRecordLimit records.
	//
	// Example: NotCompactableError{Problem: noHeaderProblem}.
	noHeaderProblem NotCompactableProblem = iota
	// noSummaryProblem is no compaction with a non-empty summary.
	//
	// Example: NotCompactableError{Problem: noSummaryProblem}.
	noSummaryProblem
	// startBeforeHeaderProblem is a retained start at or before the header.
	//
	// Example: NotCompactableError{Problem: startBeforeHeaderProblem}.
	startBeforeHeaderProblem
	// missingEntryProblem is a compaction naming entry ID, which the transcript lacks.
	//
	// Example: NotCompactableError{Problem: missingEntryProblem, ID: "a1"}.
	missingEntryProblem
	// noKeptEntryProblem is no compaction naming any kept entry.
	//
	// Example: NotCompactableError{Problem: noKeptEntryProblem}.
	noKeptEntryProblem
	// lineDecodeProblem is the line at Offset not decoding; Err is the JSON cause.
	//
	// Example: NotCompactableError{Problem: lineDecodeProblem, Offset: 42, Err: err}.
	lineDecodeProblem
	// duplicateIDProblem is entry ID kept twice.
	//
	// Example: NotCompactableError{Problem: duplicateIDProblem, ID: "a1"}.
	duplicateIDProblem
	// parentNotStringProblem is a parentId value ParentID that is not a string; Err is the JSON cause.
	//
	// Example: NotCompactableError{Problem: parentNotStringProblem, ParentID: json.RawMessage("7"), Err: err}.
	parentNotStringProblem
	// parentNotKeptProblem is a parentId ID that the candidate does not keep.
	//
	// Example: NotCompactableError{Problem: parentNotKeptProblem, ID: "a1"}.
	parentNotKeptProblem
	// candidateTooLargeProblem is a candidate of Size bytes, at or above compactLimit.
	//
	// Example: NotCompactableError{Problem: candidateTooLargeProblem, Size: 11 << 20}.
	candidateTooLargeProblem
	// notObjectProblem is an entry that is not a JSON object.
	//
	// Example: NotCompactableError{Problem: notObjectProblem}.
	notObjectProblem
	// noParentIDProblem is an entry without a top-level parentId.
	//
	// Example: NotCompactableError{Problem: noParentIDProblem}.
	noParentIDProblem
)

// NotCompactableError marks a transcript whose structure admits no tail-keep candidate; the caller moves it without
// replacement. Problem names why; ID, Offset, ParentID and Size carry the value the problem names, Err the JSON
// cause of a decode problem.
//
// Example: errors.As(err, &NotCompactableError{}) for a transcript without a summarized compaction.
type NotCompactableError struct {
	Problem  NotCompactableProblem
	ID       EntryID
	Offset   int64
	ParentID json.RawMessage
	Size     int64
	Err      error
}

// Error names the problem and its value.
//
// Example: "transcript is not compactable: duplicate id a1".
func (e NotCompactableError) Error() string {
	prefix := "transcript is not compactable: "
	switch e.Problem {
	case noHeaderProblem:
		return prefix + "no session header in the first " + strconv.Itoa(headerRecordLimit) + " records"
	case noSummaryProblem:
		return prefix + "no compaction with a summary"
	case startBeforeHeaderProblem:
		return prefix + "retained start precedes the header"
	case missingEntryProblem:
		return prefix + "a compaction names missing entry " + string(e.ID)
	case noKeptEntryProblem:
		return prefix + "no compaction names a kept entry"
	case lineDecodeProblem:
		return prefix + "line at offset " + strconv.FormatInt(e.Offset, 10) + ": " + e.Err.Error()
	case duplicateIDProblem:
		return prefix + "duplicate id " + string(e.ID)
	case parentNotStringProblem:
		return prefix + "parentId " + string(e.ParentID) + " is not a string: " + e.Err.Error()
	case parentNotKeptProblem:
		return prefix + "parentId " + string(e.ID) + " is not kept"
	case candidateTooLargeProblem:
		return prefix + "candidate would be " + strconv.FormatInt(e.Size, 10) + " bytes, limit " +
			strconv.Itoa(compactLimit)
	case notObjectProblem:
		return prefix + "entry is not a JSON object"
	case noParentIDProblem:
		return prefix + "entry has no parentId"
	default:
		return prefix + "NotCompactableProblem(" + strconv.Itoa(int(e.Problem)) + ")"
	}
}

// Unwrap returns the JSON cause of a decode problem, nil otherwise.
//
// Example: var se *json.SyntaxError; errors.As(err, &se).
func (e NotCompactableError) Unwrap() error {
	return e.Err
}

// entryRecord is the subset of a transcript line's JSON that this tool reads.
//
// Example: {"type":"compaction","id":"a1","parentId":"a0","summary":"...","firstKeptEntryId":"9f"}.
type entryRecord struct {
	Type                         EntryType       `json:"type"`
	CustomType                   string          `json:"customType"`
	ID                           EntryID         `json:"id"`
	ParentID                     json.RawMessage `json:"parentId"`
	Summary                      json.RawMessage `json:"summary"`
	FirstKeptEntryID             EntryID         `json:"firstKeptEntryId"`
	ProviderReplayThroughEntryID EntryID         `json:"providerReplayThroughEntryId"`
	ParentSession                json.RawMessage `json:"parentSession"`
}

// isSessionHeader reports whether r is a transcript's session header.
//
// Example: {"type":"session","id":"01a2..."} is a header.
func (r entryRecord) isSessionHeader() bool {
	return r.Type == entrySession && r.ID != ""
}

// parentSession returns the header's optional parentSession string; a missing or non-string value names no parent,
// so a malformed optional field never turns a valid header into a non-transcript.
//
// Example: {"type":"session","id":"b","parentSession":"/s/p/a.jsonl"} has parent "/s/p/a.jsonl".
func (r entryRecord) parentSession() string {
	var parent string
	if json.Unmarshal(r.ParentSession, &parent) != nil {
		return ""
	}
	return parent
}

// summarized reports whether r is a compaction whose summary is a non-empty string.
//
// Example: {"type":"compaction","summary":"s"} is summarized; "summary":{} is not.
func (r entryRecord) summarized() bool {
	var summary string
	return r.Type == entryCompaction && json.Unmarshal(r.Summary, &summary) == nil && summary != ""
}

// entryMeta is what compaction needs to know about one transcript line, without its payload.
//
// Example: entryMeta{Offset: 0, Length: 120, Type: "title"}.
type entryMeta struct {
	Offset     int64
	Length     int64
	Type       EntryType
	CustomType string
	ID         EntryID
	// ParentID is the raw top-level parentId value; nil when the key is absent.
	ParentID json.RawMessage
	// Header is true for the session header.
	Header bool
	// Summarized is true for a compaction whose summary is a non-empty string.
	Summarized bool
	// Kept are the ids a compaction names as kept (firstKeptEntryId, providerReplayThroughEntryId), when set.
	Kept []EntryID
}

// stateKey groups pre-tail state entries; only the newest entry per key is carried over.
//
// Example: stateKey{Type: "custom", CustomType: "mode-state"}.
type stateKey struct {
	Type       EntryType
	CustomType string
}

// CompactionPlan selects which lines of a transcript form its tail-keep candidate.
//
// Example: plan, err := PlanCompaction(f); err = plan.Write(f, out).
type CompactionPlan struct {
	// Prefix are the title-slot and header lines, kept byte-identical.
	Prefix []entryMeta
	// State are the newest pre-tail state entries per stateKey, in original order; their parentId is relinked.
	State []entryMeta
	// Tail is the retained-start entry; every line from it to EOF is kept, only its parentId is relinked.
	Tail entryMeta
	// Size is the total size of the transcript the plan was made from.
	Size int64
	// keptIDs are the ids of State and of every entry from Tail on, in file order.
	keptIDs []EntryID
	// tailParents are the raw parentIds of every entry after Tail.
	tailParents []json.RawMessage
}

// PlanCompaction scans transcript r (one JSON record per line) and plans its tail-keep candidate: the boundary is
// the newest compaction with a non-empty string summary; the retained start is the earliest entry named as kept by
// the boundary or any later compaction; the candidate keeps the title slot and header, the newest pre-start state
// entry per (type, customType) and every line from the retained start on. It returns a NotCompactableError when no
// boundary or retained start exists.
//
// Example: plan, err := PlanCompaction(f).
func PlanCompaction(r io.Reader) (CompactionPlan, error) {
	entries, err := scanEntries(r)
	if err != nil {
		return CompactionPlan{}, err
	}
	header := -1
	for i := 0; i < len(entries) && i < headerRecordLimit; i++ {
		if entries[i].Header {
			header = i
			break
		}
	}
	if header < 0 {
		return CompactionPlan{}, NotCompactableError{Problem: noHeaderProblem}
	}
	boundary := -1
	for i := len(entries) - 1; i > header; i-- {
		if entries[i].Summarized {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return CompactionPlan{}, NotCompactableError{Problem: noSummaryProblem}
	}
	start, err := retainedStart(entries, boundary)
	if err != nil {
		return CompactionPlan{}, err
	}
	if start <= header {
		return CompactionPlan{}, NotCompactableError{Problem: startBeforeHeaderProblem}
	}

	last := entries[len(entries)-1]
	plan := CompactionPlan{
		Prefix: entries[:header+1],
		Tail:   entries[start],
		Size:   last.Offset + last.Length,
	}
	newest := map[stateKey]int{}
	for i := header + 1; i < start; i++ {
		if e := entries[i]; carriesState(e.Type) && e.ID != "" {
			newest[stateKey{Type: e.Type, CustomType: e.CustomType}] = i
		}
	}
	for i := header + 1; i < start; i++ {
		if j, ok := newest[stateKey{Type: entries[i].Type, CustomType: entries[i].CustomType}]; ok && j == i {
			plan.State = append(plan.State, entries[i])
			plan.keptIDs = append(plan.keptIDs, entries[i].ID)
		}
	}
	for _, e := range entries[start:] {
		if e.ID != "" {
			plan.keptIDs = append(plan.keptIDs, e.ID)
		}
	}
	for _, e := range entries[start+1:] {
		plan.tailParents = append(plan.tailParents, e.ParentID)
	}
	return plan, nil
}

// retainedStart returns the earliest index named as kept by the compaction at boundary or any later compaction; a
// named id missing from the transcript, or no named id at all, is a NotCompactableError.
//
// Example: start, err := retainedStart(entries, boundary).
func retainedStart(
	entries []entryMeta,
	boundary int,
) (int, error) {
	index := make(map[EntryID]int, len(entries))
	for i, e := range entries {
		if e.ID != "" {
			index[e.ID] = i
		}
	}
	start := len(entries)
	var named []EntryID
	for _, e := range entries[boundary:] {
		named = append(named, e.Kept...)
	}
	for _, id := range named {
		j, ok := index[id]
		if !ok {
			return 0, NotCompactableError{Problem: missingEntryProblem, ID: id}
		}
		start = min(start, j)
	}
	if start == len(entries) {
		return 0, NotCompactableError{Problem: noKeptEntryProblem}
	}
	return start, nil
}

// scanEntries reads every line of r and returns its metadata; a line that is not a JSON object is a
// NotCompactableError.
//
// Example: entries, err := scanEntries(f).
func scanEntries(r io.Reader) ([]entryMeta, error) {
	br := bufio.NewReaderSize(r, lineReadBuffer)
	var entries []entryMeta
	var offset int64
	for {
		line, err := br.ReadBytes('\n')
		switch {
		case err == nil:
		case errors.Is(err, io.EOF) && len(line) == 0:
			return entries, nil
		case errors.Is(err, io.EOF):
		default:
			return nil, err
		}
		var rec entryRecord
		if uerr := json.Unmarshal(line, &rec); uerr != nil {
			return nil, NotCompactableError{Problem: lineDecodeProblem, Offset: offset, Err: uerr}
		}
		meta := entryMeta{
			Offset:     offset,
			Length:     int64(len(line)),
			Type:       rec.Type,
			CustomType: rec.CustomType,
			ID:         rec.ID,
			ParentID:   rec.ParentID,
			Header:     rec.isSessionHeader(),
			Summarized: rec.summarized(),
		}
		meta.Kept = rec.keptIDs()
		entries = append(entries, meta)
		offset += int64(len(line))
		if err != nil {
			return entries, nil
		}
	}
}

// keptIDs returns the entry ids a compaction names as kept (firstKeptEntryId, providerReplayThroughEntryId), the set
// ones only; other entry types name none.
//
// Example: {"type":"compaction","firstKeptEntryId":"9f"} names [9f].
func (r entryRecord) keptIDs() []EntryID {
	if r.Type != entryCompaction {
		return nil
	}
	var ids []EntryID
	for _, id := range []EntryID{r.FirstKeptEntryID, r.ProviderReplayThroughEntryID} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// Validate checks the plan's chain: kept ids are unique and every parentId after the retained start is null or a
// kept id. Write enforces the size limit.
//
// Example: if err := plan.Validate(); err != nil { move without replacement }.
func (p CompactionPlan) Validate() error {
	kept := make(map[EntryID]struct{}, len(p.keptIDs))
	for _, id := range p.keptIDs {
		if _, dup := kept[id]; dup {
			return NotCompactableError{Problem: duplicateIDProblem, ID: id}
		}
		kept[id] = struct{}{}
	}
	for _, parent := range p.tailParents {
		if err := checkParent(parent, kept); err != nil {
			return err
		}
	}
	return nil
}

// checkParent accepts a raw parentId that is absent, null, or an id in kept.
//
// Example: checkParent(json.RawMessage(`"a1"`), kept) fails unless a1 is in kept.
func checkParent(
	raw json.RawMessage,
	kept map[EntryID]struct{},
) error {
	if len(raw) == 0 || bytes.Equal(raw, []byte(jsonNull)) {
		return nil
	}
	var id EntryID
	if err := json.Unmarshal(raw, &id); err != nil {
		return NotCompactableError{Problem: parentNotStringProblem, ParentID: raw, Err: err}
	}
	if _, ok := kept[id]; !ok {
		return NotCompactableError{Problem: parentNotKeptProblem, ID: id}
	}
	return nil
}

// Write writes the planned candidate from transcript src to w: prefix lines byte-identical, state lines and the
// retained start with only their top-level parentId relinked into one chain, then the rest byte-identical. It fails
// with a NotCompactableError, before copying the tail, when the candidate would reach compactLimit.
//
// Example: err := plan.Write(f, tmp).
func (p CompactionPlan) Write(
	src io.ReaderAt,
	w io.Writer,
) error {
	var written int64
	for _, e := range p.Prefix {
		n, err := io.Copy(w, io.NewSectionReader(src, e.Offset, e.Length))
		written += n
		if err != nil {
			return err
		}
	}
	parent := json.RawMessage(jsonNull)
	for _, e := range append(append([]entryMeta(nil), p.State...), p.Tail) {
		line := make([]byte, e.Length)
		if _, err := src.ReadAt(line, e.Offset); err != nil {
			return err
		}
		relinked, err := setParentID(line, parent)
		if err != nil {
			return err
		}
		n, err := w.Write(relinked)
		written += int64(n)
		if err != nil {
			return err
		}
		if parent, err = json.Marshal(e.ID); err != nil {
			return err
		}
	}
	tailRest := p.Tail.Offset + p.Tail.Length
	if size := written + p.Size - tailRest; size >= compactLimit {
		return NotCompactableError{Problem: candidateTooLargeProblem, Size: size}
	}
	_, err := io.Copy(w, io.NewSectionReader(src, tailRest, p.Size-tailRest))
	return err
}

// setParentID returns line with its top-level parentId value replaced by parent and every other byte unchanged; a
// line without a top-level parentId is a NotCompactableError.
//
// Example: setParentID([]byte(`{"id":"b","parentId":"a"}`), json.RawMessage("null")) is `{"id":"b","parentId":null}`.
func setParentID(
	line []byte,
	parent json.RawMessage,
) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, NotCompactableError{Problem: notObjectProblem}
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if key != parentIDKey {
			continue
		}
		end := dec.InputOffset()
		start := end - int64(len(value))
		out := make([]byte, 0, len(line)-len(value)+len(parent))
		out = append(out, line[:start]...)
		out = append(out, parent...)
		return append(out, line[end:]...), nil
	}
	return nil, NotCompactableError{Problem: noParentIDProblem}
}

// writeCandidate plans, validates and writes the tail-keep candidate of transcript src into dst.
//
// Example: err := writeCandidate(orig, tmp).
func writeCandidate(
	src *os.File,
	dst io.Writer,
) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	plan, err := PlanCompaction(src)
	if err != nil {
		return err
	}
	if err := plan.Validate(); err != nil {
		return err
	}
	return plan.Write(src, dst)
}
