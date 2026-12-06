package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// defaultMinAge is how long a session group must stay unmodified before it is
// considered unused; a week leaves room to resume recent sessions.
//
// Example: -min-age 168h.
const defaultMinAge = 7 * 24 * time.Hour

// sessionGroup is one session as stored in a project directory: the
// `<stem>.jsonl` transcript plus its sibling `<stem>/` subagent directory,
// or any other single top-level entry. Its members move together so a
// session is never split between the live tree and the backup.
//
// Example: {Stem: "2026-…_id", Members: [".../id.jsonl", ".../id"]}.
type sessionGroup struct {
	Stem    string
	Members []string
}

// unusedConfig holds the parameters of one unused-session sweep.
//
// Example: unusedConfig{Root: "~/.omp/agent/sessions", Backup: "~/tmp/backup/sessions", MinAge: defaultMinAge}.
type unusedConfig struct {
	Root   string
	Backup string
	MinAge time.Duration
	Now    time.Time
	DryRun bool
}

// runUnused parses the `unused` subcommand flags and moves every session
// group that no process holds open and that has not been modified for
// MinAge from Root to Backup, preserving its path relative to Root.
//
// Example: session-archive unused -dry-run.
func runUnused(args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg := unusedConfig{Now: time.Now()}
	fset := flag.NewFlagSet("unused", flag.ContinueOnError)
	fset.StringVar(&cfg.Root, "root", filepath.Join(home, ".omp", "agent", "sessions"), "omp sessions directory")
	fset.StringVar(&cfg.Backup, "backup", filepath.Join(home, "tmp", "backup", "sessions"), "backup directory mirroring -root")
	fset.DurationVar(&cfg.MinAge, "min-age", defaultMinAge, "minimum time since the newest modification in a session")
	fset.BoolVar(&cfg.DryRun, "dry-run", false, "print planned moves without moving")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if cfg.MinAge <= 0 {
		return fmt.Errorf("-min-age must be positive, got %v", cfg.MinAge)
	}

	open, err := openPaths()
	if err != nil {
		return fmt.Errorf("listing open files: %w", err)
	}
	moved, err := archiveUnused(cfg, open)
	for _, m := range moved {
		fmt.Println(m)
	}
	return err
}

// archiveUnused moves each eligible session group under cfg.Root to the
// mirrored path under cfg.Backup and returns the moved (or, in dry-run,
// planned) member paths. A group is eligible when none of its files is in
// open and its newest modification is at least cfg.MinAge before cfg.Now.
//
// Example: moved, err := archiveUnused(cfg, openSet).
func archiveUnused(cfg unusedConfig, open map[string]struct{}) ([]string, error) {
	// /proc fd links name resolved paths, so resolve root (e.g. a symlinked
	// home) before matching session files against the open set.
	root, err := filepath.EvalSymlinks(cfg.Root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	projects, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var moved []string
	var errs []error
	cutoff := cfg.Now.Add(-cfg.MinAge)
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		groups, err := listGroups(filepath.Join(root, project.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, g := range groups {
			idle, err := groupIdle(g, cutoff, open)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !idle {
				continue
			}
			for _, src := range g.Members {
				rel, err := filepath.Rel(root, src)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				if !cfg.DryRun {
					if err := movePath(src, filepath.Join(cfg.Backup, rel)); err != nil {
						errs = append(errs, err)
						continue
					}
				}
				moved = append(moved, src)
			}
		}
	}
	return moved, errors.Join(errs...)
}

// listGroups groups a project directory's entries by session stem
// (`x.jsonl` and `x/` share stem `x`), sorted by stem.
//
// Example: listGroups("~/.omp/agent/sessions/--home-u-proj--").
func listGroups(projectDir string) ([]sessionGroup, error) {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return nil, err
	}
	byStem := map[string]*sessionGroup{}
	for _, e := range entries {
		stem := strings.TrimSuffix(e.Name(), ".jsonl")
		g := byStem[stem]
		if g == nil {
			g = &sessionGroup{Stem: stem}
			byStem[stem] = g
		}
		g.Members = append(g.Members, filepath.Join(projectDir, e.Name()))
	}
	groups := make([]sessionGroup, 0, len(byStem))
	for _, g := range byStem {
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Stem < groups[j].Stem })
	return groups, nil
}

// groupIdle reports whether every file in g was last modified before cutoff
// and none is in open. Directories count by their own mtime too, so a
// recently created or removed child keeps the group live.
//
// Example: idle, err := groupIdle(g, now.Add(-7*24*time.Hour), openSet).
func groupIdle(g sessionGroup, cutoff time.Time, open map[string]struct{}) (bool, error) {
	idle := true
	for _, member := range g.Members {
		err := filepath.WalkDir(member, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if _, busy := open[path]; busy {
				idle = false
				return filepath.SkipAll
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.ModTime().Before(cutoff) {
				idle = false
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		if !idle {
			return false, nil
		}
	}
	return true, nil
}
