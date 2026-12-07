package stockbuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// script writes an executable shell script at path that prints text.
func script(
	t *testing.T,
	path string,
	text string,
) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte("#!/bin/sh\necho "+text+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestCommandRunsOnlyTheBoundBuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "omp")
	script(t, path, "old")
	b, err := Bind(path)
	if err != nil {
		t.Fatal(err)
	}

	cmd, release, err := b.Command(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	script(t, path, "new") // an update lands after the check, before the exec
	out, err := cmd.Output()
	if rerr := release(); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil || string(out) != "old\n" {
		t.Fatalf("the checked build must run, got %q, %v", out, err)
	}
	if cmd.Args[0] != path {
		t.Fatalf("argv[0] stays the stock path, got %q", cmd.Args[0])
	}

	if err := b.Check(); !errors.As(err, &ChangedError{}) {
		t.Fatalf("a replaced executable is a ChangedError, got %v", err)
	}
	if _, _, err := b.Command(context.Background()); !errors.As(err, &ChangedError{}) {
		t.Fatalf("no command runs a replaced executable, got %v", err)
	}
	now, err := Bind(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := now.Check(); err != nil {
		t.Fatalf("an unchanged build checks: %v", err)
	}
	parsed, err := Parse(path, now.String())
	if err != nil || parsed != now {
		t.Fatalf("String and Parse round-trip: %+v, %v", parsed, err)
	}
}
