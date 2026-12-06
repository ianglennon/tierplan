// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/scantest"
)

// fixtureLimits lets the 64 KiB fixture DB through the size band (Pitfall 8).
var fixtureLimits = dbwire.Limits{MinUnpacked: 1, MaxUnpacked: 1 << 20}

// TestVerifyTheFixtureBlob verifies the fixture layer in one pass and reads its build
// time, schema and bbolt facts off the stream.
func TestVerifyTheFixtureBlob(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	meta, err := scantest.FixtureDBMetadata()
	if err != nil {
		t.Fatal(err)
	}
	res, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: scantest.TrivyDBSchemaVersion}, fixtureLimits, nil)
	if err != nil {
		t.Fatalf("Verify the fixture blob: %v", err)
	}
	if res.Schema != 2 {
		t.Errorf("Schema = %d, want 2", res.Schema)
	}
	if !res.UpdatedAt.Equal(meta.UpdatedAt) || !res.NextUpdate.Equal(meta.NextUpdate) {
		t.Errorf("times = %v and %v, want %v and %v", res.UpdatedAt, res.NextUpdate, meta.UpdatedAt, meta.NextUpdate)
	}
	if res.Bolt.PageSize != 4096 {
		t.Errorf("Bolt.PageSize = %d, want 4096", res.Bolt.PageSize)
	}
	if res.Bolt.PgID == 0 || res.Bolt.TxID == 0 {
		t.Errorf("Bolt = %+v, want a page count and a txid", res.Bolt)
	}
	if res.UnpackedBytes != blob.UnpackedBytes || res.UnpackedBytes != 65536 {
		t.Errorf("UnpackedBytes = %d, want %d (65536)", res.UnpackedBytes, blob.UnpackedBytes)
	}
	if res.Compressed != blob.Size || "sha256:"+res.SHA256 != blob.Digest {
		t.Errorf("Compressed = %d and SHA256 = %s, want %d and %s", res.Compressed, res.SHA256, blob.Size, blob.Digest)
	}
}

// TestVerifyExtractsExactlyTheTwoFiles hands the extractor trivy.db and metadata.json,
// each once and with its exact bytes.
func TestVerifyExtractsExactlyTheTwoFiles(t *testing.T) {
	t.Parallel()
	blob := dbwiretest.FixtureBlob(t)
	db, meta := dbwiretest.FixtureDB(t)
	got := map[string][]byte{}
	var order []string
	x := func(name string, size int64, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if int64(len(b)) != size {
			t.Errorf("%s: the size argument is %d but %d bytes came", name, size, len(b))
		}
		got[name] = b
		order = append(order, name)
		return nil
	}
	if _, err := dbwire.Verify(bytes.NewReader(blob.Bytes), dbwire.Want{Digest: blob.Digest, Size: blob.Size, Schema: 2}, fixtureLimits, x); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(order) != 2 || order[0] != "trivy.db" || order[1] != "metadata.json" {
		t.Fatalf("the extractor saw %v, want trivy.db then metadata.json", order)
	}
	if !bytes.Equal(got["trivy.db"], db) {
		t.Error("trivy.db arrived with other bytes")
	}
	if !bytes.Equal(got["metadata.json"], meta) {
		t.Error("metadata.json arrived with other bytes")
	}
}
