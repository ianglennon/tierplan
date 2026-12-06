// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
