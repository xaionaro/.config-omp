package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTranscript writes n JSONL entries, each carrying a payload string of size bytes.
func writeTranscript(t *testing.T, path string, n int, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	b.WriteString(`{"type":"session","id":"s1"}` + "\n")
	payload := strings.Repeat("é", size/2)
	for i := range n {
		line, _ := json.Marshal(map[string]any{"type": "message", "i": i, "content": []any{map[string]any{"text": payload}}})
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBackupBigTranscripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	backup := filepath.Join(dir, "backup")

	big := filepath.Join(root, "proj", "sess", "Worker.jsonl")
	busy := filepath.Join(root, "proj", "busy.jsonl")
	small := filepath.Join(root, "proj", "small.jsonl")
	writeTranscript(t, big, 50, 10_000)
	writeTranscript(t, busy, 50, 10_000)
	writeTranscript(t, small, 1, 10)
	bigBytes, _ := os.ReadFile(big)

	cfg := bigConfig{Root: root, Backup: backup, Limit: 100_000, Compact: true}
	if err := backupBigTranscripts(cfg, map[string]struct{}{busy: {}}); err != nil {
		t.Fatal(err)
	}

	moved, err := os.ReadFile(filepath.Join(backup, "proj", "sess", "Worker.jsonl"))
	if err != nil || !bytes.Equal(moved, bigBytes) {
		t.Fatalf("backup missing or altered: %v", err)
	}
	for _, p := range []string{busy, small} {
		if _, err := os.Stat(filepath.Join(backup, "proj", filepath.Base(p))); !os.IsNotExist(err) {
			t.Fatalf("%s must not be backed up", p)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s must stay in place: %v", p, err)
		}
	}

	f, err := os.Open(big)
	if err != nil {
		t.Fatalf("compacted transcript missing: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	lines := 0
	for sc.Scan() {
		var v map[string]any
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatalf("compacted line %d invalid: %v", lines, err)
		}
		lines++
	}
	if lines != 51 {
		t.Fatalf("compacted lines = %d, want 51", lines)
	}
	if info, _ := f.Stat(); info.Size() >= int64(len(bigBytes))/2 || info.Size() >= compactLimit {
		t.Fatalf("compacted size %d not reduced", info.Size())
	}
}

func TestBackupBigTranscriptsDryRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	big := filepath.Join(dir, "s", "a.jsonl")
	writeTranscript(t, big, 50, 10_000)

	cfg := bigConfig{Root: filepath.Join(dir, "s"), Backup: filepath.Join(dir, "b"), Limit: 1000, DryRun: true, Compact: true}
	if err := backupBigTranscripts(cfg, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(big); err != nil {
		t.Fatalf("dry run moved file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); !os.IsNotExist(err) {
		t.Fatal("dry run created backup")
	}
}

func TestTruncateStringsKeepsUTF8(t *testing.T) {
	t.Parallel()
	got := truncateStrings(map[string]any{"a": strings.Repeat("é", 10), "b": "ok"}, 5).(map[string]any)
	if got["a"] != "éé"+truncationMarker || got["b"] != "ok" {
		t.Fatalf("got %q", got)
	}
}
