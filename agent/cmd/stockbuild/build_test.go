package stockbuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// install atomically replaces path with an executable shell script printing text, the way an update renames a new
// file over the old name; it holds syscall.ForkLock so no concurrent fork inherits the write descriptor (ETXTBSY).
func install(
	t *testing.T,
	path string,
	text string,
) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte("#!/bin/sh\necho "+text+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// run runs b once and returns its output.
func run(
	t *testing.T,
	b *Binding,
) (string, error) {
	t.Helper()
	cmd, err := b.Command(context.Background())
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	return string(out), err
}

func TestBindingRunsItsPinnedFileAcrossRenames(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "omp")
	install(t, path, "B")
	b, err := Select(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	install(t, path, "C")
	out, err := run(t, b)
	if err != nil || out != "B\n" {
		t.Fatalf("a rename over the path must not change the pinned build: %q, %v", out, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, b); err != nil || out != "B\n" {
		t.Fatalf("an unlinked path is no change either: %q, %v", out, err)
	}

	if _, err := Select(path); !errors.As(err, &SelectionError{}) {
		t.Fatalf("a missing stock is a selection failure, got %v", err)
	}
	install(t, path, "C")
	c, err := Select(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if out, err := run(t, c); err != nil || out != "C\n" {
		t.Fatalf("a later selection uses the new build: %q, %v", out, err)
	}
}

func TestBindingRefusesAModifiedPinnedFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "omp")
	install(t, path, "B")
	b, err := Select(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}

	if _, err := run(t, b); !errors.As(err, &ModifiedError{}) {
		t.Fatalf("a modified pinned file is an operational failure, got %v", err)
	}
}

func TestAdoptChecksTheParentsWitnessNotTheCurrentState(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "omp")
	install(t, path, "B")
	parent, err := Select(path)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	witness := parent.Witness()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	child, err := Adopt(f, path, witness)
	if err != nil {
		t.Fatalf("the unchanged file matches its witness: %v", err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	f, err = os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := Adopt(f, path, witness); !errors.As(err, &ModifiedError{}) {
		t.Fatalf("a file modified between selection and import is refused, got %v", err)
	}
	if _, err := Adopt(f, path, "x"); !errors.As(err, &WitnessError{}) {
		t.Fatalf("a malformed witness is refused, got %v", err)
	}
}
