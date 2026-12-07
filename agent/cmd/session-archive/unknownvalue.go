package main

import "strconv"

// EnumKind names an enum of this tool whose switches can meet a value outside their constants.
//
// Example: replaceOutcomeEnum.String() is "replace outcome".
type EnumKind int

const (
	// subcommandEnum is subcommand.
	//
	// Example: UnknownValueError{Kind: subcommandEnum, Value: 9}.
	subcommandEnum EnumKind = iota
	// collisionPolicyEnum is CollisionPolicy.
	//
	// Example: UnknownValueError{Kind: collisionPolicyEnum, Value: 9}.
	collisionPolicyEnum
	// placeOpEnum is placeOp.
	//
	// Example: UnknownValueError{Kind: placeOpEnum, Value: 9}.
	placeOpEnum
	// fileRoleEnum is fileRole.
	//
	// Example: UnknownValueError{Kind: fileRoleEnum, Value: 9}.
	fileRoleEnum
	// replaceOutcomeEnum is replaceOutcome.
	//
	// Example: UnknownValueError{Kind: replaceOutcomeEnum, Value: 9}.
	replaceOutcomeEnum
	// placeOutcomeEnum is PlaceOutcome.
	//
	// Example: UnknownValueError{Kind: placeOutcomeEnum, Value: 9}.
	placeOutcomeEnum
	// refusalEnum is Refusal.
	//
	// Example: UnknownValueError{Kind: refusalEnum, Value: 9}.
	refusalEnum
	// blockerEnum is Blocker.
	//
	// Example: UnknownValueError{Kind: blockerEnum, Value: 9}.
	blockerEnum
)

// String names the enum as messages show it.
//
// Example: placeOpEnum.String() is "placement".
func (k EnumKind) String() string {
	switch k {
	case subcommandEnum:
		return "subcommand"
	case collisionPolicyEnum:
		return "collision policy"
	case placeOpEnum:
		return "placement"
	case fileRoleEnum:
		return "file role"
	case replaceOutcomeEnum:
		return "replace outcome"
	case placeOutcomeEnum:
		return "placement outcome"
	case refusalEnum:
		return "placement refusal"
	case blockerEnum:
		return "liveness blocker"
	default:
		return "EnumKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// UnknownValueError is a value outside its enum's constants, a programming error: Kind names the enum, Value is
// the value.
//
// Example: UnknownValueError{Kind: replaceOutcomeEnum, Value: 7}.
type UnknownValueError struct {
	Kind  EnumKind
	Value int
}

// Error names the enum and the value.
//
// Example: "unknown replace outcome 7".
func (e UnknownValueError) Error() string {
	return "unknown " + e.Kind.String() + " " + strconv.Itoa(e.Value)
}
