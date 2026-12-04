package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestPrivateBashRoles(t *testing.T) {
	t.Parallel()
	command := "printf 'λ'; /bin/bash -euo pipefail -c 'case x in c'c1'|cc1plus) :;; esac'"
	request, err := json.Marshal([]string{"eci-bash-roles/1", command})
	if err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if code := run([]string{"--bash-roles-v1"}, strings.NewReader(string(request)), &output, io.Discard); code != 0 {
		t.Fatalf("private request failed (%d): %s", code, &output)
	}
	var reply struct {
		Kind  string `json:"kind"`
		Scope struct {
			Source   string `json:"source"`
			Children []struct {
				Anchor [2]int `json:"anchor"`
				Scope  struct {
					Source   string   `json:"source"`
					Patterns [][2]int `json:"patterns"`
				} `json:"scope"`
			} `json:"children"`
		} `json:"scope"`
	}
	if err := json.Unmarshal([]byte(output.String()), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Kind != "eci-bash-roles/1" || reply.Scope.Source != command || len(reply.Scope.Children) != 1 {
		t.Fatalf("unexpected private result: %s", &output)
	}
	child := reply.Scope.Children[0]
	if anchor := child.Anchor; command[anchor[0]:anchor[1]] != "'case x in c'c1'|cc1plus) :;; esac'" {
		t.Fatalf("wrong Bash operand anchor: %v", anchor)
	}
	if child.Scope.Source != "case x in cc1|cc1plus) :;; esac" || len(child.Scope.Patterns) != 2 {
		t.Fatalf("wrong decoded scope: %+v", child.Scope)
	}
	for n, want := range []string{"cc1", "cc1plus"} {
		span := child.Scope.Patterns[n]
		if got := child.Scope.Source[span[0]:span[1]]; got != want {
			t.Errorf("pattern %d = %q, want %q", n, got, want)
		}
	}
	for _, req := range []string{string(request) + `[]`, `["eci-bash-roles/1","case x in cc1) :;;"]`, `{"command":"echo ok"}`, `["other","echo ok"]`} {
		output.Reset()
		if code := run([]string{"--bash-roles-v1"}, strings.NewReader(req), &output, io.Discard); code == 0 || output.Len() != 0 {
			t.Errorf("invalid request returned role facts: %s (status %d): %s", req, code, &output)
		}
	}
	for _, args := range [][]string{nil, {"--hook"}} {
		output.Reset()
		if code := run(args, strings.NewReader(string(request)), &output, io.Discard); code == 0 || strings.Contains(output.String(), "eci-bash-roles/1") {
			t.Errorf("ordinary entry accepted private request (%d): %s", code, &output)
		}
	}
}
