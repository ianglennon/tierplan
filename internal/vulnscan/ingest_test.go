// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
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

// fakeAudit records the entries an Ingester writes. block, when set, is waited on inside Record, with entered
// told first, so a test can hold an ingest in the middle of its run.
type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
	entered chan struct{}
	block   chan struct{}
}

func (f *fakeAudit) Record(_ context.Context, e audit.Entry) error {
	if f.entered != nil {
		f.entered <- struct{}{}
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return f.err
}

func (f *fakeAudit) rows() []audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audit.Entry(nil), f.entries...)
}

// tableCounts is the number of rows in the three tables a refusal must leave alone.
type tableCounts struct{ results, findings, aliases int }

func countTables(t testing.TB, s *Store) tableCounts {
	t.Helper()
	var c tableCounts
	for q, dst := range map[string]*int{
		`SELECT COUNT(*) FROM vuln_results`:  &c.results,
		`SELECT COUNT(*) FROM vuln_findings`: &c.findings,
		`SELECT COUNT(*) FROM vuln_aliases`:  &c.aliases,
	} {
		if err := s.St.Read.QueryRow(q).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// aliasRows lists every stored alias as "scope|inspect|platform|digest", sorted.
func aliasRows(t testing.TB, s *Store) []string {
	t.Helper()
	rows, err := s.St.Read.Query(`SELECT scope, inspect_id, platform, digest FROM vuln_aliases`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var a, b, c, d string
		if err := rows.Scan(&a, &b, &c, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, a+"|"+b+"|"+c+"|"+d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func findingIDs(t testing.TB, s *Store, k Key, env string) []string {
	t.Helper()
	r, ok, err := s.ReadResult(testsupport.Context(t), k, env)
	if err != nil || !ok {
		t.Fatalf("ReadResult(%v): ok %v, err %v", k, ok, err)
	}
	fs, err := s.Findings(testsupport.Context(t), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range fs {
		ids = append(ids, f.ID)
	}
	return ids
}

func TestIngestRefuses(t *testing.T) {
	k := storeKey(1)
	other := storeKey(2)
	variant := Key{Digest: k.Digest, Platform: "linux/arm64/v8"}
	arm := Key{Digest: k.Digest, Platform: "linux/arm64"}

	cases := []struct {
		name string
		job  Job
		out  func() tunnel.ScanOutcome
		// wantExpDigest, wantExpPlatform, wantRepDigest and wantRepPlatform are the audit details.
		wantExpDigest, wantExpPlatform, wantRepDigest, wantRepPlatform string
	}{
		{
			name:          "another digest than the job's",
			job:           ingestJob(&k, "x1"),
			out:           func() tunnel.ScanOutcome { return ingestOutcome(ingestReport(other, testFinding("CVE-BAD")), nil) },
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: other.Digest, wantRepPlatform: other.Platform,
		},
		{
			name:          "differs only in the platform variant",
			job:           func() Job { j := ingestJob(&variant, "x1"); return j }(),
			out:           func() tunnel.ScanOutcome { return ingestOutcome(ingestReport(arm, testFinding("CVE-BAD")), nil) },
			wantExpDigest: variant.Digest, wantExpPlatform: variant.Platform, wantRepDigest: arm.Digest, wantRepPlatform: arm.Platform,
		},
		{
			name: "a malformed digest",
			job:  ingestJob(nil, "x1"),
			out: func() tunnel.ScanOutcome {
				r := ingestReport(k, testFinding("CVE-BAD"))
				r.Image.ConfigDigest = "sha256:XYZ"
				return ingestOutcome(r, nil)
			},
			wantRepDigest: "sha256:XYZ", wantRepPlatform: k.Platform,
		},
		{
			name: "a malformed platform",
			job:  ingestJob(&k, "x1"),
			out: func() tunnel.ScanOutcome {
				r := ingestReport(k, testFinding("CVE-BAD"))
				r.Image.Platform = "Linux AMD64"
				return ingestOutcome(r, nil)
			},
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: k.Digest, wantRepPlatform: "Linux AMD64",
		},
		{
			name: "a negative count",
			job:  ingestJob(&k, "x1"),
			out: func() tunnel.ScanOutcome {
				r := ingestReport(k, testFinding("CVE-BAD"))
				r.Counts.High = -1
				return ingestOutcome(r, nil)
			},
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: k.Digest, wantRepPlatform: k.Platform,
		},
		{
			name: "a severity outside the known set",
			job:  ingestJob(&k, "x1"),
			out: func() tunnel.ScanOutcome {
				f := testFinding("CVE-BAD")
				f.Severity = "SEVERE"
				return ingestOutcome(ingestReport(k, f), nil)
			},
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: k.Digest, wantRepPlatform: k.Platform,
		},
		{
			name:          "a finding with no advisory ID",
			job:           ingestJob(&k, "x1"),
			out:           func() tunnel.ScanOutcome { return ingestOutcome(ingestReport(k, testFinding("")), nil) },
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: k.Digest, wantRepPlatform: k.Platform,
		},
		{
			name: "an inventory error from the tunnel",
			job:  ingestJob(&k, "x1"),
			out: func() tunnel.ScanOutcome {
				out := ingestOutcome(ingestReport(k, testFinding("CVE-BAD")), nil)
				out.InventoryErr = fmt.Errorf("sha mismatch: %w", tunnel.ErrInventory)
				return out
			},
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform, wantRepDigest: k.Digest, wantRepPlatform: k.Platform,
		},
		{
			name:          "a missing report",
			job:           ingestJob(&k, "x1"),
			out:           func() tunnel.ScanOutcome { return ingestOutcome(nil, nil) },
			wantExpDigest: k.Digest, wantExpPlatform: k.Platform,
		},
		{
			name:          "a re-match with no expected content",
			job:           func() Job { j := ingestJob(nil, "x1"); j.Mode = ModeRematch; return j }(),
			out:           func() tunnel.ScanOutcome { return ingestOutcome(ingestReport(k, testFinding("CVE-BAD")), nil) },
			wantRepDigest: k.Digest, wantRepPlatform: k.Platform,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ing, s := newTestIngester(t)
			sink := &fakeAudit{}
			ing.Audit = sink
			ctx := testsupport.Context(t)

			// A good result for k is already stored, with an alias: a refusal must leave all of it as it was.
			if _, err := ing.Ingest(ctx, ingestJob(&k, "x0"), ingestOutcome(ingestReport(k, testFinding("CVE-OLD")), []byte("old-inventory"))); err != nil {
				t.Fatal(err)
			}
			before := countTables(t, s)
			aliasesBefore := aliasRows(t, s)

			res, err := ing.Ingest(ctx, c.job, c.out())
			if err != nil {
				t.Fatalf("Ingest: %v", err)
			}
			if res.Stored || res.Code != CodeBadReport {
				t.Fatalf("Ingested = %+v, want a refusal with code %q", res, CodeBadReport)
			}
			if after := countTables(t, s); after != before {
				t.Errorf("tables changed by a refusal: %+v -> %+v", before, after)
			}
			if got := aliasRows(t, s); !reflect.DeepEqual(got, aliasesBefore) {
				t.Errorf("aliases = %v, want %v", got, aliasesBefore)
			}
			if got := findingIDs(t, s, k, "env-a"); !reflect.DeepEqual(got, []string{"CVE-OLD"}) {
				t.Errorf("findings of the previous result = %v, want CVE-OLD only", got)
			}

			rows := sink.rows()
			if len(rows) != 1 {
				t.Fatalf("%d audit rows, want 1", len(rows))
			}
			e := rows[0]
			if e.Action != audit.ActionVulnReportRefused || e.Actor != audit.SystemVulnScan || e.EnvID != "env-a" {
				t.Errorf("entry = action %q, actor %+v, env %q", e.Action, e.Actor, e.EnvID)
			}
			want := map[string]string{
				audit.DetailTag: audit.TagSecurity, "agent": "agent-a", "node": "node-a",
				"expected_digest": c.wantExpDigest, "reported_digest": c.wantRepDigest,
				"expected_platform": c.wantExpPlatform, "reported_platform": c.wantRepPlatform,
				"reason": e.Details["reason"],
			}
			if e.Details["reason"] == "" {
				t.Error("the refusal gives no reason")
			}
			if !reflect.DeepEqual(e.Details, want) {
				t.Errorf("details = %v, want %v", e.Details, want)
			}
		})
	}
}

func TestIngestRefusedThenAccepted(t *testing.T) {
	ing, s := newTestIngester(t)
	sink := &fakeAudit{}
	ing.Audit = sink
	ctx := testsupport.Context(t)
	k := storeKey(1)

	bad := ingestReport(k, testFinding("CVE-REFUSED"))
	bad.Counts.Low = -3
	if res, err := ing.Ingest(ctx, ingestJob(&k, "x1"), ingestOutcome(bad, nil)); err != nil || res.Stored {
		t.Fatalf("the bad report: %+v, %v", res, err)
	}
	if n := countTables(t, s); n != (tableCounts{}) {
		t.Fatalf("a refused report stored something: %+v", n)
	}
	if res, err := ing.Ingest(ctx, ingestJob(&k, "x1"), ingestOutcome(ingestReport(k, testFinding("CVE-OK")), nil)); err != nil || !res.Stored {
		t.Fatalf("the good report: %+v, %v", res, err)
	}
	if got := findingIDs(t, s, k, ""); !reflect.DeepEqual(got, []string{"CVE-OK"}) {
		t.Errorf("findings = %v, want the accepted one only", got)
	}
	if n := len(sink.rows()); n != 1 {
		t.Errorf("%d audit rows, want the one refusal", n)
	}
}

func TestIngestAuditFailureStillRefuses(t *testing.T) {
	ing, s := newTestIngester(t)
	ing.Audit = &fakeAudit{err: errors.New("disk full")}
	k := storeKey(1)
	bad := ingestReport(k, testFinding("CVE-BAD"))
	bad.Counts.High = -1
	res, err := ing.Ingest(testsupport.Context(t), ingestJob(&k, "x1"), ingestOutcome(bad, nil))
	if !errors.Is(err, ErrAudit) {
		t.Errorf("err = %v, want one wrapping ErrAudit", err)
	}
	if res.Stored || res.Code != CodeBadReport {
		t.Errorf("Ingested = %+v, want a refusal", res)
	}
	if n := countTables(t, s); n != (tableCounts{}) {
		t.Errorf("a refused report stored something: %+v", n)
	}
}

func TestIngestHintPlatform(t *testing.T) {
	want := "linux/arm64/v8"
	reported := Key{Digest: storeKey(1).Digest, Platform: "linux/arm64"}
	run := func(t *testing.T, api, requested string) (Ingested, *fakeAudit, *Store) {
		ing, s := newTestIngester(t)
		sink := &fakeAudit{}
		ing.Audit = sink
		job := ingestJob(nil, "x1")
		job.RequestPlatform, job.EngineAPI = requested, api
		res, err := ing.Ingest(testsupport.Context(t), job, ingestOutcome(ingestReport(reported, testFinding("CVE-1")), nil))
		if err != nil {
			t.Fatal(err)
		}
		return res, sink, s
	}

	t.Run("1.48 holds the platform to the one requested", func(t *testing.T) {
		res, sink, s := run(t, "1.48", want)
		if res.Stored || res.Code != CodeBadReport || len(sink.rows()) != 1 {
			t.Fatalf("Ingested = %+v, %d rows; want a refusal and one row", res, len(sink.rows()))
		}
		d := sink.rows()[0].Details
		if d["expected_platform"] != want || d["reported_platform"] != "linux/arm64" || d["expected_digest"] != "" {
			t.Errorf("details = %v", d)
		}
		if n := countTables(t, s); n != (tableCounts{}) {
			t.Errorf("stored %+v", n)
		}
	})
	t.Run("a later API holds it too", func(t *testing.T) {
		if res, _, _ := run(t, "1.100", want); res.Stored {
			t.Errorf("API 1.100 accepted a platform that was not requested: %+v", res)
		}
	})
	t.Run("1.48 accepts the platform requested", func(t *testing.T) {
		ing, _ := newTestIngester(t)
		job := ingestJob(nil, "x1")
		job.RequestPlatform, job.EngineAPI = "linux/arm64", "1.48"
		res, err := ing.Ingest(testsupport.Context(t), job, ingestOutcome(ingestReport(reported, testFinding("CVE-1")), nil))
		if err != nil || !res.Stored {
			t.Fatalf("Ingested = %+v, %v", res, err)
		}
	})
	for _, api := range []string{"1.44", "1.47", "1.9", ""} {
		t.Run("API "+api+" uses the reported platform", func(t *testing.T) {
			res, sink, s := run(t, api, want)
			if !res.Stored || res.Key != reported || len(sink.rows()) != 0 {
				t.Fatalf("Ingested = %+v, %d rows; want a stored result under the reported platform", res, len(sink.rows()))
			}
			if key, ok, err := s.ResolveAlias(testsupport.Context(t), "env-a", "x1", reported.Platform); err != nil || !ok || key != reported {
				t.Errorf("alias = %v, %v, %v; want %v", key, ok, err, reported)
			}
		})
	}
}

func TestIngestNoHintAlias(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope Scope
	}{{"shared", ScopeShared}, {"an environment's own scope", "env-a"}} {
		t.Run(tc.name, func(t *testing.T) {
			ing, s := newTestIngester(t)
			ctx := testsupport.Context(t)
			k := storeKey(1)
			// H2 (env A) and H3 (env B) hold the same layers as H1, so they share its grouping value, but the job
			// names H1 alone: nothing about H2 or H3 reaches Ingest.
			job := ingestJob(nil, "sha256:x1")
			job.Scope = tc.scope
			job.RequestPlatform, job.EngineAPI = k.Platform, "1.48"
			if res, err := ing.Ingest(ctx, job, ingestOutcome(ingestReport(k, testFinding("CVE-1")), nil)); err != nil || !res.Stored {
				t.Fatalf("Ingested = %+v, %v", res, err)
			}
			want := []string{string(tc.scope) + "|sha256:x1|linux/amd64|" + k.Digest}
			if got := aliasRows(t, s); !reflect.DeepEqual(got, want) {
				t.Fatalf("aliases = %v, want exactly %v", got, want)
			}
			for _, env := range []string{"env-a", "env-b", ""} {
				for _, id := range []string{"sha256:x2", "sha256:x3"} {
					if key, ok, err := s.ResolveAlias(ctx, env, id, k.Platform); err != nil || ok {
						t.Errorf("env %q resolves %s to %v (ok %v, err %v), want nothing", env, id, key, ok, err)
					}
				}
			}
			if tc.scope != ScopeShared {
				if _, ok, _ := s.ResolveAlias(ctx, "env-b", "sha256:x1", k.Platform); ok {
					t.Error("another environment resolves the alias of a scoped result")
				}
			}
		})
	}
}

func TestIngestSameLayersDifferentConfig(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	k1, k2 := storeKey(1), storeKey(2)
	for _, c := range []struct {
		id string
		k  Key
	}{{"sha256:x1", k1}, {"sha256:x2", k2}} {
		job := ingestJob(nil, c.id)
		job.RequestPlatform, job.EngineAPI = c.k.Platform, "1.48"
		if res, err := ing.Ingest(ctx, job, ingestOutcome(ingestReport(c.k, testFinding("CVE-"+c.id)), nil)); err != nil || !res.Stored {
			t.Fatalf("Ingested = %+v, %v", res, err)
		}
	}
	if n := countTables(t, s); n.results != 2 || n.aliases != 2 {
		t.Errorf("counts = %+v, want two results and two aliases", n)
	}
	want := []string{"shared|sha256:x1|linux/amd64|" + k1.Digest, "shared|sha256:x2|linux/amd64|" + k2.Digest}
	if got := aliasRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("aliases = %v, want %v", got, want)
	}
}

func TestIngestRematch(t *testing.T) {
	ing, s := newTestIngester(t)
	sink := &fakeAudit{}
	ing.Audit = sink
	ctx := testsupport.Context(t)
	k := storeKey(1)
	inv := []byte("stored-inventory")

	if _, err := ing.Ingest(ctx, ingestJob(&k, "sha256:x1"), ingestOutcome(ingestReport(k, testFinding("CVE-OLD")), inv)); err != nil {
		t.Fatal(err)
	}
	aliases := aliasRows(t, s)

	rematch := func(dbBuilt time.Time, fs ...scanwire.Finding) (Ingested, error) {
		r := ingestReport(k, fs...)
		r.Image.ManifestDigest = "" // the sbom report names no manifest
		r.DB.UpdatedAt = dbBuilt
		job := ingestJob(&k, "sha256:other")
		job.Mode, job.AgentID, job.NodeID = ModeRematch, "agent-b", "node-b"
		return ing.Ingest(ctx, job, ingestOutcome(r, nil))
	}

	res, err := rematch(ingestDBBuilt.Add(6*time.Hour), testFinding("CVE-NEW"))
	if err != nil || !res.Stored || res.Via != ViaRematch || res.Code != "" {
		t.Fatalf("rematch = %+v, %v", res, err)
	}
	r, _, _ := s.ReadResult(ctx, k, "")
	// The source stays the agent that produced the inventory: a re-match does not take the result over.
	if r.Via != ViaRematch || !r.DBBuiltAt.Equal(ingestDBBuilt.Add(6*time.Hour)) || r.Source.AgentID != "agent-a" {
		t.Errorf("header via/build/agent = %q/%v/%q", r.Via, r.DBBuiltAt, r.Source.AgentID)
	}
	if r.ManifestDigest != ingestManifest {
		t.Errorf("manifest digest = %q, want the stored one kept", r.ManifestDigest)
	}
	if got := findingIDs(t, s, k, ""); !reflect.DeepEqual(got, []string{"CVE-NEW"}) {
		t.Errorf("findings = %v", got)
	}
	if gz, _, ok, _ := s.Inventory(ctx, r.ID); !ok || !bytes.Equal(gz, inv) {
		t.Errorf("the stored inventory was not kept: ok %v, %q", ok, gz)
	}
	if got := aliasRows(t, s); !reflect.DeepEqual(got, aliases) {
		t.Errorf("a re-match wrote an alias: %v, want %v", got, aliases)
	}

	// An older DB than the stored result's is not saved, and it is not a refusal.
	res, err = rematch(ingestDBBuilt.Add(time.Hour), testFinding("CVE-STALE"))
	if err != nil || res.Stored || res.Code != CodeStaleDB {
		t.Fatalf("stale rematch = %+v, %v; want code %q and not stored", res, err, CodeStaleDB)
	}
	if got := findingIDs(t, s, k, ""); !reflect.DeepEqual(got, []string{"CVE-NEW"}) {
		t.Errorf("a stale re-match changed the findings: %v", got)
	}
	r2, _, _ := s.ReadResult(ctx, k, "")
	if !r2.DBBuiltAt.Equal(r.DBBuiltAt) {
		t.Errorf("a stale re-match moved the DB build to %v", r2.DBBuiltAt)
	}
	// The same build is not older.
	if res, err := rematch(ingestDBBuilt.Add(6*time.Hour), testFinding("CVE-SAME")); err != nil || !res.Stored {
		t.Errorf("a re-match on the same build = %+v, %v; want stored", res, err)
	}
	if n := len(sink.rows()); n != 0 {
		t.Errorf("%d audit rows for well-formed re-matches, want none", n)
	}
}

// TestIngestRematchRefusesARevokedSource: a re-match of a result whose source was revoked stores nothing and keeps
// the mark and the source, so the revoked agent's inventory is not re-attributed to the agent that re-matched it
// (review CR-01, AP-01).
func TestIngestRematchRefusesARevokedSource(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	k := storeKey(1)
	if _, err := ing.Ingest(ctx, ingestJob(&k, "sha256:x1"), ingestOutcome(ingestReport(k, testFinding("CVE-OLD")), []byte("inventory"))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkSourceRevoked(ctx, []string{"agent-a"}); err != nil {
		t.Fatal(err)
	}

	r := ingestReport(k, testFinding("CVE-NEW"))
	r.DB.UpdatedAt = ingestDBBuilt.Add(6 * time.Hour)
	job := ingestJob(&k, "sha256:other")
	job.Mode, job.AgentID, job.NodeID = ModeRematch, "agent-b", "node-b"
	res, err := ing.Ingest(ctx, job, ingestOutcome(r, nil))
	if err != nil || res.Stored || res.Code != CodeSourceRevoked || res.Via != ViaRematch {
		t.Fatalf("rematch = %+v, %v; want code %q and not stored", res, err, CodeSourceRevoked)
	}
	got, _, _ := s.ReadResult(ctx, k, "")
	if !got.SourceRevoked || got.Source.AgentID != "agent-a" || got.Via != ViaScan {
		t.Errorf("header = revoked %v agent %q via %q; want the revoked mark, agent-a and the full scan kept", got.SourceRevoked, got.Source.AgentID, got.Via)
	}
	if ids := findingIDs(t, s, k, ""); !reflect.DeepEqual(ids, []string{"CVE-OLD"}) {
		t.Errorf("findings = %v, want the old ones kept", ids)
	}
}

// TestIngestMismatchForgetsTheAlias: a report that contradicts the alias a job was keyed through proves the alias
// wrong, so it is deleted and the holder is planned from its hint again; an alias that names another digest stays
// (review WR-04).
func TestIngestMismatchForgetsTheAlias(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	right, wrong, third := storeKey(1), storeKey(2), storeKey(3)
	const holder = "x1"
	for _, c := range []struct {
		scope Scope
		key   Key
	}{{ScopeShared, wrong}, {"env-a", third}, {"env-b", wrong}} {
		in := saveInput(c.key, c.scope, storeT0)
		in.Aliases = []Alias{{Scope: c.scope, InspectID: holder, Platform: c.key.Platform}}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}

	// The job was keyed through the shared alias; the agent's export is another image.
	job := ingestJob(&wrong, holder)
	job.Scope = ScopeShared
	res, err := ing.Ingest(ctx, job, ingestOutcome(ingestReport(right, testFinding("CVE-1")), nil))
	if err != nil || res.Stored || res.Code != CodeBadReport {
		t.Fatalf("Ingest = %+v, %v; want a refusal", res, err)
	}
	want := []string{
		"env-a|" + holder + "|linux/amd64|" + third.Digest, // names another digest: kept
		"env-b|" + holder + "|linux/amd64|" + wrong.Digest, // not a scope env-a reads: kept
	}
	if got := aliasRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("aliases = %v, want %v", got, want)
	}
	if k, ok, err := s.ResolveAlias(ctx, "env-c", holder, "linux/amd64"); err != nil || ok {
		t.Errorf("another environment still resolves the holder to %v, %v, %v", k, ok, err)
	}

	// A job keyed through the environment's own alias is refused the same way, and forgets that alias.
	again := ingestJob(&third, holder)
	if _, err := ing.Ingest(ctx, again, ingestOutcome(ingestReport(right, testFinding("CVE-1")), nil)); err != nil {
		t.Fatal(err)
	}
	if got := aliasRows(t, s); len(got) != 1 || got[0] != want[1] {
		t.Errorf("aliases after the env-a job = %v, want only env-b's", got)
	}
}

// TestIngestRefusesAFutureDB: a report whose DB build is later than the mirror's for its schema (or, with no DB in the
// mirror, later than now plus a small skew) is refused, because it would freeze the result (review WR-06).
func TestIngestRefusesAFutureDB(t *testing.T) {
	k := storeKey(1)
	built := ingestDBBuilt
	for _, c := range []struct {
		name    string
		mirror  func(int) (time.Time, bool)
		updated time.Time
		refused bool
	}{
		{"the mirror's own build", func(int) (time.Time, bool) { return built, true }, built, false},
		{"an older build", func(int) (time.Time, bool) { return built, true }, built.Add(-6 * time.Hour), false},
		{"a build after the mirror's", func(int) (time.Time, bool) { return built, true }, built.Add(time.Second), true},
		{"a far future build", func(int) (time.Time, bool) { return built, true }, storeT0.AddDate(10, 0, 0), true},
		{"another schema's mirror is not the one asked", func(s int) (time.Time, bool) { return built.Add(24 * time.Hour), s != 2 }, storeT0.Add(2 * time.Hour), true},
		{"no DB in the mirror, a build within the skew", func(int) (time.Time, bool) { return time.Time{}, false }, storeT0.Add(dbBuildSkew), false},
		{"no DB in the mirror, a build past the skew", func(int) (time.Time, bool) { return time.Time{}, false }, storeT0.Add(dbBuildSkew + time.Minute), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ing, s := newTestIngester(t)
			sink := &fakeAudit{}
			ing.Audit, ing.Mirror = sink, c.mirror
			r := ingestReport(k, testFinding("CVE-1"))
			r.DB.UpdatedAt = c.updated
			res, err := ing.Ingest(testsupport.Context(t), ingestJob(&k, "x1"), ingestOutcome(r, nil))
			if err != nil {
				t.Fatal(err)
			}
			if c.refused {
				if res.Stored || res.Code != CodeBadReport || len(sink.rows()) != 1 {
					t.Fatalf("Ingested = %+v, %d audit rows; want a refusal and one row", res, len(sink.rows()))
				}
				if n := countTables(t, s); n != (tableCounts{}) {
					t.Errorf("a refused report stored %+v", n)
				}
				return
			}
			if !res.Stored || res.Code != "" {
				t.Fatalf("Ingested = %+v, want it stored", res)
			}
		})
	}
}

func TestIngestEmpty(t *testing.T) {
	for _, analysable := range []bool{true, false} {
		t.Run(fmt.Sprintf("analysable %v", analysable), func(t *testing.T) {
			ing, s := newTestIngester(t)
			sink := &fakeAudit{}
			ing.Audit = sink
			ctx := testsupport.Context(t)
			k := storeKey(1)
			r := ingestReport(k)
			r.Analysable = analysable
			res, err := ing.Ingest(ctx, ingestJob(&k, "x1"), ingestOutcome(r, nil))
			if err != nil || !res.Stored {
				t.Fatalf("Ingested = %+v, %v; want stored, not refused", res, err)
			}
			h, ok, _ := s.ReadResult(ctx, k, "")
			if !ok || h.Status != StatusScanned || h.Analysable != analysable || h.Counts != (scanwire.Counts{}) {
				t.Errorf("header = %+v", h)
			}
			if ids := findingIDs(t, s, k, ""); len(ids) != 0 {
				t.Errorf("findings = %v", ids)
			}
			if len(sink.rows()) != 0 {
				t.Error("an empty report was audited as a refusal")
			}
		})
	}
}

func TestIngestDropsAnOversizeInventory(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	k := storeKey(1)
	big := make([]byte, scanwire.MaxInventoryBytes+1)
	res, err := ing.Ingest(ctx, ingestJob(&k, "x1"), ingestOutcome(ingestReport(k, testFinding("CVE-1")), big))
	if err != nil || !res.Stored {
		t.Fatalf("Ingested = %+v, %v; want the result kept", res, err)
	}
	if _, _, ok, _ := s.Inventory(ctx, res.ResultID); ok {
		t.Error("an inventory over the cap was stored")
	}
}

func TestIngestClearsTheHoldersBackoff(t *testing.T) {
	ing, s := newTestIngester(t)
	ctx := testsupport.Context(t)
	k := storeKey(1)
	if err := s.RecordFailure(ctx, Failure{Scope: ScopeShared, InspectID: "x1", Platform: "linux/amd64", EnvID: "env-a", Code: "timeout", Attempts: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordFailure(ctx, Failure{Scope: ScopeShared, InspectID: "x9", Platform: "linux/amd64", EnvID: "env-a", Code: "timeout", Attempts: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := ing.Ingest(ctx, ingestJob(&k, "x1"), ingestOutcome(ingestReport(k, testFinding("CVE-1")), nil)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.FailureFor(ctx, ScopeShared, "x1", "linux/amd64"); ok {
		t.Error("the exporting holder's backoff was kept")
	}
	if _, ok, _ := s.FailureFor(ctx, ScopeShared, "x9", "linux/amd64"); !ok {
		t.Error("another holder's backoff was cleared")
	}
}

func TestIngestsRunOneAtATime(t *testing.T) {
	ing, _ := newTestIngester(t)
	sink := &fakeAudit{entered: make(chan struct{}), block: make(chan struct{})}
	ing.Audit = sink
	k := storeKey(1)
	bad := ingestReport(k)
	bad.Counts.Low = -1

	done := make(chan error, 1)
	go func() {
		_, err := ing.Ingest(testsupport.Context(t), ingestJob(&k, "x1"), ingestOutcome(bad, nil))
		done <- err
	}()
	select {
	case <-sink.entered: // the first ingest is in the middle of its run
	case err := <-done:
		t.Fatalf("the ingest ended without reaching the audit log: %v", err)
	}
	if ing.mu.TryLock() {
		ing.mu.Unlock()
		t.Error("a second ingest could start while the first was running")
	}
	close(sink.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !ing.mu.TryLock() {
		t.Fatal("the lock was still held after the ingest returned")
	}
	ing.mu.Unlock()
}

// BenchmarkIngest50k is one Ingest of a report at the 50,000-finding cap, replacing the previous result of the
// same key: the time the single writer is held by one ingest.
func BenchmarkIngest50k(b *testing.B) {
	ing, _ := newTestIngester(b)
	ctx := testsupport.Context(b)
	k := storeKey(1)
	findings := make([]scanwire.Finding, scanwire.MaxFindings)
	for i := range findings {
		findings[i] = testFinding(fmt.Sprintf("CVE-2026-%06d", i))
		findings[i].Pkg = fmt.Sprintf("pkg-%d", i%900)
	}
	rep := ingestReport(k, findings...)
	out := ingestOutcome(rep, bytes.Repeat([]byte("inventory"), 4096))
	job := ingestJob(&k, "x1")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if res, err := ing.Ingest(ctx, job, out); err != nil || !res.Stored {
			b.Fatalf("Ingested = %+v, %v", res, err)
		}
	}
}
