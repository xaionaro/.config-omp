package main

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSWRRow3ExtensionBindsTheStoppedGoalAndItsExactTurn(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH; the extension's component check needs it")
	}
	for _, scenario := range []string{"wrong-accounting", "wrong-parent", "orphan", "historical", "other-timestamp",
		"admitted", "startup-other-accounting", "no-native-pause", "wrong-successor", "native-active", "switch", "e2e-foreign",
		"later-turn", "goal-changed", "e2e-chain", "e2e-abort-leaf"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, node, "--experimental-strip-types", "--no-warnings",
				"testdata/c4.mjs", scenario).CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}
