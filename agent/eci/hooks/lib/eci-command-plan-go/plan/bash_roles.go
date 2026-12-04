package plan

import (
	"bytes"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

const (
	// bashRolesVersion distinguishes parser facts from any admission or callback envelope.
	//
	// Example: an old planner cannot decode this tagged array as a request object.
	bashRolesVersion = "eci-bash-roles/1"
	// maxBashRoleDepth bounds the recursive parsing of decoded shell operands.
	//
	// Example: a fifth successive nested -c invocation produces no proof.
	maxBashRoleDepth = 4
	// maxBashRolesReply bounds the complete serialized projection, including nested source.
	//
	// Example: a projection larger than 256 KiB produces no proof.
	maxBashRolesReply = 256 << 10
)

// bashRoleRange is a half-open UTF-8 byte interval in one shell source.
//
// Example: offsets in a decoded -c operand are relative to that operand, not to the launcher.
type bashRoleRange [2]int

// bashRoleChild anchors a decoded program at its owning word in the parent source.
//
// Example: adjacent quoted pieces of a bash -c argument own one child source.
type bashRoleChild struct {
	Anchor bashRoleRange `json:"anchor"`
	Scope  bashRoleScope `json:"scope"`
}

// bashRoleCall binds ordered argument words to the simple command containing them.
//
// Example: g++ a.cc inside a quoted substitution retains separate argv source spans.
type bashRoleCall struct {
	Span bashRoleRange   `json:"span"`
	Argv []bashRoleRange `json:"argv"`
}

// bashRoleScope lists literal passive patterns, simple calls and nested source.
//
// Example: a call in a command substitution is listed separately from the case pattern.
type bashRoleScope struct {
	Source   string          `json:"source"`
	Patterns []bashRoleRange `json:"patterns"`
	Calls    []bashRoleCall  `json:"calls"`
	Children []bashRoleChild `json:"children"`
}

// RunBashRoles parses a private request without classifying or evaluating commands.
// Only a complete projection may produce a positively tagged reply.
//
// Example: ["eci-bash-roles/1","case x in cc1) :;; esac"] reports a pattern and a call.
func RunBashRoles(
	input io.Reader,
	output io.Writer,
) int {
	raw, err := io.ReadAll(io.LimitReader(input, maxRequestBytes+1))
	if err != nil || len(raw) > maxRequestBytes || !utf8.Valid(raw) {
		return StatusInternal
	}
	var request []*string
	if err := json.Unmarshal(raw, &request); err != nil || len(request) != 2 || request[0] == nil || *request[0] != bashRolesVersion || request[1] == nil || strings.ContainsAny(*request[1], "\x00\r") {
		return StatusInternal
	}
	scope, ok := parseBashRoleScope(*request[1], 0)
	if !ok {
		return StatusInternal
	}
	reply := struct {
		Kind     string        `json:"kind"`
		Complete bool          `json:"complete"`
		Scope    bashRoleScope `json:"scope"`
	}{Kind: bashRolesVersion, Complete: true, Scope: scope}
	var encoded bytes.Buffer
	if err := json.NewEncoder(&encoded).Encode(reply); err != nil || encoded.Len() > maxBashRolesReply {
		return StatusInternal
	}
	if _, err := encoded.WriteTo(output); err != nil {
		return StatusInternal
	}
	return StatusAllow
}

// parseBashRoleScope retains parser roles without pruning unreachable or deferred calls.
//
// Example: a compiler in an uncalled function still appears as a simple call.
func parseBashRoleScope(
	source string,
	depth int,
) (bashRoleScope, bool) {
	scope := bashRoleScope{Source: source, Patterns: []bashRoleRange{}, Calls: []bashRoleCall{}, Children: []bashRoleChild{}}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(source), "")
	if err != nil {
		return scope, false
	}
	complete := true
	syntax.Walk(file,
		// Record patterns separately; descend into dynamic patterns and every command body.
		//
		// Example: a compiler inside $(...) is represented as a call, not inert text.
		func(node syntax.Node) bool {
			switch n := node.(type) {
			case *syntax.CaseItem:
				for _, word := range n.Patterns {
					if _, literal := literalSyntaxWord(source, word); literal {
						scope.Patterns = append(scope.Patterns, bashRoleSpan(word))
					}
				}
			case *syntax.CallExpr:
				if len(n.Args) == 0 {
					break
				}
				argv := make([]bashRoleRange, len(n.Args))
				for index, word := range n.Args {
					argv[index] = bashRoleSpan(word)
				}
				scope.Calls = append(scope.Calls, bashRoleCall{Span: bashRoleSpan(n), Argv: argv})
				complete = scope.collectBashRoleChildren(n.Args, depth) && complete
			}
			return complete
		})
	slices.SortFunc(scope.Patterns, compareBashRoleRanges)
	slices.SortFunc(scope.Calls,
		// Order calls in their local source, including calls inside arguments.
		//
		// Example: an enclosing printf precedes a call in its substitution.
		func(a, b bashRoleCall) int { return compareBashRoleRanges(a.Span, b.Span) })
	slices.SortFunc(scope.Children,
		// Order sibling child operands by their anchor in the enclosing source.
		//
		// Example: the first of two consecutive bash -c operands comes first.
		func(a, b bashRoleChild) int { return compareBashRoleRanges(a.Anchor, b.Anchor) })
	return scope, complete
}

// compareBashRoleRanges orders source ranges by their opening byte.
//
// Example: an enclosing call precedes its argument substitution.
func compareBashRoleRanges(
	a bashRoleRange,
	b bashRoleRange,
) int {
	return a[0] - b[0]
}

// bashRoleSpan obtains the parse node's span in the source passed to the parser.
//
// Example: the span of a pattern excludes its separator and case terminator.
func bashRoleSpan(node syntax.Node) bashRoleRange {
	return bashRoleRange{int(node.Pos().Offset()), int(node.End().Offset())}
}

// collectBashRoleChildren finds static shell operands, leaving wrapper/policy resolution to TS.
//
// Example: the caller can associate the operand of env bash -c '...' with the exact owning word.
func (scope *bashRoleScope) collectBashRoleChildren(
	words []*syntax.Word,
	depth int,
) bool {
	var argv []shellArgument
	for index, word := range words {
		name, literal := literalSyntaxWord(scope.Source, word)
		if !literal || !isShellName(path.Base(name)) {
			continue
		}
		if argv == nil {
			argv = make([]shellArgument, len(words))
			for i := index; i < len(words); i++ {
				value, static := literalSyntaxWord(scope.Source, words[i])
				argv[i] = shellArgument{Value: value, Literal: static, CardinalityUnknown: !static}
			}
		}
		payload := literalShellInvocation(argv[index:])
		if payload.commandIndex == 0 || payload.commandDynamic {
			continue
		}
		if depth == maxBashRoleDepth {
			return false
		}
		anchor := bashRoleSpan(words[index+payload.commandIndex])
		child, ok := parseBashRoleScope(payload.command, depth+1)
		if !ok {
			return false
		}
		scope.Children = append(scope.Children, bashRoleChild{Anchor: anchor, Scope: child})
		break
	}
	return true
}
