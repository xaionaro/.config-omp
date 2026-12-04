package main

import (
	"fmt"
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
