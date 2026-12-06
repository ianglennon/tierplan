// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/ianglennon/tierplan/proto/dbwire"
)

const (
	// partSuffix marks a blob that is still being written; no reader ever opens one.
	partSuffix = ".part"
	// blobSuffix is the name a finished blob has: <hex>.tar.gz.
	blobSuffix = ".tar.gz"
)

// storage is the blob directory: <dir>/<schema>/<hex>.tar.gz. Every path is built from an integer schema and a
// digest that passed dbwire.ValidDigest, so nothing a registry says can name a file outside it.
type storage struct {
	dir string
}

func (s storage) schemaDir(schema int) string { return filepath.Join(s.dir, strconv.Itoa(schema)) }

// hexOf returns the 64 hex digits of a valid "sha256:<hex>" digest.
func hexOf(digest string) (string, error) {
	if !dbwire.ValidDigest(digest) {
		return "", fmt.Errorf("vulndb: %q is not a sha256 digest", digest)
	}
	return strings.TrimPrefix(digest, "sha256:"), nil
}

// blobPath is where the finished blob of digest lives.
func (s storage) blobPath(schema int, digest string) (string, error) {
	h, err := hexOf(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.schemaDir(schema), h+blobSuffix), nil
}

// part is a blob being written. Commit makes it a blob; Abort removes it. Exactly one of them ends its life,
// and Abort after Commit does nothing.
type part struct {
	f     *os.File
	tmp   string
	final string
	dir   string
	n     int64
	done  bool
}

// Begin creates <dir>/<schema>/<hex>.tar.gz.part (mode 0600, in a 0700 directory) for the blob digest names.
func (s storage) Begin(schema int, digest string) (*part, error) {
	final, err := s.blobPath(schema, digest)
	if err != nil {
		return nil, err
	}
	dir := s.schemaDir(schema)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("vulndb: make the blob directory: %w", err)
	}
	tmp := final + partSuffix
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: built from an integer and a validated digest under the data directory
	if err != nil {
		return nil, fmt.Errorf("vulndb: start the blob file: %w", err)
	}
	return &part{f: f, tmp: tmp, final: final, dir: dir}, nil
}

// Write appends to the part.
func (p *part) Write(b []byte) (int, error) {
	n, err := p.f.Write(b)
	p.n += int64(n)
	return n, err
}

// Written is how many bytes the part holds.
func (p *part) Written() int64 { return p.n }

// Commit fsyncs the file, renames it to its final name and fsyncs the directory, so the blob is whole on disk
// before anything names it. On an error the part is removed.
func (p *part) Commit() error {
	if p.done {
		return errors.New("vulndb: the blob file is already finished")
	}
	p.done = true
	if err := p.f.Sync(); err != nil {
		_ = p.f.Close()
		_ = os.Remove(p.tmp)
		return fmt.Errorf("vulndb: sync the blob file: %w", err)
	}
	if err := p.f.Close(); err != nil {
		_ = os.Remove(p.tmp)
		return fmt.Errorf("vulndb: close the blob file: %w", err)
	}
	if err := os.Rename(p.tmp, p.final); err != nil {
		_ = os.Remove(p.tmp)
		return fmt.Errorf("vulndb: name the blob file: %w", err)
	}
	return syncDir(p.dir)
}

// Abort closes and deletes the part.
func (p *part) Abort() {
	if p.done {
		return
	}
	p.done = true
	_ = p.f.Close()
	_ = os.Remove(p.tmp)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the blob directory this package made
	if err != nil {
		return fmt.Errorf("vulndb: open the blob directory: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("vulndb: sync the blob directory: %w", err)
	}
	return nil
}

// The preflight wants room for the blob written once more beside the one kept for rollback, with a margin
// for the state database and the rest of the volume's users.
const (
	spaceMargin = 256 << 20
	// maxBlobSize is the largest compressed blob the mirror takes: the unpacked cap of the verifier, because a
	// gzip of a DB is never larger than the DB by much.
	maxBlobSize = 8 << 30
)

// freeBytes is the default free-space reader: the bytes an unprivileged writer may still use.
func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec // G115: free-block counts are never negative
}

// Preflight refuses a blob of size bytes the volume has no room for: free space must be at least 2 × size +
// 256 MiB (D-17). It creates the schema directory so the volume asked about is the one the blob goes to. free
// nil means statfs. The refusals are *dbwire.VerifyError with no_space or size_out_of_band.
func (s storage) Preflight(schema int, size int64, free func(string) (uint64, error)) error {
	if size <= 0 || size > maxBlobSize {
		return &dbwire.VerifyError{Code: dbwire.ErrSizeOutOfBand, Detail: fmt.Sprintf("the offered blob is %d bytes, over the %d the mirror takes", size, int64(maxBlobSize))}
	}
	dir := s.schemaDir(schema)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("vulndb: make the blob directory: %w", err)
	}
	if free == nil {
		free = freeBytes
	}
	have, err := free(dir)
	if err != nil {
		return fmt.Errorf("vulndb: read the free space: %w", err)
	}
	need := uint64(size)*2 + spaceMargin //nolint:gosec // G115: size is positive and at most maxBlobSize
	if have < need {
		return &dbwire.VerifyError{Code: dbwire.ErrNoSpace, Detail: fmt.Sprintf("the blob needs %d bytes free (twice its %d and 256 MiB), the volume has %d", need, size, have)}
	}
	return nil
}

// Prune deletes every .part and every finished blob of schema except those whose digest is in keep.
func (s storage) Prune(schema int, keep ...string) error {
	return s.prune(schema, func(hex string) bool {
		return slices.ContainsFunc(keep, func(d string) bool { return strings.TrimPrefix(d, "sha256:") == hex && d != "" })
	}, true)
}

// prune removes the .part files of schema and, when blobs is set, the finished blobs kept says no to.
func (s storage) prune(schema int, kept func(hex string) bool, blobs bool) error {
	ents, err := os.ReadDir(s.schemaDir(schema))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vulndb: read the blob directory: %w", err)
	}
	var errs []error
	for _, e := range ents {
		name := e.Name()
		switch {
		case e.IsDir():
		case strings.HasSuffix(name, partSuffix):
			errs = append(errs, removeIfThere(filepath.Join(s.schemaDir(schema), name)))
		case blobs && strings.HasSuffix(name, blobSuffix) && !kept(strings.TrimSuffix(name, blobSuffix)):
			errs = append(errs, removeIfThere(filepath.Join(s.schemaDir(schema), name)))
		}
	}
	return errors.Join(errs...)
}

func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("vulndb: remove %s: %w", filepath.Base(path), err)
	}
	return nil
}

// Sweep clears every numeric schema directory under the root, except the ones busy names: .part files always,
// and finished blobs for a schema that has an entry in keep (the digests its row holds). A schema with no entry
// keeps its blobs.
func (s storage) Sweep(keep map[int][]string, busy func(schema int) bool) error {
	ents, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("vulndb: read the blob root: %w", err)
	}
	var errs []error
	for _, e := range ents {
		schema, err := strconv.Atoi(e.Name())
		if !e.IsDir() || err != nil || schema < 0 || (busy != nil && busy(schema)) {
			continue
		}
		digests, tracked := keep[schema]
		errs = append(errs, s.prune(schema, func(hex string) bool {
			return slices.ContainsFunc(digests, func(d string) bool { return d != "" && strings.TrimPrefix(d, "sha256:") == hex })
		}, tracked))
	}
	return errors.Join(errs...)
}
