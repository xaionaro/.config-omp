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

// memoryTopology identifies peer claims, enclosing boundaries, and maximal
// protected subtrees for the host and, in stock mode, for ancestor reclaim credit.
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
	Identity memoryGroupIdentity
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
	var strictObservation memoryDiscovery
	var observation *memoryDiscovery
	if w.strict {
		observation = &strictObservation
	}
	protected, err := w.readProtection(path, observation)
	if err != nil {
		return err
	}
	var claim memoryClaim
	if filepath.Base(path) == commandLeaf && isOwnedCommandScope(filepath.Base(filepath.Dir(path))) {
		claim, err = w.readClaim(path, observation)
		if isGoneMemoryCgroup(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if observation != nil {
		present, err := observation.presentAt(w.View, path)
		if err != nil || !present {
			return err
		}
	}
	if protected {
		w.topology.recordProtection(path, w.strict)
	}
	if claim.Path != "" {
		w.topology.Claims = append(w.topology.Claims, claim)
	}
	return nil
}

// memoryDiscovery collects presence of the controls consulted for one group.
//
// Example: a readable zero and a missing limit are inconsistent on a live peer.
type memoryDiscovery struct {
	Present bool
	Missing error
}

// observe records a successful or missing control and propagates other failures.
//
// Example: a permissions error is not evidence that the controller is absent.
func (o *memoryDiscovery) observe(err error) error {
	switch {
	case err == nil:
		if o != nil {
			o.Present = true
		}
	case isGoneMemoryCgroup(err):
		if o != nil && o.Missing == nil {
			o.Missing = err
		}
	default:
		return err
	}
	return nil
}

// presentAt validates one local observation before publishing it.
//
// Example: a threaded child can lack memory interfaces despite its parent distributing memory.
func (o memoryDiscovery) presentAt(
	view memoryHostView,
	path string,
) (bool, error) {
	if o.Missing == nil {
		return true, nil
	}
	_, err := view.memoryGroupDirectory(path)
	switch {
	case isGoneMemoryCgroup(err):
		return false, nil
	case err != nil:
		return false, err
	case o.Present:
		return false, fmt.Errorf("inconsistent memory controls at %s: %w", path, o.Missing)
	}

	controllers, err := view.readFile(filepath.Join(path, cgroupControllersFile))
	if err != nil {
		return false, err
	}
	if hasMemoryController(controllers) {
		return false, o.Missing
	}
	return false, nil
}

// readClaim reads a potential owned claim, recording its finite cap and identity.
//
// Example: an unlimited cap is present but is not a claim.
func (w *memoryTopologyWalker) readClaim(
	path string,
	observation *memoryDiscovery,
) (memoryClaim, error) {
	var identity memoryGroupIdentity
	if observation != nil && observation.Missing == nil {
		var err error
		identity, err = w.View.memoryGroupInfo(path)
		if err != nil {
			return memoryClaim{}, err
		}
	}
	limit, finite, err := w.View.readMemoryControl(path, memoryMaxFile, memoryLimitControl)
	if err := observation.observe(err); err != nil {
		return memoryClaim{}, err
	}
	if !finite {
		return memoryClaim{}, nil
	}
	return memoryClaim{Path: path, Cap: limit, Identity: identity}, nil
}

// readProtection reads explicit reclaim protection controls.
//
// Example: strict discovery validates a missing low even when min is positive.
func (w *memoryTopologyWalker) readProtection(
	path string,
	observation *memoryDiscovery,
) (bool, error) {
	protected := false
	for _, name := range [...]string{memoryMinFile, memoryLowFile} {
		value, _, err := w.View.readMemoryControl(path, name, memoryProtectionControl)
		if err := observation.observe(err); err != nil {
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

// recordProtection indexes a protected cgroup for the host and, unless host-only,
// for each enclosing ancestor distinct from the protected cgroup itself.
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
