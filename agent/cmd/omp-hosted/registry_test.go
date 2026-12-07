package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// pinnedRegistry is stock v19.4.8's cli-commands.ts registry: every name and alias besides launch.
const pinnedRegistry = "__complete acp agents anonymize auth auth-broker auth-gateway bash bench browser-relay " +
	"cleanse clip collab commit completions compress config debug dry-balance find gallery gc git grep grievances " +
	"if-bench images img install join login models mv play plugin plugins predict ps q read render say search " +
	"secrets session setup sh share shell size-bench skill skills ssh stats stream tiny-models token toks ttsr " +
	"update usage web-search wm-bench worktree wt zsh"

func TestEnrollFollowsThePinnedStockRegistry(t *testing.T) {
	t.Parallel()
	noEnv := func(string) string { return "" }
	for _, name := range strings.Fields(pinnedRegistry) {
		for _, args := range [][]string{{name}, {name, "x"}, {"--model", "m", name, "x"}} {
			_, report, ok := Enroll(args, true, noEnv)
			assert.False(t, ok, "%q runs stock's command", args)
			assert.Empty(t, report, "%q passes through silently", args)
		}
		_, _, ok := Enroll([]string{"fix", name}, true, noEnv)
		assert.True(t, ok, "%q after the prompt's first word is prompt text", name)
		_, _, ok = Enroll([]string{"--model", "m", "launch", name, "list"}, true, noEnv)
		assert.True(t, ok, "launch %s is a prompt-shaped hosted start", name)
	}
	for args, hosted := range map[string]bool{
		"launch":                    true,
		"launch fix it":             true,
		"fix launch":                true,
		"help":                      false,
		"list":                      false,
		"list all my files":         true,
		"upgrade the deps":          true,
		"uninstall foo@bar":         false,
		"marketplace":               false,
		"marketplace add x":         false,
		"marketplace of ideas":      true,
		"enable plugin@market":      false,
		"discover":                  false,
		"fix list":                  true,
		"-- update":                 false,
		"--model m list all things": true,
	} {
		_, _, ok := Enroll(strings.Fields(args), true, noEnv)
		assert.Equal(t, hosted, ok, "%q", args)
	}
}

func TestAnAlternateAgentRootIsNotHosted(t *testing.T) {
	t.Parallel()
	getenv := func(name string) string {
		if name == "PI_CODING_AGENT_DIR" {
			return "/elsewhere/agent"
		}
		return ""
	}

	_, report, ok := Enroll([]string{"fix it"}, true, getenv)

	assert.False(t, ok, "stock with another agent root never writes the default hosted store")
	assert.Contains(t, report, "PI_CODING_AGENT_DIR", "the unhosted run names why")
}
