package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// journal is a synthetic v3 transcript: state entries, old messages, two compactions (the newer one naming its
// retained start through providerReplayThroughEntryId) and a tail.
var journal = []string{
	`{"type":"title","v":1,"title":"t","updatedAt":"2026-12-06T12:00:00Z","pad":"   "}`,
	`{"type":"session","version":3,"id":"S","cwd":"/x"}`,
	`{"type":"model_change","id":"a","parentId":null,"model":"m1"}`,
	`{"type":"thinking_level_change","id":"b","parentId":"a","thinkingLevel":"low"}`,
	`{"type":"custom","customType":"mode","id":"c","parentId":"b","data":{"m":1}}`,
	`{"type":"message","id":"d","parentId":"c","message":{"role":"user","content":"old"}}`,
	`{"type":"model_change","id":"e","parentId":"d","model":"m2"}`,
	`{"type":"compaction","id":"f","parentId":"e","summary":"s1","firstKeptEntryId":"d"}`,
	`{"type":"message","id":"g","parentId":"f","message":{"role":"user","content":"kept"}}`,
	`{"type":"model_usage","id":"h","parentId":"g","usage":1}`,
	`{"type":"compaction","id":"i","parentId":"h","summary":"s2","firstKeptEntryId":"k","providerReplayThroughEntryId":"g"}`,
	`{"type":"message","id":"k","parentId":"i","message":{"role":"assistant","content":"tail"}}`,
}

// compactBytes plans, validates and writes the candidate of transcript lines.
func compactBytes(t *testing.T, lines []string) ([]byte, error) {
	t.Helper()
	src := []byte(strings.Join(lines, "\n") + "\n")
	plan, err := PlanCompaction(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = plan.Write(bytes.NewReader(src), &out)
	return out.Bytes(), err
}

func TestCompactionKeepsStateAndTail(t *testing.T) {
	t.Parallel()
	got, err := compactBytes(t, journal)
	require.NoError(t, err)

	want := strings.Join([]string{
		journal[0],
		journal[1],
		`{"type":"thinking_level_change","id":"b","parentId":null,"thinkingLevel":"low"}`,
		`{"type":"custom","customType":"mode","id":"c","parentId":"b","data":{"m":1}}`,
		`{"type":"model_change","id":"e","parentId":"c","model":"m2"}`,
		`{"type":"message","id":"g","parentId":"e","message":{"role":"user","content":"kept"}}`,
		journal[9],
		journal[10],
		journal[11],
	}, "\n") + "\n"
	assert.Equal(t, want, string(got))
	assert.NotContains(t, string(got), `"old"`, "pre-tail messages are dropped")
	assert.NotContains(t, string(got), `"m1"`, "older state of a kind is dropped")
}

func TestCompactionRefusals(t *testing.T) {
	t.Parallel()
	withLine := func(i int, line string) []string {
		lines := append([]string(nil), journal...)
		lines[i] = line
		return lines
	}
	cases := map[string][]string{
		"no summarized compaction": withLine(7, `{"type":"compaction","id":"f","parentId":"e","summary":{"x":1},"firstKeptEntryId":"d"}`)[:10],
		"missing named id":         withLine(10, `{"type":"compaction","id":"i","parentId":"h","summary":"s2","firstKeptEntryId":"zz"}`),
		"dangling parent in tail":  withLine(11, `{"type":"message","id":"k","parentId":"d","message":{}}`),
		"candidate over limit": withLine(11, `{"type":"message","id":"k","parentId":"i","message":"`+
			strings.Repeat("x", compactLimit)+`"}`),
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := compactBytes(t, lines)
			require.ErrorAs(t, err, &NotCompactableError{})
		})
	}
	// The same journal without the defect compacts, so each refusal is caused by its defect.
	_, err := compactBytes(t, journal)
	require.NoError(t, err)
}
