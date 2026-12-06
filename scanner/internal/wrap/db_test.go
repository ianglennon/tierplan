// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/scantest"
)

// dbSchema is the schema the fixture DB has and the scanner reads.
const dbSchema = scantest.TrivyDBSchemaVersion

// treeHash maps every file directly in dir to its sha256, so a test can see that the
// installed DB did not change. A missing directory is an empty map.
func treeHash(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: a path the test built
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		out[e.Name()] = hex.EncodeToString(sum[:])
	}
	return out
}

// putPart writes bytes as the .part of digest, as the receive would have.
func putPart(t *testing.T, te *testEnv, digest string, b []byte) string {
	t.Helper()
	if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
		t.Fatal(err)
	}
	h, err := digestHex(digest)
	if err != nil {
		t.Fatal(err)
	}
	p := partPath(te.Root, h)
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: a path the test built under its own temp directory
		t.Fatal(err)
	}
	return p
}

func stagingEntries(t *testing.T, te *testEnv) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(te.Root, "db", "staging"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestDBReceivePreflightNeedsExactlyPreflightNeed(t *testing.T) {
	blob := dbwiretest.FixtureBlob(t)
	for name, tc := range map[string]struct {
		withDB bool
		offset int64
	}{
		"no DB on the volume":      {},
		"a DB on the volume":       {withDB: true},
		"resuming at an offset":    {offset: 100},
		"a DB and a resume offset": {withDB: true, offset: 100},
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			var current int64
			if tc.withDB {
				placeDB(t, te)
				current = dirSize(t, filepath.Join(te.Root, "db", "trivy"))
			}
			if tc.offset > 0 {
				putPart(t, te, blob.Digest, blob.Bytes[:tc.offset])
			}
			need := dbwire.PreflightNeed(blob.Size-tc.offset, current)
			h, _ := digestHex(blob.Digest)

			te.setFree(uint64(need - 1)) //nolint:gosec // G115: a positive size the test computed
			before := treeHash(t, filepath.Join(te.Root, "db", "staging"))
			res := DBReceive(te.Env, blob.Digest, tc.offset, blob.Size, bytes.NewReader(blob.Bytes[tc.offset:]))
			if res.Error != dbwire.ErrNoSpace {
				t.Fatalf("one byte under the need: %+v, want no_space", res)
			}
			if after := treeHash(t, filepath.Join(te.Root, "db", "staging")); len(after) != len(before) || (tc.offset == 0 && exists(partPath(te.Root, h))) {
				t.Fatalf("no_space wrote something: before %v after %v", before, after)
			}

			te.setFree(uint64(need)) //nolint:gosec // G115: a positive size the test computed
			res = DBReceive(te.Env, blob.Digest, tc.offset, blob.Size, bytes.NewReader(blob.Bytes[tc.offset:]))
			if res.Error != "" || res.Size != blob.Size {
				t.Fatalf("exactly the need: %+v, want size %d", res, blob.Size)
			}
			got, err := os.ReadFile(partPath(te.Root, h)) //nolint:gosec // G304: a path the test built
			if err != nil || !bytes.Equal(got, blob.Bytes) {
				t.Fatalf("the part differs from the blob (%v)", err)
			}
		})
	}
}

func dirSize(t *testing.T, dir string) int64 {
	t.Helper()
	n, err := dirBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDBReceiveRefusesBadArgumentsBeforeAnyPathExists(t *testing.T) {
	good := "sha256:" + strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		digest       string
		offset, size int64
	}{
		"upper-case hex":   {"sha256:" + strings.Repeat("A", 64), 0, 10},
		"a path":           {"../x", 0, 10},
		"empty":            {"", 0, 10},
		"a short digest":   {"sha256:abc", 0, 10},
		"no algorithm":     {strings.Repeat("a", 64), 0, 10},
		"a negative start": {good, -1, 10},
		"a zero size":      {good, 0, 0},
		"offset past size": {good, 11, 10},
	} {
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			res := DBReceive(te.Env, tc.digest, tc.offset, tc.size, strings.NewReader("x"))
			if res.Error != dbwire.ErrInvalidOffer {
				t.Fatalf("%+v, want invalid_offer", res)
			}
			if entries, _ := os.ReadDir(te.Root); len(entries) != 0 {
				t.Fatalf("the volume holds %d entries, want none", len(entries))
			}
		})
	}
}

func TestDBReceiveProtocolErrors(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	h, _ := digestHex(digest)
	t.Run("offset beyond the part", func(t *testing.T) {
		te := newTestEnv(t)
		putPart(t, te, digest, []byte("12345"))
		res := DBReceive(te.Env, digest, 6, 20, strings.NewReader("x"))
		if res.Error != dbwire.ErrProtocol {
			t.Fatalf("%+v, want protocol", res)
		}
		if b, _ := os.ReadFile(partPath(te.Root, h)); string(b) != "12345" { //nolint:gosec // G304: a path the test built
			t.Fatalf("the part is %q after a refused offset, want it untouched", b)
		}
	})
	t.Run("a stream longer than the blob", func(t *testing.T) {
		te := newTestEnv(t)
		res := DBReceive(te.Env, digest, 0, 5, strings.NewReader("123456"))
		if res.Error != dbwire.ErrProtocol {
			t.Fatalf("%+v, want protocol", res)
		}
		if b, _ := os.ReadFile(partPath(te.Root, h)); len(b) > 5 { //nolint:gosec // G304: a path the test built
			t.Fatalf("the part holds %d bytes, want no more than the blob's 5", len(b))
		}
	})
	t.Run("an offset inside the part truncates it", func(t *testing.T) {
		te := newTestEnv(t)
		putPart(t, te, digest, []byte("12345678"))
		res := DBReceive(te.Env, digest, 3, 8, strings.NewReader("abcde"))
		if res.Error != "" || res.Size != 8 {
			t.Fatalf("%+v, want size 8", res)
		}
		if b, _ := os.ReadFile(partPath(te.Root, h)); string(b) != "123abcde" { //nolint:gosec // G304: a path the test built
			t.Fatalf("the part is %q, want 123abcde", b)
		}
	})
}

func TestDBReceiveDeletesOtherPartsAndEveryStagingDirectory(t *testing.T) {
	te := newTestEnv(t)
	a := "sha256:" + strings.Repeat("a", 64)
	b := "sha256:" + strings.Repeat("b", 64)
	putPart(t, te, a, []byte("stale"))
	if err := os.MkdirAll(filepath.Join(te.Root, "db", "staging", strings.Repeat("c", 64)), 0o755); err != nil { //nolint:gosec // G301: a test volume
		t.Fatal(err)
	}
	res := DBReceive(te.Env, b, 0, 4, strings.NewReader("data"))
	if res.Error != "" || res.Size != 4 {
		t.Fatalf("%+v", res)
	}
	hb, _ := digestHex(b)
	if names := stagingEntries(t, te); len(names) != 1 || names[0] != hb+".part" {
		t.Fatalf("staging holds %v, want only %s.part", names, hb)
	}
}

func TestDBStatusListsOnlyWellNamedParts(t *testing.T) {
	te := newTestEnv(t)
	a := "sha256:" + strings.Repeat("a", 64)
	putPart(t, te, a, []byte("123"))
	for _, n := range []string{"notahash.part", strings.Repeat("A", 64) + ".part", strings.Repeat("a", 64)} {
		if err := os.WriteFile(filepath.Join(te.Root, "db", "staging", n), []byte("x"), 0o600); err != nil { //nolint:gosec // G703: a path the test built
			t.Fatal(err)
		}
	}
	st, err := DBStatus(te.Env)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Parts) != 1 || st.Parts[0] != (dbwire.Part{Digest: a, Size: 3}) {
		t.Fatalf("Parts = %+v, want only the well-named one", st.Parts)
	}
}

// installRefusals are blobs the install must refuse, each with the code and the
// verdict on the part.
func TestDBInstallRefusalsLeaveTheInstalledDBAlone(t *testing.T) {
	flipped := dbwiretest.FixtureBlob(t)
	// Byte 4 is the gzip header's mtime: the stream stays valid and only the digest changes.
	flippedBytes := bytes.Clone(flipped.Bytes)
	flippedBytes[4] ^= 0xff
	good := dbwiretest.FixtureBlob(t)
	cutAt := int(good.Size / 2)

	type row struct {
		name string
		blob dbwiretest.Blob
		code string
	}
	rows := []row{
		{name: "a flipped byte", blob: dbwiretest.Blob{Bytes: flippedBytes, Digest: good.Digest, Size: good.Size}, code: dbwire.ErrDigestMismatch},
		{name: "a cut blob", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{CutBlobAt: cutAt}), code: dbwire.ErrTruncated},
		{name: "an extra entry", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{Extra: "extra"}), code: dbwire.ErrBadLayout},
		{name: "a symlink", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{Symlink: true}), code: dbwire.ErrBadLayout},
		{name: "a ./trivy.db name", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{DBName: "./trivy.db"}), code: dbwire.ErrBadLayout},
		{name: "trailing bytes", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{TrailingBytes: []byte("tail")}), code: dbwire.ErrBadLayout},
		{name: "schema 3 for a scanner that reads 2", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{Version: 3}), code: dbwire.ErrWrongSchema},
		{name: "flipped meta checksums", blob: dbwiretest.BuildBlob(t, dbwiretest.Options{FlipMetaChecksums: true}), code: dbwire.ErrBadDBFile},
	}
	for _, withDB := range []bool{false, true} {
		for _, r := range rows {
			t.Run(map[bool]string{false: "no DB: ", true: "a DB: "}[withDB]+r.name, func(t *testing.T) {
				te := newTestEnv(t)
				if withDB {
					placeDB(t, te)
				}
				trivy := filepath.Join(te.Root, "db", "trivy")
				before := treeHash(t, trivy)
				part := putPart(t, te, r.blob.Digest, r.blob.Bytes)

				res := DBInstall(te.Env, r.blob.Digest, r.blob.Size, dbSchema)
				if res.Error != r.code {
					t.Fatalf("%+v, want %s", res, r.code)
				}
				if exists(part) {
					t.Fatalf("the part of a refused blob is still there")
				}
				if names := stagingEntries(t, te); len(names) != 0 {
					t.Fatalf("staging holds %v, want nothing", names)
				}
				after := treeHash(t, trivy)
				if len(after) != len(before) {
					t.Fatalf("db/trivy holds %d files after, %d before", len(after), len(before))
				}
				for n, sum := range before {
					if after[n] != sum {
						t.Fatalf("%s changed", n)
					}
				}
			})
		}
	}
}

func TestDBInstallRefusesDigestMismatchWhenTheOfferedDigestIsAnotherBlobs(t *testing.T) {
	te := newTestEnv(t)
	placeDB(t, te)
	a := dbwiretest.FixtureBlob(t)
	other := "sha256:" + strings.Repeat("d", 64)
	part := putPart(t, te, other, a.Bytes)
	before := treeHash(t, filepath.Join(te.Root, "db", "trivy"))
	res := DBInstall(te.Env, other, a.Size, dbSchema)
	if res.Error != dbwire.ErrDigestMismatch || exists(part) {
		t.Fatalf("%+v, part exists %v: want digest_mismatch and the part deleted", res, exists(part))
	}
	after := treeHash(t, filepath.Join(te.Root, "db", "trivy"))
	for n, sum := range before {
		if after[n] != sum {
			t.Fatalf("%s changed", n)
		}
	}
}

func TestDBInstallNoSpaceDuringExtractionKeepsThePart(t *testing.T) {
	// The installed DB is the fixture's, so the blob must be a newer build to be installed.
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)})
	te := newTestEnv(t)
	placeDB(t, te)
	trivy := filepath.Join(te.Root, "db", "trivy")
	before := treeHash(t, trivy)
	part := putPart(t, te, blob.Digest, blob.Bytes)

	te.setFree(uint64(blob.UnpackedBytes + dbwire.PreflightReserve - 1)) //nolint:gosec // G115: a positive size the test computed
	res := DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if res.Error != dbwire.ErrNoSpace {
		t.Fatalf("%+v, want no_space", res)
	}
	if !exists(part) {
		t.Fatal("the part was deleted on no_space, want it kept")
	}
	if names := stagingEntries(t, te); len(names) != 1 || !strings.HasSuffix(names[0], ".part") {
		t.Fatalf("staging holds %v, want only the part", names)
	}
	for n, sum := range before {
		if treeHash(t, trivy)[n] != sum {
			t.Fatalf("%s changed", n)
		}
	}

	te.setFree(uint64(blob.UnpackedBytes + dbwire.PreflightReserve)) //nolint:gosec // G115: a positive size the test computed
	res = DBInstall(te.Env, blob.Digest, blob.Size, dbSchema)
	if res.Error != "" || res.Schema != dbSchema || res.BuiltAt == nil || !res.BuiltAt.Equal(blob.UpdatedAt.Truncate(time.Nanosecond)) {
		t.Fatalf("exactly enough space: %+v", res)
	}
}
