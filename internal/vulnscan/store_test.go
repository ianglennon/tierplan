// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var storeT0 = time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)

// storeKey is a valid key whose digest differs by n.
func storeKey(n int) Key {
	return Key{Digest: fmt.Sprintf("sha256:%064x", n), Platform: "linux/amd64"}
}

func testReport(findings ...scanwire.Finding) *scanwire.Report {
	return &scanwire.Report{
		V:          scanwire.ReportVersion,
		Analysable: true,
		OS:         &scanwire.OSInfo{Family: "debian", Name: "12.5"},
		Findings:   findings,
		Counts:     scanwire.Counts{High: len(findings)},
	}
}

func testFinding(id string) scanwire.Finding {
	return scanwire.Finding{
		ID: id, Pkg: "openssl", PkgType: "os", Installed: "3.0.1", Fixed: "3.0.2", Severity: "HIGH",
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: 7.5, V3Vector: "CVSS:3.1/AV:N"}},
	}
}

func saveInput(k Key, scope Scope, at time.Time, fs ...scanwire.Finding) SaveInput {
	return SaveInput{
		Key: k, Scope: scope, Via: ViaScan, ScannedAt: at, DBSchema: 2, DBBuiltAt: at.Add(-time.Hour),
		Source: Source{EnvID: "env-a", AgentID: "agent-a", NodeID: "node-a", ScannerName: "trivy", ScannerVersion: "0.60.0"},
		Report: testReport(fs...),
	}
}

// newTestStore is a Store over a migrated database whose clock is the returned fake.
func newTestStore(t testing.TB) (*Store, *testClock) {
	t.Helper()
	clk := newTestClock(storeT0)
	return NewStore(storetest.New(t), clk.Now), clk
}

func TestStoreScopePrecedence(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(1)
	shared := saveInput(k, ScopeShared, storeT0, testFinding("CVE-SHARED"))
	shared.Source.EnvID = "env-x"
	envA := saveInput(k, "env-a", storeT0.Add(time.Minute), testFinding("CVE-A"))
	envC := saveInput(k, "env-c", storeT0.Add(2*time.Minute), testFinding("CVE-C"))
	for _, in := range []SaveInput{shared, envA, envC} {
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}

	read := func(env string) Result {
		t.Helper()
		r, ok, err := s.ReadResult(ctx, k, env)
		if err != nil || !ok {
			t.Fatalf("ReadResult(%q) = ok %v, err %v", env, ok, err)
		}
		return r
	}
	if r := read("env-a"); r.Scope != "env-a" {
		t.Errorf("env-a read scope %q, want its own", r.Scope)
	}
	if r := read("env-b"); r.Scope != ScopeShared {
		t.Errorf("env-b read scope %q, want shared", r.Scope)
	}
	if r := read(""); r.Scope != ScopeShared {
		t.Errorf("a reader with no environment read scope %q, want shared", r.Scope)
	}
	// env-c's row is invisible to everyone else, whichever way they ask.
	for _, env := range []string{"env-a", "env-b", ""} {
		if r := read(env); r.Scope == "env-c" {
			t.Errorf("env %q read env-c's result", env)
		}
	}
	fs, err := s.Findings(ctx, read("env-b").ID)
	if err != nil || len(fs) != 1 || fs[0].ID != "CVE-SHARED" {
		t.Errorf("env-b findings = %+v, %v", fs, err)
	}

	// With no shared row, a reader whose own scope has none gets nothing, though another env has one.
	only := storeKey(2)
	if err := s.Save(ctx, saveInput(only, "env-c", storeT0)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ReadResult(ctx, only, "env-a"); err != nil || ok {
		t.Errorf("env-a read env-c's only result: ok %v, err %v", ok, err)
	}
	if _, ok, err := s.ReadResult(ctx, only, "env-c"); err != nil || !ok {
		t.Errorf("env-c did not read its own result: ok %v, err %v", ok, err)
	}
}

func TestStoreReadEmpty(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	r, ok, err := s.ReadResult(ctx, storeKey(9), "env-a")
	if err != nil || ok || r.ID != 0 {
		t.Errorf("ReadResult on an empty store = %+v, %v, %v; want zero, false, nil", r, ok, err)
	}
	if _, ok, err := s.ResolveAlias(ctx, "env-a", "sha256:x", "linux/amd64"); err != nil || ok {
		t.Errorf("ResolveAlias on an empty store: ok %v, err %v", ok, err)
	}
	if _, _, ok, err := s.Inventory(ctx, 1); err != nil || ok {
		t.Errorf("Inventory on an empty store: ok %v, err %v", ok, err)
	}
}

func TestStoreSaveReplaces(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(4)

	first := saveInput(k, ScopeShared, storeT0, testFinding("CVE-1"), testFinding("CVE-2"))
	first.Inventory = []byte("first-inventory")
	if err := s.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	r1, _, _ := s.ReadResult(ctx, k, "")

	clk.Advance(48 * time.Hour)
	second := saveInput(k, ScopeShared, clk.Now(), testFinding("CVE-3"))
	second.Inventory = []byte("second-inventory")
	if err := s.Save(ctx, second); err != nil {
		t.Fatal(err)
	}
	r2, _, _ := s.ReadResult(ctx, k, "")

	if r2.ID != r1.ID {
		t.Errorf("the header id changed from %d to %d: it is one header per key and scope", r1.ID, r2.ID)
	}
	if !r2.FirstSeenAt.Equal(r1.FirstSeenAt) || !r2.FirstSeenAt.Equal(storeT0) {
		t.Errorf("first_seen_at = %v, want %v kept", r2.FirstSeenAt, storeT0)
	}
	if !r2.LastSeenAt.Equal(clk.Now()) {
		t.Errorf("last_seen_at = %v, want %v advanced", r2.LastSeenAt, clk.Now())
	}
	if !r2.ScannedAt.Equal(clk.Now()) {
		t.Errorf("scanned_at = %v, want %v", r2.ScannedAt, clk.Now())
	}
	fs, err := s.Findings(ctx, r2.ID)
	if err != nil || len(fs) != 1 || fs[0].ID != "CVE-3" {
		t.Errorf("findings = %+v, %v; want only the second set", fs, err)
	}
	gz, sha, ok, err := s.Inventory(ctx, r2.ID)
	if err != nil || !ok || string(gz) != "second-inventory" || len(sha) != 64 {
		t.Errorf("inventory = %q sha %q ok %v err %v; want the second", gz, sha, ok, err)
	}
	var headers, findings int
	if err := s.St.Read.QueryRow(`SELECT COUNT(*) FROM vuln_results`).Scan(&headers); err != nil {
		t.Fatal(err)
	}
	if err := s.St.Read.QueryRow(`SELECT COUNT(*) FROM vuln_findings`).Scan(&findings); err != nil {
		t.Fatal(err)
	}
	if headers != 1 || findings != 1 {
		t.Errorf("%d headers and %d findings stored, want 1 and 1: no history is kept", headers, findings)
	}

	// The CVSS map comes back as the agent normalised it.
	if got := fs[0].CVSS["nvd"]; got.V3Score != 7.5 || got.V3Vector != "CVSS:3.1/AV:N" {
		t.Errorf("cvss = %+v", fs[0].CVSS)
	}

	// A save with zero findings stores the header and an empty set; with no inventory it removes the old.
	clk.Advance(time.Hour)
	if err := s.Save(ctx, saveInput(k, ScopeShared, clk.Now())); err != nil {
		t.Fatal(err)
	}
	r3, ok, err := s.ReadResult(ctx, k, "")
	if err != nil || !ok || r3.Status != StatusScanned {
		t.Fatalf("zero-finding save: %+v ok %v err %v", r3, ok, err)
	}
	if fs, err := s.Findings(ctx, r3.ID); err != nil || len(fs) != 0 {
		t.Errorf("findings after a zero-finding save = %+v, %v", fs, err)
	}
	if _, _, ok, _ := s.Inventory(ctx, r3.ID); ok {
		t.Error("a save with no inventory and no KeepInventory left the old inventory")
	}
	if r3.OSFamily != "debian" || !r3.Analysable || r3.Source.AgentID != "agent-a" || r3.Via != ViaScan {
		t.Errorf("header fields not stored: %+v", r3)
	}
}

func TestStoreSaveAliases(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(5)
	const inspect = "sha256:" + "5555555555555555555555555555555555555555555555555555555555555555"

	in := saveInput(k, ScopeShared, storeT0)
	in.Aliases = []Alias{{Scope: ScopeShared, InspectID: inspect, Platform: k.Platform, StoreKind: "containerd"}}
	if err := s.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	// A second report for the same inspect ID, in env A's scope, teaches A's own alias.
	k2 := storeKey(6)
	in2 := saveInput(k2, "env-a", storeT0)
	in2.Aliases = []Alias{{Scope: "env-a", InspectID: inspect, Platform: k2.Platform}}
	if err := s.Save(ctx, in2); err != nil {
		t.Fatal(err)
	}

	resolve := func(env string) (Key, bool) {
		t.Helper()
		got, ok, err := s.ResolveAlias(ctx, env, inspect, k.Platform)
		if err != nil {
			t.Fatal(err)
		}
		return got, ok
	}
	if got, ok := resolve("env-a"); !ok || got != k2 {
		t.Errorf("env-a resolved %v %v, want its own alias %v", got, ok, k2)
	}
	if got, ok := resolve("env-b"); !ok || got != k {
		t.Errorf("env-b resolved %v %v, want the shared alias %v", got, ok, k)
	}
	if got, ok := resolve("env-c"); !ok || got != k {
		t.Errorf("env-c resolved %v %v, want the shared alias, never env-a's", got, ok)
	}

	// An alias scoped to env A alone is invisible to B and C.
	const only = "sha256:" + "6666666666666666666666666666666666666666666666666666666666666666"
	in3 := saveInput(storeKey(7), "env-a", storeT0)
	in3.Aliases = []Alias{{Scope: "env-a", InspectID: only, Platform: "linux/amd64"}}
	if err := s.Save(ctx, in3); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"env-b", "env-c", ""} {
		if _, ok, _ := s.ResolveAlias(ctx, env, only, "linux/amd64"); ok {
			t.Errorf("env %q resolved an alias scoped to env-a", env)
		}
	}

	// A Save writes an alias only for an inspect ID it was given.
	var n int
	if err := s.St.Read.QueryRow(`SELECT COUNT(*) FROM vuln_aliases`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("%d alias rows, want exactly the 3 given", n)
	}

	// An alias for another platform than the key's is refused: the table has one platform for both.
	bad := saveInput(storeKey(8), ScopeShared, storeT0)
	bad.Aliases = []Alias{{Scope: ScopeShared, InspectID: inspect, Platform: "linux/arm64"}}
	if err := s.Save(ctx, bad); !errors.Is(err, ErrBadSave) {
		t.Errorf("an alias for another platform: err = %v, want ErrBadSave", err)
	}
	if _, ok, _ := s.ResultFor(ctx, storeKey(8), ScopeShared); ok {
		t.Error("a refused save left a header behind")
	}
}

func TestStoreSaveKeepsInventory(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(10)
	first := saveInput(k, ScopeShared, storeT0)
	first.Inventory = []byte("inventory-bytes")
	first.InventorySHA = strings.Repeat("ab", 32)
	if err := s.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	rematch := saveInput(k, ScopeShared, storeT0.Add(time.Hour), testFinding("CVE-NEW"))
	rematch.Via = ViaRematch
	rematch.KeepInventory = true
	if err := s.Save(ctx, rematch); err != nil {
		t.Fatal(err)
	}
	r, _, _ := s.ReadResult(ctx, k, "")
	gz, sha, ok, err := s.Inventory(ctx, r.ID)
	if err != nil || !ok || !bytes.Equal(gz, []byte("inventory-bytes")) || sha != first.InventorySHA {
		t.Errorf("inventory after a re-match = %q %q ok %v err %v; want the stored one", gz, sha, ok, err)
	}
	if r.Via != ViaRematch || !r.LastRematchAt.Equal(rematch.ScannedAt) {
		t.Errorf("via %q last_rematch_at %v; want rematch at %v", r.Via, r.LastRematchAt, rematch.ScannedAt)
	}

	// A full scan after a re-match leaves the pacing clock where the re-match put it.
	full := saveInput(k, ScopeShared, storeT0.Add(2*time.Hour))
	if err := s.Save(ctx, full); err != nil {
		t.Fatal(err)
	}
	r, _, _ = s.ReadResult(ctx, k, "")
	if !r.LastRematchAt.Equal(rematch.ScannedAt) || r.Via != ViaScan {
		t.Errorf("after a full scan: via %q last_rematch_at %v", r.Via, r.LastRematchAt)
	}

	// An inventory over the cap is refused, not stored.
	big := saveInput(storeKey(11), ScopeShared, storeT0)
	big.Inventory = make([]byte, scanwire.MaxInventoryBytes+1)
	if err := s.Save(ctx, big); !errors.Is(err, ErrInventoryTooLarge) {
		t.Errorf("an oversize inventory: err = %v", err)
	}
}

func TestStoreSaveClearsFailure(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	const inspect = "sha256:" + "7777777777777777777777777777777777777777777777777777777777777777"
	for _, id := range []string{inspect, "other"} {
		err := s.St.Q.UpsertVulnFailure(ctx, sqlc.UpsertVulnFailureParams{
			Scope: string(ScopeShared), InspectID: id, Platform: "linux/amd64", EnvID: "env-a",
			LastError: "too_large", Attempts: 1, LastSeenAt: nanos(storeT0),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	has := func(id string) bool {
		t.Helper()
		_, err := s.St.RQ.GetVulnFailure(ctx, sqlc.GetVulnFailureParams{Scope: string(ScopeShared), InspectID: id, Platform: "linux/amd64"})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return err == nil
	}
	in := saveInput(storeKey(12), ScopeShared, storeT0)
	in.ClearFailures = []FailureRef{{Scope: ScopeShared, InspectID: inspect, Platform: "linux/amd64"}}
	if err := s.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	if has(inspect) {
		t.Error("the failure the Save learned the key for is still there")
	}
	if !has("other") {
		t.Error("another holder's failure went too")
	}
}

func TestStoreSaveAtomic(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(13)
	first := saveInput(k, ScopeShared, storeT0, testFinding("CVE-OLD-1"), testFinding("CVE-OLD-2"))
	first.Inventory = []byte("old-inventory")
	if err := s.Save(ctx, first); err != nil {
		t.Fatal(err)
	}

	// 500 findings, one of which has no ID: the table refuses it in the second batch, after the first
	// batch of 200 was already written inside the transaction.
	var many []scanwire.Finding
	for i := range 500 {
		id := fmt.Sprintf("CVE-NEW-%d", i)
		if i == 350 {
			id = ""
		}
		many = append(many, testFinding(id))
	}
	second := saveInput(k, ScopeShared, storeT0.Add(time.Hour), many...)
	second.Inventory = []byte("new-inventory")
	second.Aliases = []Alias{{Scope: ScopeShared, InspectID: "never-stored", Platform: k.Platform}}
	if err := s.Save(ctx, second); err == nil {
		t.Fatal("a finding with no ID was stored")
	}

	r, ok, err := s.ReadResult(ctx, k, "")
	if err != nil || !ok {
		t.Fatalf("the previous result is gone: ok %v err %v", ok, err)
	}
	if !r.ScannedAt.Equal(storeT0) {
		t.Errorf("scanned_at = %v, want the previous %v", r.ScannedAt, storeT0)
	}
	fs, _ := s.Findings(ctx, r.ID)
	if len(fs) != 2 || fs[0].ID != "CVE-OLD-1" || fs[1].ID != "CVE-OLD-2" {
		t.Errorf("findings = %+v, want the previous two", fs)
	}
	if gz, _, _, _ := s.Inventory(ctx, r.ID); string(gz) != "old-inventory" {
		t.Errorf("inventory = %q, want the previous", gz)
	}
	if _, ok, _ := s.ResolveAlias(ctx, "", "never-stored", k.Platform); ok {
		t.Error("an alias of the failed save was stored")
	}
}

func TestFindingsInsertUsesPlaceholdersOnly(t *testing.T) {
	stmt := findingsInsert(3)
	if got := strings.Count(stmt, "?"); got != 3*findingColumns {
		t.Errorf("%d placeholders, want %d", got, 3*findingColumns)
	}
	if strings.Contains(stmt, "CVE") || strings.Contains(stmt, "'") {
		t.Errorf("the statement holds a value: %s", stmt)
	}
}

// BenchmarkStoreSave50k is one Save of a report at the 50,000-finding cap (research A3). It is reported,
// not asserted: the number says how long the single writer is held.
func BenchmarkStoreSave50k(b *testing.B) {
	s, _ := newTestStore(b)
	ctx := testsupport.Context(b)
	findings := make([]scanwire.Finding, scanwire.MaxFindings)
	for i := range findings {
		findings[i] = testFinding(fmt.Sprintf("CVE-2026-%06d", i))
		findings[i].Pkg = fmt.Sprintf("pkg-%d", i%900)
	}
	in := saveInput(storeKey(1), ScopeShared, storeT0, findings...)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := s.Save(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func TestStoreAttempts(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := testsupport.Context(t)

	// A known key with a scanned result keeps its findings and status; only the backoff changes.
	k := storeKey(20)
	if err := s.Save(ctx, saveInput(k, ScopeShared, storeT0, testFinding("CVE-1"))); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Hour)
	next := clk.Now().Add(24 * time.Hour)
	err := s.RecordAttempt(ctx, Attempt{
		Key: k, Scope: ScopeShared, EnvID: "env-z", Code: "timeout", At: clk.Now(), Next: next, Attempts: 2,
		ScannerVersion: "0.61.0", Limits: "mem=1g",
	})
	if err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.ResultFor(ctx, k, ScopeShared)
	if err != nil || !ok {
		t.Fatalf("ResultFor: ok %v err %v", ok, err)
	}
	if r.Status != StatusScanned || r.Source.EnvID != "env-a" || r.Source.AgentID != "agent-a" {
		t.Errorf("an attempt changed the scanned result's status or source: %+v", r)
	}
	if r.LastError != "timeout" || r.Attempts != 2 || !r.NextAttemptAt.Equal(next) || !r.LastAttemptAt.Equal(clk.Now()) ||
		r.BackoffScannerVersion != "0.61.0" || r.BackoffLimits != "mem=1g" {
		t.Errorf("backoff columns not recorded: %+v", r)
	}
	if fs, _ := s.Findings(ctx, r.ID); len(fs) != 1 {
		t.Errorf("an attempt removed the findings: %+v", fs)
	}

	// A key with no row gets a failed header, or an unscannable one.
	k2 := storeKey(21)
	if err := s.RecordAttempt(ctx, Attempt{Key: k2, Scope: "env-a", EnvID: "env-a", Code: "resource_limit", At: clk.Now(), Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	k3 := storeKey(22)
	if err := s.RecordAttempt(ctx, Attempt{Key: k3, Scope: "env-a", EnvID: "env-a", Code: "db_schema", At: clk.Now(), Unscannable: true}); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[Key]Status{k2: StatusFailed, k3: StatusUnscannable} {
		r, ok, err := s.ResultFor(ctx, k, "env-a")
		if err != nil || !ok || r.Status != want || r.Source.EnvID != "env-a" || !r.FirstSeenAt.Equal(clk.Now()) {
			t.Errorf("header for %v = %+v ok %v err %v; want %s", k, r, ok, err, want)
		}
	}
	// A failed header does not count as a result from its environment, and has no findings.
	if n, err := s.CountFromEnv(ctx, "env-a"); err != nil || n != 1 {
		t.Errorf("CountFromEnv = %d, %v; want the one scanned result", n, err)
	}

	// A later full scan clears the backoff of a failed header.
	if err := s.Save(ctx, saveInput(k2, "env-a", clk.Now())); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.ResultFor(ctx, k2, "env-a"); r.Status != StatusScanned || r.LastError != "" || r.Attempts != 0 || !r.NextAttemptAt.IsZero() {
		t.Errorf("a scan did not clear the backoff: %+v", r)
	}

	// A not-yet-keyed holder's failure is upserted and read back; a later one replaces it.
	f := Failure{
		Scope: ScopeShared, InspectID: "sha256:abc", Platform: "linux/amd64", EnvID: "env-a", Code: "too_large",
		At: clk.Now(), Next: next, Attempts: 1, ScannerVersion: "0.60.0", Limits: "mem=1g",
	}
	if err := s.RecordFailure(ctx, f); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.FailureFor(ctx, f.Scope, f.InspectID, f.Platform)
	f.LastSeenAt = clk.Now()
	if err != nil || !ok || got != f {
		t.Fatalf("FailureFor = %+v ok %v err %v; want %+v", got, ok, err, f)
	}
	f.Attempts, f.Code = 2, "timeout"
	if err := s.RecordFailure(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.FailureFor(ctx, f.Scope, f.InspectID, f.Platform); got.Attempts != 2 || got.Code != "timeout" {
		t.Errorf("a second failure did not replace the first: %+v", got)
	}
	// Scopes are separate: the same inspect ID in another scope has no row.
	if _, ok, _ := s.FailureFor(ctx, "env-b", f.InspectID, f.Platform); ok {
		t.Error("a failure in the shared scope was read from env-b's")
	}
}

func TestStoreReadFallsThroughAFailedHeader(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(3)
	if err := s.RecordAttempt(ctx, Attempt{Key: k, Scope: "env-a", EnvID: "env-a", Code: "timeout", At: storeT0, Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	r, ok, err := s.ReadResult(ctx, k, "env-a")
	if err != nil || !ok || r.Status != StatusFailed {
		t.Fatalf("with only a failed header: %+v ok %v err %v", r, ok, err)
	}
	if err := s.Save(ctx, saveInput(k, ScopeShared, storeT0)); err != nil {
		t.Fatal(err)
	}
	r, _, _ = s.ReadResult(ctx, k, "env-a")
	if r.Scope != ScopeShared || r.Status != StatusScanned {
		t.Errorf("a failed own-scope header hid the shared result: %+v", r)
	}
}

func TestStoreRevoked(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	a1, a2 := storeKey(30), storeKey(31)
	other := storeKey(32)
	for _, in := range []SaveInput{
		saveInput(a1, ScopeShared, storeT0),
		saveInput(a2, "env-a", storeT0),
		saveInput(other, ScopeShared, storeT0),
	} {
		if in.Key == other {
			in.Source.AgentID = "agent-b"
		}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	// A failed header has no source agent and is never matched, even by an empty agent ID.
	if err := s.RecordAttempt(ctx, Attempt{Key: storeKey(33), Scope: ScopeShared, Code: "timeout", At: storeT0}); err != nil {
		t.Fatal(err)
	}

	refs, err := s.MarkSourceRevoked(ctx, []string{"agent-a", ""})
	if err != nil {
		t.Fatal(err)
	}
	want := map[ResultRef]bool{{Key: a1, Scope: ScopeShared}: true, {Key: a2, Scope: "env-a"}: true}
	if len(refs) != len(want) {
		t.Fatalf("refs = %+v, want %v", refs, want)
	}
	for _, r := range refs {
		if !want[r] {
			t.Errorf("unexpected ref %+v", r)
		}
	}
	revoked := func(k Key, scope Scope) bool {
		r, ok, err := s.ResultFor(ctx, k, scope)
		if err != nil || !ok {
			t.Fatalf("ResultFor(%v): ok %v err %v", k, ok, err)
		}
		return r.SourceRevoked
	}
	if !revoked(a1, ScopeShared) || !revoked(a2, "env-a") {
		t.Error("agent-a's results are not marked")
	}
	if revoked(other, ScopeShared) || revoked(storeKey(33), ScopeShared) {
		t.Error("a result of another agent, or a failed header, was marked")
	}
	// The mark stays readable, and the next full scan clears it.
	if _, ok, _ := s.ReadResult(ctx, a1, ""); !ok {
		t.Error("a revoked result is not readable")
	}
	if err := s.Save(ctx, saveInput(a1, ScopeShared, storeT0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if revoked(a1, ScopeShared) {
		t.Error("a new scan left the revoked mark")
	}
	if refs, err := s.MarkSourceRevoked(ctx, nil); err != nil || refs != nil {
		t.Errorf("no agents: refs %v err %v", refs, err)
	}
}

// TestStoreRematchKeepsTheRevokedMark: only a full scan ends a revocation (D-03, D-11.3). A re-match Save keeps the
// revoked mark and the source of the inventory it re-matched, and a revoked result is not due a re-match (review
// CR-01, AP-01).
func TestStoreRematchKeepsTheRevokedMark(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(40)
	first := saveInput(k, ScopeShared, storeT0, testFinding("CVE-OLD"))
	first.Inventory = []byte("inventory")
	if err := s.Save(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkSourceRevoked(ctx, []string{"agent-a"}); err != nil {
		t.Fatal(err)
	}
	read := func() Result {
		t.Helper()
		r, ok, err := s.ResultFor(ctx, k, ScopeShared)
		if err != nil || !ok {
			t.Fatalf("ResultFor: ok %v err %v", ok, err)
		}
		return r
	}

	due, err := s.DueRematch(ctx, storeT0.Add(24*time.Hour), storeT0.Add(24*time.Hour), 10)
	if err != nil || len(due) != 0 {
		t.Errorf("a revoked result is due a re-match: %v, %v", due, err)
	}

	rematch := saveInput(k, ScopeShared, storeT0.Add(time.Hour), testFinding("CVE-NEW"))
	rematch.Via, rematch.KeepInventory = ViaRematch, true
	rematch.Source = Source{EnvID: "env-b", AgentID: "agent-b", NodeID: "node-b", ScannerName: "trivy", ScannerVersion: "0.61.0"}
	if err := s.Save(ctx, rematch); err != nil {
		t.Fatal(err)
	}
	r := read()
	if !r.SourceRevoked || r.Source.AgentID != "agent-a" || r.Source.EnvID != "env-a" || r.Source.NodeID != "node-a" {
		t.Errorf("after a re-match: revoked %v source %+v; want the mark and agent-a's source kept", r.SourceRevoked, r.Source)
	}
	if r.Via != ViaRematch || r.Source.ScannerVersion != "0.61.0" {
		t.Errorf("after a re-match: via %q scanner %q; want the re-match's own via and scanner", r.Via, r.Source.ScannerVersion)
	}
	if ids := keysFindings(t, s, r.ID); len(ids) != 1 || ids[0] != "CVE-NEW" {
		t.Errorf("findings = %v, want the re-match's", ids)
	}

	full := saveInput(k, ScopeShared, storeT0.Add(2*time.Hour), testFinding("CVE-FULL"))
	full.Source = Source{EnvID: "env-b", AgentID: "agent-b", NodeID: "node-b", ScannerName: "trivy", ScannerVersion: "0.61.0"}
	if err := s.Save(ctx, full); err != nil {
		t.Fatal(err)
	}
	if r := read(); r.SourceRevoked || r.Source.AgentID != "agent-b" || r.Via != ViaScan {
		t.Errorf("after a full scan: revoked %v source %+v via %q; want the mark cleared and agent-b the source", r.SourceRevoked, r.Source, r.Via)
	}
}

// keysFindings lists the vuln IDs stored for a result.
func keysFindings(t testing.TB, s *Store, id int64) []string {
	t.Helper()
	fs, err := s.Findings(testsupport.Context(t), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range fs {
		out = append(out, f.ID)
	}
	return out
}

func TestStoreDueRematch(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	build := storeT0                      // the mirror's build
	oldBuild := build.Add(-6 * time.Hour) // what the stored results were matched against
	cut := storeT0.Add(-24 * time.Hour)   // re-matched since this instant is too recent

	put := func(n int, env string, built time.Time, via Via, scannedAt time.Time) Key {
		t.Helper()
		k := storeKey(n)
		in := saveInput(k, ScopeShared, scannedAt)
		in.Source.EnvID = env
		in.DBBuiltAt = built
		in.Via = via
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
		return k
	}
	// Inserted out of order on purpose: the answer is ordered by source environment, then digest.
	c := put(3, "env-b", oldBuild, ViaScan, storeT0.Add(-30*time.Hour))
	a2 := put(2, "env-a", oldBuild, ViaScan, storeT0.Add(-30*time.Hour))
	b1 := put(1, "env-b", oldBuild, ViaRematch, storeT0.Add(-48*time.Hour)) // re-matched 48 h ago: due again
	a1 := put(4, "env-a", oldBuild, ViaRematch, storeT0.Add(-1*time.Hour))  // re-matched 1 h ago: not due
	put(5, "env-a", build, ViaScan, storeT0)                                // built on the current DB: not due
	if err := s.RecordAttempt(ctx, Attempt{Key: storeKey(6), Scope: ScopeShared, EnvID: "env-a", Code: "timeout", At: storeT0}); err != nil {
		t.Fatal(err)
	}

	got, err := s.DueRematch(ctx, build, cut, 10)
	if err != nil {
		t.Fatal(err)
	}
	var keys []Key
	for _, r := range got {
		keys = append(keys, r.Key)
	}
	want := []Key{a2, b1, c} // env-a (a2), then env-b by digest (b1 < c)
	if len(keys) != len(want) {
		t.Fatalf("due = %v, want %v (a1 %v is too recent)", keys, want, a1)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Errorf("due[%d] = %v, want %v", i, keys[i], want[i])
		}
	}
	if got, _ := s.DueRematch(ctx, build, cut, 2); len(got) != 2 {
		t.Errorf("limit 2 returned %d", len(got))
	}
}

func TestStoreStaleDB(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	k := storeKey(40)
	if err := s.Save(ctx, saveInput(k, ScopeShared, storeT0)); err != nil {
		t.Fatal(err)
	}
	ref := ResultRef{Key: k, Scope: ScopeShared}
	if err := s.SetStaleDB(ctx, ref, true); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.ResultFor(ctx, k, ScopeShared); !r.StaleDB {
		t.Error("stale_db not set")
	}
	if err := s.SetStaleDB(ctx, ref, false); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.ResultFor(ctx, k, ScopeShared); r.StaleDB {
		t.Error("stale_db not cleared")
	}
	// A result written by a scan clears the mark.
	if err := s.SetStaleDB(ctx, ref, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, saveInput(k, ScopeShared, storeT0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.ResultFor(ctx, k, ScopeShared); r.StaleDB {
		t.Error("a new result kept the stale_db mark")
	}
}

func TestStoreGC(t *testing.T) {
	s, clk := newTestStore(t)
	ctx := testsupport.Context(t)
	old, kept, touched := storeKey(50), storeKey(51), storeKey(52)

	// Three results seen at T0 with findings and inventories; an alias and a failure each for old and kept.
	for i, k := range []Key{old, kept, touched} {
		in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-1"), testFinding("CVE-2"))
		in.Inventory = []byte("inv")
		in.Aliases = []Alias{{Scope: ScopeShared, InspectID: fmt.Sprintf("inspect-%d", i), Platform: k.Platform}}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	fail := func(id string) {
		t.Helper()
		if err := s.RecordFailure(ctx, Failure{Scope: ScopeShared, InspectID: id, Platform: "linux/amd64", Code: "timeout", At: clk.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	fail("failing-old")

	clk.Advance(20 * 24 * time.Hour)
	// A pass 20 days on sees `kept` and `touched` (and one alias and the failure of a second holder).
	fail("failing-kept")
	if err := s.TouchSeen(ctx,
		[]ResultRef{{Key: kept, Scope: ScopeShared}, {Key: touched, Scope: ScopeShared}},
		[]AliasRef{{Scope: ScopeShared, InspectID: "inspect-1", Platform: "linux/amd64"}, {Scope: ScopeShared, InspectID: "inspect-2", Platform: "linux/amd64"}},
		nil, clk.Now()); err != nil {
		t.Fatal(err)
	}
	// A known-key failed header that nobody holds ages out the same way as a result.
	if err := s.RecordAttempt(ctx, Attempt{Key: storeKey(53), Scope: "env-a", Code: "timeout", At: storeT0, Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	// Re-stamp it as seen at T0 (the attempt above stamped the store's clock, which is now 20 days on).
	if _, err := s.St.Write.ExecContext(ctx, `UPDATE vuln_results SET last_seen_at = ? WHERE scope = 'env-a'`, nanos(storeT0)); err != nil {
		t.Fatal(err)
	}

	clk.Advance(15 * 24 * time.Hour) // 35 days after T0, 15 after the pass
	counts, err := s.GC(ctx, clk.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := GCCounts{Results: 2, Findings: 2, Inventories: 1, Aliases: 1, Failures: 1}
	if counts != want {
		t.Errorf("GC counts = %+v, want %+v", counts, want)
	}
	if _, ok, _ := s.ResultFor(ctx, old, ScopeShared); ok {
		t.Error("the unseen result is still there")
	}
	if _, ok, _ := s.ResultFor(ctx, storeKey(53), "env-a"); ok {
		t.Error("the unseen failed header is still there")
	}
	for _, k := range []Key{kept, touched} {
		r, ok, _ := s.ResultFor(ctx, k, ScopeShared)
		if !ok {
			t.Fatalf("the seen result %v was deleted", k)
		}
		if fs, _ := s.Findings(ctx, r.ID); len(fs) != 2 {
			t.Errorf("a kept result lost findings: %+v", fs)
		}
		if _, _, ok, _ := s.Inventory(ctx, r.ID); !ok {
			t.Error("a kept result lost its inventory")
		}
	}
	// Cascade: no orphan findings or inventories are left behind.
	var orphans int
	if err := s.St.Read.QueryRow(`SELECT (SELECT COUNT(*) FROM vuln_findings WHERE result_id NOT IN (SELECT id FROM vuln_results))
		+ (SELECT COUNT(*) FROM vuln_inventories WHERE result_id NOT IN (SELECT id FROM vuln_results))`).Scan(&orphans); err != nil || orphans != 0 {
		t.Errorf("orphans = %d, err %v", orphans, err)
	}
	if _, ok, _ := s.ResolveAlias(ctx, "", "inspect-0", "linux/amd64"); ok {
		t.Error("the unseen alias is still there")
	}
	if _, ok, _ := s.ResolveAlias(ctx, "", "inspect-1", "linux/amd64"); !ok {
		t.Error("a seen alias was deleted")
	}
	if _, ok, _ := s.FailureFor(ctx, ScopeShared, "failing-old", "linux/amd64"); ok {
		t.Error("the unseen failure is still there")
	}
	if _, ok, _ := s.FailureFor(ctx, ScopeShared, "failing-kept", "linux/amd64"); !ok {
		t.Error("a seen failure was deleted")
	}
	// GC is idempotent.
	if counts, err := s.GC(ctx, clk.Now().Add(-30*24*time.Hour)); err != nil || counts != (GCCounts{}) {
		t.Errorf("a second GC = %+v, %v", counts, err)
	}
}

func TestStoreCountFromEnv(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := testsupport.Context(t)
	for i, env := range []string{"env-a", "env-a", "env-b"} {
		in := saveInput(storeKey(60+i), ScopeShared, storeT0)
		in.Source.EnvID = env
		if i == 1 {
			in.Scope = "env-a" // a non-sharing environment's own result counts too
		}
		if err := s.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	for env, want := range map[string]int{"env-a": 2, "env-b": 1, "env-c": 0} {
		if n, err := s.CountFromEnv(ctx, env); err != nil || n != want {
			t.Errorf("CountFromEnv(%s) = %d, %v; want %d", env, n, err, want)
		}
	}
}
