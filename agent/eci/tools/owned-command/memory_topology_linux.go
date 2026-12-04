package main

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

const (
	// memoryMinFile names the explicit hard reclaim protection.
	//
	// Example: a child with memory.min>0 is protected from its parent's reclaim.
	memoryMinFile = "memory.min"

	// memoryLowFile names the explicit best-effort reclaim protection.
	//
	// Example: a child with memory.low>0 is excluded from claimable cache credit.
	memoryLowFile = "memory.low"
)

// memoryTopology identifies peer claims, enclosing boundaries, and the maximal
// protected subtrees relevant to ancestor reclaim credit.
//
// Example: a claim in a different user slice affects host admission only.
type memoryTopology struct {
	Claims    []memoryClaim
	Ancestors []string
	Protected map[memoryBoundID][]string
}

// memoryClaim fixes the finite cap observed while the command cgroup existed.
//
// Example: keep holding Cap if Path disappears during a later sampling pass.
type memoryClaim struct {
	Path     string
	Cap      MemoryBytes
	Identity fs.FileInfo
}

// memoryTopologyWalker accumulates claims and protections in preorder.
// The root and command are normalized absolute paths with command below root.
// The topology is assembled by the walk so protections stay maximal in
// preorder and the prospective command never becomes a peer claim.
//
// Example: walk records a protected parent before visiting its children.
type memoryTopologyWalker struct {
	View     memoryHostView
	root     string
	command  string
	strict   bool
	topology memoryTopology
}

// discoverMemoryTopology inventories live peers and the candidate's enclosing
// cgroups below root. The caller holds the host admission lock.
//
// Example: include a finite peer even if its guard is no longer in the scope.
func discoverMemoryTopology(
	ctx context.Context,
	view memoryHostView,
	root string,
	command string,
	strict bool,
) (memoryTopology, error) {
	root, command = filepath.Clean(root), filepath.Clean(command)
	if !filepath.IsAbs(root) || !isStrictMemoryDescendant(command, root) {
		return memoryTopology{}, fmt.Errorf("memory admission command %s is not below %s", command, root)
	}

	walker := memoryTopologyWalker{
		View:     view,
		root:     root,
		command:  command,
		strict:   strict,
		topology: memoryTopology{Protected: make(map[memoryBoundID][]string)},
	}
	for dir := filepath.Dir(command); dir != root; dir = filepath.Dir(dir) {
		walker.topology.Ancestors = append(walker.topology.Ancestors, dir)
	}

	// Preorder visits explicit protections before any of their descendants.
	if err := walker.walk(ctx, root); err != nil {
		return memoryTopology{}, fmt.Errorf("discover memory admission topology: %w", err)
	}
	return walker.topology, nil
}

// walk visits one cgroup before its children, skipping deactivated subtrees.
//
// Example: a live sibling is still inspected after another directory disappears.
func (w *memoryTopologyWalker) walk(
	ctx context.Context,
	dir string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.record(dir); err != nil {
		return err
	}
	entries, err := fs.ReadDir(w.View.Source, hostMemoryFSPath(dir))
	switch {
	case dir != w.root && isGoneMemoryCgroup(err):
		return nil
	case err != nil:
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := w.walk(ctx, filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// record samples claim and protection controls for a visited cgroup.
//
// Example: a candidate's tentative leaf is not counted as a peer claim.
func (w *memoryTopologyWalker) record(path string) error {
	if path == w.root || path == w.command {
		return nil
	}
	protected, err := w.hasProtection(path)
	if err != nil {
		return err
	}
	if protected {
		w.topology.recordProtection(path, w.strict)
	}
	return w.recordClaim(path, filepath.Base(path))
}

// recordClaim records a finite cap, but not unrelated or unlimited groups.
//
// Example: old launchers' scopes use the same name as current scopes.
func (w *memoryTopologyWalker) recordClaim(
	path string,
	leaf string,
) error {
	if leaf != commandLeaf || !isOwnedCommandScope(filepath.Base(filepath.Dir(path))) {
		return nil
	}
	var identity fs.FileInfo
	if w.strict {
		var err error
		identity, err = w.View.memoryGroupInfo(path)
		switch {
		case isGoneMemoryCgroup(err):
			return nil
		case err != nil:
			return err
		}
	}
	limit, finite, err := w.View.readMemoryControl(path, memoryMaxFile, memoryLimitControl)
	if isGoneMemoryCgroup(err) {
		return w.missingDiscoveryControl(path, err)
	}
	if err != nil {
		return err
	}
	if finite {
		w.topology.Claims = append(w.topology.Claims, memoryClaim{Path: path, Cap: limit, Identity: identity})
	}
	return nil
}

// hasProtection checks explicit protection, validating both controls in strict discovery.
//
// Example: a positive memory.min does not excuse a missing expected memory.low.
func (w *memoryTopologyWalker) hasProtection(path string) (bool, error) {
	protected := false
	for _, name := range [...]string{memoryMinFile, memoryLowFile} {
		value, _, err := w.View.readMemoryControl(path, name, memoryProtectionControl)
		if isGoneMemoryCgroup(err) {
			if err := w.missingDiscoveryControl(path, err); err != nil {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if value != 0 {
			if !w.strict {
				return true, nil
			}
			protected = true
		}
	}
	return protected, nil
}

// missingDiscoveryControl distinguishes controller absence from an incomplete live cgroup.
//
// Example: an uncapped peer needs no memory.max if its parent does not distribute memory.
func (w *memoryTopologyWalker) missingDiscoveryControl(
	path string,
	readErr error,
) error {
	if !w.strict {
		return nil
	}
	_, err := w.View.memoryGroupInfo(path)
	switch {
	case isGoneMemoryCgroup(err):
		return nil
	case err != nil:
		return err
	}

	// A parent's subtree_control determines which interfaces its children expose.
	controllers, err := w.View.readFile(filepath.Join(filepath.Dir(path), cgroupSubtreeControlFile))
	if err != nil {
		return err
	}
	if hasMemoryController(controllers) {
		return readErr
	}
	return nil
}

// recordProtection distributes a protected cgroup to the applicable bounds.
//
// Example: a protected ancestor contributes for the host but not itself.
func (t *memoryTopology) recordProtection(
	path string,
	hostOnly bool,
) {
	t.addProtection(hostMemoryBoundID, path)
	if hostOnly {
		return
	}
	for _, ancestor := range t.Ancestors {
		if isStrictMemoryDescendant(path, ancestor) {
			t.addProtection(cgroupMemoryBoundID(ancestor), path)
		}
	}
}

// addProtection records a maximal protected subtree in preorder.
//
// Example: a protected descendant of the last recorded subtree is already covered.
func (t *memoryTopology) addProtection(
	bound memoryBoundID,
	path string,
) {
	protected := t.Protected[bound]
	if len(protected) == 0 || !isStrictMemoryDescendant(path, protected[len(protected)-1]) {
		t.Protected[bound] = append(protected, path)
	}
}

// isStrictMemoryDescendant tests path containment at a directory boundary.
//
// Example: /root/a/b is below /root/a; /root/ab is not.
func isStrictMemoryDescendant(
	path string,
	root string,
) bool {
	suffix, ok := strings.CutPrefix(path, strings.TrimSuffix(root, "/"))
	return ok && len(suffix) > 1 && suffix[0] == '/'
}
