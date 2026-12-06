// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package dbwiretest builds Trivy DB layer blobs for tests: the fixture DB packed the
// way the upstream layer is packed (a gzip of a tar holding trivy.db and then
// metadata.json), and every hostile variant the verifier must refuse. It depends on the
// standard library and proto/scantest only, so the server, the agent and the scanner
// wrapper tests all use it.
package dbwiretest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scantest"
)

// Blob is a built layer and what a correct reader learns from it.
type Blob struct {
	// Bytes is the compressed layer, the content of the OCI blob.
	Bytes []byte
	// Digest is "sha256:<64 hex>" of Bytes and Size is len(Bytes).
	Digest string
	Size   int64
	// UpdatedAt and Schema are the metadata.json the blob was built with.
	UpdatedAt time.Time
	Schema    int
	// UnpackedBytes is the size of trivy.db inside the blob.
	UnpackedBytes int64
}

// Options asks BuildBlob for a variant of the fixture blob. The zero Options is the
// fixture blob itself.
type Options struct {
	// UpdatedAt replaces the build time in metadata.json; NextUpdate follows it by 24
	// hours. Zero keeps the fixture's.
	UpdatedAt time.Time
	// Version replaces the schema in metadata.json. Zero keeps the fixture's.
	Version int

	// The rest each break exactly one thing in an otherwise well-formed gzip and tar.

	// Extra adds a third regular file with this name after metadata.json.
	Extra string
	// Symlink makes the trivy.db entry a symbolic link to /etc/passwd, with no content.
	Symlink bool
	// DBName and MetadataName replace the names of the two entries ("../trivy.db",
	// "./trivy.db"). Empty keeps the real name.
	DBName, MetadataName string
	// Directory puts a directory entry before trivy.db.
	Directory bool
	// DuplicateDB writes the trivy.db entry twice.
	DuplicateDB bool
	// OmitMetadata leaves metadata.json out.
	OmitMetadata bool
	// MetadataRaw replaces the content of metadata.json, as given.
	MetadataRaw []byte
	// FlipMetaChecksums corrupts the checksum of both bbolt meta pages in trivy.db.
	FlipMetaChecksums bool
	// CutDBTo keeps only the first CutDBTo bytes of trivy.db. Zero keeps all of it.
	CutDBTo int
	// PadDBTo appends zero bytes to trivy.db until it is PadDBTo bytes long. Zero, or a
	// size below the DB's own, adds nothing.
	PadDBTo int
	// TrailingBytes follows the gzip member in the blob.
	TrailingBytes []byte
	// CutBlobAt keeps only the first CutBlobAt bytes of the finished blob. Zero keeps
	// all of it.
	CutBlobAt int
}

// FixtureDB returns the files of the committed fixture DB: trivy.db (64 KiB, page size
// 4096) and its metadata.json.
func FixtureDB(t testing.TB) (db, metadata []byte) {
	t.Helper()
	dir := t.TempDir()
	if err := scantest.WriteScannerCache(dir); err != nil {
		t.Fatalf("dbwiretest: write the fixture cache: %v", err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, "db", name)) //nolint:gosec // G304: a fixed name under a temp directory
		if err != nil {
			t.Fatalf("dbwiretest: read the fixture %s: %v", name, err)
		}
		return b
	}
	return read("trivy.db"), read("metadata.json")
}

// FixtureBlob returns the fixture DB as a layer, in the upstream order: trivy.db, then
// metadata.json.
func FixtureBlob(t testing.TB) Blob {
	t.Helper()
	return BuildBlob(t, Options{})
}

// BuildBlob builds the layer o describes. Each option breaks at most one thing, and the
// gzip and the tar are otherwise well formed. The Blob describes the bytes as built,
// including a cut or a tail, but its UpdatedAt and Schema are those of the metadata the
// blob started from (with the UpdatedAt and Version options applied), even when
// MetadataRaw replaced the file.
func BuildBlob(t testing.TB, o Options) Blob {
	t.Helper()
	db, meta := FixtureDB(t)
	var m struct {
		Version    int       `json:"Version"`
		NextUpdate time.Time `json:"NextUpdate"`
		UpdatedAt  time.Time `json:"UpdatedAt"`
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		t.Fatalf("dbwiretest: parse the fixture metadata: %v", err)
	}
	if !o.UpdatedAt.IsZero() {
		m.UpdatedAt = o.UpdatedAt
		m.NextUpdate = o.UpdatedAt.Add(24 * time.Hour)
	}
	if o.Version != 0 {
		m.Version = o.Version
	}
	if !o.UpdatedAt.IsZero() || o.Version != 0 {
		var err error
		if meta, err = json.Marshal(m); err != nil {
			t.Fatalf("dbwiretest: encode the metadata: %v", err)
		}
	}
	if o.MetadataRaw != nil {
		meta = o.MetadataRaw
	}

	if o.PadDBTo > len(db) {
		db = append(db, make([]byte, o.PadDBTo-len(db))...)
	}
	if o.CutDBTo > 0 && o.CutDBTo < len(db) {
		db = db[:o.CutDBTo]
	}
	if o.FlipMetaChecksums {
		// The checksum of meta page 0 is at offset 72 and that of page 1 one page later.
		pageSize := int(binary.LittleEndian.Uint32(db[pageSizeOffset:]))
		for _, off := range []int{checksumOffset, pageSize + checksumOffset} {
			if off < len(db) {
				db[off] ^= 0xff
			}
		}
	}

	dbEntry := entry{name: pick(o.DBName, "trivy.db"), body: db}
	if o.Symlink {
		dbEntry = entry{name: dbEntry.name, typ: tar.TypeSymlink, link: "/etc/passwd"}
	}
	var files []entry
	if o.Directory {
		files = append(files, entry{name: "layer/", typ: tar.TypeDir})
	}
	files = append(files, dbEntry)
	if o.DuplicateDB {
		files = append(files, dbEntry)
	}
	if !o.OmitMetadata {
		files = append(files, entry{name: pick(o.MetadataName, "metadata.json"), body: meta})
	}
	if o.Extra != "" {
		files = append(files, entry{name: o.Extra, body: []byte("extra")})
	}

	b := pack(t, files)
	b = append(b, o.TrailingBytes...)
	if o.CutBlobAt > 0 && o.CutBlobAt < len(b) {
		b = b[:o.CutBlobAt]
	}
	return describe(b, m.UpdatedAt, m.Version, int64(len(db)))
}

// The offsets of the bbolt meta page fields the builder edits.
const (
	pageSizeOffset = 24
	checksumOffset = 72
)

func pick(override, name string) string {
	if override != "" {
		return override
	}
	return name
}

// entry is one entry of the tar: a regular file unless typ says otherwise.
type entry struct {
	name string
	body []byte
	typ  byte
	link string
}

// pack writes the entries as a tar inside one gzip member.
func pack(t testing.TB, files []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}
		if f.typ != 0 {
			hdr.Typeflag, hdr.Linkname = f.typ, f.link
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("dbwiretest: write the tar header of %s: %v", f.name, err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatalf("dbwiretest: write %s: %v", f.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("dbwiretest: close the tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("dbwiretest: close the gzip: %v", err)
	}
	return buf.Bytes()
}

// describe fills in the digest and size of b.
func describe(b []byte, updatedAt time.Time, schema int, unpacked int64) Blob {
	sum := sha256.Sum256(b)
	return Blob{
		Bytes:         b,
		Digest:        "sha256:" + hex.EncodeToString(sum[:]),
		Size:          int64(len(b)),
		UpdatedAt:     updatedAt,
		Schema:        schema,
		UnpackedBytes: unpacked,
	}
}
