package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// noEnv is an environment with nothing set.
func noEnv(string) string { return "" }

func TestEnroll(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		args     []string
		terminal bool
		hosted   bool
		reported bool
	}{
		"bare interactive":            {nil, true, true, false},
		"positional prompt":           {[]string{"fix it"}, true, true, false},
		"prompt and @file":            {[]string{"--model", "opus", "@notes.md", "fix it"}, true, true, false},
		"prompt naming a command":     {[]string{"--model", "opus", "fix", "update"}, true, true, false},
		"continue":                    {[]string{"-c"}, true, true, false},
		"goal":                        {[]string{"--goal", "ship it"}, true, true, false},
		"absolute resume":             {[]string{"--resume", "/h/p/x.jsonl"}, true, true, false},
		"inline restore":              {[]string{"--restore=/h/p/x.jsonl"}, true, true, false},
		"runtime booleans":            {[]string{"--no-lsp", "--hide-thinking"}, true, true, false},
		"not a terminal":              {nil, false, false, false},
		"subcommand":                  {[]string{"update"}, true, false, false},
		"subcommand after options":    {[]string{"--model", "opus", "config"}, true, false, false},
		"print mode":                  {[]string{"-p", "hi"}, true, false, false},
		"rpc mode":                    {[]string{"--mode=rpc"}, true, false, false},
		"help":                        {[]string{"--help"}, true, false, false},
		"end of options":              {[]string{"--", "-x"}, true, false, true},
		"unknown option":              {[]string{"--auto-approve"}, true, false, true},
		"explicit store":              {[]string{"--session-dir", "/elsewhere"}, true, false, true},
		"cwd":                         {[]string{"--cwd", "/x"}, true, false, true},
		"extensions disabled":         {[]string{"--no-extensions"}, true, false, true},
		"resume by id":                {[]string{"--resume", "abc"}, true, false, true},
		"resume without a value":      {[]string{"--resume"}, true, false, true},
		"value that looks like flag":  {[]string{"--model", "--no-lsp"}, true, false, true},
		"two session selectors":       {[]string{"-c", "--goal", "x"}, true, false, true},
		"boolean with an inline":      {[]string{"--no-lsp=1"}, true, false, true},
		"variable-arity resume alias": {[]string{"-r"}, true, false, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, report, ok := Enroll(tc.args, tc.terminal, noEnv)
			assert.Equal(t, tc.hosted, ok)
			assert.Equal(t, tc.reported, report != "", "report: %q", report)
		})
	}
	for _, name := range excludingEnv {
		_, report, ok := Enroll(nil, true, func(key string) string {
			if key == name {
				return "x"
			}
			return ""
		})
		assert.False(t, ok, "%s passes through", name)
		assert.NotEmpty(t, report)
	}
}

func TestEnrollmentKeepsOnlyRuntimeOptions(t *testing.T) {
	t.Parallel()
	e, _, ok := Enroll([]string{"--model", "opus", "--goal", "ship it", "--thinking=high", "@notes.md", "first prompt",
		"--no-lsp", "--config", "/c.yml"}, true, noEnv)

	assert.True(t, ok)
	assert.Equal(t, []string{"--model=opus", "--thinking=high", "--no-lsp", "--config=/c.yml"}, e.Runtime,
		"a successor repeats runtime options in --name=value form; prompts, @files and one-shots never")
	assert.Empty(t, e.SessionPath)
}
