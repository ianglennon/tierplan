// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwiretest_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/scantest"
)

// TestFixtureBlobDescribesItself checks the digest, the size and the facts the Blob
// carries against the bytes and the committed fixture.
func TestFixtureBlobDescribesItself(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	sum := sha256.Sum256(blob.Bytes)
	if want := "sha256:" + hex.EncodeToString(sum[:]); blob.Digest != want {
		t.Errorf("Digest = %s, want %s", blob.Digest, want)
	}
	if blob.Size != int64(len(blob.Bytes)) {
		t.Errorf("Size = %d, want len(Bytes) = %d", blob.Size, len(blob.Bytes))
	}
	meta, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if !blob.UpdatedAt.Equal(meta.UpdatedAt) || blob.Schema != meta.Version {
		t.Errorf("UpdatedAt = %v and Schema = %d, want %v and %d", blob.UpdatedAt, blob.Schema, meta.UpdatedAt, meta.Version)
	}
	db, _ := dbwiretest.FixtureDB(t)
	if blob.UnpackedBytes != int64(len(db)) {
		t.Errorf("UnpackedBytes = %d, want %d", blob.UnpackedBytes, len(db))
	}
}

// TestBuildBlobIsDeterministic: the same options give the same bytes, so a digest in one
// test is the digest in the next.
func TestBuildBlobIsDeterministic(t *testing.T) {
	t.Parallel()
	o := dbwiretest.Options{UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), PadDBTo: 100000}
	if a, b := dbwiretest.BuildBlob(t, o), dbwiretest.BuildBlob(t, o); !bytes.Equal(a.Bytes, b.Bytes) || a.Digest != b.Digest {
		t.Error("two builds of the same options differ")
	}
}

type tarEntry struct {
	Name     string
	Typeflag byte
	Size     int64
}

// entries lists the tar entries of a blob, and the bytes after the gzip member.
func entries(t *testing.T, b []byte) (list []tarEntry, files map[string][]byte) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	files = map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return list, files
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		list = append(list, tarEntry{hdr.Name, hdr.Typeflag, hdr.Size})
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar body: %v", err)
		}
		if _, dup := files[hdr.Name]; !dup {
			files[hdr.Name] = body
		}
	}
}

// TestBuildBlobOptionsBreakExactlyOneThing reads each variant back and checks it is the
// thing its option names, so a refusal test cannot pass on a blob that is wrong in some
// other way.
func TestBuildBlobOptionsBreakExactlyOneThing(t *testing.T) {
	t.Parallel()
	const dbSize, metaName, dbName = 65536, "metadata.json", "trivy.db"
	reg := byte(tar.TypeReg)
	cases := []struct {
		name string
		opts dbwiretest.Options
		want []tarEntry // nil: skip
	}{
		{"the fixture", dbwiretest.Options{}, []tarEntry{{dbName, reg, dbSize}, {metaName, reg, 105}}},
		{"an extra entry", dbwiretest.Options{Extra: "README"}, []tarEntry{{dbName, reg, dbSize}, {metaName, reg, 105}, {"README", reg, 5}}},
		{"a symlink", dbwiretest.Options{Symlink: true}, []tarEntry{{dbName, tar.TypeSymlink, 0}, {metaName, reg, 105}}},
		{"a directory", dbwiretest.Options{Directory: true}, []tarEntry{{"layer/", tar.TypeDir, 0}, {dbName, reg, dbSize}, {metaName, reg, 105}}},
		{"two trivy.db", dbwiretest.Options{DuplicateDB: true}, []tarEntry{{dbName, reg, dbSize}, {dbName, reg, dbSize}, {metaName, reg, 105}}},
		{"no metadata", dbwiretest.Options{OmitMetadata: true}, []tarEntry{{dbName, reg, dbSize}}},
		{"other names", dbwiretest.Options{DBName: "../trivy.db", MetadataName: "./metadata.json"}, []tarEntry{{"../trivy.db", reg, dbSize}, {"./metadata.json", reg, 105}}},
		{"a padded DB", dbwiretest.Options{PadDBTo: 200000}, []tarEntry{{dbName, reg, 200000}, {metaName, reg, 105}}},
		{"a cut DB", dbwiretest.Options{CutDBTo: 12288}, []tarEntry{{dbName, reg, 12288}, {metaName, reg, 105}}},
		{"raw metadata", dbwiretest.Options{MetadataRaw: []byte("xyz")}, []tarEntry{{dbName, reg, dbSize}, {metaName, reg, 3}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			blob := dbwiretest.BuildBlob(t, c.opts)
			got, _ := entries(t, blob.Bytes)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("entries = %v, want %v", got, c.want)
			}
		})
	}

	t.Run("flipped checksums change only the checksums", func(t *testing.T) {
		t.Parallel()
		_, files := entries(t, dbwiretest.BuildBlob(t, dbwiretest.Options{FlipMetaChecksums: true}).Bytes)
		fixture, _ := dbwiretest.FixtureDB(t)
		var diff []int
		for i, b := range files[dbName] {
			if b != fixture[i] {
				diff = append(diff, i)
			}
		}
		if !reflect.DeepEqual(diff, []int{72, 4096 + 72}) {
			t.Errorf("bytes changed at %v, want the two checksum bytes 72 and %d", diff, 4096+72)
		}
	})
	t.Run("version and time reach the metadata", func(t *testing.T) {
		t.Parallel()
		at := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
		blob := dbwiretest.BuildBlob(t, dbwiretest.Options{Version: 3, UpdatedAt: at})
		_, files := entries(t, blob.Bytes)
		want := `{"Version":3,"NextUpdate":"2026-12-02T06:00:00Z","UpdatedAt":"2026-12-01T06:00:00Z"}`
		if string(files[metaName]) != want {
			t.Errorf("metadata.json = %s, want %s", files[metaName], want)
		}
		if blob.Schema != 3 || !blob.UpdatedAt.Equal(at) {
			t.Errorf("Blob says schema %d and %v, want 3 and %v", blob.Schema, blob.UpdatedAt, at)
		}
	})
	t.Run("trailing and cut bytes describe the final blob", func(t *testing.T) {
		t.Parallel()
		plain := dbwiretest.FixtureBlob(t)
		trail := dbwiretest.BuildBlob(t, dbwiretest.Options{TrailingBytes: []byte("xx")})
		if !bytes.Equal(trail.Bytes, append(append([]byte(nil), plain.Bytes...), 'x', 'x')) || trail.Size != plain.Size+2 || trail.Digest == plain.Digest {
			t.Error("TrailingBytes did not append to the blob and describe the result")
		}
		short := dbwiretest.BuildBlob(t, dbwiretest.Options{CutBlobAt: 50})
		if !bytes.Equal(short.Bytes, plain.Bytes[:50]) || short.Size != 50 {
			t.Error("CutBlobAt did not cut the blob and describe the result")
		}
	})
}
