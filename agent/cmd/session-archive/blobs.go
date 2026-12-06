package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/facebookincubator/go-belt/tool/logger"
)

// Blob preservation exists because `omp gc` unlinks every blob that nothing under the sessions root references:
// once a session leaves the sessions root, its images would be swept unless the backup holds them too.

const (
	// blobRefPrefix starts every blob reference omp writes.
	//
	// Example: "blob:sha256:<64 hex>".
	blobRefPrefix = "blob:sha256:"
	// blobHashLen is the hex length of a blob's sha256.
	//
	// Example: len("0027471026...") is 64.
	blobHashLen = 64
	// blobHexDigits is the lowercase hex range a blob hash is written in; references also accept uppercase.
	//
	// Example: "[" + blobHexDigits + "]" matches "a" and "7".
	blobHexDigits = "a-f0-9"
	// blobRefLen is the byte length of one blob reference: the prefix plus the hash. Every blobRefPattern match is
	// exactly this long, because the pattern folds only ASCII case.
	//
	// Example: len("blob:sha256:<64 hex>") is 76.
	blobRefLen = len(blobRefPrefix) + blobHashLen
	// blobScanCarry is how many bytes each scan chunk carries into the next: one reference plus the byte before it,
	// so a reference cut by a chunk boundary is matched whole, with both of its word boundaries visible.
	//
	// Example: 77.
	blobScanCarry = blobRefLen + 1
	// blobScanChunk is how many new bytes each scan step reads; the scan holds only this plus blobScanCarry.
	//
	// Example: a 115 MB journal is scanned in 110 steps of 1 MiB.
	blobScanChunk = 1 << 20
)

// blobRefPattern is omp's scan pattern for blob references in session file bytes. Like omp it folds only ASCII
// case (no (?i), which would also match "ſ" for "s" and change the match length the chunked scan relies on).
//
// Example: "blob:sha256:<64 hex>" or "BLOB:SHA256:<64 HEX>" inside an image content part.
var blobRefPattern = regexp.MustCompile(`\b` + asciiFoldPattern(blobRefPrefix) + `([` + blobHexDigits +
	strings.ToUpper(blobHexDigits) + `]{` + strconv.Itoa(blobHashLen) + `})\b`)

// blobNamePattern is omp's blob-store name pattern: the content sha256, optionally with an extension.
//
// Example: "<64 hex>" and "<64 hex>.png" name one blob.
var blobNamePattern = regexp.MustCompile(`^([` + blobHexDigits + `]{` + strconv.Itoa(blobHashLen) +
	`})(?:\.[A-Za-z0-9][A-Za-z0-9._-]{0,31})?$`)

// asciiFoldPattern returns a regexp source matching s literally except for ASCII letter case.
//
// Example: asciiFoldPattern("ab:") is "[aA][bB]:".
func asciiFoldPattern(s string) string {
	var b strings.Builder
	for _, c := range s {
		lower, upper := strings.ToLower(string(c)), strings.ToUpper(string(c))
		switch {
		case c < 0x80 && lower != upper:
			b.WriteString("[" + lower + upper + "]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// BlobHash is the lowercase hex sha256 that names a blob.
//
// Example: BlobHash("0027471026...").
type BlobHash string

// blobNameHash returns the hash a blob-store name carries; it is the only parser of blob names.
//
// Example: blobNameHash("<h>.png") is (<h>, true); blobNameHash("notes") is ("", false).
func blobNameHash(name string) (BlobHash, bool) {
	m := blobNamePattern.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	return BlobHash(m[1]), true
}

// blobRefs returns every blob hash referenced by regular files among paths' trees, streaming each file in
// fixed-size chunks.
//
// Example: refs, err := blobRefs([]string{"/s/p/x.jsonl", "/s/p/x"}).
func blobRefs(paths []string) (map[BlobHash]struct{}, error) {
	refs := map[BlobHash]struct{}{}
	for _, root := range paths {
		if err := addTreeBlobRefs(root, refs); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// addTreeBlobRefs adds the blob hashes referenced by every regular file in root's tree to refs.
//
// Example: err := addTreeBlobRefs("/s/p/x", refs).
func addTreeBlobRefs(
	root string,
	refs map[BlobHash]struct{},
) error {
	var c entryCollector
	if err := filepath.WalkDir(root, c.visit); err != nil {
		return err
	}
	for _, e := range c.entries {
		if !e.Info.Mode().IsRegular() {
			continue
		}
		if err := addFileBlobRefs(e.Path, refs); err != nil {
			return err
		}
	}
	return nil
}

// addFileBlobRefs adds the blob hashes referenced in file path to refs.
//
// The scan is chunked rather than line by line: any session file over the size limit is a target, and a file
// without newlines must not be read into memory whole.
//
// Example: err := addFileBlobRefs("/s/p/x.jsonl", refs).
func addFileBlobRefs(
	path string,
	refs map[BlobHash]struct{},
) (_err error) {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer closeJoin(&_err, f)
	return addReaderBlobRefs(f, blobScanChunk, refs)
}

// addReaderBlobRefs adds every blobRefPattern match in r to refs, reading chunk bytes at a time and carrying the
// last blobScanCarry bytes into the next step; the result equals a whole-input scan. A match is decided only where
// both of its boundary bytes are visible: one that touches the buffer's end before EOF is decided next step (it then
// starts after the first carried byte), and one that starts at the first carried byte was decided the step before.
// A chunk smaller than blobScanCarry is a ScanChunkError.
//
// Example: err := addReaderBlobRefs(f, blobScanChunk, refs).
func addReaderBlobRefs(
	r io.Reader,
	chunk int,
	refs map[BlobHash]struct{},
) error {
	if chunk < blobScanCarry {
		return ScanChunkError{Chunk: chunk}
	}
	buf := make([]byte, blobScanCarry+chunk)
	carried := 0
	for {
		n, err := io.ReadFull(r, buf[carried:carried+chunk])
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		default:
			return err
		}
		data := buf[:carried+n]
		for _, m := range blobRefPattern.FindAllSubmatchIndex(data, -1) {
			decidedBefore := carried > 0 && m[0] == 0
			undecided := m[1] == len(data) && err == nil
			if !decidedBefore && !undecided {
				refs[BlobHash(strings.ToLower(string(data[m[2]:m[3]])))] = struct{}{}
			}
		}
		if err != nil {
			return nil
		}
		carried = copy(buf, data[len(data)-blobScanCarry:])
	}
}

// ScanChunkError is a scan chunk size below blobScanCarry, which could not hold a reference cut by a boundary.
//
// Example: ScanChunkError{Chunk: 16}.
type ScanChunkError struct {
	Chunk int
}

// Error names the chunk size and the minimum.
//
// Example: "blob scan chunk 16 is below the carry of 77 bytes".
func (e ScanChunkError) Error() string {
	return "blob scan chunk " + strconv.Itoa(e.Chunk) + " is below the carry of " + strconv.Itoa(blobScanCarry) +
		" bytes"
}

// blobStoreNames indexes the blob store's names by hash, each hash's names sorted with the bare hash first. A
// missing blob store is normal (omp has stored no blob yet): no names.
//
// Example: names, err := blobStoreNames(s.Blobs); names[h] is ["<h>", "<h>.png"].
func blobStoreNames(blobs string) (map[BlobHash][]string, error) {
	entries, err := os.ReadDir(blobs)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	default:
		return nil, err
	}
	names := map[BlobHash][]string{}
	for _, e := range entries {
		h, ok := blobNameHash(e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		names[h] = append(names[h], e.Name())
	}
	for h := range names {
		slices.Sort(names[h])
	}
	return names, nil
}

// preserveBlobs makes the backup hold every blob that the files in paths reference, before those bytes leave the
// sessions root, and returns how many blob names it preserved (or, in dry-run, would preserve). A referenced hash
// absent from the blob store is a Warn; any other failure is returned and the caller must not move the files.
//
// Example: n, err := a.preserveBlobs(ctx, g.Members).
func (a Archiver) preserveBlobs(
	ctx context.Context,
	paths []string,
) (int, error) {
	refs, err := blobRefs(paths)
	if err != nil || len(refs) == 0 {
		return 0, err
	}
	names, err := blobStoreNames(a.Store.Blobs)
	if err != nil {
		return 0, BlobError{Step: listingBlobsStep, Err: err}
	}
	preserved := 0
	for _, h := range slices.Sorted(maps.Keys(refs)) {
		hashNames := names[h]
		if len(hashNames) == 0 {
			logger.Warnf(ctx, "referenced blob %s is not in the blob store %q; nothing to preserve", h, a.Store.Blobs)
			continue
		}
		preserved += len(hashNames)
		if a.DryRun {
			continue
		}
		if err := a.preserveBlob(hashNames); err != nil {
			return 0, err
		}
	}
	return preserved, nil
}

// preserveBlob links a hash's first blob-store name into the backup (a verified copy across filesystems) and each
// further name to that backup copy, never adding a name that already exists.
//
// Example: err := a.preserveBlob([]string{"<h>", "<h>.png"}).
func (a Archiver) preserveBlob(names []string) error {
	first := a.Store.BlobBackupPath(names[0])
	if err := a.Mover.PreserveBlob(filepath.Join(a.Store.Blobs, names[0]), first); err != nil {
		return BlobError{Step: preservingBlobStep, Name: names[0], Err: err}
	}
	for _, name := range names[1:] {
		if err := a.Mover.PreserveBlob(first, a.Store.BlobBackupPath(name)); err != nil {
			return BlobError{Step: preservingBlobStep, Name: name, Err: err}
		}
	}
	return nil
}

// BlobStep names a blob-preservation step.
//
// Example: preservingBlobStep.String() is "preserving blob".
type BlobStep int

const (
	// listingBlobsStep is listing the blob store.
	//
	// Example: BlobError{Step: listingBlobsStep, Err: err}.
	listingBlobsStep BlobStep = iota
	// preservingBlobStep is preserving one blob-store name.
	//
	// Example: BlobError{Step: preservingBlobStep, Name: "<h>", Err: err}.
	preservingBlobStep
)

// String names the step as messages show it.
//
// Example: listingBlobsStep.String() is "listing blob store".
func (o BlobStep) String() string {
	switch o {
	case listingBlobsStep:
		return "listing blob store"
	case preservingBlobStep:
		return "preserving blob"
	default:
		return "BlobStep(" + strconv.Itoa(int(o)) + ")"
	}
}

// BlobError is a failed blob-preservation step: Step names it, Name the blob-store name (preservingBlobStep only),
// Err the cause.
//
// Example: BlobError{Step: preservingBlobStep, Name: "<h>.png", Err: fs.ErrPermission}.
type BlobError struct {
	Step BlobStep
	Name string
	Err  error
}

// Error formats the step, the name and the cause.
//
// Example: "preserving blob <h>.png: permission denied".
func (e BlobError) Error() string {
	switch e.Step {
	case preservingBlobStep:
		return e.Step.String() + " " + e.Name + ": " + e.Err.Error()
	case listingBlobsStep:
		return e.Step.String() + ": " + e.Err.Error()
	default:
		return e.Step.String() + ": " + e.Err.Error()
	}
}

// Unwrap returns the cause.
//
// Example: errors.Is(err, fs.ErrPermission).
func (e BlobError) Unwrap() error {
	return e.Err
}
