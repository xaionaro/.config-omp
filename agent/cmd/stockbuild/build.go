// Package stockbuild binds the stock omp executable for one maintenance cut by descriptor: the cut resolves the
// current stock entry, opens that file once and runs everything the cut needs (the verifier's resumes and the
// successor) from that same open file, so an `omp update` that renames or retargets the path at any moment cannot
// put a different build into the cut, while the next cut simply selects the newer build. Checks read the open file,
// never the path: a rename or unlink of the path is no change, while a detectable modification of the pinned file
// (identity, size, mtime, mode) is an operational failure. Descriptor anchoring does not guard against a writer
// changing the same file in place; nothing is copied or installed.
package stockbuild

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	// AnchoredFD is the descriptor number a pinned executable has in a child that receives it as its first extra
	// file.
	//
	// Example: /proc/self/fd/3.
	AnchoredFD = 3

	// execBits are the mode bits of which an executable needs at least one.
	//
	// Example: 0o111.
	execBits = 0o111
)

// identity is the part of a file version a binding pins.
//
// Example: identity{Dev: 2049, Ino: 12, Size: 1000, ModNs: 1765000000000000000}.
type identity struct {
	Dev   uint64
	Ino   uint64
	Size  int64
	ModNs int64
}

// identityOf returns info's identity; ok is false unless info is an executable regular file.
//
// Example: id, ok := identityOf(info).
func identityOf(info os.FileInfo) (identity, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&execBits == 0 {
		return identity{}, false
	}
	return identity{Dev: st.Dev, Ino: st.Ino, Size: st.Size, ModNs: st.Mtim.Nano()}, true
}

// Binding is one open stock executable, pinned for a cut or a running generation.
//
// Example: b, err := Select("/home/u/.local/bin/omp"); defer b.Close().
type Binding struct {
	// Path is the stock path the binding was selected from; children see it as argv[0].
	Path string
	file *os.File
	id   identity
}

// SelectionError is a failure to select a stock build: the path is missing, unreadable or no executable file.
//
// Example: SelectionError{Path: "/home/u/.local/bin/omp", Err: fs.ErrNotExist}.
type SelectionError struct {
	Path string
	Err  error
}

// Error names the path and the cause.
//
// Example: `selecting stock omp "/home/u/.local/bin/omp": no such file or directory`.
func (e SelectionError) Error() string {
	return "selecting stock omp " + strconv.Quote(e.Path) + ": " + e.Err.Error()
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrNotExist).
func (e SelectionError) Unwrap() error {
	return e.Err
}

// ModifiedError is a pinned executable whose open file no longer has the pinned identity, size, mtime or
// executable mode.
//
// Example: ModifiedError{Path: "/home/u/.local/bin/omp"}.
type ModifiedError struct {
	Path string
	// Err is the cause when the open file could not be read; nil for a detected change.
	Err error
}

// Error names the path and the cause.
//
// Example: `pinned stock omp "/home/u/.local/bin/omp" was modified`.
func (e ModifiedError) Error() string {
	if e.Err != nil {
		return "pinned stock omp " + strconv.Quote(e.Path) + " cannot be read: " + e.Err.Error()
	}
	return "pinned stock omp " + strconv.Quote(e.Path) + " was modified"
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, os.ErrClosed).
func (e ModifiedError) Unwrap() error {
	return e.Err
}

// Select opens path's current executable once and pins it.
//
// Example: b, err := Select("/home/u/.local/bin/omp").
func Select(path string) (*Binding, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, SelectionError{Path: path, Err: err}
	}
	b, err := from(f, path)
	if err != nil {
		return nil, errors.Join(SelectionError{Path: path, Err: err}, f.Close())
	}
	return b, nil
}

// from pins the already open executable f, selected from path, at its current state; the binding owns f.
//
// Example: b, err := from(f, "/home/u/.local/bin/omp").
func from(
	f *os.File,
	path string,
) (*Binding, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	id, ok := identityOf(info)
	if !ok {
		return nil, ModifiedError{Path: path}
	}
	return &Binding{Path: path, file: f, id: id}, nil
}

// Check reports whether the open file is still the pinned executable; the path is not consulted.
//
// Example: if err := b.Check(); err != nil { do not credit }.
func (b *Binding) Check() error {
	info, err := b.file.Stat()
	if err != nil {
		return ModifiedError{Path: b.Path, Err: err}
	}
	if id, ok := identityOf(info); !ok || id != b.id {
		return ModifiedError{Path: b.Path}
	}
	return nil
}

// Command returns a command that execs exactly the pinned file with args, through the descriptor the child gets
// as AnchoredFD; argv[0] stays b.Path. It checks the pinned file first.
//
// Example: cmd, err := b.Command(ctx, "--mode", "rpc").
func (b *Binding) Command(
	ctx context.Context,
	args ...string,
) (*exec.Cmd, error) {
	if err := b.Check(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/fd/"+strconv.Itoa(AnchoredFD), args...)
	cmd.Args[0] = b.Path
	cmd.ExtraFiles = []*os.File{b.file}
	return cmd, nil
}

// File returns the pinned open file, for handing to a child that execs it itself.
//
// Example: cmd.ExtraFiles = []*os.File{b.File()}.
func (b *Binding) File() *os.File {
	return b.file
}

// Close releases the pinned descriptor; a nil binding is a no-op.
//
// Example: defer b.Close().
func (b *Binding) Close() error {
	if b == nil {
		return nil
	}
	return b.file.Close()
}

// Same reports whether b and o pin the same file version; a nil binding is the same as nothing.
//
// Example: if !sel.Same(s.stock) { query sel too }.
func (b *Binding) Same(o *Binding) bool {
	return b != nil && o != nil && b.id == o.id
}

// Witness writes the pinned version as a fixed-field record, dev:ino:size:mtime-ns, for a child that adopts the
// same open file.
//
// Example: "2049:12:1000:1765000000000000000".
func (b *Binding) Witness() string {
	return strconv.FormatUint(b.id.Dev, 10) + ":" + strconv.FormatUint(b.id.Ino, 10) + ":" +
		strconv.FormatInt(b.id.Size, 10) + ":" + strconv.FormatInt(b.id.ModNs, 10)
}

// Adopt takes over an inherited open executable f, selected from path by a parent whose Witness is witness, and
// checks it against that witness rather than taking its current state as the baseline; the binding owns f.
//
// Example: b, err := Adopt(os.NewFile(AnchoredFD, path), path, witness).
func Adopt(
	f *os.File,
	path string,
	witness string,
) (*Binding, error) {
	var id identity
	fields := strings.Split(witness, ":")
	if len(fields) != 4 {
		return nil, WitnessError{Witness: witness}
	}
	var errs [4]error
	id.Dev, errs[0] = strconv.ParseUint(fields[0], 10, 64)
	id.Ino, errs[1] = strconv.ParseUint(fields[1], 10, 64)
	id.Size, errs[2] = strconv.ParseInt(fields[2], 10, 64)
	id.ModNs, errs[3] = strconv.ParseInt(fields[3], 10, 64)
	if err := errors.Join(errs[:]...); err != nil {
		return nil, WitnessError{Witness: witness}
	}
	b := &Binding{Path: path, file: f, id: id}
	if err := b.Check(); err != nil {
		return nil, err
	}
	return b, nil
}

// WitnessError is a witness that is not a dev:ino:size:mtime-ns record.
//
// Example: WitnessError{Witness: "x"}.
type WitnessError struct {
	Witness string
}

// Error quotes the witness.
//
// Example: `invalid stock witness "x"`.
func (e WitnessError) Error() string {
	return "invalid stock witness " + strconv.Quote(e.Witness)
}
