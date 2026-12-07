// Package stockbuild binds one stock omp executable file version for the life of a hosted session: the generation,
// the archive verifier and every successor run that exact file, checked by device, inode, size, mtime and ctime, and
// each exec goes through a descriptor opened and checked first, so a concurrent `omp update` that replaces the file
// cannot slip a different build into a launch. A changed or unprovable executable is a distinct failure, never a
// verification result; nothing is copied or installed, so updates stay free to roll forward.
package stockbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	// anchoredFD is the descriptor number the checked executable has in the child (the first ExtraFiles slot).
	//
	// Example: /proc/self/fd/3.
	anchoredFD = 3

	// versionSeparator joins a build's fields in its text form.
	//
	// Example: "2049:12:1000:1765000000000000000:1765000000000000000".
	versionSeparator = ":"
)

// Build is one executable file version.
//
// Example: b, err := Bind("/home/u/.local/bin/omp").
type Build struct {
	Path    string
	Dev     uint64
	Ino     uint64
	Size    int64
	ModNs   int64
	CtimeNs int64
}

// ChangedError is an executable that is no longer the bound build, or cannot be shown to be.
//
// Example: ChangedError{Path: "/home/u/.local/bin/omp", Err: err}.
type ChangedError struct {
	Path string
	// Err is the cause when the file could not be read; nil for a different version.
	Err error
}

// Error names the path and the cause.
//
// Example: `stock omp "/home/u/.local/bin/omp" is not the bound build`.
func (e ChangedError) Error() string {
	if e.Err != nil {
		return "stock omp " + strconv.Quote(e.Path) + " cannot be checked: " + e.Err.Error()
	}
	return "stock omp " + strconv.Quote(e.Path) + " is not the bound build"
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrNotExist).
func (e ChangedError) Unwrap() error {
	return e.Err
}

// of returns the build of path's regular file described by info.
//
// Example: b, ok := of(path, info).
func of(
	path string,
	info os.FileInfo,
) (Build, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return Build{}, false
	}
	return Build{
		Path: path, Dev: st.Dev, Ino: st.Ino, Size: st.Size,
		ModNs: st.Mtim.Nano(), CtimeNs: st.Ctim.Nano(),
	}, true
}

// Bind records path's current executable version.
//
// Example: b, err := Bind("/home/u/.local/bin/omp").
func Bind(path string) (Build, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Build{}, ChangedError{Path: path, Err: err}
	}
	b, ok := of(path, info)
	if !ok {
		return Build{}, ChangedError{Path: path, Err: errors.New("not a regular file")}
	}
	return b, nil
}

// Check reports whether the file at b.Path is still b.
//
// Example: if err := b.Check(); err != nil { do not cut }.
func (b Build) Check() error {
	now, err := Bind(b.Path)
	switch {
	case err != nil:
		return err
	case now != b:
		return ChangedError{Path: b.Path}
	default:
		return nil
	}
}

// String returns b's version fields in the form Parse reads.
//
// Example: "2049:12:1000:1765000000000000000:1765000000000000000".
func (b Build) String() string {
	return strings.Join([]string{
		strconv.FormatUint(b.Dev, 10), strconv.FormatUint(b.Ino, 10), strconv.FormatInt(b.Size, 10),
		strconv.FormatInt(b.ModNs, 10), strconv.FormatInt(b.CtimeNs, 10),
	}, versionSeparator)
}

// Parse reads the build of path from text written by String.
//
// Example: b, err := Parse("/home/u/.local/bin/omp", "2049:12:1000:1:1").
func Parse(
	path string,
	text string,
) (Build, error) {
	f := strings.Split(text, versionSeparator)
	if len(f) != 5 {
		return Build{}, fmt.Errorf("stock build %q: want dev:ino:size:mtime-ns:ctime-ns", text)
	}
	dev, e1 := strconv.ParseUint(f[0], 10, 64)
	ino, e2 := strconv.ParseUint(f[1], 10, 64)
	size, e3 := strconv.ParseInt(f[2], 10, 64)
	mod, e4 := strconv.ParseInt(f[3], 10, 64)
	ctime, e5 := strconv.ParseInt(f[4], 10, 64)
	if err := errors.Join(e1, e2, e3, e4, e5); err != nil {
		return Build{}, fmt.Errorf("stock build %q: %w", text, err)
	}
	return Build{Path: path, Dev: dev, Ino: ino, Size: size, ModNs: mod, CtimeNs: ctime}, nil
}

// Command returns a command that runs exactly b with args: it opens b.Path, checks the open file is b, and has the
// child exec that descriptor, so a replacement after the check cannot run instead; argv[0] stays b.Path. Call
// release once the command started (or failed to).
//
// Example: cmd, release, err := b.Command(ctx, "--mode", "rpc"); defer release().
func (b Build) Command(
	ctx context.Context,
	args ...string,
) (*exec.Cmd, func() error, error) {
	f, err := os.Open(b.Path)
	if err != nil {
		return nil, nil, ChangedError{Path: b.Path, Err: err}
	}
	info, err := f.Stat()
	if err != nil {
		return nil, nil, errors.Join(ChangedError{Path: b.Path, Err: err}, f.Close())
	}
	if now, ok := of(b.Path, info); !ok || now != b {
		return nil, nil, errors.Join(ChangedError{Path: b.Path}, f.Close())
	}
	cmd := exec.CommandContext(ctx, "/proc/self/fd/"+strconv.Itoa(anchoredFD), args...)
	cmd.Args[0] = b.Path
	cmd.ExtraFiles = []*os.File{f}
	return cmd, f.Close, nil
}
