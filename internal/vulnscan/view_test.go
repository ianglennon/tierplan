// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// viewer is a Viewer over the rig's service, store and policy cache.
func (r *rig) viewer() *Viewer {
	return &Viewer{Service: r.svc, Store: r.store, Policy: r.cache, Ignores: IgnoreStore{Q: r.ps.Q, W: r.ps.W}, Now: r.clk.Now}
}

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

// addNamed puts a classic holder of k, with the given names, on an agent in env that can take work.
func (r *rig) addNamed(env, agent string, k Key, names ...string) Holder {
	r.t.Helper()
	h := classicHolder(env, agent, k)
	h.Names = names
	h.Used = true // a running container uses it, so its findings count toward the bell (D-24)
	r.holders.set(env, append(r.holdersOf(env), h)...)
	r.addAgent(agent, 1)
	return h
}

// viewOf returns the entry of k in env's view.
func viewOf(t *testing.T, v *Viewer, env string, k Key) ImageState {
	t.Helper()
	all, err := v.View(testsupport.Context(t), env)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.Key != nil && *s.Key == k {
			return s
		}
	}
	t.Fatalf("View(%q) = %+v, want an entry for %v", env, all, k)
	return ImageState{}
}

func TestViewStates(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	v := r.viewer()
	keys := map[string]Key{}
	for i, name := range []string{"not_scanned", "scanning", "scanned", "failed", "unscannable", "stale_db", "source_revoked"} {
		keys[name] = storeKey(i + 1)
		r.addNamed("env-a", "agent-"+name, keys[name], name+":1")
	}
	save := func(name string, mutate func(*SaveInput)) {
		t.Helper()
		in := saveInput(keys[name], ScopeShared, storeT0, testFinding("CVE-2024-0001"))
		in.Source.AgentID = "agent-" + name
		if mutate != nil {
			mutate(&in)
		}
		if err := r.store.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	// A scanning key keeps the counts of its last result.
	save("scanning", nil)
	save("scanned", nil)
	save("stale_db", nil)
	save("source_revoked", nil)
	if err := r.store.SetStaleDB(ctx, ResultRef{Key: keys["stale_db"], Scope: ScopeShared}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.MarkSourceRevoked(ctx, []string{"agent-source_revoked"}); err != nil {
		t.Fatal(err)
	}
	next := storeT0.Add(time.Hour)
	err := r.store.RecordAttempt(ctx, Attempt{Key: keys["failed"], Scope: ScopeShared, EnvID: "env-a", Code: scanwire.ErrTooLarge, At: storeT0, Next: next, Attempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	err = r.store.RecordAttempt(ctx, Attempt{Key: keys["unscannable"], Scope: ScopeShared, EnvID: "env-a", Code: "no_os", At: storeT0, Attempts: 1, Unscannable: true})
	if err != nil {
		t.Fatal(err)
	}

	// The scanning key is held open on its agent.
	release := r.hub.holdAgent("agent-scanning")
	r.start()
	w2, _ := newWaiter("env-a")
	r.svc.Submit(keyReq(keys["scanning"], "env-a", PriorityOnDemand, w2))
	testsupport.Await(t, "the scan to start", r.hub.started)
	t.Cleanup(func() { close(release) })

	for name, want := range map[string]string{
		"not_scanned": ImageNotScanned, "scanning": ImageScanning, "scanned": ImageScanned, "failed": ImageFailed,
		"unscannable": ImageUnscannable, "stale_db": ImageStaleDB, "source_revoked": ImageSourceRevoked,
	} {
		if got := viewOf(t, v, "env-a", keys[name]); got.State != want {
			t.Errorf("%s: state = %q, want %q (%+v)", name, got.State, want, got)
		}
	}
	if s := viewOf(t, v, "env-a", keys["scanning"]); !s.HasResult || s.Counts.High != 1 {
		t.Errorf("scanning: %+v, want the last result's counts kept", s)
	}
	f := viewOf(t, v, "env-a", keys["failed"])
	if f.Code != scanwire.ErrTooLarge || !f.NextRetry.Equal(next) || f.HasResult || f.Source != (SourceView{}) {
		t.Errorf("failed: %+v, want code too_large, the next retry and no source", f)
	}
	if u := viewOf(t, v, "env-a", keys["unscannable"]); u.Reason != "no_os" {
		t.Errorf("unscannable: reason %q, want the stored one", u.Reason)
	}
	if ns := viewOf(t, v, "env-a", keys["not_scanned"]); ns.HasResult || ns.Counts != (Counts{}) || ns.Via != "" {
		t.Errorf("not_scanned: %+v, want no result", ns)
	}
}

func TestViewLiveReasons(t *testing.T) {
	r := newRig(t, "env-a")
	v := r.viewer()
	local, old, off := storeKey(1), storeKey(2), storeKey(3)

	lh := classicHolder("env-a", "", local)
	lh.Local = true
	oh := classicHolder("env-a", "agent-old", old) // connected, but it reported no scan facts
	r.holders.set("env-a", lh, oh)
	r.addNamed("env-a", "agent-off", off)
	r.hub.mu.Lock()
	view := r.hub.views["agent-off"]
	view.Facts.State = wire.ScanStateDisabledByHost
	r.hub.views["agent-off"] = view
	r.hub.mu.Unlock()

	for k, want := range map[Key]string{local: "local_socket_only", old: "agent_needs_update", off: "disabled_by_host"} {
		s := viewOf(t, v, "env-a", k)
		if s.State != ImageUnscannable || s.Reason != want {
			t.Errorf("%v: %q %q, want unscannable %q", k, s.State, s.Reason, want)
		}
	}
	// A holder that can scan leaves the image not scanned.
	ok := storeKey(4)
	r.addNamed("env-a", "agent-ok", ok)
	if s := viewOf(t, v, "env-a", ok); s.State != ImageNotScanned || s.Reason != "" {
		t.Errorf("a capable holder: %q %q, want not_scanned", s.State, s.Reason)
	}
}

func TestViewUnresolved(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	v := r.viewer()
	h := hintHolder("env-a", "agent-a", "inspect-1", "layer-1")
	r.holders.set("env-a", h)
	r.addAgent("agent-a", 1)

	all, err := v.View(ctx, "env-a")
	if err != nil || len(all) != 1 {
		t.Fatalf("View = %+v, %v, want one entry", all, err)
	}
	if s := all[0]; s.Key != nil || s.Platform != "linux/amd64" || s.State != ImageNotScanned || !slices.Equal(s.ImageIDs, []string{"inspect-1"}) {
		t.Errorf("no failure row: %+v, want not_scanned keyed by image ID and platform", s)
	}

	next := storeT0.Add(time.Hour)
	if err := r.store.RecordFailure(ctx, Failure{Scope: ScopeShared, InspectID: "inspect-1", Platform: "linux/amd64", EnvID: "env-a", Code: scanwire.ErrTooLarge, At: storeT0, Next: next, Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	all, err = v.View(ctx, "env-a")
	if err != nil || len(all) != 1 {
		t.Fatalf("View = %+v, %v, want one entry", all, err)
	}
	if s := all[0]; s.State != ImageFailed || s.Code != scanwire.ErrTooLarge || !s.NextRetry.Equal(next) || s.Key != nil {
		t.Errorf("with a failure row: %+v, want failed too_large with the next retry", s)
	}
}

func TestViewTwoEnvs(t *testing.T) {
	r := newRig(t, "env-a", "env-b")
	ctx := testsupport.Context(t)
	v := r.viewer()
	k := storeKey(1)
	r.addNamed("env-a", "agent-a", k, "app:1")
	r.addNamed("env-b", "agent-b", k, "app:1")
	shared := saveInput(k, ScopeShared, storeT0, testFinding("CVE-SHARED"))
	shared.Source.EnvID = "env-x"
	if err := r.store.Save(ctx, shared); err != nil {
		t.Fatal(err)
	}

	for _, env := range []string{"env-a", "env-b"} {
		if s := viewOf(t, v, env, k); s.State != ImageScanned || s.Scope != ScopeShared || s.Source.EnvID != "env-x" {
			t.Errorf("%s sharing: %+v, want the one shared result", env, s)
		}
	}

	// env-b stops sharing (AP-02, D-03): that only keeps its own results from others. It still reads the shared
	// result, as the periodic and on-demand paths do, so the read model agrees with them.
	off := false
	r.setPolicy("env-b", Overrides{ShareResults: &off})
	if s := viewOf(t, v, "env-b", k); s.State != ImageScanned || s.Scope != ScopeShared || !s.HasResult || s.Counts.High != 1 {
		t.Errorf("env-b not sharing, no scoped result: %+v, want the shared result", s)
	}
	if _, fs, ok, err := v.Detail(ctx, "env-b", k); err != nil || !ok || len(fs) != 1 {
		t.Errorf("env-b Detail with sharing off = %d findings, ok %v, err %v, want the shared result's one finding", len(fs), ok, err)
	}
	if s := viewOf(t, v, "env-a", k); s.State != ImageScanned || s.Scope != ScopeShared {
		t.Errorf("env-a after env-b stopped sharing: %+v, want the shared result still", s)
	}
	own := saveInput(k, "env-b", storeT0.Add(time.Minute), testFinding("CVE-B1"), testFinding("CVE-B2"), testFinding("CVE-B3"))
	own.Source.EnvID = "env-b"
	if err := r.store.Save(ctx, own); err != nil {
		t.Fatal(err)
	}
	if s := viewOf(t, v, "env-b", k); s.State != ImageScanned || s.Scope != "env-b" || s.Counts.High != 3 {
		t.Errorf("env-b with its own result: %+v, want its scoped result", s)
	}
	if s := viewOf(t, v, "env-a", k); s.Scope != ScopeShared || s.Counts.High != 1 {
		t.Errorf("env-a: %+v, want it never to read env-b's scoped result", s)
	}
}

func TestViewEmpty(t *testing.T) {
	r := newRig(t, "env-a")
	all, err := r.viewer().View(testsupport.Context(t), "env-a")
	if err != nil || all == nil || len(all) != 0 {
		t.Fatalf("View of an environment with no images = %#v, %v, want an empty non-nil slice", all, err)
	}
}

func TestViewOrder(t *testing.T) {
	r := newRig(t, "env-a")
	zeta := storeKey(9)
	alphaHigh, alphaLow := storeKey(5), storeKey(2)
	alphaArm := Key{Digest: storeKey(1).Digest, Platform: "linux/arm64"}
	r.addNamed("env-a", "agent-1", zeta, "zeta:1")
	r.addNamed("env-a", "agent-2", alphaHigh, "beta:2", "alpha:1")
	r.addNamed("env-a", "agent-3", alphaArm, "alpha:1")
	r.addNamed("env-a", "agent-4", alphaLow, "alpha:1")

	all, err := r.viewer().View(testsupport.Context(t), "env-a")
	if err != nil {
		t.Fatal(err)
	}
	var got []Key
	for _, s := range all {
		got = append(got, *s.Key)
	}
	want := []Key{alphaLow, alphaHigh, alphaArm, zeta}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want first name, then platform, then key: %v", got, want)
	}
	if n := all[1].Names; !slices.Equal(n, []string{"alpha:1", "beta:2"}) {
		t.Errorf("names = %v, want them sorted", n)
	}
}

func TestViewQueued(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	k := storeKey(1)
	r.addNamed("env-a", "agent-a", k, "app:1")
	in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-2024-0001"))
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	// No service runs, so the item stays queued.
	w, _ := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityOnDemand, w))

	s := viewOf(t, r.viewer(), "env-a", k)
	if s.State != ImageQueued || !s.HasResult || s.Counts.High != 1 || s.Source.AgentID != "agent-a" {
		t.Errorf("entry = %+v, want queued with the last result's counts and source kept", s)
	}
	// Another environment's queue does not show on this one's view.
	r2 := newRig(t, "env-a", "env-b")
	r2.addNamed("env-b", "agent-b", k, "app:1")
	w2, _ := newWaiter("env-a")
	r2.svc.Submit(keyReq(k, "env-a", PriorityOnDemand, w2))
	if s := viewOf(t, r2.viewer(), "env-b", k); s.State == ImageQueued {
		t.Errorf("env-b = %+v, want env-a's queued item not to show on it", s)
	}
}

func TestViewDetail(t *testing.T) {
	r := newRig(t, "env-a", "env-b")
	ctx := testsupport.Context(t)
	v := r.viewer()
	held, bare, elsewhere := storeKey(1), storeKey(2), storeKey(3)
	r.addNamed("env-a", "agent-a", held, "app:1")
	r.addNamed("env-a", "agent-a2", bare, "bare:1")
	r.addNamed("env-b", "agent-b", elsewhere, "other:1")

	finding := func(id, pkg, severity string) scanwire.Finding {
		f := testFinding(id)
		f.Pkg, f.Severity = pkg, severity
		return f
	}
	in := saveInput(held, ScopeShared, storeT0,
		finding("CVE-2024-0003", "libc", "LOW"), finding("CVE-2024-0009", "zlib", "critical"), finding("CVE-2024-0002", "b-pkg", "HIGH"),
		finding("CVE-2024-0002", "a-pkg", "HIGH"), finding("CVE-2024-0001", "libx", "HIGH"), finding("CVE-2024-0004", "liby", "MEDIUM"),
		finding("CVE-2024-0005", "libz", "UNKNOWN"))
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Save(ctx, saveInput(elsewhere, ScopeShared, storeT0, testFinding("CVE-2024-0100"))); err != nil {
		t.Fatal(err)
	}

	s, fs, ok, err := v.Detail(ctx, "env-a", held)
	if err != nil || !ok || s.State != ImageScanned || s.Key == nil || *s.Key != held {
		t.Fatalf("Detail = %+v, %v, %v; want the scanned entry of %v", s, ok, err, held)
	}
	var got []string
	for _, f := range fs {
		got = append(got, f.Severity+" "+f.ID+" "+f.Pkg)
	}
	want := []string{
		"critical CVE-2024-0009 zlib", "HIGH CVE-2024-0001 libx", "HIGH CVE-2024-0002 a-pkg", "HIGH CVE-2024-0002 b-pkg",
		"MEDIUM CVE-2024-0004 liby", "LOW CVE-2024-0003 libc", "UNKNOWN CVE-2024-0005 libz",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings = %q, want severity (critical first), then ID, then package: %q", got, want)
	}
	if fs[1].CVSS["nvd"].V3Score != 7.5 {
		t.Errorf("CVSS = %+v, want the stored map", fs[1].CVSS)
	}

	// A held key with no result has the state and no findings, not nil.
	s, fs, ok, err = v.Detail(ctx, "env-a", bare)
	if err != nil || !ok || s.State != ImageNotScanned || fs == nil || len(fs) != 0 {
		t.Errorf("Detail of an unscanned key = %+v, %#v, %v, %v; want not_scanned and an empty non-nil list", s, fs, ok, err)
	}
	// A key that only another environment holds, and a key nobody holds, are the same: not held.
	for name, k := range map[string]Key{"held by env-b": elsewhere, "held by nobody": storeKey(99)} {
		if s, fs, ok, err := v.Detail(ctx, "env-a", k); err != nil || ok || len(fs) != 0 || s.Key != nil {
			t.Errorf("Detail of a key %s = %+v, %v, %v, %v; want not held and nothing else", name, s, fs, ok, err)
		}
	}
}

// scoredFinding is a finding whose NVD v3 score is score, with a fixed version when fixed is not empty.
func scoredFinding(id, severity string, score float64, fixed string) scanwire.Finding {
	return scanwire.Finding{
		ID: id, Pkg: "openssl", PkgType: "os", Installed: "3.0.1", Fixed: fixed, Severity: severity,
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: score, V3Vector: "CVSS:3.1/AV:N"}},
	}
}

// verdictFindings are one critical finding with a fix, one high without and one low without.
func verdictFindings() []scanwire.Finding {
	return []scanwire.Finding{
		scoredFinding("CVE-2026-0001", "CRITICAL", 9.8, "3.0.2"),
		scoredFinding("CVE-2026-0002", "HIGH", 7.5, ""),
		scoredFinding("CVE-2026-0003", "LOW", 3.1, ""),
	}
}

// holdScanned makes env hold the image k under names and stores a scanned result of it with the findings.
func (r *rig) holdScanned(env string, k Key, names []string, fs ...scanwire.Finding) {
	r.t.Helper()
	agent := "agent-" + env + "-" + k.Digest[len(k.Digest)-4:]
	r.addNamed(env, agent, k, names...)
	in := saveInput(k, ScopeShared, storeT0, fs...)
	in.Source.AgentID = agent
	// Storing the largest result (50,000 findings) takes more than one Deadline on a loaded machine under -race.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := r.store.Save(ctx, in); err != nil {
		r.t.Fatal(err)
	}
}

func TestViewVerdict(t *testing.T) {
	r := newRig(t, "env-a")
	k, other := storeKey(1), storeKey(2)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	r.addNamed("env-a", "agent-other", other, "other:1")

	v := r.viewer()
	got := viewOf(t, v, "env-a", k)
	want := &ImageVerdict{
		Thresholds: vulns.Thresholds{NotifyMin: 70, BlockMin: 90},
		Summary:    vulns.Summary{Critical: 1, High: 1, Low: 1, Notify: 2, NotifyCritical: 1, NotifyHigh: 1, Block: 1, Fixable: 1, NoFix: 2, WorstTenths: 98},
	}
	if got.Verdict == nil || *got.Verdict != *want {
		t.Fatalf("verdict = %+v, want %+v", got.Verdict, want)
	}
	if s := viewOf(t, v, "env-a", other); s.Verdict != nil {
		t.Errorf("an image not scanned has verdict %+v, want none", s.Verdict)
	}
}

func TestViewRepositories(t *testing.T) {
	r := newRig(t, "env-a")
	k, k2, k3 := storeKey(1), storeKey(2), storeKey(3)
	digest := "sha256:" + strings.Repeat("a", 64)
	r.holdScanned("env-a", k, []string{"web:1", "web@" + digest, "ghcr.io/acme/app:2"}, verdictFindings()...)
	r.addNamed("env-a", "agent-none", k2)
	r.addNamed("env-a", "agent-weird", k3, "<none>:<none>")

	v := r.viewer()
	got := viewOf(t, v, "env-a", k)
	if want := []string{"docker.io/library/web", "ghcr.io/acme/app"}; !slices.Equal(got.Repositories, want) {
		t.Errorf("repositories = %v, want %v", got.Repositories, want)
	}
	for _, key := range []Key{k2, k3} {
		if s := viewOf(t, v, "env-a", key); s.Repositories == nil || len(s.Repositories) != 0 {
			t.Errorf("repositories of %v = %#v, want empty and not nil", key, s.Repositories)
		}
	}
}

func TestViewContainers(t *testing.T) {
	r := newRig(t, "env-a")
	k := storeKey(1)
	h1 := r.addNamed("env-a", "agent-1", k, "web:1")
	h2 := classicHolder("env-a", "agent-2", k)
	h1.Containers = []HolderContainer{{ID: "c2", Name: "web-b", NodeID: "agent-1"}}
	h2.Containers = []HolderContainer{{ID: "c1", Name: "web-a", Service: "web", NodeID: "agent-2"}}
	r.holders.set("env-a", h1, h2)
	r.addAgent("agent-2", 1)

	got := viewOf(t, r.viewer(), "env-a", k)
	want := []HolderContainer{{ID: "c1", Name: "web-a", Service: "web", NodeID: "agent-2"}, {ID: "c2", Name: "web-b", NodeID: "agent-1"}}
	if !slices.Equal(got.Containers, want) {
		t.Errorf("containers = %+v, want %+v", got.Containers, want)
	}
}

// createIgnore stores an ignore the way the API would.
func (r *rig) createIgnore(in IgnoreInput) {
	r.t.Helper()
	if in.Category == "" {
		in.Category = "not_affected"
	}
	if in.Reason == "" {
		in.Reason = "test"
	}
	store := IgnoreStore{Q: r.ps.Q, W: r.ps.W}
	if _, err := store.Create(testsupport.Context(r.t), r.ps.Q, in, "tester", r.clk.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func TestViewIgnoreAppliesAtOnce(t *testing.T) {
	r := newRig(t, "env-a")
	k := storeKey(1)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	v := r.viewer()
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Critical != 1 || s.Ignored != 0 {
		t.Fatalf("before the ignore: %+v", s)
	}

	expiry := storeT0.Add(time.Hour)
	r.createIgnore(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "env-a", ExpiresAt: expiry})
	s := viewOf(t, v, "env-a", k).Verdict.Summary
	if s.Critical != 0 || s.Ignored != 1 || s.Block != 0 || s.Notify != 1 {
		t.Errorf("after the ignore, with no rescan: %+v, want critical 0 and ignored 1", s)
	}

	r.clk.Advance(time.Hour - time.Nanosecond)
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Ignored != 1 {
		t.Errorf("just before its expiry the ignore applies: %+v", s)
	}
	r.clk.Advance(time.Nanosecond)
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Critical != 1 || s.Ignored != 0 {
		t.Errorf("at its expiry the finding counts again: %+v", s)
	}
}

func TestViewVerdictFollowsThresholdChange(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	k := storeKey(1)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	v := r.viewer()
	if got := viewOf(t, v, "env-a", k).Verdict; got.Summary.Notify != 2 {
		t.Fatalf("default notify = %d, want 2", got.Summary.Notify)
	}

	d, ver, err := r.ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.Thresholds.NotifyMin = 30
	if _, err := r.ps.SetDefaults(ctx, r.ps.Q, d, ver, "tester", storeT0); err != nil {
		t.Fatal(err)
	}
	if err := r.cache.Load(ctx); err != nil {
		t.Fatal(err)
	}
	got := viewOf(t, v, "env-a", k).Verdict
	if got.Summary.Notify != 3 || got.Thresholds.NotifyMin != 30 {
		t.Errorf("after NotifyMin 30: %+v, want notify 3 under 30", got)
	}
}

func TestViewVerdictUsesOnlyItsEnvironmentsRules(t *testing.T) {
	r := newRig(t, "env-1", "env-2")
	k := storeKey(1)
	r.holdScanned("env-1", k, []string{"web:1"}, verdictFindings()...)
	r.addNamed("env-2", "agent-env-2", k, "web:1")
	v := r.viewer()
	before := viewOf(t, v, "env-1", k).Verdict

	r.createIgnore(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "env-2"})
	n := 10
	r.setPolicy("env-2", Overrides{NotifyMin: &n, BlockMin: &n})
	after := viewOf(t, v, "env-1", k).Verdict
	if *after != *before {
		t.Errorf("env-1's verdict changed from %+v to %+v by env-2's rules", before, after)
	}
	two := viewOf(t, v, "env-2", k).Verdict
	if two.Summary.Ignored != 1 || two.Thresholds.NotifyMin != 10 {
		t.Errorf("env-2's own rules did not apply: %+v", two)
	}
}

func TestViewIgnoreByRepository(t *testing.T) {
	r := newRig(t, "env-a")
	k, k2 := storeKey(1), storeKey(2)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	r.holdScanned("env-a", k2, []string{"ghcr.io/acme/app:2"}, verdictFindings()...)
	r.createIgnore(IgnoreInput{VulnID: "CVE-2026-0001", Repository: "docker.io/library/web"})

	v := r.viewer()
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Ignored != 1 {
		t.Errorf("the image held as web:1: %+v, want the finding ignored", s)
	}
	if s := viewOf(t, v, "env-a", k2).Verdict.Summary; s.Ignored != 0 || s.Critical != 1 {
		t.Errorf("the other repository: %+v, want the finding counted", s)
	}
}

func TestHeldEvidence(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	scanned, revoked, none := storeKey(1), storeKey(2), storeKey(3)
	r.holdScanned("env-a", scanned, []string{"web:1"}, verdictFindings()...)
	r.holdScanned("env-a", revoked, []string{"old:1"}, verdictFindings()...)
	if _, err := r.store.MarkSourceRevoked(ctx, []string{"agent-env-a-" + revoked.Digest[len(revoked.Digest)-4:]}); err != nil {
		t.Fatal(err)
	}
	r.addNamed("env-a", "agent-none", none, "new:1")

	v := r.viewer()
	got, err := v.Held(ctx, "env-a")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Complete || len(got.Images) != 3 {
		t.Fatalf("Held = %+v, want three images and a complete set", got)
	}
	byKey := map[Key]HeldImage{}
	for _, h := range got.Images {
		byKey[*h.Key] = h
	}
	if h := byKey[scanned]; !h.Usable || h.ResultID == 0 || !slices.Equal(h.Repositories, []string{"docker.io/library/web"}) {
		t.Errorf("scanned = %+v, want usable with a result and its repository", h)
	}
	if h := byKey[revoked]; h.Usable || h.ResultID == 0 || h.State != ImageSourceRevoked {
		t.Errorf("revoked = %+v, want a result that is not usable", h)
	}
	if h := byKey[none]; h.Usable || h.ResultID != 0 {
		t.Errorf("not scanned = %+v, want no result", h)
	}

	rules, err := v.Rules(ctx, "env-a")
	if err != nil {
		t.Fatal(err)
	}
	ev, fs, err := v.Evaluate(ctx, byKey[scanned], rules)
	if err != nil || len(fs) != 3 || ev.Summary.Notify != 2 {
		t.Errorf("Evaluate = %+v, %d findings, %v", ev.Summary, len(fs), err)
	}
	if ev, fs, err := v.Evaluate(ctx, byKey[none], rules); err != nil || len(fs) != 0 || len(ev.Verdicts) != 0 {
		t.Errorf("Evaluate of an image with no result = %+v, %d findings, %v", ev, len(fs), err)
	}

	r.holders.markIncomplete("env-a", true)
	if got, err := v.Held(ctx, "env-a"); err != nil || got.Complete {
		t.Errorf("Held with an incomplete holder set: complete %v, %v", got.Complete, err)
	}
}

func TestHeldEmptyEnvironment(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	got, err := r.viewer().Held(ctx, "env-a")
	if err != nil || len(got.Images) != 0 || got.Images == nil {
		t.Errorf("Held of an empty environment = %+v, %v", got, err)
	}
	all, err := r.viewer().View(ctx, "env-a")
	if err != nil || all == nil || len(all) != 0 {
		t.Errorf("View of an empty environment = %#v, %v", all, err)
	}
}
