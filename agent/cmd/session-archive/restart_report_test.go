package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestartReportStartCommandRoundTripsThroughTheShell(t *testing.T) {
	t.Parallel()
	successor := "/home/u/My Project's dir/hosted-sessions/--p--/a b.jsonl"
	report := restartReport(RestartResult{Archive: "/b/x.jsonl", OldID: "X", OldVersion: "1:2:3:4",
		Successor: successor, NewID: "Y"}, "/s/p/x.jsonl")

	var start string
	for _, line := range strings.Split(report, "\n") {
		if s, ok := strings.CutPrefix(line, "start: "); ok {
			start = s
		}
	}
	require.NotEmpty(t, start)
	out, err := exec.Command("sh", "-c", `set -- `+start+`; printf '%s\n' "$#" "$4"`).Output()
	require.NoError(t, err)
	assert.Equal(t, "4\n"+successor+"\n", string(out), "the printed command passes the path as one argument")
}
