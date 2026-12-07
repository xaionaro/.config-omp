package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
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
	err = plan.Write(bytes.NewReader(src), &out, compactLimit)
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

// activation is a session_activation record written at second sec.
func activation(id string, parent string, sec int) string {
	return fmt.Sprintf(`{"type":"custom","customType":"session_activation","id":%q,"parentId":%q,"timestamp":"2026-12-06T12:00:%02d.000Z"}`,
		id, parent, sec)
}

// reactivation is a subagent_reactivation record naming agent.
func reactivation(id string, parent string, agent string) string {
	return fmt.Sprintf(`{"type":"custom","customType":"subagent_reactivation","id":%q,"parentId":%q,"data":%q}`, id, parent, agent)
}

func TestCompactionKeepsActivationWindow(t *testing.T) {
	t.Parallel()
	lines := []string{
		journal[0],
		journal[1],
		activation("a1", "", 1),
		reactivation("r0", "a1", "Old"),
		activation("a2", "r0", 2),
		reactivation("r1", "a2", "Alpha"),
		reactivation("r2", "r1", "Beta"),
		activation("a3", "r2", 3),
		`{"type":"message","id":"g","parentId":"a3","message":{"role":"user","content":"kept"}}`,
		`{"type":"compaction","id":"i","parentId":"g","summary":"s2","firstKeptEntryId":"g"}`,
	}
	lines[2] = strings.Replace(lines[2], `"parentId":""`, `"parentId":null`, 1)

	got, err := compactBytes(t, lines)
	require.NoError(t, err)

	out := string(got)
	for _, id := range []string{`"id":"a2"`, `"id":"a3"`, `"data":"Alpha"`, `"data":"Beta"`} {
		assert.Contains(t, out, id, "the activation interval a restart reads survives")
	}
	assert.NotContains(t, out, `"id":"a1"`, "activations older than the interval are dropped")
	assert.NotContains(t, out, `"data":"Old"`, "reactivations before the interval are dropped")
}

// TestCompactionKeepsEvalWitness reproduces the wingout rejection: omp's resume adds an eval-state reminder when any
// message on the branch shows eval, so a candidate that dropped the only eval exchange resumed with one message fewer.
func TestCompactionKeepsEvalWitness(t *testing.T) {
	t.Parallel()
	evalCall := `{"type":"message","id":"e1","parentId":"d","message":{"role":"assistant","content":[{"type":"toolCall","name":"eval"}]}}`
	otherCall := `{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"toolCall","name":"read"}]}}`
	tailEval := `{"type":"message","id":"z","parentId":"k","message":{"role":"toolResult","toolName":"eval","content":[]}}`
	withEvalBefore := append(append(append([]string(nil), journal[:6]...), evalCall, otherCall), journal[6:]...)
	withEvalBefore[8] = strings.Replace(withEvalBefore[8], `"parentId":"d"`, `"parentId":"e2"`, 1)

	got, err := compactBytes(t, withEvalBefore)
	require.NoError(t, err)
	assert.Contains(t, string(got), `"id":"e1"`, "the only eval exchange survives as the branch's witness")
	assert.NotContains(t, string(got), `"id":"e2"`, "other pre-start messages are still dropped")

	got, err = compactBytes(t, append(append([]string(nil), withEvalBefore...), tailEval))
	require.NoError(t, err)
	assert.NotContains(t, string(got), `"id":"e1"`, "a tail that shows eval needs no witness")
}

// TestScanDoesNotCopyMessagePayloads scans one large tool-result line and one genuine eval call: the eval witness
// is still found, and the scan allocates about one copy of the line (the reader's), not the message and content
// copies that a raw-message decode makes.
func TestScanDoesNotCopyMessagePayloads(t *testing.T) {
	payload := strings.Repeat("x", 8<<20)
	big := `{"type":"message","id":"r","parentId":"q","message":{"role":"toolResult","toolName":"bash","content":[{"type":"text","text":"` +
		payload + `"}]}}` + "\n"
	call := `{"type":"message","id":"e","parentId":"r","message":{"role":"assistant","content":[{"type":"text","text":"` +
		payload + `"},{"type":"toolCall","name":"eval","arguments":{"code":"1"}}]}}` + "\n"

	entries, err := scanEntries(strings.NewReader(big + call))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.False(t, entries[0].ShowsEval, "a bash result is no eval witness")
	assert.True(t, entries[1].ShowsEval, "an assistant eval call stays a witness")

	// The same bytes in records without a message cost only the line reader: the baseline.
	plain := `{"type":"custom","id":"r","parentId":"q","data":"` + strings.Repeat("x", len(big)-48) + `"}` + "\n" +
		`{"type":"custom","id":"e","parentId":"r","data":"` + strings.Repeat("x", len(call)-48) + `"}` + "\n"
	baseline := scanAllocs(t, plain)
	messages := scanAllocs(t, big+call)
	assert.Less(t, messages, baseline+uint64(len(big)+len(call))/4, "message payloads are not copied")
}

// scanAllocs returns the bytes allocated by scanning journal.
func scanAllocs(
	t *testing.T,
	journal string,
) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := scanEntries(strings.NewReader(journal))
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	return after.TotalAlloc - before.TotalAlloc
}

func TestEvalCallsKeepsTheArrayShapeRules(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]bool{
		`[{"type":"text","text":"x"},{"type":"toolCall","name":"eval"}]`: true,
		`[{"type":"toolCall","name":"read"}]`:                            false,
		`[null,{"type":"toolCall","name":"eval"}]`:                       true,
		`[{"type":"toolCall","name":"eval"},7]`:                          false,
		`[{"type":"toolCall","name":"eval"},{"name":3}]`:                 false,
		`"text"`: false,
	} {
		var c evalCalls
		if err := json.Unmarshal([]byte(content), &c); err != nil {
			t.Fatal(err)
		}
		if bool(c) != want {
			t.Errorf("%s: got %v, want %v", content, c, want)
		}
	}
}
