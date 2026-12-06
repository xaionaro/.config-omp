package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	// compactLimit is the size a compacted replacement transcript must stay below.
	//
	// Example: a 12 MiB candidate is discarded and the original is moved without replacement.
	compactLimit = 10 << 20
)

// errNotCompactable marks a transcript whose structure admits no tail-keep candidate; the caller moves it without
// replacement.
//
// Example: errors.Is(err, errNotCompactable) for a transcript without a summarized compaction.
var errNotCompactable = errors.New("transcript is not compactable")

// droppedStateTypes are entry types never carried over from before the retained start: conversation content and
// records omp rebuilds or does not need to restore session state.
//
// Example: a pre-tail `message` entry is dropped; the newest pre-tail `model_change` is kept.
var droppedStateTypes = map[string]struct{}{
	"message":        {},
	"custom_message": {},
	"compaction":     {},
	"branch_summary": {},
	"model_usage":    {},
	"label":          {},
	"title":          {},
	"session":        {},
}

// entryMeta is what compaction needs to know about one transcript line, without its payload.
//
// Example: entryMeta{Offset: 0, Length: 120, Type: "title"}.
type entryMeta struct {
	Offset     int64
	Length     int64
	Type       string
	CustomType string
	ID         string
	// ParentID is the raw top-level parentId value; nil when the key is absent.
	ParentID json.RawMessage
	// Summarized is true for a compaction whose summary is a non-empty string.
	Summarized     bool
	FirstKept      string
	ProviderReplay string
}

// entryRecord is the subset of a transcript line's JSON that compaction reads.
//
// Example: {"type":"compaction","id":"a1","parentId":"a0","summary":"...","firstKeptEntryId":"9f"}.
type entryRecord struct {
	Type                         string          `json:"type"`
	CustomType                   string          `json:"customType"`
	ID                           string          `json:"id"`
	ParentID                     json.RawMessage `json:"parentId"`
	Summary                      json.RawMessage `json:"summary"`
	FirstKeptEntryID             string          `json:"firstKeptEntryId"`
	ProviderReplayThroughEntryID string          `json:"providerReplayThroughEntryId"`
}

// stateKey groups pre-tail state entries; only the newest entry per key is carried over.
//
// Example: stateKey{Type: "custom", CustomType: "mode-state"}.
type stateKey struct {
	Type       string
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
	// Tail is the retained-start entry R; every line from it to EOF is kept, only R's parentId is relinked.
	Tail entryMeta
	// Size is the total size of the transcript the plan was made from.
	Size int64
	// keptIDs are the ids of State and of every entry from Tail on, in file order.
	keptIDs []string
	// tailParents are the raw parentIds of every entry after Tail.
	tailParents []json.RawMessage
}

// PlanCompaction scans transcript r (one JSON record per line) and plans its tail-keep candidate:
// B = newest compaction with a non-empty string summary (C1); R = earliest entry named by firstKeptEntryId or
// providerReplayThroughEntryId of B or any later compaction (C2); the candidate keeps the title slot and header, the
// newest pre-R state entry per (type, customType) and every line from R on (C3). It returns errNotCompactable when no
// such B or R exists.
//
// Example: plan, err := PlanCompaction(f).
func PlanCompaction(r io.Reader) (CompactionPlan, error) {
	entries, err := scanEntries(r)
	if err != nil {
		return CompactionPlan{}, err
	}

	header := -1
	for i := 0; i < len(entries) && i < 2; i++ {
		if entries[i].Type == "session" {
			header = i
			break
		}
	}
	if header < 0 {
		return CompactionPlan{}, fmt.Errorf("%w: no session header in the first two records", errNotCompactable)
	}

	boundary := -1
	for i := len(entries) - 1; i > header; i-- {
		if entries[i].Type == "compaction" && entries[i].Summarized {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return CompactionPlan{}, fmt.Errorf("%w: no compaction with a summary", errNotCompactable)
	}

	index := make(map[string]int, len(entries))
	for i, e := range entries {
		if e.ID != "" {
			index[e.ID] = i
		}
	}
	start := len(entries)
	for i := boundary; i < len(entries); i++ {
		if entries[i].Type != "compaction" {
			continue
		}
		for _, id := range []string{entries[i].FirstKept, entries[i].ProviderReplay} {
			if id == "" {
				continue
			}
			j, ok := index[id]
			if !ok {
				return CompactionPlan{}, fmt.Errorf("%w: compaction %s names missing entry %s", errNotCompactable, entries[i].ID, id)
			}
			start = min(start, j)
		}
	}
	if start >= len(entries) || start <= header {
		return CompactionPlan{}, fmt.Errorf("%w: no retained start inside the transcript", errNotCompactable)
	}

	plan := CompactionPlan{
		Prefix: entries[:header+1],
		Tail:   entries[start],
	}
	last := entries[len(entries)-1]
	plan.Size = last.Offset + last.Length
	newest := map[stateKey]int{}
	for i := header + 1; i < start; i++ {
		e := entries[i]
		if _, drop := droppedStateTypes[e.Type]; drop || e.ID == "" {
			continue
		}
		newest[stateKey{Type: e.Type, CustomType: e.CustomType}] = i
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

// scanEntries reads every line of r and returns its metadata; a line that is not a JSON object is an error.
//
// Example: entries, err := scanEntries(f).
func scanEntries(r io.Reader) ([]entryMeta, error) {
	br := bufio.NewReaderSize(r, 1<<20)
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
			return nil, fmt.Errorf("%w: line at offset %d: %v", errNotCompactable, offset, uerr)
		}
		var summary string
		summarized := rec.Type == "compaction" && json.Unmarshal(rec.Summary, &summary) == nil && summary != ""
		entries = append(entries, entryMeta{
			Offset:         offset,
			Length:         int64(len(line)),
			Type:           rec.Type,
			CustomType:     rec.CustomType,
			ID:             rec.ID,
			ParentID:       rec.ParentID,
			Summarized:     summarized,
			FirstKept:      rec.FirstKeptEntryID,
			ProviderReplay: rec.ProviderReplayThroughEntryID,
		})
		offset += int64(len(line))
		if err != nil {
			return entries, nil
		}
	}
}

// Validate checks the plan's chain (C4): kept ids are unique and every parentId after the retained start is null
// or a kept id. Write enforces the size limit.
//
// Example: if err := plan.Validate(); err != nil { move without replacement }.
func (p CompactionPlan) Validate() error {
	kept := make(map[string]struct{}, len(p.keptIDs))
	for _, id := range p.keptIDs {
		if _, dup := kept[id]; dup {
			return fmt.Errorf("%w: duplicate id %s", errNotCompactable, id)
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
	kept map[string]struct{},
) error {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return fmt.Errorf("%w: parentId %s is not a string: %v", errNotCompactable, raw, err)
	}
	if _, ok := kept[id]; !ok {
		return fmt.Errorf("%w: parentId %s is not kept", errNotCompactable, id)
	}
	return nil
}

// Write writes the planned candidate from transcript src to w: prefix lines byte-identical, state lines and the
// retained start with only their top-level parentId relinked into one chain, then the rest byte-identical. It fails
// with errNotCompactable, before copying the tail, when the candidate would reach compactLimit.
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
	parent := json.RawMessage("null")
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
		id, err := json.Marshal(e.ID)
		if err != nil {
			return err
		}
		parent = id
	}
	tailRest := p.Tail.Offset + p.Tail.Length
	if size := written + p.Size - tailRest; size >= compactLimit {
		return fmt.Errorf("%w: candidate would be %d bytes, limit %d", errNotCompactable, size, compactLimit)
	}
	_, err := io.Copy(w, io.NewSectionReader(src, tailRest, p.Size-tailRest))
	return err
}

// setParentID returns line with its top-level parentId value replaced by parent and every other byte unchanged; a
// line without a top-level parentId is an error.
//
// Example: setParentID([]byte(`{"id":"b","parentId":"a"}`), json.RawMessage("null")) is `{"id":"b","parentId":null}`.
func setParentID(
	line []byte,
	parent json.RawMessage,
) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("%w: entry is not a JSON object", errNotCompactable)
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
		if key != "parentId" {
			continue
		}
		end := dec.InputOffset()
		start := end - int64(len(value))
		out := make([]byte, 0, len(line)-len(value)+len(parent))
		out = append(out, line[:start]...)
		out = append(out, parent...)
		return append(out, line[end:]...), nil
	}
	return nil, fmt.Errorf("%w: entry has no parentId", errNotCompactable)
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
