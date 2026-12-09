// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The scan result read routes (Phase 32, D-22, D-01): GET /api/env/{envId}/vulns/images and its key route.

// fakeImages is a VulnImageReader that answers from a table.
type fakeImages struct {
	views map[string][]vulnscan.ImageState
}

func (f *fakeImages) View(_ context.Context, envID string) ([]vulnscan.ImageState, error) {
	return f.views[envID], nil
}

// Rollups rolls the table's images up as the real viewer does, at the clock of the tests.
func (f *fakeImages) Rollups(_ context.Context, envID string, local bool) (vulnscan.EnvRollups, error) {
	return vulnscan.RollUp(f.views[envID], vulns.Thresholds{NotifyMin: 70, BlockMin: 90}, local, scanImagesAt), nil
}

func (f *fakeImages) DetailVerdicts(context.Context, string, vulnscan.Key) (vulnscan.ImageState, []scanwire.Finding, []vulns.Verdict, bool, error) {
	return vulnscan.ImageState{}, nil, nil, false, nil
}

// vulnImagesBody is the answer of the list route.
type vulnImagesBody struct {
	Images []struct {
		Key      string   `json:"key"`
		Platform string   `json:"platform"`
		Names    []string `json:"names"`
		State    string   `json:"state"`
		Badge    struct {
			State     string `json:"state"`
			Reason    string `json:"reason"`
			DBLevel   string `json:"dbLevel"`
			DBAgeDays int    `json:"dbAgeDays"`
		} `json:"badge"`
		Code      string `json:"code"`
		Reason    string `json:"reason"`
		NextRetry string `json:"nextRetry"`
		HasResult bool   `json:"hasResult"`
		Via       string `json:"via"`
		DBSchema  int    `json:"dbSchema"`
		DBBuiltAt string `json:"dbBuiltAt"`
		ScannedAt string `json:"scannedAt"`
		Counts    struct {
			Critical, High, Medium, Low, Unknown int
		} `json:"counts"`
		Source *struct {
			EnvName        string `json:"envName"`
			EnvID          string `json:"envId"`
			AgentID        string `json:"agentId"`
			NodeID         string `json:"nodeId"`
			ScannerName    string `json:"scannerName"`
			ScannerVersion string `json:"scannerVersion"`
			ScannerDigest  string `json:"scannerDigest"`
		} `json:"source"`
	} `json:"images"`
}

// scanImagesFix is a scan fixture with two environments, a viewer of the first only, and an instance admin.
type scanImagesFix struct {
	*vulnScanFix
	envA, envB string
	cookies    map[string][2]string
	// policy and ignores are the reader's, set by realImages.
	policy  *vulnscan.PolicyCache
	ignores vulnscan.IgnoreStore
}

// newScanImagesFix attaches the read routes over images, which may be nil for the fixture's own real reader to be set
// by the test.
func newScanImagesFix(t *testing.T, images api.VulnImageReader) *scanImagesFix {
	t.Helper()
	a := newAgentFix(t)
	v := attachVulnScan(t, a.authFixture)
	envA, envB := a.srv.NewEnvironment(t, "Home swarm"), a.srv.NewEnvironment(t, "Lab swarm")
	v.addUser(t, "viewer", false)
	v.addEnvRole(t, "viewer", envA.ID, "viewer")
	v.addUser(t, "stranger", false)
	f := &scanImagesFix{vulnScanFix: v, envA: envA.ID, envB: envB.ID, cookies: map[string][2]string{}}
	for _, name := range []string{"admin", "viewer", "stranger"} {
		cookie, csrf := v.signIn(t, name, false)
		f.cookies[name] = [2]string{cookie, csrf}
	}
	f.setImages(t, images)
	return f
}

// setImages sets the reader and rebuilds the router.
func (f *scanImagesFix) setImages(t *testing.T, images api.VulnImageReader) {
	t.Helper()
	f.vulnscan.Images = images
	if r, ok := images.(api.VulnFindingsReader); ok {
		f.vulnscan.Findings = r
	}
	f.vulnscan.Envs = f.envSvc
	f.h = f.build(t)
}

func (f *scanImagesFix) get(t *testing.T, who, envID string) (int, vulnImagesBody) {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/images", cookie: c[0]})
	var got vulnImagesBody
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, got
}

var scanImagesAt = time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)

// scannedState is the state of one scanned image whose result came from the environment src.
func scannedState(n int, src string) vulnscan.ImageState {
	k := vulnscan.Key{Digest: "sha256:" + fmtHex(n), Platform: "linux/amd64"}
	return vulnscan.ImageState{
		Key: &k, Platform: k.Platform, Names: []string{"registry.example/app:1"}, ImageIDs: []string{k.Digest}, Stacks: []string{"web"},
		Nodes: 2, Used: true, State: vulnscan.ImageScanned, HasResult: true, Counts: vulnscan.Counts{Critical: 1, High: 2},
		DBSchema: 2, DBBuiltAt: scanImagesAt.Add(-time.Hour), ScannedAt: scanImagesAt, Via: vulnscan.ImageViaFull, Scope: vulnscan.ScopeShared,
		Source: vulnscan.SourceView{EnvID: src, AgentID: "agent-1", NodeID: "node-1", ScannerName: "trivy", ScannerVersion: "0.77.0", ScannerDigest: "sha256:scanner"},
	}
}

func TestVulnImagesList(t *testing.T) {
	t.Parallel()
	images := &fakeImages{views: map[string][]vulnscan.ImageState{}}
	f := newScanImagesFix(t, images)
	images.views[f.envA] = []vulnscan.ImageState{scannedState(1, f.envA)}

	code, got := f.get(t, "viewer", f.envA)
	if code != http.StatusOK || len(got.Images) != 1 {
		t.Fatalf("get = %d %+v, want one image", code, got)
	}
	i := got.Images[0]
	if i.State != "scanned" || !i.HasResult || i.Platform != "linux/amd64" || i.Via != "full" || i.DBSchema != 2 {
		t.Errorf("image = %+v, want a scanned result of a full scan", i)
	}
	if i.Counts.Critical != 1 || i.Counts.High != 2 || len(i.Names) != 1 || i.Key == "" {
		t.Errorf("image = %+v, want its counts, name and key token", i)
	}
	if i.ScannedAt != "2026-12-07T03:30:00Z" || i.DBBuiltAt != "2026-12-07T02:30:00Z" {
		t.Errorf("times = %q, %q, want RFC 3339 UTC", i.ScannedAt, i.DBBuiltAt)
	}
	if i.Source == nil || i.Source.EnvName != "Home swarm" || i.Source.EnvID != f.envA || i.Source.AgentID != "agent-1" || i.Source.ScannerDigest != "sha256:scanner" {
		t.Errorf("source = %+v, want the viewer's own environment named with its IDs", i.Source)
	}
}

// fmtHex is a 64 digit hex string that differs by n.
func fmtHex(n int) string { return fmt.Sprintf("%064x", n) }

func TestVulnImagesSource(t *testing.T) {
	t.Parallel()
	images := &fakeImages{views: map[string][]vulnscan.ImageState{}}
	f := newScanImagesFix(t, images)
	gone := "env-gone-0000"
	images.views[f.envA] = []vulnscan.ImageState{scannedState(1, f.envA), scannedState(2, f.envB), scannedState(3, gone)}

	byKey := func(who string) map[string]*struct {
		EnvName        string `json:"envName"`
		EnvID          string `json:"envId"`
		AgentID        string `json:"agentId"`
		NodeID         string `json:"nodeId"`
		ScannerName    string `json:"scannerName"`
		ScannerVersion string `json:"scannerVersion"`
		ScannerDigest  string `json:"scannerDigest"`
	} {
		t.Helper()
		code, got := f.get(t, who, f.envA)
		if code != http.StatusOK || len(got.Images) != 3 {
			t.Fatalf("%s: get = %d %+v, want three images", who, code, got)
		}
		out := map[string]*struct {
			EnvName        string `json:"envName"`
			EnvID          string `json:"envId"`
			AgentID        string `json:"agentId"`
			NodeID         string `json:"nodeId"`
			ScannerName    string `json:"scannerName"`
			ScannerVersion string `json:"scannerVersion"`
			ScannerDigest  string `json:"scannerDigest"`
		}{}
		for _, i := range got.Images {
			if i.Source == nil {
				t.Fatalf("%s: image %s has no source", who, i.Key)
			}
			// The scanner, its digest, the DB build and the way of scanning are shown to everyone.
			if i.Source.ScannerName != "trivy" || i.Source.ScannerVersion != "0.77.0" || i.Source.ScannerDigest != "sha256:scanner" || i.DBBuiltAt == "" || i.Via != "full" {
				t.Errorf("%s: image %+v, want the scanner, its digest, the DB build and the via", who, i)
			}
			out[i.Key] = i.Source
		}
		return out
	}
	key := func(n int) string { return scannedState(n, "").Key.Token() }

	// A viewer of the first environment may read only it.
	v := byKey("viewer")
	if s := v[key(1)]; s.EnvName != "Home swarm" || s.EnvID != f.envA || s.AgentID != "agent-1" || s.NodeID != "node-1" {
		t.Errorf("viewer, own environment: %+v, want its name and IDs", s)
	}
	for _, n := range []int{2, 3} {
		if s := v[key(n)]; s.EnvName != "another environment" || s.EnvID != "" || s.AgentID != "" || s.NodeID != "" {
			t.Errorf("viewer, source %d: %+v, want another environment with no IDs", n, s)
		}
	}

	// An instance admin may read every environment, and a removed one is said to be removed.
	a := byKey("admin")
	if s := a[key(2)]; s.EnvName != "Lab swarm" || s.EnvID != f.envB || s.AgentID != "agent-1" {
		t.Errorf("admin, other environment: %+v, want its name and IDs", s)
	}
	if s := a[key(3)]; s.EnvName != "a removed environment" || s.AgentID != "" {
		t.Errorf("admin, removed environment: %+v, want a removed environment with no IDs", s)
	}
}

// makeLocal turns an environment of the fixture into the server's own local one, as the opt-in does.
func (f *scanImagesFix) makeLocal(t *testing.T, envID string) {
	t.Helper()
	if _, err := f.st.Write.Exec(`UPDATE environments SET kind = 'local', socket_path = '/var/run/docker.sock' WHERE id = ?`, envID); err != nil {
		t.Fatal(err)
	}
}

// T-34-07: an install-wide result can exist for a local environment's image, and the environment still says agent_needed.
func TestVulnImagesLocalEnvironmentIsAgentNeeded(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	holders.set(f.envB, localHolder(f.envB, k))
	// One low finding: below the notify threshold, so the image is clean wherever it is read, and shared with every environment.
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "zlib", "", 3.0))
	f.makeLocal(t, f.envB)

	code, agent := f.get(t, "admin", f.envA)
	if code != http.StatusOK || len(agent.Images) != 1 {
		t.Fatalf("agent environment = %d %+v, want one image", code, agent)
	}
	if i := agent.Images[0]; i.State != "scanned" || i.Badge.State != "clean" || i.Badge.DBLevel != "current" {
		t.Errorf("agent environment image = %+v, want a clean badge on the scanned result", i)
	}

	code, local := f.get(t, "admin", f.envB)
	if code != http.StatusOK || len(local.Images) != 1 {
		t.Fatalf("local environment = %d %+v, want one image", code, local)
	}
	if i := local.Images[0]; i.State != "scanned" || i.Badge.State != "agent_needed" || i.Badge.DBLevel != "none" {
		t.Errorf("local environment image = %+v, want the shared result there and agent_needed on the badge", i)
	}
	rec := f.getImage(t, "admin", f.envB, k.Token())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"agent_needed"`) {
		t.Errorf("local environment detail = %d %s, want an agent_needed badge", rec.Code, rec.Body)
	}
}

func TestVulnImagesEmpty(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, &fakeImages{views: map[string][]vulnscan.ImageState{}})
	c := f.cookies["viewer"]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + f.envA + "/vulns/images", cookie: c[0]})
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["images"]) != "[]" {
		t.Errorf("images = %s, want [] and never null", raw["images"])
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestVulnImagesInvisible(t *testing.T) {
	t.Parallel()
	images := &fakeImages{views: map[string][]vulnscan.ImageState{}}
	f := newScanImagesFix(t, images)
	images.views[f.envB] = []vulnscan.ImageState{scannedState(1, f.envB)}
	for _, tc := range []struct{ who, env string }{{"stranger", f.envA}, {"viewer", f.envB}, {"admin", "no-such-env"}} {
		c := f.cookies[tc.who]
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + tc.env + "/vulns/images", cookie: c[0]})
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "environment_not_found") {
			t.Errorf("%s on %s = %d %s, want 404 environment_not_found", tc.who, tc.env, rec.Code, rec.Body)
		}
	}
}

// listHolders is a vulnscan.HolderLister over a table the test changes.
type listHolders struct {
	mu    sync.Mutex
	byEnv map[string][]vulnscan.Holder
}

func (l *listHolders) Holders(_ context.Context, envID string) ([]vulnscan.Holder, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.byEnv[envID]), nil
}

func (l *listHolders) set(envID string, hs ...vulnscan.Holder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byEnv[envID] = hs
}

// localHolder is an image held through the local socket on a classic store, whose inspect ID is the key's digest.
func localHolder(envID string, k vulnscan.Key) vulnscan.Holder {
	return vulnscan.Holder{
		EnvID: envID, NodeID: "node-" + envID, Role: "worker", Local: true, StoreKind: dockerx.StoreKindClassic,
		InspectID: k.Digest, Platform: k.Platform, Names: []string{"registry.example/" + k.Digest[7:15] + ":1"},
	}
}

// realImages wires the real vulnscan.Viewer over the fixture's database and the holders the test sets.
func (f *scanImagesFix) realImages(t *testing.T) (*vulnscan.Store, *listHolders) {
	t.Helper()
	holders := &listHolders{byEnv: map[string][]vulnscan.Holder{}}
	store := vulnscan.NewStore(f.st, f.clk.now)
	cache := &vulnscan.PolicyCache{Store: &vulnscan.PolicyStore{Q: f.st.Q, W: f.st.Write}}
	if err := cache.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc := vulnscan.NewService(vulnscan.ServiceConfig{Store: store, Policy: cache, Holders: holders})
	f.policy, f.ignores = cache, vulnscan.IgnoreStore{Q: f.st.Q, W: f.st.Write}
	f.setImages(t, &vulnscan.Viewer{Service: svc, Store: store, Policy: cache, Ignores: f.ignores, Now: func() time.Time { return scanImagesAt }})
	return store, holders
}

// save stores a scanned result of k in scope, with one finding, whose source is the environment src.
func saveResult(t *testing.T, s *vulnscan.Store, k vulnscan.Key, scope vulnscan.Scope, src string, findings ...scanwire.Finding) {
	t.Helper()
	report := &scanwire.Report{V: scanwire.ReportVersion, Analysable: true, Findings: findings, Counts: scanwire.Counts{High: len(findings)}}
	err := s.Save(context.Background(), vulnscan.SaveInput{
		Key: k, Scope: scope, Via: vulnscan.ViaScan, ScannedAt: scanImagesAt, DBSchema: 2, DBBuiltAt: scanImagesAt.Add(-time.Hour),
		Source: vulnscan.Source{EnvID: src, AgentID: "agent-" + src, NodeID: "node-" + src, ScannerName: "trivy", ScannerVersion: "0.77.0"},
		Report: report,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func imageKey(n int) vulnscan.Key {
	return vulnscan.Key{Digest: "sha256:" + fmtHex(n), Platform: "linux/amd64"}
}

func (f *scanImagesFix) getImage(t *testing.T, who, envID, key string) *httptest.ResponseRecorder {
	t.Helper()
	c := f.cookies[who]
	return f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/images/" + key, cookie: c[0]})
}

// vulnImageDetail is the answer of the key route.
type vulnImageDetail struct {
	Image struct {
		Key    string `json:"key"`
		State  string `json:"state"`
		Source *struct {
			EnvName string `json:"envName"`
		} `json:"source"`
	} `json:"image"`
	Findings []struct {
		VulnID   string `json:"vulnId"`
		Pkg      string `json:"pkg"`
		Fixed    string `json:"fixed"`
		Severity string `json:"severity"`
		CVSS     map[string]struct {
			V3Score  float64 `json:"v3Score"`
			V3Vector string  `json:"v3Vector"`
		} `json:"cvss"`
	} `json:"findings"`
}

func TestVulnImageFindings(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	low := scanwire.Finding{ID: "CVE-2024-0002", Pkg: "zlib", PkgType: "os", Installed: "1.0", Severity: "LOW"}
	crit := scanwire.Finding{
		ID: "CVE-2024-0001", Pkg: "openssl", PkgType: "os", Installed: "3.0.1", Fixed: "3.0.2", Severity: "CRITICAL",
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: 9.8, V3Vector: "CVSS:3.1/AV:N"}},
	}
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, low, crit)

	rec := f.getImage(t, "viewer", f.envA, k.Token())
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	var got vulnImageDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Image.Key != k.Token() || got.Image.State != "scanned" || got.Image.Source == nil || got.Image.Source.EnvName != "Home swarm" {
		t.Errorf("image = %+v, want the scanned entry of %s", got.Image, k.Token())
	}
	if len(got.Findings) != 2 || got.Findings[0].VulnID != "CVE-2024-0001" || got.Findings[1].VulnID != "CVE-2024-0002" {
		t.Fatalf("findings = %+v, want critical first", got.Findings)
	}
	c := got.Findings[0]
	if c.Pkg != "openssl" || c.Fixed != "3.0.2" || c.CVSS["nvd"].V3Score != 9.8 || c.CVSS["nvd"].V3Vector != "CVSS:3.1/AV:N" {
		t.Errorf("finding = %+v, want its package, fix and CVSS map", c)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
}

func TestVulnImageNotHeld(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	theirs, nobodys := imageKey(2), imageKey(3)
	saveResult(t, store, theirs, vulnscan.ScopeShared, f.envB, scanwire.Finding{ID: "CVE-2024-0100", Pkg: "libx", PkgType: "os", Installed: "1", Severity: "HIGH"})
	saveResult(t, store, theirs, vulnscan.Scope(f.envB), f.envB, scanwire.Finding{ID: "CVE-2024-0101", Pkg: "libx", PkgType: "os", Installed: "1", Severity: "HIGH"})

	answer := func(k vulnscan.Key) (int, string) {
		t.Helper()
		rec := f.getImage(t, "admin", f.envA, k.Token())
		return rec.Code, rec.Body.String()
	}
	// Another environment holds the key, with results in both scopes: this environment is told nothing.
	holders.set(f.envB, localHolder(f.envB, theirs))
	heldCode, heldBody := answer(theirs)
	nobodyCode, nobodyBody := answer(nobodys)
	if heldCode != http.StatusNotFound || !strings.Contains(heldBody, "vuln_image_not_found") {
		t.Fatalf("a key held elsewhere = %d %s, want 404 vuln_image_not_found", heldCode, heldBody)
	}
	if nobodyCode != heldCode || nobodyBody != heldBody {
		t.Errorf("a key nobody holds = %d %s, want the same answer as for a key held elsewhere: %d %s", nobodyCode, nobodyBody, heldCode, heldBody)
	}
	// And the answer is the same when the other environment stops holding it.
	holders.set(f.envB)
	if code, body := answer(theirs); code != heldCode || body != heldBody {
		t.Errorf("after env B dropped the key = %d %s, want the same answer: %d %s", code, body, heldCode, heldBody)
	}
}

func TestVulnImagesTwoEnvs(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	shared, mine := imageKey(1), imageKey(2)
	finding := scanwire.Finding{ID: "CVE-2024-0001", Pkg: "openssl", PkgType: "os", Installed: "1", Severity: "HIGH"}
	holders.set(f.envA, localHolder(f.envA, shared), localHolder(f.envA, mine))
	saveResult(t, store, shared, vulnscan.ScopeShared, f.envA, finding)

	list := func(env string) string {
		t.Helper()
		c := f.cookies["admin"]
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + env + "/vulns/images", cookie: c[0]})
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s = %d %s", env, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	before := list(f.envA)
	var got vulnImagesBody
	if err := json.Unmarshal([]byte(before), &got); err != nil || len(got.Images) != 2 {
		t.Fatalf("list = %s, %v, want two images", before, err)
	}

	// Environment B holds the same key and a key of its own, with a result of its own: A's list does not change.
	other := imageKey(3)
	holders.set(f.envB, localHolder(f.envB, shared), localHolder(f.envB, other))
	saveResult(t, store, shared, vulnscan.Scope(f.envB), f.envB, finding, finding)
	saveResult(t, store, other, vulnscan.Scope(f.envB), f.envB, finding)
	if after := list(f.envA); after != before {
		t.Errorf("env A's list changed when env B held images:\nbefore %s\nafter  %s", before, after)
	}
	// B reads the shared result of the key both hold.
	var b vulnImagesBody
	if err := json.Unmarshal([]byte(list(f.envB)), &b); err != nil || len(b.Images) != 2 {
		t.Fatalf("env B list = %+v, %v, want two images", b, err)
	}
}

func TestVulnImageBadKey(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, &fakeImages{views: map[string][]vulnscan.ImageState{}})
	for _, key := range []string{"nope", fmtHex(1) + "_linux", fmtHex(1) + "_LINUX_amd64", "zz" + fmtHex(1)[2:] + "_linux_amd64"} {
		rec := f.getImage(t, "viewer", f.envA, key)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("key %q = %d %s, want 422", key, rec.Code, rec.Body)
		}
	}
}

// verdictFinding is one finding of the detail route with its verdict fields.
type verdictFinding struct {
	VulnID    string `json:"vulnId"`
	Pkg       string `json:"pkg"`
	Effective struct {
		Score   float64 `json:"score"`
		Version string  `json:"version"`
		Source  string  `json:"source"`
		Kind    string  `json:"kind"`
	} `json:"effective"`
	Band    string `json:"band"`
	Fixable bool   `json:"fixable"`
	Notify  bool   `json:"notify"`
	Block   bool   `json:"block"`
	Ignored bool   `json:"ignored"`
	Ignore  *struct {
		ID        string  `json:"id"`
		Scope     string  `json:"scope"`
		Category  string  `json:"category"`
		Reason    string  `json:"reason"`
		ExpiresAt *string `json:"expiresAt"`
	} `json:"ignore"`
}

// verdictBody is the verdict of one image.
type verdictBody struct {
	NotifyMin  float64 `json:"notifyMin"`
	BlockMin   float64 `json:"blockMin"`
	Critical   int     `json:"critical"`
	High       int     `json:"high"`
	Medium     int     `json:"medium"`
	Low        int     `json:"low"`
	Unscored   int     `json:"unscored"`
	Estimated  int     `json:"estimated"`
	Ignored    int     `json:"ignored"`
	Fixable    int     `json:"fixable"`
	NoFix      int     `json:"noFix"`
	Notify     int     `json:"notify"`
	Block      int     `json:"block"`
	WorstScore float64 `json:"worstScore"`

	NotifyCritical int `json:"notifyCritical"`
	NotifyHigh     int `json:"notifyHigh"`
	NotifyMedium   int `json:"notifyMedium"`
	NotifyLow      int `json:"notifyLow"`
}

// verdictDetail is the detail route's answer with its verdicts.
type verdictDetail struct {
	Image struct {
		Verdict      *verdictBody `json:"verdict"`
		Repositories []string     `json:"repositories"`
	} `json:"image"`
	Findings []verdictFinding `json:"findings"`
}

// detail reads the detail route as who and decodes it.
func (f *scanImagesFix) detail(t *testing.T, who, envID, key, query string) verdictDetail {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/images/" + key + query, cookie: c[0]})
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d %s", rec.Code, rec.Body)
	}
	var got verdictDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return got
}

// nvdFinding is a finding with an NVD v3 score.
func nvdFinding(id, pkg, fixed string, score float64) scanwire.Finding {
	return scanwire.Finding{
		ID: id, Pkg: pkg, PkgType: "os", Installed: "1.0", Fixed: fixed, Severity: "CRITICAL",
		CVSS: map[string]scanwire.CVSS{"nvd": {V3Score: score, V3Vector: "CVSS:3.1/AV:N"}},
	}
}

func TestVulnImageFindingEffective(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "1.2", 9.8),
		scanwire.Finding{ID: "CVE-2024-0002", Pkg: "zlib", PkgType: "os", Installed: "1.0", Severity: "UNKNOWN"})

	got := f.detail(t, "viewer", f.envA, k.Token(), "")
	if len(got.Findings) != 2 {
		t.Fatalf("findings = %+v, want two", got.Findings)
	}
	c, u := got.Findings[0], got.Findings[1]
	if c.VulnID != "CVE-2024-0001" || c.Effective.Score != 9.8 || c.Effective.Version != "3.x" || c.Effective.Source != "nvd" || c.Effective.Kind != "scored" ||
		c.Band != "critical" || !c.Fixable || !c.Notify || !c.Block || c.Ignored || c.Ignore != nil {
		t.Errorf("scored finding = %+v, want 9.8 nvd 3.x critical, fixable, notify and block", c)
	}
	if u.VulnID != "CVE-2024-0002" || u.Effective.Score != 0 || u.Effective.Version != "" || u.Effective.Source != "" || u.Effective.Kind != "unscored" ||
		u.Band != "" || u.Fixable || u.Notify || u.Block {
		t.Errorf("unscored finding = %+v, want no score, band, notify or block", u)
	}
	v := got.Image.Verdict
	if v == nil || v.NotifyMin != 7 || v.BlockMin != 9 || v.Critical != 1 || v.Unscored != 1 || v.WorstScore != 9.8 || v.Notify != 1 || v.Block != 1 {
		t.Errorf("verdict = %+v, want notifyMin 7, blockMin 9, critical 1, unscored 1, worst 9.8", v)
	}
}

// ignoreFinding stores an ignore on the fixture's real ignore store.
func (f *scanImagesFix) ignoreFinding(t *testing.T, in vulnscan.IgnoreInput) vulnscan.IgnoreRecord {
	t.Helper()
	ctx := testsupport.Context(t)
	tx, err := f.st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := f.ignores.Create(ctx, f.st.Q.WithTx(tx), in, "admin", scanImagesAt)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("Create(%+v) = %v", in, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return rec
}

// setThresholds gives an environment its own thresholds, in tenths, and reloads the policy the reader follows.
func (f *scanImagesFix) setThresholds(t *testing.T, envID string, notify, block int) {
	t.Helper()
	ctx := testsupport.Context(t)
	tx, err := f.st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ps := vulnscan.PolicyStore{Q: f.st.Q, W: f.st.Write}
	if _, err := ps.SetEnv(ctx, f.st.Q.WithTx(tx), envID, vulnscan.Overrides{NotifyMin: &notify, BlockMin: &block}, 0, "admin", scanImagesAt); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.policy.Load(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestVulnImageShowIgnored(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "1.2", 9.8),
		scanwire.Finding{ID: "CVE-2024-0002", Pkg: "zlib", PkgType: "os", Installed: "1.0", Severity: "UNKNOWN"})
	rec := f.ignoreFinding(t, vulnscan.IgnoreInput{VulnID: "CVE-2024-0001", EnvID: f.envA, Category: "not_affected", Reason: "not reachable"})

	got := f.detail(t, "viewer", f.envA, k.Token(), "")
	if len(got.Findings) != 1 || got.Findings[0].VulnID != "CVE-2024-0002" {
		t.Fatalf("findings = %+v, want only the unscored one", got.Findings)
	}
	if v := got.Image.Verdict; v == nil || v.Critical != 0 || v.Ignored != 1 || v.Notify != 0 || v.Block != 0 || v.Unscored != 1 {
		t.Errorf("verdict = %+v, want critical 0, ignored 1 and unscored 1", v)
	}

	shown := f.detail(t, "viewer", f.envA, k.Token(), "?showIgnored=true")
	if len(shown.Findings) != 2 {
		t.Fatalf("findings = %+v, want both", shown.Findings)
	}
	i := shown.Findings[0]
	if i.VulnID != "CVE-2024-0001" || !i.Ignored || i.Notify || i.Block || i.Ignore == nil {
		t.Fatalf("ignored finding = %+v, want ignored, with no notify or block, and its ignore", i)
	}
	if ig := i.Ignore; ig.ID != rec.ID || ig.Scope != "environment" || ig.Category != "not_affected" || ig.Reason != "not reachable" || ig.ExpiresAt != nil {
		t.Errorf("ignore = %+v, want the stored environment ignore that never expires", ig)
	}
	if shown.Findings[1].Ignored || shown.Findings[1].Ignore != nil {
		t.Errorf("other finding = %+v, want it not ignored", shown.Findings[1])
	}
	if v := shown.Image.Verdict; v == nil || v.Ignored != 1 || v.Critical != 0 {
		t.Errorf("verdict with showIgnored = %+v, want the same counts", v)
	}
}

func TestVulnImageListVerdict(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	scanned, bare := imageKey(1), imageKey(2)
	holders.set(f.envA, localHolder(f.envA, scanned), localHolder(f.envA, bare))
	saveResult(t, store, scanned, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "", 9.8))

	c := f.cookies["viewer"]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + f.envA + "/vulns/images", cookie: c[0]})
	var got struct {
		Images []struct {
			Key          string       `json:"key"`
			State        string       `json:"state"`
			Verdict      *verdictBody `json:"verdict"`
			Repositories []string     `json:"repositories"`
		} `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || len(got.Images) != 2 {
		t.Fatalf("list = %d %s %v, want two images", rec.Code, rec.Body, err)
	}
	for _, i := range got.Images {
		if len(i.Repositories) != 1 || !strings.HasPrefix(i.Repositories[0], "registry.example/") {
			t.Errorf("image %s repositories = %v, want one registry.example repository", i.Key, i.Repositories)
		}
		switch i.Key {
		case scanned.Token():
			if i.State != "scanned" || i.Verdict == nil || i.Verdict.Critical != 1 || i.Verdict.NoFix != 1 || i.Verdict.WorstScore != 9.8 {
				t.Errorf("scanned image = %+v %+v, want a verdict of one critical finding with no fix", i, i.Verdict)
			}
		case bare.Token():
			if i.State == "scanned" || i.Verdict != nil {
				t.Errorf("image with no result = %+v %+v, want no verdict", i, i.Verdict)
			}
		default:
			t.Errorf("unexpected image %s", i.Key)
		}
	}
	if strings.Contains(rec.Body.String(), `"verdict":null`) {
		t.Errorf("body = %s, want the verdict left out, not null", rec.Body)
	}
}

func TestVulnImageVerdictUsesOnlyItsEnvironment(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	holders.set(f.envB, localHolder(f.envB, k))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "1.2", 9.8))

	listOf := func(env string) string {
		t.Helper()
		c := f.cookies["admin"]
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + env + "/vulns/images", cookie: c[0]})
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s = %d %s", env, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	listA, detailA := listOf(f.envA), f.detail(t, "admin", f.envA, k.Token(), "?showIgnored=true")

	// Environment B ignores the finding and raises its thresholds above it: A sees none of it.
	f.ignoreFinding(t, vulnscan.IgnoreInput{VulnID: "CVE-2024-0001", EnvID: f.envB, Category: "not_affected", Reason: "ours"})
	f.setThresholds(t, f.envB, 100, 100)
	if after := listOf(f.envA); after != listA {
		t.Errorf("env A's list changed with env B's rules:\nbefore %s\nafter  %s", listA, after)
	}
	afterA := f.detail(t, "admin", f.envA, k.Token(), "?showIgnored=true")
	if afterA.Findings[0].Ignored || !afterA.Findings[0].Notify || afterA.Image.Verdict.Notify != 1 || afterA.Image.Verdict.NotifyMin != 7 {
		t.Errorf("env A's detail = %+v, want the default rules and no ignore", afterA)
	}
	if before, after := string(mustJSON(t, detailA)), string(mustJSON(t, afterA)); before != after {
		t.Errorf("env A's detail changed:\nbefore %s\nafter  %s", before, after)
	}
	// B itself follows its own rules.
	b := f.detail(t, "admin", f.envB, k.Token(), "?showIgnored=true")
	if !b.Findings[0].Ignored || b.Image.Verdict.NotifyMin != 10 || b.Image.Verdict.Ignored != 1 {
		t.Errorf("env B's detail = %+v, want its own ignore and thresholds", b)
	}
}

func TestVulnImageOrderKept(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, localHolder(f.envA, k))
	low := scanwire.Finding{ID: "CVE-2024-0003", Pkg: "zlib", PkgType: "os", Installed: "1.0", Severity: "LOW"}
	high := scanwire.Finding{ID: "CVE-2024-0002", Pkg: "curl", PkgType: "os", Installed: "1.0", Severity: "HIGH"}
	crit2 := nvdFinding("CVE-2024-0009", "a", "", 9.1)
	crit1 := nvdFinding("CVE-2024-0001", "b", "", 9.8)
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, low, crit2, high, crit1)
	f.ignoreFinding(t, vulnscan.IgnoreInput{VulnID: "CVE-2024-0002", EnvID: f.envA, Category: "not_affected", Reason: "x"})

	ids := func(query string) []string {
		var out []string
		for _, fi := range f.detail(t, "viewer", f.envA, k.Token(), query).Findings {
			out = append(out, fi.VulnID)
		}
		return out
	}
	if got, want := ids(""), []string{"CVE-2024-0001", "CVE-2024-0009", "CVE-2024-0003"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if got, want := ids("?showIgnored=true"), []string{"CVE-2024-0001", "CVE-2024-0009", "CVE-2024-0002", "CVE-2024-0003"}; !slices.Equal(got, want) {
		t.Errorf("order with showIgnored = %v, want %v", got, want)
	}
}

// summaryRollup is one roll-up of the summary route.
type summaryRollup struct {
	Name      string      `json:"name"`
	ID        string      `json:"id"`
	NodeID    string      `json:"nodeId"`
	Verdict   verdictBody `json:"verdict"`
	Images    int         `json:"images"`
	Unscanned int         `json:"unscanned"`
}

func TestVulnImageSummaryRoute(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	scanned, bare := imageKey(1), imageKey(2)
	h := localHolder(f.envA, scanned)
	h.Stacks = []string{"shop"}
	h.Containers = []vulnscan.HolderContainer{
		{ID: "c1", Name: "web.1", Service: "web", NodeID: "node-a"}, {ID: "c2", Name: "web.2", Service: "web", NodeID: "node-b"},
	}
	b := localHolder(f.envA, bare)
	b.Stacks = []string{"shop"}
	b.Containers = []vulnscan.HolderContainer{{ID: "c3", Name: "cache", NodeID: "node-a"}}
	holders.set(f.envA, h, b)
	saveResult(t, store, scanned, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "1.2", 9.8), nvdFinding("CVE-2024-0002", "zlib", "", 7.5))

	get := func(who, env string) (int, string, struct {
		NotifyMin  float64         `json:"notifyMin"`
		BlockMin   float64         `json:"blockMin"`
		Stacks     []summaryRollup `json:"stacks"`
		Services   []summaryRollup `json:"services"`
		Containers []summaryRollup `json:"containers"`
	}) {
		t.Helper()
		var got struct {
			NotifyMin  float64         `json:"notifyMin"`
			BlockMin   float64         `json:"blockMin"`
			Stacks     []summaryRollup `json:"stacks"`
			Services   []summaryRollup `json:"services"`
			Containers []summaryRollup `json:"containers"`
		}
		c := f.cookies[who]
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + env + "/vulns/summary", cookie: c[0]})
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %s: %v", rec.Body, err)
			}
		}
		return rec.Code, rec.Body.String(), got
	}
	code, body, got := get("viewer", f.envA)
	if code != http.StatusOK {
		t.Fatalf("summary = %d %s", code, body)
	}
	if got.NotifyMin != 7 || got.BlockMin != 9 || len(got.Stacks) != 1 || len(got.Services) != 1 || len(got.Containers) != 3 {
		t.Fatalf("summary = %s, want thresholds, one stack, one service and three containers", body)
	}
	shop, web := got.Stacks[0], got.Services[0]
	if shop.Name != "shop" || shop.Images != 2 || shop.Unscanned != 1 || shop.Verdict.Critical != 1 || shop.Verdict.High != 1 || shop.Verdict.WorstScore != 9.8 || shop.Verdict.NotifyMin != 7 {
		t.Errorf("stack = %+v, want two images, one unscanned, a critical and a high, worst 9.8", shop)
	}
	if web.Name != "web" || web.Images != 1 || web.Unscanned != 0 || web.Verdict.Notify != 2 || web.Verdict.Block != 1 || web.Verdict.Fixable != 1 || web.Verdict.NoFix != 1 {
		t.Errorf("service = %+v, want its one image counted once for two containers", web)
	}
	if c := got.Containers[0]; c.Name != "cache" || c.ID != "c3" || c.NodeID != "node-a" || c.Unscanned != 1 || c.Verdict.Critical != 0 {
		t.Errorf("first container = %+v, want cache, unscanned", c)
	}

	// An environment the caller has no grant on, or that does not exist, is not found.
	for _, tc := range []struct{ who, env string }{{"stranger", f.envA}, {"viewer", f.envB}, {"admin", "no-such-env"}} {
		code, body, _ := get(tc.who, tc.env)
		if code != http.StatusNotFound || !strings.Contains(body, "environment_not_found") {
			t.Errorf("%s on %s = %d %s, want 404 environment_not_found", tc.who, tc.env, code, body)
		}
	}
	// An environment that holds nothing has three empty lists, not null.
	_, empty, _ := get("admin", f.envB)
	if !strings.Contains(empty, `"stacks":[]`) || !strings.Contains(empty, `"services":[]`) || !strings.Contains(empty, `"containers":[]`) {
		t.Errorf("empty summary = %s, want three empty lists", empty)
	}
}

// rollupStates is the badge part of a roll-up of the summary route.
type rollupStates struct {
	Name     string `json:"name"`
	ID       string `json:"id"`
	State    string `json:"state"`
	Reason   string `json:"reason"`
	Coverage struct {
		AgentNeeded, Unscannable, Failed, Scanning, Queued, Stale, NotScanned, Revoked int
	} `json:"coverage"`
	FailCode  string `json:"failCode"`
	DBLevel   string `json:"dbLevel"`
	DBAgeDays int    `json:"dbAgeDays"`
	ScannedAt string `json:"scannedAt"`
	Verdict   struct {
		Notify   int `json:"notify"`
		Unscored int `json:"unscored"`
	} `json:"verdict"`
}

// summaryStates is the answer of the summary route as far as the badges go.
type summaryStates struct {
	Stacks      []rollupStates `json:"stacks"`
	Services    []rollupStates `json:"services"`
	Containers  []rollupStates `json:"containers"`
	Environment rollupStates   `json:"environment"`
	Local       bool           `json:"local"`
	ScanOn      bool           `json:"scanOn"`
	LastScanAt  *string        `json:"lastScanAt"`
	Scans       []runningScan  `json:"scans"`
}

// runningScan is one entry of the summary's scans.
type runningScan struct {
	JobID    string `json:"jobId"`
	State    string `json:"state"`
	Scope    string `json:"scope"`
	Image    string `json:"image"`
	Platform string `json:"platform"`
	Stack    string `json:"stack"`
	Done     int    `json:"done"`
	Total    int    `json:"total"`
}

func (f *scanImagesFix) summaryStates(t *testing.T, who, envID string) summaryStates {
	t.Helper()
	c := f.cookies[who]
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/summary", cookie: c[0]})
	if rec.Code != http.StatusOK {
		t.Fatalf("summary = %d %s", rec.Code, rec.Body)
	}
	var got summaryStates
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return got
}

// judged is a scanned state of image n with a verdict of the summary, held by one container of the stack "shop".
func judged(n int, src, container string, sum vulns.Summary) vulnscan.ImageState {
	img := scannedState(n, src)
	img.Stacks = []string{"shop"}
	img.Containers = []vulnscan.HolderContainer{{ID: "id-" + container, Name: container, Service: "", NodeID: "node-1"}}
	img.Verdict = &vulnscan.ImageVerdict{Thresholds: vulns.Thresholds{NotifyMin: 70, BlockMin: 90}, Summary: sum}
	return img
}

func TestVulnSummaryRollupStates(t *testing.T) {
	t.Parallel()
	images := &fakeImages{views: map[string][]vulnscan.ImageState{}}
	f := newScanImagesFix(t, images)

	vulnerable := judged(1, f.envA, "web.1", vulns.Summary{Critical: 1, Notify: 1, WorstTenths: 98})
	vulnerable.Containers[0].Service = "web"
	bare := vulnscan.ImageState{
		State: vulnscan.ImageNotScanned, Stacks: []string{"shop"}, Platform: "linux/amd64",
		Containers: []vulnscan.HolderContainer{{ID: "id-cache", Name: "cache", NodeID: "node-1"}},
	}
	old := judged(3, f.envA, "worker", vulns.Summary{Unscored: 2})
	old.DBBuiltAt = scanImagesAt.Add(-80 * time.Hour)
	old.ScannedAt = scanImagesAt.Add(-90 * time.Hour)
	failed := vulnscan.ImageState{
		State: vulnscan.ImageFailed, Code: "export_failed", NextRetry: scanImagesAt.Add(time.Hour), Stacks: []string{"jobs"},
		Containers: []vulnscan.HolderContainer{{ID: "id-job", Name: "job", NodeID: "node-1"}},
	}
	images.views[f.envA] = []vulnscan.ImageState{vulnerable, bare, old, failed}

	got := f.summaryStates(t, "viewer", f.envA)
	byName := func(rs []rollupStates, name string) rollupStates {
		for _, r := range rs {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no roll-up named %q in %+v", name, rs)
		return rollupStates{}
	}
	// The finding is above the threshold, so the stack is vulnerable though one image was never scanned: and it says so.
	shop := byName(got.Stacks, "shop")
	if shop.State != "vulnerable" || shop.Coverage.NotScanned != 1 || shop.Coverage.Stale != 1 || shop.Verdict.Notify != 1 || shop.Verdict.Unscored != 2 ||
		shop.DBLevel != "stale" || shop.DBAgeDays != 3 || shop.ScannedAt != "2026-12-03T09:30:00Z" {
		t.Errorf("stack shop = %+v, want vulnerable, one image not scanned, one stale, the oldest scan and the worst DB", shop)
	}
	if web := byName(got.Services, "web"); web.State != "vulnerable" || web.DBLevel != "current" || web.ScannedAt != "2026-12-07T03:30:00Z" {
		t.Errorf("service web = %+v, want vulnerable with a current DB and its scan time", web)
	}
	if c := byName(got.Containers, "cache"); c.State != "not_scanned" || c.Coverage.NotScanned != 1 || c.ScannedAt != "" || c.DBLevel != "none" {
		t.Errorf("container cache = %+v, want not_scanned with no scan time", c)
	}
	if c := byName(got.Containers, "worker"); c.State != "stale_db" || c.DBLevel != "stale" || c.Verdict.Unscored != 2 {
		t.Errorf("container worker = %+v, want stale_db: unscored findings never make it vulnerable", c)
	}
	if c := byName(got.Stacks, "jobs"); c.State != "failed" || c.FailCode != "export_failed" || c.Coverage.Failed != 1 {
		t.Errorf("stack jobs = %+v, want failed with its code", c)
	}
	if !strings.Contains(f.rawSummary(t, "viewer", f.envA), `"nextRetry":"2026-12-07T04:30:00Z"`) {
		t.Errorf("the summary has no nextRetry for the failed image")
	}
}

// rawSummary is the summary route's body as text.
func (f *scanImagesFix) rawSummary(t *testing.T, who, envID string) string {
	t.Helper()
	c := f.cookies[who]
	return f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + envID + "/vulns/summary", cookie: c[0]}).Body.String()
}

// setScanning turns scanning on or off for one environment, over the instance default.
func (f *scanImagesFix) setScanning(t *testing.T, envID string, on bool) {
	t.Helper()
	ctx := testsupport.Context(t)
	tx, err := f.st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ps := vulnscan.PolicyStore{Q: f.st.Q, W: f.st.Write}
	if _, err := ps.SetEnv(ctx, f.st.Q.WithTx(tx), envID, vulnscan.Overrides{Enabled: &on}, 0, "admin", scanImagesAt); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestVulnSummaryEnvironmentBlock(t *testing.T) {
	t.Parallel()
	images := &fakeImages{views: map[string][]vulnscan.ImageState{}}
	f := newScanImagesFix(t, images)

	two := judged(1, f.envA, "web.1", vulns.Summary{High: 2, Notify: 2, WorstTenths: 75})
	newer := judged(2, f.envA, "db", vulns.Summary{})
	newer.ScannedAt = scanImagesAt.Add(time.Hour)
	// A third image no container uses: its findings are not the environment's.
	unused := judged(3, f.envA, "none", vulns.Summary{Critical: 4, Notify: 4, WorstTenths: 99})
	unused.Containers = nil
	images.views[f.envA] = []vulnscan.ImageState{two, newer, unused}
	images.views[f.envB] = []vulnscan.ImageState{judged(1, f.envA, "web.1", vulns.Summary{})}

	got := f.summaryStates(t, "viewer", f.envA)
	if got.Environment.State != "vulnerable" || got.Environment.Verdict.Notify != 2 || got.Local || got.ScanOn {
		t.Errorf("environment = %+v local %v scanOn %v, want vulnerable with the two images' notify and scanning off by default", got.Environment, got.Local, got.ScanOn)
	}
	if got.LastScanAt == nil || *got.LastScanAt != "2026-12-07T04:30:00Z" {
		t.Errorf("lastScanAt = %v, want the newest scan time", got.LastScanAt)
	}
	f.setScanning(t, f.envA, true)
	if got := f.summaryStates(t, "viewer", f.envA); !got.ScanOn {
		t.Errorf("scanOn = false after the environment turned scanning on, want true")
	}

	// A local environment is agent_needed whatever the shared result says.
	f.makeLocal(t, f.envB)
	local := f.summaryStates(t, "admin", f.envB)
	if !local.Local || local.Environment.State != "agent_needed" || local.Environment.Reason != "local_socket_only" || local.Stacks[0].State != "agent_needed" || local.Containers[0].State != "agent_needed" {
		t.Errorf("local environment = %+v, want agent_needed in every roll-up", local)
	}

	// No scanned image: no last scan time, and nothing is clean.
	images.views[f.envA] = []vulnscan.ImageState{{
		State: vulnscan.ImageNotScanned, Stacks: []string{"shop"}, Containers: []vulnscan.HolderContainer{{ID: "id-x", Name: "x", NodeID: "node-1"}},
	}}
	if raw := f.rawSummary(t, "viewer", f.envA); strings.Contains(raw, "lastScanAt") || !strings.Contains(raw, `"scans":[]`) {
		t.Errorf("summary = %s, want no lastScanAt and an empty scans list", raw)
	}
	if got := f.summaryStates(t, "viewer", f.envA); got.Environment.State != "not_scanned" {
		t.Errorf("environment = %+v, want not_scanned", got.Environment)
	}
}

func TestVulnSummaryRunningScans(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	release, half := make(chan struct{}), make(chan struct{})
	f.starter.items = 2
	f.starter.run = func(ctx context.Context, r *jobs.Reporter) {
		r.Finish("1", jobs.ItemDone, "", "", map[string]string{"critical": "0"})
		close(half)
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		r.Finish("2", jobs.ItemDone, "", "", map[string]string{"critical": "0"})
	}
	code, started, body := f.start(t, "operator", f.envA, `{"stack":"shop"}`)
	if code != http.StatusAccepted {
		t.Fatalf("start = %d %s", code, body)
	}
	<-half

	scans := func(envID string) []runningScan { return f.summaryStates(t, "admin", envID).Scans }
	got := scans(f.envA)
	if len(got) != 1 || got[0].JobID != started.JobID || got[0].Scope != "stack" || got[0].Stack != "shop" || got[0].Done != 1 || got[0].Total != 2 || got[0].State != "running" {
		t.Fatalf("scans = %+v, want the running stack scan with one of two images done", got)
	}
	// A job of another environment is not listed.
	if other := scans(f.envB); len(other) != 0 {
		t.Errorf("scans of the other environment = %+v, want none", other)
	}

	// A finished job is gone.
	close(release)
	if _, err := f.hub.Wait(testsupport.Context(t), started.JobID); err != nil {
		t.Fatal(err)
	}
	if got := scans(f.envA); len(got) != 0 {
		t.Errorf("scans after the job ended = %+v, want none", got)
	}
}

func TestVulnImagesNotifyBandsAtMidBandThreshold(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	f.setThresholds(t, f.envA, 55, 90)
	atBound, below := imageKey(1), imageKey(2)
	holders.set(f.envA, localHolder(f.envA, atBound), localHolder(f.envA, below))
	saveResult(t, store, atBound, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "1.2", 5.5), nvdFinding("CVE-2024-0003", "zlib", "", 9.1))
	saveResult(t, store, below, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0002", "openssl", "1.2", 5.4))

	sumOK := func(v *verdictBody) bool {
		return v.NotifyCritical+v.NotifyHigh+v.NotifyMedium+v.NotifyLow == v.Notify
	}

	// The detail route.
	d := f.detail(t, "viewer", f.envA, atBound.Token(), "")
	if v := d.Image.Verdict; v == nil || v.NotifyMedium != 1 || v.NotifyCritical != 1 || v.NotifyHigh != 0 || v.NotifyLow != 0 || v.Notify != 2 || !sumOK(v) {
		t.Errorf("5.5 image verdict = %+v, want notifyMedium 1 and notifyCritical 1 summing to notify 2", v)
	}
	d = f.detail(t, "viewer", f.envA, below.Token(), "")
	if v := d.Image.Verdict; v == nil || v.NotifyMedium != 0 || v.Medium != 1 || v.Notify != 0 || !sumOK(v) {
		t.Errorf("5.4 image verdict = %+v, want medium 1 and no notify band", v)
	}

	// The list route.
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/env/" + f.envA + "/vulns/images", cookie: f.cookies["viewer"][0]})
	var list struct {
		Images []struct {
			Key     string       `json:"key"`
			Verdict *verdictBody `json:"verdict"`
		} `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK || len(list.Images) != 2 {
		t.Fatalf("list = %d %s %v", rec.Code, rec.Body, err)
	}
	for _, i := range list.Images {
		if i.Verdict == nil || !sumOK(i.Verdict) {
			t.Fatalf("image %s verdict = %+v", i.Key, i.Verdict)
		}
		want := 0
		if i.Key == atBound.Token() {
			want = 1
		}
		if i.Verdict.NotifyMedium != want {
			t.Errorf("image %s notifyMedium = %d, want %d", i.Key, i.Verdict.NotifyMedium, want)
		}
	}
}
