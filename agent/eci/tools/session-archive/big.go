package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// mib is one mebibyte.
	//
	// Example: 100 * mib is the default oversize threshold.
	mib = 1 << 20

	// defaultBigLimit is the transcript size above which `big` backs a transcript up.
	//
	// Example: a 150 MiB session .jsonl exceeds defaultBigLimit and is moved.
	defaultBigLimit = 100 * mib

	// compactLimit is the size a compacted replacement transcript must stay below.
	//
	// Example: a compacted file of 12 MiB is discarded; the original stays only in the backup.
	compactLimit = 10 * mib

	// transcriptSuffix identifies session transcript files (Main and subagent).
	//
	// Example: ".../2026-12-01T01-08-07Z_<id>/Worker.jsonl".
	transcriptSuffix = ".jsonl"

	// truncationMarker is appended to every string shortened by compaction.
	//
	// Example: "long tool output…[truncated: full transcript in backup]".
	truncationMarker = "…[truncated: full transcript in backup]"
)

// compactStringLimits lists the per-string byte caps tried in order until the compacted transcript fits compactLimit.
//
// Example: a transcript first compacts with 4 KiB strings, then 512 B, then 64 B.
var compactStringLimits = []int{4096, 512, 64}

// bigConfig holds the `big` subcommand parameters.
//
// Example: bigConfig{Root: "~/.omp/agent/sessions", Backup: "~/tmp/backup", Limit: defaultBigLimit}.
type bigConfig struct {
	Root    string
	Backup  string
	Limit   int64
	DryRun  bool
	Compact bool
}

// runBig parses `big` flags and backs up every oversized, unopened transcript under the sessions root.
//
// Example: runBig([]string{"-dry-run"}) lists what would move.
func runBig(args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home: %w", err)
	}

	fset := flag.NewFlagSet("big", flag.ContinueOnError)
	cfg := bigConfig{}
	fset.StringVar(&cfg.Root, "root", filepath.Join(home, ".omp", "agent", "sessions"), "sessions root")
	fset.StringVar(&cfg.Backup, "backup", filepath.Join(home, "tmp", "backup"), "backup root; relative paths under -root are preserved")
	fset.Int64Var(&cfg.Limit, "limit", defaultBigLimit, "size in bytes above which a transcript is moved")
	fset.BoolVar(&cfg.DryRun, "dry-run", false, "only print what would move")
	fset.BoolVar(&cfg.Compact, "compact", true, "leave a compacted (<10MiB) transcript in place of each moved one")
	if err := fset.Parse(args); err != nil {
		return err
	}

	open, err := openPaths()
	if err != nil {
		return fmt.Errorf("list open files: %w", err)
	}

	return backupBigTranscripts(cfg, open)
}

// backupBigTranscripts moves every transcript under cfg.Root larger than cfg.Limit and absent from open into cfg.Backup.
//
// Example: backupBigTranscripts(cfg, map[string]struct{}{}) moves all oversized transcripts.
func backupBigTranscripts(
	cfg bigConfig,
	open map[string]struct{},
) error {
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return fmt.Errorf("resolve root: %w", err)
	}

	var errs []error
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(path, transcriptSuffix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if info.Size() <= cfg.Limit {
			return nil
		}
		if _, busy := open[path]; busy {
			fmt.Fprintf(os.Stderr, "skip (open by a live process): %s\n", path)
			return nil
		}
		if err := backupTranscript(cfg, root, path); err != nil {
			errs = append(errs, err)
		}
		return nil
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	return errors.Join(errs...)
}

// backupTranscript moves one transcript to the backup tree and optionally writes its compaction back in place.
//
// Example: backupTranscript(cfg, "/s", "/s/p/x.jsonl") moves it to cfg.Backup + "/p/x.jsonl".
func backupTranscript(
	cfg bigConfig,
	root string,
	path string,
) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return fmt.Errorf("relativize %s: %w", path, err)
	}
	dst := filepath.Join(cfg.Backup, rel)
	fmt.Printf("move %s -> %s\n", path, dst)
	if cfg.DryRun {
		return nil
	}

	if err := movePath(path, dst); err != nil {
		return fmt.Errorf("move %s: %w", path, err)
	}
	if !cfg.Compact {
		return nil
	}
	ok, err := writeCompacted(dst, path)
	if err != nil {
		return fmt.Errorf("compact %s: %w", dst, err)
	}
	if ok {
		fmt.Printf("compacted %s\n", path)
	}
	return nil
}

// writeCompacted writes a compaction of src to dst when one fits compactLimit, reporting whether it did.
//
// Example: ok, err := writeCompacted(backupPath, originalPath).
func writeCompacted(
	src string,
	dst string,
) (bool, error) {
	for _, limit := range compactStringLimits {
		data, err := compactTranscript(src, limit)
		if err != nil {
			return false, err
		}
		if len(data) >= compactLimit {
			continue
		}
		tmp := dst + ".compact.tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return false, err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return false, errors.Join(err, os.Remove(tmp))
		}
		return true, nil
	}
	return false, nil
}

// compactTranscript returns src's JSONL with every JSON string value longer than limit bytes truncated, keeping each line valid JSON and every entry present.
//
// Example: compactTranscript("/b/x.jsonl", 4096).
func compactTranscript(
	src string,
	limit int,
) (_ []byte, _err error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer func() { _err = errors.Join(_err, f.Close()) }()

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	r := bufio.NewReaderSize(f, mib)
	for {
		line, err := r.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var v any
			if uerr := json.Unmarshal(trimmed, &v); uerr != nil {
				return nil, fmt.Errorf("parse line: %w", uerr)
			}
			if eerr := enc.Encode(truncateStrings(v, limit)); eerr != nil {
				return nil, eerr
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return out.Bytes(), nil
		default:
			return nil, err
		}
	}
}

// truncateStrings returns v with every string longer than limit bytes cut at a UTF-8 boundary and marked.
//
// Example: truncateStrings(map[string]any{"out": hugeString}, 4096).
func truncateStrings(
	v any,
	limit int,
) any {
	switch t := v.(type) {
	case string:
		if len(t) <= limit {
			return t
		}
		cut := limit
		for cut > 0 && !utf8.RuneStart(t[cut]) {
			cut--
		}
		return t[:cut] + truncationMarker
	case map[string]any:
		for k, e := range t {
			t[k] = truncateStrings(e, limit)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = truncateStrings(e, limit)
		}
		return t
	default:
		return v
	}
}
