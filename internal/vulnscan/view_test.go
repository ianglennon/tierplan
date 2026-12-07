// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// viewer is a Viewer over the rig's service, store and policy cache.
func (r *rig) viewer() *Viewer { return &Viewer{Service: r.svc, Store: r.store, Policy: r.cache} }

func TestViewScanned(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	k := storeKey(1)
	h := r.addClassic("env-a", "agent-a", k)
	h.Names, h.Stacks, h.Used = []string{"registry.example/app:1"}, []string{"web"}, true
	r.holders.set("env-a", h)
	in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-2024-0001"), testFinding("CVE-2024-0002"))
	in.Source.ScannerDigest = ingestScanner
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}

	got, err := r.viewer().View(ctx, "env-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("View = %+v, want one entry", got)
	}
	s := got[0]
	if s.Key == nil || *s.Key != k || s.Platform != k.Platform || s.State != ImageScanned || !s.HasResult {
		t.Fatalf("entry = %+v, want %v scanned with a result", s, k)
	}
	if s.Counts.High != 2 || s.Counts.Critical != 0 {
		t.Errorf("counts = %+v, want two high", s.Counts)
	}
	if s.Via != ImageViaFull || s.Scope != ScopeShared || s.DBSchema != 2 || !s.DBBuiltAt.Equal(storeT0.Add(-time.Hour)) || !s.ScannedAt.Equal(storeT0) {
		t.Errorf("entry = %+v, want a full scan in the shared scope with its DB build", s)
	}
	want := SourceView{EnvID: "env-a", AgentID: "agent-a", NodeID: "node-a", ScannerName: "trivy", ScannerVersion: "0.60.0", ScannerDigest: ingestScanner}
	if s.Source != want {
		t.Errorf("source = %+v, want %+v", s.Source, want)
	}
	if s.Nodes != 1 || !s.Used || len(s.Names) != 1 || s.Names[0] != "registry.example/app:1" || len(s.Stacks) != 1 || s.Stacks[0] != "web" || len(s.ImageIDs) != 1 {
		t.Errorf("holders = %+v, want one node, used, one name, stack and ID", s)
	}
}
