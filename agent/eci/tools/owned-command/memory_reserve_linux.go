package main

import (
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"time"
)

// admissionReserve parses exact extra admission bytes, not a page-rounded control.
//
// Example: a one-byte reserve remains one byte.
type admissionReserve MemoryBytes

// String reports the extra admission headroom in decimal bytes.
//
// Example: the omitted flag has the zero default.
func (r *admissionReserve) String() string { return strconv.FormatUint(uint64(*r), 10) }

// Set accepts positive byte quantities with the workload flag's numeric syntax.
//
// Example: 0x80 specifies 128 bytes.
func (r *admissionReserve) Set(raw string) error {
	bytes, err := strconv.ParseUint(raw, 0, 64)
	if err != nil {
		return err
	}
	if bytes == 0 {
		return fmt.Errorf("memory reserve must be positive; omit the flag for stock admission")
	}
	*r = admissionReserve(bytes)
	return nil
}

// memoryDemand separates the workload control from the additional headroom check.
//
// Example: a 64 MiB cap with a 128 MiB reserve requires 192 MiB at admission.
type memoryDemand struct {
	Cap     MemoryBytes
	Reserve MemoryBytes
}

// strict reports whether additional headroom must fit without ancestor reclaim credit.
//
// Example: the zero-value reserve preserves stock admission.
func (d memoryDemand) strict() bool { return d.Reserve != 0 }

// total returns the demand, with false for an impossible unrepresentable sum.
//
// Example: a maximal reserve plus a positive cap never wraps.
func (d memoryDemand) total() (MemoryBytes, bool) {
	if d.Reserve > ^MemoryBytes(0)-d.Cap {
		return 0, false
	}
	return d.Cap + d.Reserve, true
}

// commandMemoryRequest groups admission inputs with their queue policy.
//
// Example: reserve admission has no departure projection or wait budget.
type commandMemoryRequest struct {
	memoryDemand
	Wait time.Duration
}

// valid checks the mode combinations supported by Linux admission.
//
// Example: a reserve requires a workload cap and no positive wait.
func (r commandMemoryRequest) valid() bool {
	return validMemoryWait(r.Wait, r.Cap) && (!r.strict() || (r.Cap != 0 && r.Wait == 0))
}

// memoryGroupInfo reads a cgroup directory identity from the sampling view.
//
// Example: a peer recreated at the same path can have a different identity.
func (v memoryHostView) memoryGroupInfo(path string) (fs.FileInfo, error) {
	info, err := fs.Stat(v.Source, hostMemoryFSPath(path))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("memory admission cgroup %s is not a directory", path)
	}
	return info, nil
}

// revalidateMemoryClaim checks the observed cap and directory identity after sampling.
//
// Example: an observed peer removal keeps the full-cap debit; a live changed peer cannot admit.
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
	case !os.SameFile(claim.Identity, info):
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
	_, err := v.memoryGroupInfo(path)
	switch {
	case isGoneMemoryCgroup(err):
		return nil
	case err != nil:
		return err
	default:
		return readErr
	}
}
