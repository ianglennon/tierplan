// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// ingestDBBuilt is the DB build time the test reports carry.
var ingestDBBuilt = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

const (
	ingestManifest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	ingestScanner  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// ingestReport is the report an honest agent sends for k.
func ingestReport(k Key, fs ...scanwire.Finding) *scanwire.Report {
	r := testReport(fs...)
	r.Image = scanwire.ImageInfo{Ref: "registry.example/app:1", ConfigDigest: k.Digest, ManifestDigest: ingestManifest, Platform: k.Platform}
	r.Scanner = scanwire.ScannerInfo{Name: "trivy", Version: "0.77.0"}
	r.DB = scanwire.DBInfo{Schema: 2, UpdatedAt: ingestDBBuilt}
	return r
}

// ingestOutcome wraps a report as the tunnel hands it over.
func ingestOutcome(r *scanwire.Report, inventory []byte) tunnel.ScanOutcome {
	out := tunnel.ScanOutcome{Result: scanwire.ScanResult{T: scanwire.TypeScanResult, JobID: "job-1", Report: r}}
	if len(inventory) > 0 {
		h := sha256.Sum256(inventory)
		out.Inventory, out.InventorySHA256 = inventory, hex.EncodeToString(h[:])
	}
	return out
}

// ingestJob is a full-scan job that expects k, exported by one holder with the given inspect ID.
func ingestJob(k *Key, inspectID string) Job {
	return Job{
		EnvID: "env-a", AgentID: "agent-a", NodeID: "node-a", Scope: ScopeShared, Mode: ModeScan, Expected: k,
		ScannerDigest: ingestScanner,
		Holder:        Holder{EnvID: "env-a", AgentID: "agent-a", NodeID: "node-a", InspectID: inspectID, Platform: "linux/amd64", StoreKind: "classic"},
	}
}

func newTestIngester(t testing.TB) (*Ingester, *Store) {
	t.Helper()
	s, clk := newTestStore(t)
	return &Ingester{Store: s, Now: clk.Now}, s
}

func TestIngestStores(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	k := storeKey(1)
	inv := bytes.Repeat([]byte("inventory-"), 205)[:2048]
	want := []scanwire.Finding{testFinding("CVE-2024-0001"), testFinding("CVE-2024-0002")}

	res, err := ing.Ingest(ctx, ingestJob(&k, "sha256:inspect-1"), ingestOutcome(ingestReport(k, want...), inv))
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	if !res.Stored || res.Code != "" || res.Key != k || res.Via != ViaScan || res.ResultID == 0 {
		t.Fatalf("Ingested = %+v, want a stored scan of %v", res, k)
	}

	r, ok, err := s.ReadResult(ctx, k, "env-a")
	if err != nil || !ok {
		t.Fatalf("ReadResult: ok %v, err %v", ok, err)
	}
	if r.ID != res.ResultID || r.Scope != ScopeShared || r.Via != ViaScan || r.Status != StatusScanned {
		t.Errorf("header id/scope/via/status = %d/%q/%q/%q", r.ID, r.Scope, r.Via, r.Status)
	}
	wantSrc := Source{EnvID: "env-a", AgentID: "agent-a", NodeID: "node-a", ScannerName: "trivy", ScannerVersion: "0.77.0", ScannerDigest: ingestScanner}
	if r.Source != wantSrc {
		t.Errorf("source = %+v, want %+v", r.Source, wantSrc)
	}
	if r.DBSchema != 2 || !r.DBBuiltAt.Equal(ingestDBBuilt) {
		t.Errorf("DB schema/build = %d/%v, want 2/%v", r.DBSchema, r.DBBuiltAt, ingestDBBuilt)
	}
	if r.ManifestDigest != ingestManifest || !r.ScannedAt.Equal(storeT0) || !r.Analysable {
		t.Errorf("manifest/scanned/analysable = %q/%v/%v", r.ManifestDigest, r.ScannedAt, r.Analysable)
	}

	got, err := s.Findings(ctx, r.ID)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("findings = %+v, %v; want %+v", got, err, want)
	}
	gz, sum, ok, err := s.Inventory(ctx, r.ID)
	h := sha256.Sum256(inv)
	if err != nil || !ok || !bytes.Equal(gz, inv) || sum != hex.EncodeToString(h[:]) {
		t.Errorf("inventory ok %v, %d bytes, sha %q, err %v", ok, len(gz), sum, err)
	}
	if key, ok, err := s.ResolveAlias(ctx, "env-a", "sha256:inspect-1", "linux/amd64"); err != nil || !ok || key != k {
		t.Errorf("alias resolves to %v, %v, %v; want %v", key, ok, err, k)
	}
}
