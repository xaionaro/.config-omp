package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"

	"github.com/buger/jsonparser"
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
	// entryCustom is an extension or runtime record keyed by customType.
	//
	// Example: {"type":"custom","customType":"session_activation"}.
	entryCustom EntryType = "custom"
)

const (
	// sessionActivationType is the customType omp appends each time a process starts on a session; --restore reads
	// the interval between the newest two.
	//
	// Example: {"type":"custom","customType":"session_activation","timestamp":"..."}.
	sessionActivationType = "session_activation"
	// subagentReactivationType is the customType omp appends for each subagent a restore revived, data naming it.
	//
	// Example: {"type":"custom","customType":"subagent_reactivation","data":"Worker"}.
	subagentReactivationType = "subagent_reactivation"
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
	Message                      messageView     `json:"message"`
}

const (
	// messageRolePythonExecution is the role of omp's python execution record.
	//
	// Example: {"role":"pythonExecution"}.
	messageRolePythonExecution = "pythonExecution"
	// messageRoleToolResult is the role of a tool result.
	//
	// Example: {"role":"toolResult","toolName":"eval"}.
	messageRoleToolResult = "toolResult"
	// messageRoleAssistant is the role of a model reply.
	//
	// Example: {"role":"assistant","content":[...]}.
	messageRoleAssistant = "assistant"
	// evalToolName is omp's eval tool.
	//
	// Example: {"type":"toolCall","name":"eval"}.
	evalToolName = "eval"
	// contentToolCall is the content block type of a tool call.
	//
	// Example: {"type":"toolCall","name":"eval"}.
	contentToolCall = "toolCall"
)

// messageView is what a message entry's message shows about eval, decoded in place from the record's bytes: its
// role and tool name, and for an assistant message whether its content calls eval. No payload (tool output,
// assistant text, arguments) is copied.
//
// Example: {"role":"toolResult","toolName":"eval"} gives Role "toolResult", ToolName "eval".
type messageView struct {
	Role      string
	ToolName  string
	CallsEval bool
}

// messageHead is the role and tool name of a message; the decoder skips every other field without copying it.
//
// Example: {"role":"toolResult","toolName":"eval"}.
type messageHead struct {
	Role     string `json:"role"`
	ToolName string `json:"toolName"`
}

// assistantContent is an assistant message's content, read only for eval tool calls.
//
// Example: {"content":[{"type":"toolCall","name":"eval"}]}.
type assistantContent struct {
	Content evalCalls `json:"content"`
}

// evalCalls reports whether a content array has an eval tool call; any other content shape has none.
//
// Example: [{"type":"toolCall","name":"eval"}] is true.
type evalCalls bool

// UnmarshalJSON reads data, a content value the decoder already validated, keeping only each block's type and
// name; a value of another shape is no eval call.
//
// Example: json.Unmarshal(line, &rec) decodes rec.Message's content through it.
func (c *evalCalls) UnmarshalJSON(data []byte) error {
	*c = false
	if len(data) == 0 || data[0] != '[' {
		return nil
	}
	// Each element is projected in place, over borrowed spans of the decoder's own bytes, through one reusable
	// projection. Traversal always completes: a wrongly shaped element fails the whole array, as decoding into blocks
	// would, so it is no witness even after a matching one.
	var p blockProjection
	found := false
	var failed error
	_, err := jsonparser.ArrayEach(data, func(value []byte, kind jsonparser.ValueType, _ int, err error) {
		if failed != nil {
			return
		}
		if err != nil {
			failed = err
			return
		}
		switch kind {
		case jsonparser.Null:
			// null decodes into a block as nothing: neutral.
		case jsonparser.Object:
			if failed = p.project(value); failed == nil && p.typeOK && p.nameOK {
				found = true
			}
		default:
			failed = BlockShapeError{Kind: kind.String()}
		}
	})
	*c = evalCalls(err == nil && failed == nil && found)
	return nil
}

// blockProjection is one content block reduced to whether its type and name are the eval tool call's; one value is
// reset and reused for every block.
//
// Example: var p blockProjection; err := p.project([]byte(`{"type":"toolCall","name":"eval"}`)).
type blockProjection struct {
	typeOK bool
	nameOK bool
	// scratch holds an escaped field's unescaped bytes; it is reused.
	scratch [64]byte
}

// project reads block, an object, with encoding/json's field rules for a struct with string fields type and name:
// keys match case-insensitively, the last duplicate wins, null leaves a field as it was, and any other value
// type fails the block. The borrowed walk covers the common block; wherever the parser refuses one (an escaped key,
// a lone-surrogate escape it cannot unescape, a wrongly typed field), the standard decoder decides it, so the
// parser's narrower escape rules never veto or excuse what encoding/json would decode.
//
// Example: err := p.project(block).
func (p *blockProjection) project(block []byte) error {
	p.typeOK, p.nameOK = false, false
	err := jsonparser.ObjectEach(block,
		// projectField reads one field into the projection; an error hands the whole block to the standard decoder.
		//
		// Example: the "name" field "eval" sets nameOK.
		func(key []byte, value []byte, kind jsonparser.ValueType, _ int) error {
			if bytes.IndexByte(key, '\\') >= 0 {
				return EscapedKeyError{}
			}
			var field *bool
			var want string
			switch {
			case bytes.EqualFold(key, []byte("type")):
				field, want = &p.typeOK, contentToolCall
			case bytes.EqualFold(key, []byte("name")):
				field, want = &p.nameOK, evalToolName
			default:
				return nil
			}
			switch kind {
			case jsonparser.Null:
				return nil
			case jsonparser.String:
				text, err := jsonparser.Unescape(value, p.scratch[:])
				if err != nil {
					return err
				}
				*field = string(text) == want
				return nil
			default:
				return BlockShapeError{Kind: kind.String()}
			}
		})
	if err != nil {
		return p.projectStd(block)
	}
	return nil
}

// EscapedKeyError stops a borrowed object walk at an escaped key, which only the standard decoder matches exactly.
//
// Example: return EscapedKeyError{}.
type EscapedKeyError struct{}

// Error says what stopped the walk.
//
// Example: "an escaped object key".
func (EscapedKeyError) Error() string {
	return "an escaped object key"
}

// projectStd decodes block with encoding/json itself, for the keys the borrowed path does not read.
//
// Example: err := p.projectStd(block).
func (p *blockProjection) projectStd(block []byte) error {
	var b struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(block, &b); err != nil {
		return err
	}
	p.typeOK, p.nameOK = b.Type == contentToolCall, b.Name == evalToolName
	return nil
}

// BlockShapeError is a content element or block field of a type a block cannot decode from.
//
// Example: BlockShapeError{Kind: "number"}.
type BlockShapeError struct {
	Kind string
}

// Error names the JSON type.
//
// Example: "a content block cannot be a number".
func (e BlockShapeError) Error() string {
	return "a content block cannot be a " + e.Kind
}

// UnmarshalJSON reads data, a message value the decoder already validated, in place: role and tool name first,
// and the content's tool calls only for an assistant message. A value of another JSON shape shows no eval.
//
// Example: json.Unmarshal(line, &rec) decodes rec.Message through it.
func (v *messageView) UnmarshalJSON(data []byte) error {
	*v = messageView{}
	var head messageHead
	if len(data) == 0 || data[0] != '{' || json.Unmarshal(data, &head) != nil {
		return nil
	}
	v.Role, v.ToolName = head.Role, head.ToolName
	if head.Role != messageRoleAssistant {
		return nil
	}
	var content assistantContent
	if json.Unmarshal(data, &content) == nil {
		v.CallsEval = bool(content.Content)
	}
	return nil
}

// showsEval reports whether r is a message entry in an eval exchange by omp's own rule (agent-session's history
// check): a python execution, an eval tool result, or an assistant message calling eval. On resume omp adds its
// eval-state-context reminder when any message on the session's branch shows eval, compacted part included. A
// message or content of another JSON shape (omp's user text, a test fixture's string) shows none.
//
// Example: {"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"eval"}]}}.
func (r entryRecord) showsEval() bool {
	if r.Type != entryMessage {
		return false
	}
	switch r.Message.Role {
	case messageRolePythonExecution:
		return true
	case messageRoleToolResult:
		return r.Message.ToolName == evalToolName
	case messageRoleAssistant:
		return r.Message.CallsEval
	default:
		return false
	}
}

// isSessionHeader reports whether r is a transcript's session header, by headerRecord's rule.
//
// Example: {"type":"session","id":"01a2..."} is a header.
func (r entryRecord) isSessionHeader() bool {
	return headerRecord{Type: r.Type, ID: SessionID(r.ID)}.isSessionHeader()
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
	// ShowsEval is true for a message entry in an eval exchange (entryRecord.showsEval).
	ShowsEval bool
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
// Example: plan, err := PlanCompaction(f); err = plan.Write(f, out, compactLimit).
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
	window := activationWindowStart(entries)
	evalWitness := evalWitnessIndex(entries, header, start)
	newest := map[stateKey]int{}
	for i := header + 1; i < start; i++ {
		if e := entries[i]; carriesState(e.Type) && e.ID != "" && !e.isActivationRecord() {
			newest[stateKey{Type: e.Type, CustomType: e.CustomType}] = i
		}
	}
	for i := header + 1; i < start; i++ {
		e := entries[i]
		j, newestOfKind := newest[stateKey{Type: e.Type, CustomType: e.CustomType}]
		keep := newestOfKind && j == i || i == evalWitness
		if e.isActivationRecord() {
			keep = i >= window && e.ID != ""
		}
		if keep {
			plan.State = append(plan.State, e)
			plan.keptIDs = append(plan.keptIDs, e.ID)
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

// evalWitnessIndex returns the newest pre-start message showing eval (entryMeta.ShowsEval) when no entry from
// start on shows it, or -1. omp's resume adds its eval-state reminder when the session's branch shows eval anywhere,
// so a candidate that dropped every such message would resume with one context message fewer; keeping one witness
// before the retained start keeps the branch's answer without putting the message in context.
//
// Example: i := evalWitnessIndex(entries, header, start).
func evalWitnessIndex(
	entries []entryMeta,
	header int,
	start int,
) int {
	for _, e := range entries[start:] {
		if e.ShowsEval {
			return -1
		}
	}
	for i := start - 1; i > header; i-- {
		if entries[i].ShowsEval && entries[i].ID != "" {
			return i
		}
	}
	return -1
}

// isActivationRecord reports whether e is one of the records omp's --restore reads to decide which subagents to
// revive: a session_activation (one per process start) or a subagent_reactivation (one per revived subagent).
//
// Example: {"type":"custom","customType":"session_activation"} is one.
func (e entryMeta) isActivationRecord() bool {
	return e.Type == entryCustom && (e.CustomType == sessionActivationType || e.CustomType == subagentReactivationType)
}

// activationWindowStart returns the index of the second-newest session_activation, or 0 when there are fewer than
// two. omp's restore reads the interval between the newest two activations and every subagent_reactivation in it;
// once the successor appends its own activation, the next restore reads the interval that now starts at the newest
// one, so every activation record from the second-newest activation on is kept, wherever compaction cuts.
//
// Example: activations at 3, 9 and 20 give 9.
func activationWindowStart(entries []entryMeta) int {
	var newest, second int
	for i, e := range entries {
		if e.Type == entryCustom && e.CustomType == sessionActivationType {
			second, newest = newest, i
		}
	}
	return second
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
			ShowsEval:  rec.showsEval(),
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
// with a NotCompactableError, before copying the tail, when the candidate would reach limit bytes.
//
// Example: err := plan.Write(f, tmp, compactLimit).
func (p CompactionPlan) Write(
	src io.ReaderAt,
	w io.Writer,
	limit int64,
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
	if size := written + p.Size - tailRest; size >= limit {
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

// writeCandidate plans, validates and writes the tail-keep candidate of transcript src into dst, refusing one that
// would reach limit bytes.
//
// Example: err := writeCandidate(orig, tmp, compactLimit).
func writeCandidate(
	src *os.File,
	dst io.Writer,
	limit int64,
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
	return plan.Write(src, dst, limit)
}
