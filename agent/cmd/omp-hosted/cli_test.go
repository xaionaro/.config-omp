package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stockFixture parses the captured `omp --help` of the installed stock build.
func stockFixture(t *testing.T) StockCLI {
	t.Helper()
	help, err := os.ReadFile("testdata/omp-help.txt")
	require.NoError(t, err)
	cli, err := ParseStockHelp(string(help))
	require.NoError(t, err)
	return cli
}

func TestParseStockHelp(t *testing.T) {
	t.Parallel()
	cli := stockFixture(t)

	assert.True(t, cli.Flags["--model"].TakesValue)
	assert.True(t, cli.Flags["-r"].TakesValue, "a short alias shares its long flag's spec")
	assert.False(t, cli.Flags["-p"].TakesValue)
	assert.False(t, cli.Flags["--continue"].TakesValue)
	assert.Contains(t, cli.Commands, "update")
	assert.Contains(t, cli.Commands, "zsh")
	assert.NotContains(t, cli.Commands, "omp", "usage and example lines are no commands")

	_, err := ParseStockHelp("omp v1\n")
	require.ErrorAs(t, err, &HelpFormatError{}, "a help text without FLAGS cannot drive classification")
}

func TestClassifyLaunch(t *testing.T) {
	t.Parallel()
	cli := stockFixture(t)
	hosted := "/a/hosted-sessions/p"
	cases := map[string]struct {
		args     []string
		terminal bool
		want     LaunchKind
	}{
		"bare interactive":               {nil, true, LaunchHosted},
		"initial prompt and model":       {[]string{"--model", "opus", "fix it"}, true, LaunchHosted},
		"prompt naming a command word":   {[]string{"--model", "update", "hi"}, true, LaunchHosted},
		"continue in the hosted store":   {[]string{"-c"}, true, LaunchHosted},
		"restore of a hosted journal":    {[]string{"--restore", hosted + "/x.jsonl"}, true, LaunchHosted},
		"not a terminal":                 {nil, false, LaunchPassthrough},
		"print mode":                     {[]string{"-p", "hi"}, true, LaunchPassthrough},
		"rpc mode":                       {[]string{"--mode=rpc"}, true, LaunchPassthrough},
		"subcommand":                     {[]string{"update"}, true, LaunchPassthrough},
		"help":                           {[]string{"--help"}, true, LaunchPassthrough},
		"explicit external store":        {[]string{"--session-dir", "/elsewhere"}, true, LaunchPassthrough},
		"ephemeral":                      {[]string{"--no-session"}, true, LaunchPassthrough},
		"extensions disabled":            {[]string{"--no-tools"}, true, LaunchPassthrough},
		"resume of a journal elsewhere":  {[]string{"--resume", "/s/p/x.jsonl"}, true, LaunchPassthrough},
		"restore of a journal elsewhere": {[]string{"--restore=/s/p/x.jsonl"}, true, LaunchPassthrough},
		"export":                         {[]string{"--export", "/s/p/x.jsonl"}, true, LaunchPassthrough},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, cli.Classify(tc.args, tc.terminal, hosted))
		})
	}
}

func TestSuccessorArgs(t *testing.T) {
	t.Parallel()
	cli := stockFixture(t)
	args := []string{
		"--model", "opus", "--goal", "ship it", "-c", "--thinking=high", "--resume", "abc", "--session-id", "u",
		"@notes.md", "first prompt", "--auto-approve", "-e", "/x/ext.ts", "--plan-yolo",
	}

	got := cli.SuccessorArgs(args)

	assert.Equal(t, []string{"--model", "opus", "--thinking=high", "--auto-approve", "-e", "/x/ext.ts"}, got,
		"runtime options stay; prompts, session selection and one-shot launch flags do not")
}
