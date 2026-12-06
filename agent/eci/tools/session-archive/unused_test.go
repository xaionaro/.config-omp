package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeAged creates path with content and sets its mtime to mtime.
func writeAged(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// exists reports whether path is present.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestArchiveUnused checks old idle groups move whole while fresh, open,
// and partially fresh groups stay put.
func TestArchiveUnused(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	real := t.TempDir()
	tmp := t.TempDir()
	if err := os.Symlink(real, filepath.Join(tmp, "link")); err != nil {
		t.Fatal(err)
	}
	root, backup := filepath.Join(tmp, "link", "sessions"), filepath.Join(tmp, "backup")
	proj := filepath.Join(root, "--proj--")

	writeAged(t, filepath.Join(proj, "old.jsonl"), old)
	writeAged(t, filepath.Join(proj, "old", "Sub.jsonl"), old)
	writeAged(t, filepath.Join(proj, "fresh.jsonl"), now)
	writeAged(t, filepath.Join(proj, "mixed.jsonl"), old)
	writeAged(t, filepath.Join(proj, "mixed", "Sub.jsonl"), now.Add(-time.Hour))
	writeAged(t, filepath.Join(proj, "busy.jsonl"), old)
	for _, d := range []string{filepath.Join(proj, "old"), filepath.Join(proj, "mixed")} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(proj, "busy.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	open := map[string]struct{}{resolved: {}}
	cfg := unusedConfig{Root: root, Backup: backup, MinAge: 7 * 24 * time.Hour, Now: now}

	dry := cfg
	dry.DryRun = true
	planned, err := archiveUnused(dry, open)
	if err != nil {
		t.Fatal(err)
	}
	if len(planned) != 2 || !exists(filepath.Join(proj, "old.jsonl")) || exists(backup) {
		t.Fatalf("dry run moved or misplanned: %v", planned)
	}

	moved, err := archiveUnused(cfg, open)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved) != 2 {
		t.Fatalf("moved %v, want old.jsonl and old/", moved)
	}
	for _, p := range []string{"old.jsonl", "old/Sub.jsonl"} {
		if exists(filepath.Join(proj, p)) || !exists(filepath.Join(backup, "--proj--", p)) {
			t.Errorf("%s not moved to mirrored backup path", p)
		}
	}
	for _, p := range []string{"fresh.jsonl", "mixed.jsonl", "mixed/Sub.jsonl", "busy.jsonl"} {
		if !exists(filepath.Join(proj, p)) || exists(filepath.Join(backup, "--proj--", p)) {
			t.Errorf("%s should have stayed", p)
		}
	}
}

// TestMovePathRefusesOverwrite checks an existing backup is never clobbered
// and the source survives.
func TestMovePathRefusesOverwrite(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	src, dst := filepath.Join(tmp, "a"), filepath.Join(tmp, "b", "a")
	writeAged(t, src, time.Unix(0, 0))
	writeAged(t, dst, time.Unix(0, 0))
	if err := movePath(src, dst); err == nil {
		t.Fatal("expected refusal")
	}
	if !exists(src) {
		t.Fatal("source lost")
	}
}

// TestCopyTreeAcrossFS checks the EXDEV fallback copy preserves tree content and mtimes.
func TestCopyTreeAcrossFS(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	mt := time.Unix(1_000_000, 0)
	writeAged(t, filepath.Join(tmp, "s", "x", "y.jsonl"), mt)
	if err := copyTree(filepath.Join(tmp, "s"), filepath.Join(tmp, "d")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(tmp, "d", "x", "y.jsonl"))
	if err != nil || !info.ModTime().Equal(mt) {
		t.Fatalf("copy wrong: %v %v", info, err)
	}
}

// TestOpenPathsSeesOwnFile checks a file this process holds open is reported
// and an unopened one is not.
func TestOpenPathsSeesOwnFile(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held, idle := filepath.Join(tmp, "held"), filepath.Join(tmp, "idle")
	writeAged(t, idle, time.Unix(0, 0))
	f, err := os.Create(held)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	open, err := openPaths()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := open[held]; !ok {
		t.Error("held file not reported open")
	}
	if _, ok := open[idle]; ok {
		t.Error("idle file reported open")
	}
}
