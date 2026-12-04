package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// zoneinfoFile names the source for per-zone reclaim watermarks.
	//
	// Example: low watermarks are read in pages before converting to bytes.
	zoneinfoFile = "/proc/zoneinfo"
	// memoryHighFile names the memory reclaim threshold control.
	//
	// Example: a lower memory.high is more restrictive than memory.max for admission.
	memoryHighFile = "memory.high"
	// memoryCurrentFile names the charged memory counter.
	//
	// Example: a claim's charges reduce how much more it can grow at an ancestor.
	memoryCurrentFile = "memory.current"
	// memoryStatFile names the hierarchical memory statistics file.
	//
	// Example: active_file and inactive_file track the file LRU used for reclaim estimates.
	memoryStatFile = "memory.stat"
)

// memoryCacheSample holds reclaim candidates in two disjoint cache categories.
//
// Example: a subtree's file LRU and reclaimable slab may overlap other subtree samples.
type memoryCacheSample struct {
	File MemoryBytes
	Slab MemoryBytes
}

// add combines cache from disjoint subtrees without unsigned wraparound.
//
// Example: two sibling protected cgroups both exclude cache at the host.
func (s memoryCacheSample) add(other memoryCacheSample) memoryCacheSample {
	return memoryCacheSample{
		File: s.File.saturatingAdd(other.File),
		Slab: s.Slab.saturatingAdd(other.Slab),
	}
}

// subtract removes overlapping cache without allowing a category to become negative.
//
// Example: excluding 30 file bytes from a 20-byte sample leaves zero file bytes.
func (s memoryCacheSample) subtract(other memoryCacheSample) memoryCacheSample {
	return memoryCacheSample{
		File: s.File - min(s.File, other.File),
		Slab: s.Slab - min(s.Slab, other.Slab),
	}
}

// memoryClaimSample separates LRU occupancy, used for held growth, from releasable anon.
//
// Example: a vanished peer has a zero sample but retains its published cap.
type memoryClaimSample struct {
	Current     MemoryBytes
	ResidentLRU MemoryBytes
	Release     MemoryBytes
	Cache       memoryCacheSample
}

// memoryClaimBracket holds growth and cache overlap minima for both modes.
// Stock also uses cache maxima for ancestor exclusion and anonymous release for waits.
//
// Example: a vanished peer holds its full cap and has zero cache overlap.
type memoryClaimBracket struct {
	Release        MemoryBytes
	HostGrowth     MemoryBytes
	AncestorGrowth MemoryBytes
	CacheMin       memoryCacheSample
	CacheMax       memoryCacheSample
}

// bracket bounds remaining growth and cache overlap across both samples.
// It computes release and cache maxima only for stock admission.
//
// Example: stock excludes the larger cache sample from ancestor reclaim credit.
func (s memoryClaimSample) bracket(
	other memoryClaimSample,
	limit MemoryBytes,
	strict bool,
) memoryClaimBracket {
	bracket := memoryClaimBracket{
		HostGrowth:     limit - min(s.ResidentLRU, other.ResidentLRU),
		AncestorGrowth: limit - min(limit, s.Current, other.Current),
		CacheMin: memoryCacheSample{
			File: min(s.Cache.File, other.Cache.File),
			Slab: min(s.Cache.Slab, other.Cache.Slab),
		},
	}
	if !strict {
		bracket.Release = min(s.Release, other.Release)
		bracket.CacheMax = memoryCacheSample{
			File: max(s.Cache.File, other.Cache.File),
			Slab: max(s.Cache.Slab, other.Cache.Slab),
		}
	}
	return bracket
}

// memoryAncestorSample holds the effective finite limit, current charges, and
// cache counters sampled only in stock mode.
//
// Example: stock discounts sampled cache after excluding peer cache.
type memoryAncestorSample struct {
	Bound cgroupMemoryBound
	Stat  memoryAccountingStat
}

// checkCommandMemory reads a bracketed estimate and admits only when every bound fits.
//
// Example: callers hold the admission lock and pass the host view plus discovered topology.
func checkCommandMemory(
	ctx context.Context,
	view memoryHostView,
	topology memoryTopology,
	origin string,
	floor MemoryBytes,
	demand memoryDemand,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	strict := demand.strict()
	peers := make([]memoryClaimSample, len(topology.Claims))
	for i, claim := range topology.Claims {
		if err := ctx.Err(); err != nil {
			return err
		}
		first, err := sampleMemoryClaim(view, claim, strict)
		if err != nil {
			return err
		}
		peers[i] = first
	}

	host, low, err := sampleHostMemory(view, floor, strict)
	if err != nil {
		return err
	}
	ancestors := make([]memoryAncestorSample, 0, len(topology.Ancestors))
	var observed []memoryCeilingSample
	if strict {
		observed = make([]memoryCeilingSample, len(topology.Ancestors))
	}
	for i, path := range topology.Ancestors {
		if err := ctx.Err(); err != nil {
			return err
		}
		var identity memoryGroupIdentity
		if strict {
			identity, err = view.memoryGroupInfo(path)
			if err != nil {
				return err
			}
		}
		ceiling, err := view.readMemoryCeiling(path)
		if err != nil {
			return err
		}
		if strict {
			observed[i] = memoryCeilingSample{Identity: identity, Ceiling: ceiling}
		}
		ancestor, finite, err := sampleMemoryAncestor(view, path, ceiling, strict)
		if err != nil {
			return err
		}
		if finite {
			ancestors = append(ancestors, ancestor)
		}
	}
	protected, err := sampleProtectedMemory(ctx, view, topology.Protected, ancestors, strict)
	if err != nil {
		return err
	}
	claims := make(map[string]memoryClaimBracket, len(topology.Claims))
	for i, claim := range topology.Claims {
		if err := ctx.Err(); err != nil {
			return err
		}
		second, err := sampleMemoryClaim(view, claim, strict)
		if err != nil {
			return err
		}
		if strict {
			gone, err := view.revalidateMemoryClaim(claim)
			if err != nil {
				return err
			}
			if gone {
				second = memoryClaimSample{}
			}
		}
		claims[claim.Path] = peers[i].bracket(second, claim.Cap, strict)
	}
	for i, sample := range observed {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sample.revalidate(view, topology.Ancestors[i]); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sampled := newSampledMemoryBounds(host, ancestors, low, claims, topology.Protected, protected, strict)
	requested, representable := demand.total()
	if !representable {
		return &memoryAdmissionRefusal{Bound: sampled.host, Requested: demand.Cap, Reserve: demand.Reserve}
	}
	bound := sampled.check(requested)
	if bound == nil {
		return nil
	}
	refusal := &memoryAdmissionRefusal{Bound: bound, Requested: demand.Cap, Reserve: demand.Reserve}
	if strict {
		return refusal
	}
	refusal.WaitClaims, err = sampled.waitClaims(ctx, requested, topology.Claims, origin)
	if err != nil {
		return err
	}
	return refusal
}

// memoryClaimDepartures is the set of claim paths hypothesized to disappear.
//
// Example: a departed nested claim drops its held growth without counting its anon twice.
type memoryClaimDepartures map[string]struct{}

// releasedWithin sums nonoverlapping anon release strictly inside the given bound.
//
// Example: a claim in a sibling slice releases host memory but not memory in this slice.
func (s *sampledMemoryBounds) releasedWithin(
	departures memoryClaimDepartures,
	path string,
) MemoryBytes {
	var release MemoryBytes
	for claim := range departures {
		if isStrictMemoryDescendant(claim, path) && strictMemoryAncestor(s.claims, claim, path, nil) == "" {
			release = release.saturatingAdd(s.claims[claim].Release)
		}
	}
	return release
}

// memoryProjectionMode selects the cache assumptions for a queue projection.
//
// Example: when every candidate's departure fails, the ceiling can still cover a proper subset.
type memoryProjectionMode int

const (
	// sampledMemoryProjection accounts for reattribution of protected cache after departures.
	//
	// Example: a single candidate is worth watching only if its projected departure lets the request fit.
	sampledMemoryProjection memoryProjectionMode = iota
	// ceilingMemoryProjection keeps baseline cache accounting to bound possible future headroom.
	//
	// Example: an extra departure can increase host protected-cache deductions.
	ceilingMemoryProjection
)

// waitClaims finds independent departures that together could make a refused request fit.
// Projection never admits a command; every wake gets a pristine sample.
//
// Example: two small claims can jointly justify waiting even when neither suffices alone.
func (s *sampledMemoryBounds) waitClaims(
	ctx context.Context,
	requested MemoryBytes,
	peers []memoryClaim,
	origin string,
) ([]memoryClaim, error) {
	var candidates []memoryClaim
	departures := make(memoryClaimDepartures)
	for _, peer := range peers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if peer.Path == origin || isStrictMemoryDescendant(origin, peer.Path) {
			continue // An enclosing claim cannot finish independently of this launch.
		}
		departures[peer.Path] = struct{}{}
		candidates = append(candidates, peer)
	}
	if len(candidates) == 0 || s.departuresCouldFit(requested, departures, sampledMemoryProjection) {
		return candidates, nil
	}
	// Removing every candidate can expose more protected cache than removing
	// a subset. A nested claim's cgroup must disappear before its enclosing
	// claim can disappear, so a retained claim cannot lose an enclosing claim
	// or change its protected-root owner. Host protection can therefore only
	// grow; keep its no-departure deduction in the queue-only ceiling.
	if len(candidates) > 1 && s.departuresCouldFit(requested, departures, ceilingMemoryProjection) {
		return candidates, nil
	}
	return nil, nil
}

// sampledMemoryBounds owns the bracketed inputs for both admission and departure checks.
//
// Example: projected ancestor reclaim is bounded by the original sampled reclaim.
type sampledMemoryBounds struct {
	host           hostMemoryBound
	ancestors      []memoryAncestorSample
	baseline       []cgroupMemoryBound
	low            MemoryBytes
	claims         map[string]memoryClaimBracket
	protectedRoots map[memoryBoundID][]string
	protected      map[string]memoryCacheSample
	strict         bool
}

// newSampledMemoryBounds separates raw samples from their derived baseline bounds.
//
// Example: projections never see an ancestor before its baseline credit is derived.
func newSampledMemoryBounds(
	host hostMemoryBound,
	ancestors []memoryAncestorSample,
	low MemoryBytes,
	claims map[string]memoryClaimBracket,
	protectedRoots map[memoryBoundID][]string,
	protected map[string]memoryCacheSample,
	strict bool,
) sampledMemoryBounds {
	s := sampledMemoryBounds{
		host: host, ancestors: ancestors, low: low,
		claims: claims, protectedRoots: protectedRoots, protected: protected,
		baseline: make([]cgroupMemoryBound, len(ancestors)), strict: strict,
	}
	held, excluded := s.accountBoundClaims(hostMemoryBoundID, nil)
	s.host.Held = held
	s.host.Protected = excluded.File.saturatingAdd(excluded.Slab)
	for i := range s.ancestors {
		s.baseline[i] = s.ancestorBound(&s.ancestors[i], nil)
	}
	return s
}

// check returns the first binding sampled bound, or nil if ordinary admission fits.
//
// Example: retained claims hold growth until a fresh sample no longer sees them.
func (s *sampledMemoryBounds) check(requested MemoryBytes) memoryBound {
	if !s.host.fits(requested) {
		return s.host
	}
	for _, bound := range s.baseline {
		if !bound.fits(requested) {
			return bound
		}
	}
	return nil
}

// departuresCouldFit reports whether hypothesized departures make every bound fit
// under the selected cache assumptions. Its result only guides waiting.
//
// Example: the ceiling can justify waiting but cannot supply an admission bound.
func (s *sampledMemoryBounds) departuresCouldFit(
	requested MemoryBytes,
	departures memoryClaimDepartures,
	mode memoryProjectionMode,
) bool {
	var reattributeCache bool
	switch mode {
	case sampledMemoryProjection:
		reattributeCache = true
	case ceilingMemoryProjection:
		reattributeCache = false
	default:
		panic("unknown memory projection mode")
	}

	host := s.host
	held, excluded := s.accountBoundClaims(hostMemoryBoundID, departures)
	host.Held = held
	if reattributeCache {
		host.Protected = excluded.File.saturatingAdd(excluded.Slab)
	}
	host.Available = host.Available.saturatingAdd(s.releasedWithin(departures, "/"))
	if !host.fits(requested) {
		return false
	}
	for i := range s.ancestors {
		bound := s.ancestorBound(&s.ancestors[i], departures)
		credit := s.baseline[i].Credit
		if reattributeCache {
			credit = min(credit, bound.Credit)
		}
		bound.Credit = credit
		if !bound.fits(requested) {
			return false
		}
	}
	return true
}

// ancestorBound derives held growth and cache credit from the same sampled inputs.
//
// Example: a departed claim's anon reduces charges but cannot add reclaim credit.
func (s *sampledMemoryBounds) ancestorBound(
	ancestor *memoryAncestorSample,
	departures memoryClaimDepartures,
) cgroupMemoryBound {
	bound := ancestor.Bound
	held, excluded := s.accountBoundClaims(cgroupMemoryBoundID(bound.Path), departures)
	bound.Held = held
	if !s.strict {
		bound.Credit = ancestor.Stat.reclaimCredit(excluded, s.low)
	}
	bound.Current -= min(bound.Current, s.releasedWithin(departures, bound.Path))
	return bound
}

// accountBoundClaims calculates held growth and excluded cache for one typed bound.
//
// Example: count nested cap growth independently, but exclude cache only through an outer claim.
func (s *sampledMemoryBounds) accountBoundClaims(
	bound memoryBoundID,
	departures memoryClaimDepartures,
) (MemoryBytes, memoryCacheSample) {
	atHost := bound.kind == hostMemoryKind
	stop := bound.path
	if atHost {
		stop = "/"
	}
	protectedRoots := s.protectedRoots[bound]
	remainders := make(map[string]memoryCacheSample, len(protectedRoots))
	for _, root := range protectedRoots {
		if strictMemoryAncestor(s.claims, root, stop, departures) == "" {
			remainders[root] = s.protected[root]
		}
	}

	var held MemoryBytes
	var excluded memoryCacheSample
	for path, claim := range s.claims {
		_, departed := departures[path]
		switch {
		case departed:
			continue
		case atHost:
			held = held.saturatingAdd(claim.HostGrowth)
		case isStrictMemoryDescendant(path, bound.path):
			held = held.saturatingAdd(claim.AncestorGrowth)
		default:
			continue
		}
		if !atHost && s.strict {
			continue
		}
		if atHost && len(remainders) == 0 {
			continue
		}
		if strictMemoryAncestor(s.claims, path, stop, departures) != "" {
			continue
		}
		if owner := strictMemoryAncestor(remainders, path, stop, nil); owner != "" {
			remainders[owner] = remainders[owner].subtract(claim.CacheMin)
		}
		if atHost {
			delete(remainders, path)
			continue
		}
		if cache, exact := remainders[path]; exact {
			// Exact overlap contributes the larger of the two samples.
			remainders[path] = cache.subtract(claim.CacheMax)
		}
		excluded = excluded.add(claim.CacheMax)
	}
	for _, cache := range remainders {
		excluded = excluded.add(cache)
	}
	return held, excluded
}

// strictMemoryAncestor finds the nearest indexed parent strictly below the reclaim root.
//
// Example: look up a claim's containing protected root without counting the cgroup itself.
func strictMemoryAncestor[T any](
	index map[string]T,
	path string,
	stop string,
	departures memoryClaimDepartures,
) string {
	if len(index) == 0 {
		return ""
	}
	for dir := filepath.Dir(path); dir != stop && dir != "/"; dir = filepath.Dir(dir) {
		_, departed := departures[dir]
		if _, found := index[dir]; found && !departed {
			return dir
		}
	}
	return ""
}

// sampleProtectedMemory reads each protected cgroup at most once, before the second peer pass.
//
// Example: a child protected for both the host and a finite ancestor is read once.
func sampleProtectedMemory(
	ctx context.Context,
	view memoryHostView,
	protected map[memoryBoundID][]string,
	ancestors []memoryAncestorSample,
	strict bool,
) (map[string]memoryCacheSample, error) {
	cache := make(map[string]memoryCacheSample)
	if err := sampleProtectedCache(ctx, view, cache, protected[hostMemoryBoundID], strict); err != nil {
		return nil, err
	}
	if strict {
		return cache, nil
	}
	for _, ancestor := range ancestors {
		if err := sampleProtectedCache(ctx, view, cache, protected[cgroupMemoryBoundID(ancestor.Bound.Path)], false); err != nil {
			return nil, err
		}
	}
	return cache, nil
}

// sampleProtectedCache fills missing subtree samples in a shared cache.
//
// Example: an unreadable subtree must not expand claimable capacity.
func sampleProtectedCache(
	ctx context.Context,
	view memoryHostView,
	cache map[string]memoryCacheSample,
	paths []string,
	strict bool,
) error {
	counters := memoryStatStock
	if strict {
		counters = memoryStatCache
	}
	for _, path := range paths {
		if _, exists := cache[path]; exists {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		stat, err := sampleMemoryStat(view, path, counters)
		switch {
		case isGoneMemoryCgroup(err):
			if err := view.missingMemoryGroupInput(path, strict, err); err != nil {
				return err
			}
			cache[path] = memoryCacheSample{}
			continue
		case err != nil:
			return err
		}
		cache[path] = memoryCacheSample{File: stat.File, Slab: stat.Slab}
	}
	return nil
}

// sampleMemoryClaim reads a peer's current charges and memory.stat. Stock uses
// a zero sample for missing inputs; strict treats missing inputs on a live
// directory as errors.
//
// Example: strict returns a zero sample when a missing input's directory is also gone.
func sampleMemoryClaim(
	view memoryHostView,
	claim memoryClaim,
	strict bool,
) (memoryClaimSample, error) {
	current, _, err := view.readMemoryControl(claim.Path, memoryCurrentFile, memoryCounterControl)
	switch {
	case isGoneMemoryCgroup(err):
		return memoryClaimSample{}, view.missingMemoryGroupInput(claim.Path, strict, err)
	case err != nil:
		return memoryClaimSample{}, err
	}
	counters := memoryStatStock
	if strict {
		counters = memoryStatResident
	}
	stat, err := sampleMemoryStat(view, claim.Path, counters)
	switch {
	case isGoneMemoryCgroup(err):
		return memoryClaimSample{}, view.missingMemoryGroupInput(claim.Path, strict, err)
	case err != nil:
		return memoryClaimSample{}, err
	}
	sample := memoryClaimSample{
		Current:     current,
		ResidentLRU: stat.residentLRU(current, claim.Cap),
		Cache:       memoryCacheSample{File: stat.File, Slab: stat.Slab},
	}
	if !strict {
		sample.Release = min(stat.Anon, current)
	}
	return sample, nil
}

// revalidateMemoryClaim checks the observed cap and directory identity after sampling.
//
// Example: an observed peer removal keeps the full-cap debit; a changed peer cannot admit.
func (v memoryHostView) revalidateMemoryClaim(claim memoryClaim) (gone bool, err error) {
	capBytes, finite, readErr := v.readMemoryControl(claim.Path, memoryMaxFile, memoryLimitControl)
	if readErr != nil && !isGoneMemoryCgroup(readErr) {
		return false, readErr
	}
	if readErr == nil && (!finite || capBytes != claim.Cap) {
		return false, fmt.Errorf("memory admission cap changed at %s", claim.Path)
	}
	info, err := v.memoryGroupInfo(claim.Path)
	switch {
	case isGoneMemoryCgroup(err):
		return true, nil
	case err != nil:
		return false, err
	case readErr != nil:
		return false, readErr
	case !claim.Identity.matches(info):
		return false, fmt.Errorf("memory admission cgroup changed at %s", claim.Path)
	default:
		return false, nil
	}
}

// missingMemoryGroupInput treats a missing input on a live cgroup as a read fault in strict mode.
//
// Example: a vanished directory supplies no resident credit and retains its full cap.
func (v memoryHostView) missingMemoryGroupInput(
	path string,
	strict bool,
	readErr error,
) error {
	if !strict {
		return nil
	}
	_, err := v.memoryGroupDirectory(path)
	switch {
	case isGoneMemoryCgroup(err):
		return nil
	case err != nil:
		return err
	default:
		return readErr
	}
}

// memoryCeiling records both controls, including currently unlimited controls.
//
// Example: a crossed max/high update cannot pass revalidation just because the sampled minima agree.
type memoryCeiling struct {
	Max, High             MemoryBytes
	MaxFinite, HighFinite bool
}

// readMemoryCeiling reads the pair defining an ancestor limit.
//
// Example: a failed read is not equivalent to an unlimited control.
func (v memoryHostView) readMemoryCeiling(path string) (memoryCeiling, error) {
	maxBytes, maxFinite, err := v.readMemoryControl(path, memoryMaxFile, memoryLimitControl)
	if err != nil {
		return memoryCeiling{}, err
	}
	high, highFinite, err := v.readMemoryControl(path, memoryHighFile, memoryLimitControl)
	return memoryCeiling{Max: maxBytes, High: high, MaxFinite: maxFinite, HighFinite: highFinite}, err
}

// limit returns the tighter finite control, if any.
//
// Example: an unlimited max does not neutralize a finite high.
func (c memoryCeiling) limit() (MemoryBytes, bool) {
	switch {
	case !c.MaxFinite:
		return c.High, c.HighFinite
	case !c.HighFinite:
		return c.Max, true
	default:
		return min(c.Max, c.High), true
	}
}

// memoryCeilingSample binds both ancestor ceilings to an observed directory.
//
// Example: an ancestor initially sampled as unlimited is rechecked too.
type memoryCeilingSample struct {
	Identity memoryGroupIdentity
	Ceiling  memoryCeiling
}

// revalidate rejects observed ancestor replacement or changed limit controls.
//
// Example: a later finite high cannot pass on the earlier unlimited sample.
func (s memoryCeilingSample) revalidate(
	view memoryHostView,
	path string,
) error {
	ceiling, err := view.readMemoryCeiling(path)
	if err != nil {
		return err
	}
	info, err := view.memoryGroupInfo(path)
	if err != nil {
		return err
	}
	if ceiling != s.Ceiling || !s.Identity.matches(info) {
		return fmt.Errorf("memory admission ceiling or cgroup changed at %s", path)
	}
	return nil
}

// sampleMemoryAncestor derives the finite limit from the supplied ceiling, reads
// current charges, and reads cache counters only for stock admission.
//
// Example: if both limit controls are unlimited, finite is false.
func sampleMemoryAncestor(
	view memoryHostView,
	path string,
	ceiling memoryCeiling,
	strict bool,
) (sample memoryAncestorSample, finite bool, err error) {
	limit, finite := ceiling.limit()
	if !finite {
		return memoryAncestorSample{}, false, nil
	}
	current, _, err := view.readMemoryControl(path, memoryCurrentFile, memoryCounterControl)
	if err != nil {
		return memoryAncestorSample{}, false, err
	}
	sample.Bound = cgroupMemoryBound{Path: path, Limit: limit, Current: current}
	if !strict {
		sample.Stat, err = sampleMemoryStat(view, path, memoryStatStock)
		if err != nil {
			return memoryAncestorSample{}, false, err
		}
	}
	return sample, true, nil
}

// sampleHostMemory reads MemAvailable in both modes and the zone low watermark only in stock mode.
//
// Example: MemAvailable needs no extra host-wide reclaim credit.
func sampleHostMemory(
	view memoryHostView,
	floor MemoryBytes,
	strict bool,
) (hostMemoryBound, MemoryBytes, error) {
	available, err := view.meminfoBytes(meminfoAvailableKey)
	if err != nil {
		return hostMemoryBound{}, 0, err
	}
	host := hostMemoryBound{Available: available, Floor: floor}
	if strict {
		return host, 0, nil
	}
	data, err := view.readFile(zoneinfoFile)
	if err != nil {
		return hostMemoryBound{}, 0, err
	}
	low, err := parseMemoryZoneLow(string(data), MemoryBytes(os.Getpagesize()))
	if err != nil {
		return hostMemoryBound{}, 0, fmt.Errorf("%s: %w", zoneinfoFile, err)
	}
	return host, low, nil
}

// sampleMemoryStat reads and parses a cgroup sample with contextual errors.
//
// Example: errors identify the specific memory.stat file that could not be read.
func sampleMemoryStat(
	view memoryHostView,
	path string,
	counters memoryStatCounters,
) (memoryAccountingStat, error) {
	file := filepath.Join(path, memoryStatFile)
	data, err := view.readFile(file)
	if err != nil {
		return memoryAccountingStat{}, err
	}
	stat, err := parseMemoryAccountingStat(string(data), counters)
	if err != nil {
		return memoryAccountingStat{}, fmt.Errorf("%s: %w", file, err)
	}
	return stat, nil
}
