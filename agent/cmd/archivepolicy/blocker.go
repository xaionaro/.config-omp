package archivepolicy

import "strconv"

// Blocker is what a placement's liveness check found in use: one closed set shared by the archiver, which writes
// it into a placement receipt, and the hosted launcher, which reads it. On the wire it is its text name; the zero
// Blocker is none, written as nothing (omitted or empty).
//
// Example: BlockerDescendant.
type Blocker uint8

const (
	// BlockerNone is nothing found in use: a clear check, or a conflict for another reason.
	//
	// Example: {"outcome":"conflict","reason":"not the stopped session"}.
	BlockerNone Blocker = iota
	// BlockerTarget is the journal's own session held: its lease confirmed held, or one of its paths open.
	//
	// Example: {"blocker":"target"}.
	BlockerTarget
	// BlockerDescendant is a session continuing the journal through parentSession held; the journal itself may be
	// open nowhere.
	//
	// Example: {"blocker":"descendant"}.
	BlockerDescendant
	// BlockerUnknown is a lease omp could not attribute: no holder is known, and none is ruled out.
	//
	// Example: {"blocker":"unknown"}.
	BlockerUnknown
)

// blockerNames are the blockers' wire names; BlockerNone is the empty name.
//
// Example: blockerNames[BlockerUnknown] is "unknown".
var blockerNames = [...]string{BlockerNone: "", BlockerTarget: "target", BlockerDescendant: "descendant",
	BlockerUnknown: "unknown"}

// String returns b's wire name; a value outside the set has none.
//
// Example: BlockerTarget.String() is "target".
func (b Blocker) String() string {
	if int(b) >= len(blockerNames) {
		return "Blocker(" + strconv.Itoa(int(b)) + ")"
	}
	return blockerNames[b]
}

// MarshalText writes b's wire name; a value outside the set is a BlockerValueError.
//
// Example: json.Marshal(BlockerTarget) is `"target"`.
func (b Blocker) MarshalText() ([]byte, error) {
	if int(b) >= len(blockerNames) {
		return nil, BlockerValueError{Value: b}
	}
	return []byte(blockerNames[b]), nil
}

// UnmarshalText reads a wire name: empty is BlockerNone, any other name outside the set is an UnknownBlockerError.
//
// Example: json.Unmarshal([]byte(`"descendant"`), &b) sets BlockerDescendant.
func (b *Blocker) UnmarshalText(text []byte) error {
	for blocker, name := range blockerNames {
		if name == string(text) {
			*b = Blocker(blocker)
			return nil
		}
	}
	return UnknownBlockerError{Text: string(text)}
}

// UnknownBlockerError is a wire blocker name outside the closed set.
//
// Example: UnknownBlockerError{Text: "held"}.
type UnknownBlockerError struct {
	Text string
}

// Error quotes the name.
//
// Example: `unknown liveness blocker "held"`.
func (e UnknownBlockerError) Error() string {
	return "unknown liveness blocker " + strconv.Quote(e.Text)
}

// BlockerValueError is a Blocker value outside the closed set, a programming error.
//
// Example: BlockerValueError{Value: 9}.
type BlockerValueError struct {
	Value Blocker
}

// Error names the value.
//
// Example: "liveness blocker value 9 is outside the set".
func (e BlockerValueError) Error() string {
	return "liveness blocker value " + strconv.Itoa(int(e.Value)) + " is outside the set"
}
