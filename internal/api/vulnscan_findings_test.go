// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The cross-environment findings route (Phase 34, D-01, FIND-01): GET /api/vulns/findings.

// findingLineAnswer is one finding line of an image row.
type findingLineAnswer struct {
	VulnID    string `json:"vulnId"`
	Pkg       string `json:"pkg"`
	Fixed     string `json:"fixed"`
	Band      string `json:"band"`
	Fixable   bool   `json:"fixable"`
	Ignored   bool   `json:"ignored"`
	Effective struct {
		Score   float64 `json:"score"`
		Version string  `json:"version"`
		Source  string  `json:"source"`
		Kind    string  `json:"kind"`
	} `json:"effective"`
	Ignore *struct {
		ID        string `json:"id"`
		Category  string `json:"category"`
		CreatedBy string `json:"createdBy"`
		CreatedAt string `json:"createdAt"`
	} `json:"ignore"`
}

// findingRowAnswer is one image row.
type findingRowAnswer struct {
	EnvID        string   `json:"envId"`
	EnvName      string   `json:"envName"`
	Key          string   `json:"key"`
	Platform     string   `json:"platform"`
	ImageIDs     []string `json:"imageIds"`
	Names        []string `json:"names"`
	Repositories []string `json:"repositories"`
	Repository   string   `json:"repository"`
	WorstScore   float64  `json:"worstScore"`
	Counts       struct {
		Critical, High, Medium, Low int
	} `json:"counts"`
	Unscored   int      `json:"unscored"`
	Fixable    int      `json:"fixable"`
	Stacks     []string `json:"stacks"`
	Services   []string `json:"services"`
	Containers []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Service string `json:"service"`
		Stack   string `json:"stack"`
		NodeID  string `json:"nodeId"`
	} `json:"containers"`
	Used             bool                `json:"used"`
	Muted            bool                `json:"muted"`
	ScannedAt        string              `json:"scannedAt"`
	Findings         []findingLineAnswer `json:"findings"`
	UnscoredFindings []findingLineAnswer `json:"unscoredFindings"`
}

type findingEnvAnswer struct {
	EnvID   string `json:"envId"`
	EnvName string `json:"envName"`
}

// findingsAnswer is the answer of the route.
type findingsAnswer struct {
	Groups []struct {
		EnvID      string             `json:"envId"`
		EnvName    string             `json:"envName"`
		LastScanAt string             `json:"lastScanAt"`
		Images     []findingRowAnswer `json:"images"`
	} `json:"groups"`
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
	Chips     struct {
		All, Medium, High, Critical int
	} `json:"chips"`
	Unscored struct {
		Images    []findingRowAnswer `json:"images"`
		Total     int                `json:"total"`
		Truncated bool               `json:"truncated"`
	} `json:"unscored"`
	Coverage           string             `json:"coverage"`
	UnscannedImages    int                `json:"unscannedImages"`
	AgentNeeded        []findingEnvAnswer `json:"agentNeeded"`
	ScanOff            []findingEnvAnswer `json:"scanOff"`
	NotScanned         []findingEnvAnswer `json:"notScanned"`
	FailedEnvironments []findingEnvAnswer `json:"failedEnvironments"`
}

// names are the image names of the answer's rows of one group, in order.
func (a findingsAnswer) names(group int) []string {
	var out []string
	for _, r := range a.Groups[group].Images {
		out = append(out, r.Names[0])
	}
	return out
}

// findings asks the route as who with the query and decodes a 200 answer.
func (f *scanImagesFix) findings(t *testing.T, who string, query url.Values) (int, string, findingsAnswer) {
	t.Helper()
	path := "/api/vulns/findings"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	rec := f.call(t, authReq{method: http.MethodGet, path: path, cookie: f.cookies[who][0]})
	var got findingsAnswer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, rec.Body.String(), got
}

// namedHolder is an image the environment's nodes hold under a name, used by one container of a stack.
func namedHolder(envID string, k vulnscan.Key, name string) vulnscan.Holder {
	h := localHolder(envID, k)
	h.Names = []string{name}
	return h
}

// findingsSeeded holds nginx (9.8 and 5.0) and redis (7.5) in the first environment, each with a result of its own source.
func (f *scanImagesFix) findingsSeeded(t *testing.T) (*vulnscan.Store, *listHolders, vulnscan.Key, vulnscan.Key) {
	t.Helper()
	store, holders := f.realImages(t)
	nginx, redis := imageKey(1), imageKey(2)
	holders.set(f.envA, namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27"), namedHolder(f.envA, redis, "docker.io/library/redis:7"))
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8), nvdFinding("CVE-2024-0002", "zlib", "", 5.0))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0003", "libc", "2.1", 7.5))
	return store, holders, nginx, redis
}

// scanningOn turns scanning on in each environment, as the environment's own setting.
func (f *scanImagesFix) scanningOn(t *testing.T, envIDs ...string) {
	t.Helper()
	for _, id := range envIDs {
		f.setScanning(t, id, true)
	}
}

func TestVulnFindingsByImage(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	f.findingsSeeded(t)
	f.scanningOn(t, f.envA)

	code, body, got := f.findings(t, "viewer", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	if len(got.Groups) != 1 || got.Groups[0].EnvID != f.envA || got.Groups[0].EnvName != "Home swarm" {
		t.Fatalf("groups = %+v, want one group for the first environment", got.Groups)
	}
	if names := got.names(0); len(names) != 2 || names[0] != "docker.io/library/nginx:1.27" || names[1] != "docker.io/library/redis:7" {
		t.Fatalf("rows = %v, want nginx (9.8) then redis (7.5)", names)
	}
	nginx, redis := got.Groups[0].Images[0], got.Groups[0].Images[1]
	if nginx.WorstScore != 9.8 || nginx.Counts.Critical != 1 || nginx.Counts.Medium != 1 || nginx.Fixable != 1 || nginx.EnvID != f.envA || nginx.EnvName != "Home swarm" {
		t.Errorf("nginx = %+v, want worst 9.8, one critical, one medium and one fixable", nginx)
	}
	if redis.WorstScore != 7.5 || redis.Counts.High != 1 || redis.Fixable != 1 || redis.Key == "" {
		t.Errorf("redis = %+v, want worst 7.5 and one high", redis)
	}
	// The row carries the engine image IDs the images routes take, which the content key is not.
	if want := []string{imageKey(1).Digest}; !slices.Equal(nginx.ImageIDs, want) || !strings.HasPrefix(nginx.ImageIDs[0], "sha256:") {
		t.Errorf("nginx imageIds = %v, want %v", nginx.ImageIDs, want)
	}
	if got.Total != 2 || got.Truncated {
		t.Errorf("total = %d truncated %v, want 2 and not truncated", got.Total, got.Truncated)
	}
}

func TestVulnFindingsViewerOfOneEnvironment(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders, nginx, _ := f.findingsSeeded(t)
	// The second environment holds an image with a finding of its own, which the viewer of the first may not see.
	secret := imageKey(9)
	saveResult(t, store, secret, vulnscan.Scope(f.envB), f.envB, nvdFinding("CVE-2024-0900", "libsecret", "", 9.9))
	holders.set(f.envB, namedHolder(f.envB, secret, "registry.example/secret-app:1"), namedHolder(f.envB, nginx, "docker.io/library/nginx:1.27"))
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "viewer", nil)
	if code != http.StatusOK || len(got.Groups) != 1 || got.Groups[0].EnvID != f.envA {
		t.Fatalf("viewer = %d %s, want the first environment only", code, body)
	}
	for _, leak := range []string{f.envB, "Lab swarm", "secret-app", "CVE-2024-0900"} {
		if strings.Contains(body, leak) {
			t.Errorf("the viewer's answer names %q, which belongs to an environment it may not read: %s", leak, body)
		}
	}
	code, body, got = f.findings(t, "viewer", url.Values{"env": {f.envB}})
	if code != http.StatusOK || len(got.Groups) != 0 || got.Total != 0 || strings.Contains(body, f.envB) || strings.Contains(body, "Lab swarm") {
		t.Errorf("viewer asking for the second environment = %d %s, want 200 with no groups and no name", code, body)
	}
	// An instance admin reads both.
	if _, _, all := f.findings(t, "admin", nil); len(all.Groups) != 2 || all.Groups[0].EnvName != "Home swarm" || all.Groups[1].EnvName != "Lab swarm" {
		t.Errorf("admin groups = %+v, want both environments by name", all.Groups)
	}
}

func TestVulnFindingsNoReadableEnvironment(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	f.findingsSeeded(t)
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "stranger", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	if got.Total != 0 || len(got.Groups) != 0 || got.Truncated {
		t.Errorf("answer = %+v, want nothing", got)
	}
	for _, list := range []string{`"groups":[]`, `"agentNeeded":[]`, `"scanOff":[]`, `"notScanned":[]`, `"failedEnvironments":[]`} {
		if !strings.Contains(body, list) {
			t.Errorf("answer %s lacks %s, want an empty list and never null", body, list)
		}
	}
}

func TestVulnFindingsSameImageTwoEnvironments(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	_, holders, nginx, _ := f.findingsSeeded(t)
	holders.set(f.envB, namedHolder(f.envB, nginx, "docker.io/library/nginx:1.27"))
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "admin", nil)
	if code != http.StatusOK || len(got.Groups) != 2 {
		t.Fatalf("get = %d %s, want two groups", code, body)
	}
	if a, b := got.Groups[0], got.Groups[1]; len(a.Images) != 2 || len(b.Images) != 1 || a.Images[0].Key != nginx.Token() || b.Images[0].Key != nginx.Token() ||
		a.Images[0].EnvID == b.Images[0].EnvID {
		t.Errorf("groups = %+v, want the image listed once in each environment, never merged", got.Groups)
	}
	if got.Total != 3 {
		t.Errorf("total = %d, want 3 rows", got.Total)
	}
}

// failingFindings is a reader that cannot read the environments it is told to, as an unreachable engine would answer at once.
type failingFindings struct {
	api.VulnFindingsReader
	fail map[string]bool
}

func (r failingFindings) Held(ctx context.Context, envID string) (vulnscan.Held, error) {
	if r.fail[envID] {
		return vulnscan.Held{}, errors.New("engine unreachable")
	}
	return r.VulnFindingsReader.Held(ctx, envID)
}

func TestVulnFindingsFailedEnvironment(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	_, holders, nginx, _ := f.findingsSeeded(t)
	holders.set(f.envB, namedHolder(f.envB, nginx, "docker.io/library/nginx:1.27"))
	f.scanningOn(t, f.envA, f.envB)
	f.vulnscan.Findings = failingFindings{VulnFindingsReader: f.vulnscan.Findings, fail: map[string]bool{f.envB: true}}
	f.h = f.build(t)

	code, body, got := f.findings(t, "admin", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s, want 200 while one environment fails", code, body)
	}
	if len(got.FailedEnvironments) != 1 || got.FailedEnvironments[0].EnvID != f.envB || got.FailedEnvironments[0].EnvName != "Lab swarm" {
		t.Errorf("failedEnvironments = %+v, want the second environment", got.FailedEnvironments)
	}
	if len(got.Groups) != 1 || got.Groups[0].EnvID != f.envA || len(got.Groups[0].Images) != 2 {
		t.Errorf("groups = %+v, want the first environment's rows while the second fails", got.Groups)
	}
	// The viewer of the first environment is told nothing of the failure of the second.
	if _, body, v := f.findings(t, "viewer", nil); len(v.FailedEnvironments) != 0 || strings.Contains(body, "Lab swarm") {
		t.Errorf("viewer = %s, want no word of an environment it may not read", body)
	}
}

// T-34-24: a local environment is never shown as clean, even when a shared result gives its image a verdict.
func TestVulnFindingsLocalEnvironmentIsAgentNeeded(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envB, namedHolder(f.envB, k, "docker.io/library/nginx:1.27"))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8))
	f.makeLocal(t, f.envB)
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "admin", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	if len(got.AgentNeeded) != 1 || got.AgentNeeded[0].EnvID != f.envB || got.AgentNeeded[0].EnvName != "Lab swarm" {
		t.Errorf("agentNeeded = %+v, want the local environment", got.AgentNeeded)
	}
	if len(got.Groups) != 0 || got.Total != 0 || got.Chips.All != 0 || got.Chips.Critical != 0 || got.Unscored.Total != 0 {
		t.Errorf("answer = %s, want no row, chip or count for the local environment", body)
	}
	if got.UnscannedImages != 0 {
		t.Errorf("unscannedImages = %d, want the local environment's image left out of the coverage", got.UnscannedImages)
	}
}

func TestVulnFindingsScanOffAndNotScanned(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	_, holders, nginx, _ := f.findingsSeeded(t)
	held, never := namedHolder(f.envB, nginx, "docker.io/library/nginx:1.27"), namedHolder(f.envB, imageKey(5), "registry.example/never:1")
	holders.set(f.envB, never)
	// The first environment keeps scanning off and holds scanned images, which add nothing.
	f.scanningOn(t, f.envB)

	_, body, got := f.findings(t, "admin", nil)
	if len(got.ScanOff) != 1 || got.ScanOff[0].EnvID != f.envA || len(got.Groups) != 0 {
		t.Fatalf("answer = %s, want the first environment in scanOff and no rows", body)
	}
	if len(got.NotScanned) != 1 || got.NotScanned[0].EnvID != f.envB || got.NotScanned[0].EnvName != "Lab swarm" {
		t.Errorf("notScanned = %+v, want the second environment, whose image has no result", got.NotScanned)
	}
	if got.Coverage != "none" || got.UnscannedImages != 1 {
		t.Errorf("coverage = %q unscanned %d, want none and 1", got.Coverage, got.UnscannedImages)
	}

	// Some of the images scanned: partial.
	holders.set(f.envB, never, held)
	_, _, got = f.findings(t, "admin", url.Values{"env": {f.envB}})
	if got.Coverage != "partial" || got.UnscannedImages != 1 || len(got.NotScanned) != 0 || len(got.Groups) != 1 {
		t.Errorf("answer = %+v, want partial coverage with one unscanned image and the scanned one's group", got)
	}
	// Every image scanned: complete.
	holders.set(f.envB, held)
	if _, _, got = f.findings(t, "admin", url.Values{"env": {f.envB}}); got.Coverage != "complete" || got.UnscannedImages != 0 {
		t.Errorf("coverage = %q unscanned %d, want complete and 0", got.Coverage, got.UnscannedImages)
	}
}

func TestVulnFindingsEmptyEnvironment(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	f.realImages(t)
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "admin", nil)
	if code != http.StatusOK || len(got.Groups) != 0 || len(got.AgentNeeded)+len(got.ScanOff)+len(got.NotScanned)+len(got.FailedEnvironments) != 0 {
		t.Errorf("answer = %d %s, want no group and no notice for environments with no images", code, body)
	}
	if got.Coverage != "none" || got.UnscannedImages != 0 {
		t.Errorf("coverage = %q unscanned %d, want none and 0", got.Coverage, got.UnscannedImages)
	}
}

func TestVulnFindingsHoldersAndMuted(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	nginx, redis := imageKey(1), imageKey(2)
	used := namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27")
	used.Used, used.Stacks = true, []string{"web"}
	used.Containers = []vulnscan.HolderContainer{
		{ID: "c2", Name: "web_app.2", Service: "web_app", Stack: "web", NodeID: "n1"},
		{ID: "c1", Name: "web_app.1", Service: "web_app", Stack: "web", NodeID: "n1"},
	}
	unused := namedHolder(f.envA, redis, "docker.io/library/redis:7")
	unused.Used, unused.Stacks, unused.Containers = false, nil, nil
	holders.set(f.envA, used, unused)
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0003", "libc", "2.1", 7.5))
	f.scanningOn(t, f.envA)
	f.vulnscan.Alerts = &vulnscan.AlertStore{Q: f.st.Q, W: f.st.Write}
	f.h = f.build(t)

	_, body, before := f.findings(t, "viewer", nil)
	if len(before.Groups) != 1 || len(before.Groups[0].Images) != 2 {
		t.Fatalf("answer = %s, want two rows", body)
	}
	n := before.Groups[0].Images[0]
	if n.Repository != "docker.io/library/nginx" || len(n.Repositories) != 1 || n.Muted || !n.Used || n.ScannedAt != "2026-12-07T03:30:00Z" {
		t.Errorf("nginx = %+v, want its repository, not muted, used and its scan time", n)
	}
	if len(n.Stacks) != 1 || n.Stacks[0] != "web" || len(n.Services) != 1 || n.Services[0] != "web_app" ||
		len(n.Containers) != 2 || n.Containers[0].Name != "web_app.1" || n.Containers[1].ID != "c2" || n.Containers[0].NodeID != "n1" ||
		n.Containers[0].Stack != "web" || n.Containers[1].Stack != "web" {
		t.Errorf("nginx holders = %+v, want its stack, service and two containers by name", n)
	}
	if r := before.Groups[0].Images[1]; r.Used || len(r.Containers) != 0 || len(r.Stacks) != 0 || len(r.Services) != 0 {
		t.Errorf("redis = %+v, want an image no container uses with no holders", r)
	}
	if before.Groups[0].LastScanAt != "2026-12-07T03:30:00Z" {
		t.Errorf("lastScanAt = %q, want the newest scan of the environment", before.Groups[0].LastScanAt)
	}

	c := f.cookies["admin"]
	rec := f.call(t, authReq{method: http.MethodPut, path: "/api/env/" + f.envA + "/vulns/alerts/mutes/nginx", cookie: c[0], csrf: c[1]})
	if rec.Code != http.StatusOK {
		t.Fatalf("mute = %d %s", rec.Code, rec.Body)
	}
	_, _, after := f.findings(t, "viewer", nil)
	if !after.Groups[0].Images[0].Muted || after.Groups[0].Images[1].Muted {
		t.Errorf("rows = %+v, want nginx muted and redis not", after.Groups[0].Images)
	}
}

// An image with no name is muted through the "-" segment, and its row says so.
func TestVulnFindingsUnnamedImageMuted(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	unnamed := localHolder(f.envA, k)
	unnamed.Names = nil
	holders.set(f.envA, unnamed)
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8))
	f.scanningOn(t, f.envA)
	f.vulnscan.Alerts = &vulnscan.AlertStore{Q: f.st.Q, W: f.st.Write}
	f.h = f.build(t)

	_, body, before := f.findings(t, "viewer", nil)
	if len(before.Groups) != 1 || len(before.Groups[0].Images) != 1 || before.Groups[0].Images[0].Muted || before.Groups[0].Images[0].Repository != "" {
		t.Fatalf("answer = %s, want one unnamed row that is not muted", body)
	}
	c := f.cookies["admin"]
	rec := f.call(t, authReq{method: http.MethodPut, path: "/api/env/" + f.envA + "/vulns/alerts/mutes/-", cookie: c[0], csrf: c[1]})
	if rec.Code != http.StatusOK {
		t.Fatalf("mute = %d %s", rec.Code, rec.Body)
	}
	if _, body, after := f.findings(t, "viewer", nil); len(after.Groups) != 1 || !after.Groups[0].Images[0].Muted {
		t.Errorf("answer = %s, want the unnamed row muted", body)
	}
}

// unscoredFinding has no CVSS score and no usable severity, so it has no effective score.
func unscoredFinding(id, pkg string) scanwire.Finding {
	return scanwire.Finding{ID: id, Pkg: pkg, PkgType: "os", Installed: "1.0", Severity: "UNKNOWN"}
}

// rowNames are the first names of the rows of a group, in order.
func rowNames(rows []findingRowAnswer) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Names[0])
	}
	return out
}

// countLines is how many lines the rows of every group hold in their counts.
func (a findingsAnswer) lines() (n int) {
	for _, g := range a.Groups {
		for _, r := range g.Images {
			n += r.Counts.Critical + r.Counts.High + r.Counts.Medium + r.Counts.Low
		}
	}
	return n
}

func TestVulnFindingsSeverityInclusive(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, namedHolder(f.envA, k, "docker.io/library/nginx:1.27"))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "a", "", 9.8), nvdFinding("CVE-2024-0002", "b", "", 7.0), nvdFinding("CVE-2024-0003", "c", "", 6.9),
		nvdFinding("CVE-2024-0004", "d", "", 0.1))
	f.scanningOn(t, f.envA)

	_, _, high := f.findings(t, "viewer", url.Values{"severity": {"high"}})
	if r := high.Groups[0].Images[0]; r.Counts.Critical != 1 || r.Counts.High != 1 || r.Counts.Medium != 0 || r.Counts.Low != 0 || r.WorstScore != 9.8 {
		t.Errorf("severity=high row = %+v, want 9.8 and 7.0 kept and 6.9 dropped", r)
	}
	_, _, low := f.findings(t, "viewer", url.Values{"severity": {"low"}})
	_, _, none := f.findings(t, "viewer", nil)
	if low.lines() != 4 || low.lines() != none.lines() || low.Total != none.Total {
		t.Errorf("severity=low gave %d lines, no severity %d, want the same four", low.lines(), none.lines())
	}
	// A band floor is inclusive: a finding at exactly 9.0 is critical.
	_, _, crit := f.findings(t, "viewer", url.Values{"severity": {"critical"}})
	if r := crit.Groups[0].Images[0]; r.Counts.Critical != 1 || r.Counts.High != 0 {
		t.Errorf("severity=critical row = %+v, want the 9.8 only", r)
	}
}

func TestVulnFindingsChipsIgnoreSeverity(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, namedHolder(f.envA, k, "docker.io/library/nginx:1.27"))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "a", "", 9.8), nvdFinding("CVE-2024-0002", "b", "", 7.0), nvdFinding("CVE-2024-0003", "c", "", 4.0),
		nvdFinding("CVE-2024-0004", "d", "", 2.0))
	f.scanningOn(t, f.envA)

	_, _, none := f.findings(t, "viewer", nil)
	_, _, crit := f.findings(t, "viewer", url.Values{"severity": {"critical"}})
	want := struct{ All, Medium, High, Critical int }{All: 4, Medium: 3, High: 2, Critical: 1}
	if none.Chips != want || crit.Chips != want {
		t.Errorf("chips = %+v without a severity and %+v with critical, want %+v for both", none.Chips, crit.Chips, want)
	}
	if crit.lines() != 1 {
		t.Errorf("severity=critical kept %d lines, want 1", crit.lines())
	}
	// The other filters do narrow the chips.
	if _, _, q := f.findings(t, "viewer", url.Values{"q": {"CVE-2024-0003"}}); q.Chips.All != 1 || q.Chips.Medium != 1 || q.Chips.High != 0 {
		t.Errorf("chips with q = %+v, want the one matching line", q.Chips)
	}
}

func TestVulnFindingsUnscoredSeparated(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	mixed, only := imageKey(1), imageKey(2)
	holders.set(f.envA, namedHolder(f.envA, mixed, "docker.io/library/nginx:1.27"), namedHolder(f.envA, only, "docker.io/library/redis:7"))
	saveResult(t, store, mixed, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "a", "", 9.8), unscoredFinding("CVE-2024-0002", "b"))
	saveResult(t, store, only, vulnscan.ScopeShared, f.envA, unscoredFinding("CVE-2024-0003", "c"), unscoredFinding("CVE-2024-0004", "d"))
	f.scanningOn(t, f.envA)

	check := func(label string, q url.Values) {
		t.Helper()
		_, body, got := f.findings(t, "viewer", q)
		if len(got.Groups) != 1 || len(got.Groups[0].Images) != 1 || got.Groups[0].Images[0].Names[0] != "docker.io/library/nginx:1.27" {
			t.Fatalf("%s: groups = %s, want the scored image only", label, body)
		}
		if r := got.Groups[0].Images[0]; r.Unscored != 0 || r.WorstScore != 9.8 || r.Counts.Critical != 1 {
			t.Errorf("%s: scored row = %+v, want its one scored line, no unscored and worst 9.8", label, r)
		}
		if got.Chips.All != 1 || got.Total != 1 {
			t.Errorf("%s: chips = %+v total %d, want the scored line only", label, got.Chips, got.Total)
		}
		if got.Unscored.Total != 2 || len(got.Unscored.Images) != 2 || got.Unscored.Truncated {
			t.Fatalf("%s: unscored = %+v, want both images", label, got.Unscored)
		}
		if u := got.Unscored.Images[0]; u.Names[0] != "docker.io/library/nginx:1.27" || u.Unscored != 1 || u.WorstScore != 0 || u.Counts.Critical != 0 {
			t.Errorf("%s: unscored row = %+v, want one unscored line and no score", label, u)
		}
		if u := got.Unscored.Images[1]; u.Names[0] != "docker.io/library/redis:7" || u.Unscored != 2 || u.EnvID != f.envA || u.EnvName != "Home swarm" {
			t.Errorf("%s: unscored row = %+v, want the second image's two lines with its environment", label, u)
		}
	}
	check("no filter", nil)
	check("severity critical", url.Values{"severity": {"critical"}})
	// Every other filter applies to the unscored section.
	_, _, q := f.findings(t, "viewer", url.Values{"q": {"redis"}})
	if q.Unscored.Total != 1 || q.Unscored.Images[0].Names[0] != "docker.io/library/redis:7" || q.Total != 0 {
		t.Errorf("q = redis: unscored %+v total %d, want the redis image only and no scored row", q.Unscored, q.Total)
	}
}

func TestVulnFindingsFixableIgnoredAndQuery(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	k := imageKey(1)
	holders.set(f.envA, namedHolder(f.envA, k, "docker.io/library/nginx:1.27"))
	saveResult(t, store, k, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8), nvdFinding("CVE-2024-0002", "zlib", "", 8.0), nvdFinding("CVE-2024-0003", "libc", "2.1", 5.0))
	f.scanningOn(t, f.envA)
	ig := f.ignores
	f.vulnscan.Ignores = &ig
	f.h = f.build(t)

	_, _, nofix := f.findings(t, "viewer", url.Values{"fixable": {"nofix"}})
	if r := nofix.Groups[0].Images[0]; r.Counts.High != 1 || r.Counts.Critical != 0 || r.Fixable != 0 {
		t.Errorf("fixable=nofix row = %+v, want the one line with no fixed version", r)
	}
	_, _, fixable := f.findings(t, "viewer", url.Values{"fixable": {"fixable"}})
	if r := fixable.Groups[0].Images[0]; r.Counts.Critical != 1 || r.Counts.Medium != 1 || r.Counts.High != 0 || r.Fixable != 2 {
		t.Errorf("fixable=fixable row = %+v, want the two lines with a fixed version", r)
	}

	// Ignore the zlib finding in this environment.
	c := f.cookies["admin"]
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/ignores", cookie: c[0], csrf: c[1],
		body: `{"vulnId":"CVE-2024-0002","pkg":"","repository":"","category":"accepted_risk","reason":"not reachable","expiresAt":null}`})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("ignore = %d %s", rec.Code, rec.Body)
	}
	_, _, hidden := f.findings(t, "viewer", nil)
	if hidden.lines() != 2 || hidden.Chips.All != 2 {
		t.Errorf("answer without showIgnored has %d lines and chips %+v, want the ignored one left out", hidden.lines(), hidden.Chips)
	}
	_, _, shown := f.findings(t, "viewer", url.Values{"showIgnored": {"true"}})
	if shown.lines() != 3 || shown.Chips.All != 3 {
		t.Errorf("answer with showIgnored has %d lines and chips %+v, want all three", shown.lines(), shown.Chips)
	}
	_, _, lines := f.findings(t, "viewer", url.Values{"showIgnored": {"true"}, "env": {f.envA}, "key": {k.Token()}})
	var ignored *findingLineAnswer
	for i, l := range lines.Groups[0].Images[0].Findings {
		if l.Ignored {
			ignored = &lines.Groups[0].Images[0].Findings[i]
		}
	}
	if ignored == nil || ignored.VulnID != "CVE-2024-0002" || ignored.Ignore == nil || ignored.Ignore.Category != "accepted_risk" ||
		ignored.Ignore.CreatedBy == "" || ignored.Ignore.CreatedAt == "" {
		t.Errorf("ignored line = %+v, want the ignore with who made it and when", ignored)
	}

	for _, q := range []string{"cve-2024-0003", "OPENSSL", "LIBRARY/NGINX", "nginx:1.27"} {
		_, _, got := f.findings(t, "viewer", url.Values{"q": {q}, "showIgnored": {"true"}})
		if got.Total != 1 {
			t.Errorf("q = %q total %d, want the image", q, got.Total)
		}
	}
	if _, _, got := f.findings(t, "viewer", url.Values{"q": {"nothing-like-this"}}); got.Total != 0 || len(got.Groups) != 0 {
		t.Errorf("q matching nothing = %+v, want no row", got.Groups)
	}
	// A search is a plain substring, never a pattern.
	if _, _, got := f.findings(t, "viewer", url.Values{"q": {".*"}}); got.Total != 0 {
		t.Errorf("q = .* total %d, want no match: it is not a pattern", got.Total)
	}
	if code, _, _ := f.findings(t, "viewer", url.Values{"q": {strings.Repeat("a", 201)}}); code != http.StatusUnprocessableEntity {
		t.Errorf("a 201 character q = %d, want 422", code)
	}
}

// tableFindings is a reader over a table, for the cap and the order, which need more images than a database fixture holds.
type tableFindings struct {
	images   map[string][]vulnscan.HeldImage
	findings map[int64][]scanwire.Finding
}

func (r *tableFindings) Held(_ context.Context, envID string) (vulnscan.Held, error) {
	return vulnscan.Held{Images: r.images[envID], Complete: true}, nil
}

func (r *tableFindings) Rules(_ context.Context, envID string) (vulnscan.Rules, error) {
	return vulnscan.Rules{EnvID: envID, Thresholds: vulns.DefaultThresholds()}, nil
}

func (r *tableFindings) Evaluate(_ context.Context, img vulnscan.HeldImage, rules vulnscan.Rules) (vulns.Evaluation, []scanwire.Finding, error) {
	fs := r.findings[img.ResultID]
	return vulns.Evaluate(fs, vulns.Input{Thresholds: rules.Thresholds, Repositories: img.Repositories}), fs, nil
}

// tableImage is a held image with a result n, named name, whose one finding scores score.
func (r *tableFindings) add(envID string, n int, name string, score float64) {
	k := imageKey(n)
	r.images[envID] = append(r.images[envID], vulnscan.HeldImage{
		ImageState: vulnscan.ImageState{
			Key: &k, Platform: k.Platform, Names: []string{name}, Repositories: []string{strings.SplitN(name, ":", 2)[0]},
			State: vulnscan.ImageScanned, HasResult: true, ScannedAt: scanImagesAt, Containers: []vulnscan.HolderContainer{},
		},
		ResultID: int64(n), Usable: true,
	})
	r.findings[int64(n)] = []scanwire.Finding{nvdFinding(fmt.Sprintf("CVE-2024-%04d", n), "pkg", "", score)}
}

func newTableFindings() *tableFindings {
	return &tableFindings{images: map[string][]vulnscan.HeldImage{}, findings: map[int64][]scanwire.Finding{}}
}

func (f *scanImagesFix) useFindings(t *testing.T, r api.VulnFindingsReader, envIDs ...string) {
	t.Helper()
	f.vulnscan.Findings = r
	f.h = f.build(t)
	f.scanningOn(t, envIDs...)
}

func TestVulnFindingsCapAt500(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		n         int
		truncated bool
	}{{500, false}, {501, true}} {
		f := newScanImagesFix(t, nil)
		table := newTableFindings()
		for i := 1; i <= tc.n; i++ {
			table.add(f.envA, i, fmt.Sprintf("registry.example/app-%03d:1", i), 5.0)
		}
		f.useFindings(t, table, f.envA)

		code, _, got := f.findings(t, "admin", nil)
		if code != http.StatusOK {
			t.Fatalf("%d images: get = %d", tc.n, code)
		}
		rows := got.Groups[0].Images
		if len(rows) != 500 || got.Total != tc.n || got.Truncated != tc.truncated {
			t.Errorf("%d images: %d rows, total %d, truncated %v, want 500 rows, total %d and truncated %v", tc.n, len(rows), got.Total, got.Truncated, tc.n, tc.truncated)
		}
		if last := rows[len(rows)-1].Names[0]; last != "registry.example/app-500:1" {
			t.Errorf("%d images: last row = %s, want the 500th in the order: the row dropped is the last", tc.n, last)
		}
		// The chips count every line, not the rows kept.
		if got.Chips.All != tc.n {
			t.Errorf("%d images: chips.all = %d, want every line", tc.n, got.Chips.All)
		}
	}
}

func TestVulnFindingsOrderDeterministic(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	table := newTableFindings()
	// Inserted in the wrong order: ties on 7.0 break by name, then content key, and a higher score comes first.
	table.add(f.envA, 4, "registry.example/b:1", 7.0)
	table.add(f.envA, 3, "registry.example/a:1", 7.0)
	table.add(f.envA, 2, "registry.example/a:1", 7.0)
	table.add(f.envA, 5, "registry.example/z:1", 9.0)
	table.add(f.envB, 6, "registry.example/a:1", 7.0)
	table.add(f.envB, 2, "registry.example/a:1", 7.0)
	f.useFindings(t, table, f.envA, f.envB)

	var first string
	for i := 0; i < 3; i++ {
		code, body, got := f.findings(t, "admin", nil)
		if code != http.StatusOK || len(got.Groups) != 2 {
			t.Fatalf("get = %d %s", code, body)
		}
		if i == 0 {
			first = body
		} else if body != first {
			t.Fatalf("answer %d differs from the first:\n%s\n%s", i, body, first)
		}
	}
	_, _, got := f.findings(t, "admin", nil)
	home := got.Groups[0].Images
	if names := rowNames(home); len(names) != 4 || names[0] != "registry.example/z:1" || names[1] != "registry.example/a:1" || names[2] != "registry.example/a:1" || names[3] != "registry.example/b:1" {
		t.Errorf("first environment = %v, want the 9.0 first, then a, a and b", names)
	}
	if home[1].Key != imageKey(2).Token() || home[2].Key != imageKey(3).Token() {
		t.Errorf("tied rows = %s then %s, want the lower content key first", home[1].Key, home[2].Key)
	}
	if lab := got.Groups[1].Images; len(lab) != 2 || lab[0].Key != imageKey(2).Token() || lab[1].Key != imageKey(6).Token() {
		t.Errorf("second environment = %+v, want its two rows by content key", lab)
	}
}

func TestVulnFindingsKeyLines(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	nginx, redis := imageKey(1), imageKey(2)
	holders.set(f.envA, namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27"), namedHolder(f.envA, redis, "docker.io/library/redis:7"))
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8), nvdFinding("CVE-2024-0002", "zlib", "", 7.0), nvdFinding("CVE-2024-0003", "libc", "2.1", 5.0),
		unscoredFinding("CVE-2024-0004", "odd"))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0005", "libx", "", 8.0))
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.findings(t, "viewer", url.Values{"env": {f.envA}, "key": {nginx.Token()}, "severity": {"high"}})
	if code != http.StatusOK || len(got.Groups) != 1 || len(got.Groups[0].Images) != 1 {
		t.Fatalf("get = %d %s, want nginx's row only", code, body)
	}
	row := got.Groups[0].Images[0]
	if row.Key != nginx.Token() || len(row.Findings) != 2 || row.Findings[0].VulnID != "CVE-2024-0001" || row.Findings[1].VulnID != "CVE-2024-0002" {
		t.Fatalf("findings = %+v, want the 9.8 then the 7.0 and not the 5.0", row.Findings)
	}
	if l := row.Findings[0]; l.Effective.Score != 9.8 || l.Effective.Version != "3.x" || l.Effective.Source != "nvd" || l.Band != "critical" || !l.Fixable || l.Fixed != "3.0.2" {
		t.Errorf("line = %+v, want the finding's score, band and fix", l)
	}
	if len(got.Unscored.Images) != 1 || len(got.Unscored.Images[0].UnscoredFindings) != 1 || got.Unscored.Images[0].UnscoredFindings[0].VulnID != "CVE-2024-0004" {
		t.Errorf("unscored = %+v, want the unscored line of the image", got.Unscored)
	}
	if len(row.UnscoredFindings) != 1 {
		t.Errorf("row unscoredFindings = %+v, want the unscored line on the row too", row.UnscoredFindings)
	}

	// Without a key the rows carry no lines.
	if _, body, plain := f.findings(t, "viewer", url.Values{"env": {f.envA}}); len(plain.Groups[0].Images) != 2 || strings.Contains(body, `"findings"`) {
		t.Errorf("answer without a key = %s, want two rows and no lines", body)
	}
	// A key needs exactly one environment.
	for label, q := range map[string]url.Values{
		"no environment":   {"key": {nginx.Token()}},
		"two environments": {"key": {nginx.Token()}, "env": {f.envA + "," + f.envB}},
	} {
		if code, _, _ := f.findings(t, "admin", q); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: get = %d, want 422", label, code)
		}
	}
	if code, _, _ := f.findings(t, "admin", url.Values{"key": {"nope"}, "env": {f.envA}}); code != http.StatusUnprocessableEntity {
		t.Errorf("a key that is not an image key = %d, want 422", code)
	}
	// A key of an environment the caller cannot read is answered like one that does not exist.
	if code, body, other := f.findings(t, "viewer", url.Values{"env": {f.envB}, "key": {nginx.Token()}}); code != http.StatusOK || len(other.Groups) != 0 || strings.Contains(body, f.envB) {
		t.Errorf("a key in an unreadable environment = %d %s, want 200 and nothing", code, body)
	}
}

// cveAffectedAnswer is one image a vulnerability is found in.
type cveAffectedAnswer struct {
	EnvID        string              `json:"envId"`
	EnvName      string              `json:"envName"`
	Key          string              `json:"key"`
	ImageIDs     []string            `json:"imageIds"`
	Names        []string            `json:"names"`
	Repositories []string            `json:"repositories"`
	WorstScore   float64             `json:"worstScore"`
	Findings     []findingLineAnswer `json:"findings"`
}

// cveRowAnswer is one vulnerability row of group=cve.
type cveRowAnswer struct {
	VulnID       string              `json:"vulnId"`
	WorstScore   float64             `json:"worstScore"`
	Band         string              `json:"band"`
	Fixable      int                 `json:"fixable"`
	Images       int                 `json:"images"`
	Environments int                 `json:"environments"`
	Affected     []cveAffectedAnswer `json:"affected"`
	MoreAffected int                 `json:"moreAffected"`
}

// cveAnswer is the answer of group=cve.
type cveAnswer struct {
	Groups    []json.RawMessage `json:"groups"`
	Cves      []cveRowAnswer    `json:"cves"`
	Total     int               `json:"total"`
	Truncated bool              `json:"truncated"`
	Chips     struct {
		All, Medium, High, Critical int
	} `json:"chips"`
	Unscored struct {
		Images    []json.RawMessage `json:"images"`
		Cves      []cveRowAnswer    `json:"cves"`
		Total     int               `json:"total"`
		Truncated bool              `json:"truncated"`
	} `json:"unscored"`
	Coverage           string             `json:"coverage"`
	UnscannedImages    int                `json:"unscannedImages"`
	AgentNeeded        []findingEnvAnswer `json:"agentNeeded"`
	ScanOff            []findingEnvAnswer `json:"scanOff"`
	NotScanned         []findingEnvAnswer `json:"notScanned"`
	FailedEnvironments []findingEnvAnswer `json:"failedEnvironments"`
}

// cves asks the route for group=cve as who and decodes a 200 answer.
func (f *scanImagesFix) cves(t *testing.T, who string, query url.Values) (int, string, cveAnswer) {
	t.Helper()
	q := url.Values{"group": {"cve"}}
	for k, v := range query {
		q[k] = v
	}
	path := "/api/vulns/findings?" + q.Encode()
	rec := f.call(t, authReq{method: http.MethodGet, path: path, cookie: f.cookies[who][0]})
	var got cveAnswer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, rec.Body.String(), got
}

func TestVulnFindingsByCVE(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	nginx, redis := imageKey(1), imageKey(2)
	holders.set(f.envA, namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27"))
	holders.set(f.envB, namedHolder(f.envB, redis, "docker.io/library/redis:7"))
	// The same CVE in two packages of nginx, and in one package of redis in the other environment.
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8), nvdFinding("CVE-2024-0001", "libssl3", "", 7.5), nvdFinding("CVE-2024-0002", "zlib", "", 5.0))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 8.0))
	f.scanningOn(t, f.envA, f.envB)

	code, body, got := f.cves(t, "admin", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	if len(got.Cves) != 2 || got.Total != 2 || got.Truncated {
		t.Fatalf("cves = %s, want two rows", body)
	}
	if len(got.Groups) != 0 || len(got.Unscored.Images) != 0 || !strings.Contains(body, `"groups":[]`) || !strings.Contains(body, `"cves":[`) {
		t.Errorf("answer = %s, want no image groups with group=cve", body)
	}
	a := got.Cves[0]
	if a.VulnID != "CVE-2024-0001" || a.WorstScore != 9.8 || a.Band != "critical" || a.Fixable != 2 || a.Images != 2 || a.Environments != 2 || len(a.Affected) != 2 || a.MoreAffected != 0 {
		t.Fatalf("row = %+v, want CVE-2024-0001 at 9.8, two fixable lines, two images in two environments", a)
	}
	n, r := a.Affected[0], a.Affected[1]
	if n.Names[0] != "docker.io/library/nginx:1.27" || n.EnvID != f.envA || n.EnvName != "Home swarm" || n.Key != nginx.Token() || n.WorstScore != 9.8 ||
		len(n.Repositories) != 1 || len(n.Findings) != 2 || n.Findings[0].Pkg != "openssl" || n.Findings[1].Pkg != "libssl3" {
		t.Errorf("nginx entry = %+v, want its two lines, openssl (9.8) then libssl3 (7.5)", n)
	}
	if want := []string{nginx.Digest}; !slices.Equal(n.ImageIDs, want) {
		t.Errorf("nginx entry imageIds = %v, want %v: the ID the images routes take, not the content key", n.ImageIDs, want)
	}
	if l := n.Findings[0]; l.VulnID != "CVE-2024-0001" || l.Fixed != "3.0.2" || !l.Fixable || l.Effective.Score != 9.8 || l.Ignored || l.Ignore != nil {
		t.Errorf("line = %+v, want the package, fix and score", l)
	}
	if r.Names[0] != "docker.io/library/redis:7" || r.EnvID != f.envB || r.EnvName != "Lab swarm" || len(r.Findings) != 1 {
		t.Errorf("redis entry = %+v, want its one line, in the second environment", r)
	}
	if b := got.Cves[1]; b.VulnID != "CVE-2024-0002" || b.Images != 1 || b.Environments != 1 || b.Band != "medium" || b.Fixable != 0 {
		t.Errorf("second row = %+v, want CVE-2024-0002 in one image", b)
	}
}

// T-34-33: a CVE row never names an environment or image the caller may not read, and the chips and notices equal By image's.
func TestVulnFindingsByCVEFiltersMatchImage(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	nginx, redis, secret := imageKey(1), imageKey(2), imageKey(9)
	holders.set(f.envA, namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27"), namedHolder(f.envA, redis, "docker.io/library/redis:7"))
	holders.set(f.envB, namedHolder(f.envB, secret, "registry.example/secret-app:1"))
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "3.0.2", 9.8), nvdFinding("CVE-2024-0002", "zlib", "", 5.0), unscoredFinding("CVE-2024-0006", "odd"))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, nvdFinding("CVE-2024-0001", "openssl", "", 7.5), nvdFinding("CVE-2024-0003", "libc", "2.1", 2.0))
	saveResult(t, store, secret, vulnscan.Scope(f.envB), f.envB, nvdFinding("CVE-2024-0900", "libsecret", "", 9.9), nvdFinding("CVE-2024-0001", "libsecret", "", 9.9))
	f.scanningOn(t, f.envA, f.envB)

	for label, q := range map[string]url.Values{
		"no filter": nil, "severity high": {"severity": {"high"}}, "fixable": {"fixable": {"fixable"}}, "nofix": {"fixable": {"nofix"}},
		"query": {"q": {"openssl"}}, "one environment": {"env": {f.envA}}, "showIgnored": {"showIgnored": {"true"}},
	} {
		for _, who := range []string{"admin", "viewer"} {
			_, imgBody, img := f.findings(t, who, q)
			code, cveBody, cve := f.cves(t, who, q)
			if code != http.StatusOK {
				t.Fatalf("%s as %s: cve get = %d %s", label, who, code, cveBody)
			}
			if cve.Chips != img.Chips {
				t.Errorf("%s as %s: chips = %+v by cve, %+v by image, want the same", label, who, cve.Chips, img.Chips)
			}
			same := fmt.Sprint(img.AgentNeeded, img.ScanOff, img.NotScanned, img.FailedEnvironments, img.Coverage, img.UnscannedImages) ==
				fmt.Sprint(cve.AgentNeeded, cve.ScanOff, cve.NotScanned, cve.FailedEnvironments, cve.Coverage, cve.UnscannedImages)
			if !same {
				t.Errorf("%s as %s: notices differ between By image %s and By CVE %s", label, who, imgBody, cveBody)
			}
			if lines := img.lines(); lines != cve.Chips.All && q.Get("severity") == "" {
				t.Errorf("%s as %s: by image holds %d lines, chips count %d", label, who, lines, cve.Chips.All)
			}
		}
	}
	// The viewer of the first environment never meets the second environment, its image or its CVE.
	_, body, got := f.cves(t, "viewer", nil)
	for _, leak := range []string{f.envB, "Lab swarm", "secret-app", "CVE-2024-0900", "libsecret"} {
		if strings.Contains(body, leak) {
			t.Errorf("the viewer's By CVE answer names %q, which belongs to an environment it may not read: %s", leak, body)
		}
	}
	if len(got.Cves) != 3 || got.Cves[0].VulnID != "CVE-2024-0001" || got.Cves[0].Environments != 1 || got.Cves[0].Images != 2 {
		t.Errorf("viewer rows = %+v, want the first environment's CVEs, CVE-2024-0001 in two images of one environment", got.Cves)
	}
	// The administrator's CVE-2024-0001 spans both environments.
	if _, _, all := f.cves(t, "admin", nil); all.Cves[0].VulnID != "CVE-2024-0001" || all.Cves[0].Environments != 2 || all.Cves[0].Images != 3 {
		t.Errorf("admin rows = %+v, want CVE-2024-0001 in three images of two environments", all.Cves)
	}
	// An environment the caller may not read is ignored like one that does not exist.
	if _, body, none := f.cves(t, "viewer", url.Values{"env": {f.envB}}); len(none.Cves) != 0 || none.Total != 0 || strings.Contains(body, f.envB) {
		t.Errorf("viewer asking for the second environment = %s, want nothing", body)
	}
}

// addLines is an image of a table reader, named name, with the given lines instead of one finding of its own.
func (r *tableFindings) addLines(envID string, n int, name string, fs ...scanwire.Finding) {
	r.add(envID, n, name, 1.0)
	r.findings[int64(n)] = fs
}

func TestVulnFindingsByCVEOrderAndCap(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	table := newTableFindings()
	for i := 1; i <= 501; i++ {
		table.add(f.envA, i, fmt.Sprintf("registry.example/app-%03d:1", i), 5.0)
	}
	// A higher score comes first whatever its ID, and the ties after it break by ID.
	table.findings[300] = []scanwire.Finding{nvdFinding("CVE-2024-0300", "pkg", "", 9.0)}
	table.findings[2] = []scanwire.Finding{nvdFinding("CVE-2024-0002", "pkg", "", 7.0)}
	f.useFindings(t, table, f.envA)

	code, body, got := f.cves(t, "admin", nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	if len(got.Cves) != 500 || got.Total != 501 || !got.Truncated {
		t.Fatalf("%d rows, total %d, truncated %v, want 500 rows, total 501 and truncated", len(got.Cves), got.Total, got.Truncated)
	}
	if got.Cves[0].VulnID != "CVE-2024-0300" || got.Cves[1].VulnID != "CVE-2024-0002" || got.Cves[2].VulnID != "CVE-2024-0001" || got.Cves[3].VulnID != "CVE-2024-0003" {
		t.Errorf("first rows = %s %s %s %s, want 9.0, 7.0, then the 5.0 ties by ID", got.Cves[0].VulnID, got.Cves[1].VulnID, got.Cves[2].VulnID, got.Cves[3].VulnID)
	}
	for i := 1; i < len(got.Cves); i++ {
		a, b := got.Cves[i-1], got.Cves[i]
		if a.WorstScore < b.WorstScore || a.WorstScore == b.WorstScore && a.VulnID > b.VulnID {
			t.Fatalf("rows %d and %d = %s (%v) then %s (%v), want worst score descending, then ID", i-1, i, a.VulnID, a.WorstScore, b.VulnID, b.WorstScore)
		}
	}
	if last := got.Cves[len(got.Cves)-1].VulnID; last != "CVE-2024-0500" {
		t.Errorf("last row = %s, want CVE-2024-0500: the row dropped is the last in the order, CVE-2024-0501", last)
	}
	// The chips count every line, not the rows kept.
	if got.Chips.All != 501 {
		t.Errorf("chips.all = %d, want every line", got.Chips.All)
	}
	// Exactly 500 is not truncated.
	table2 := newTableFindings()
	for i := 1; i <= 500; i++ {
		table2.add(f.envA, i, fmt.Sprintf("registry.example/app-%03d:1", i), 5.0)
	}
	f.vulnscan.Findings = table2
	f.h = f.build(t)
	if _, _, at := f.cves(t, "admin", nil); len(at.Cves) != 500 || at.Total != 500 || at.Truncated {
		t.Errorf("500 CVEs: %d rows, total %d, truncated %v, want all of them and not truncated", len(at.Cves), at.Total, at.Truncated)
	}
}

func TestVulnFindingsByCVEAffectedCap(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	table := newTableFindings()
	// 53 images hold CVE-2024-7777: 1 to 30 in the first environment, 31 to 53 in the second, image 40 with the worst score.
	for i := 1; i <= 53; i++ {
		env, score := f.envA, 5.0
		if i > 30 {
			env = f.envB
		}
		if i == 40 {
			score = 9.0
		}
		table.addLines(env, i, fmt.Sprintf("registry.example/app-%03d:1", i), nvdFinding("CVE-2024-7777", "pkg", "", score))
	}
	f.useFindings(t, table, f.envA, f.envB)

	code, body, got := f.cves(t, "admin", nil)
	if code != http.StatusOK || len(got.Cves) != 1 {
		t.Fatalf("get = %d %s, want one row", code, body)
	}
	row := got.Cves[0]
	if len(row.Affected) != 50 || row.MoreAffected != 3 || row.Images != 53 || row.Environments != 2 || row.WorstScore != 9.0 {
		t.Fatalf("row has %d affected, moreAffected %d, images %d, environments %d, worst %v; want 50, 3, 53, 2 and 9.0: the counts cover every image", len(row.Affected), row.MoreAffected, row.Images, row.Environments, row.WorstScore)
	}
	name := func(i int) string { return row.Affected[i].Names[0] }
	if name(0) != "registry.example/app-040:1" || name(1) != "registry.example/app-001:1" || name(30) != "registry.example/app-030:1" || name(31) != "registry.example/app-031:1" {
		t.Errorf("order = %s, %s ... %s, %s, want the worst line first, then the first environment's images by name, then the second's", name(0), name(1), name(30), name(31))
	}
	if last := name(49); last != "registry.example/app-050:1" {
		t.Errorf("last affected = %s, want app-050: app-051 to app-053 are the three left out", last)
	}
	// Environment name breaks a score tie before image name: Home swarm before Lab swarm.
	if row.Affected[1].EnvName != "Home swarm" || row.Affected[31].EnvName != "Lab swarm" {
		t.Errorf("environments = %s then %s, want Home swarm then Lab swarm", row.Affected[1].EnvName, row.Affected[31].EnvName)
	}
}

func TestVulnFindingsByCVEUnscored(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	store, holders := f.realImages(t)
	nginx, redis := imageKey(1), imageKey(2)
	holders.set(f.envA, namedHolder(f.envA, nginx, "docker.io/library/nginx:1.27"))
	holders.set(f.envB, namedHolder(f.envB, redis, "docker.io/library/redis:7"))
	saveResult(t, store, nginx, vulnscan.ScopeShared, f.envA,
		nvdFinding("CVE-2024-0001", "openssl", "", 9.8), unscoredFinding("CVE-2024-0100", "odd"), unscoredFinding("CVE-2024-0200", "odder"))
	saveResult(t, store, redis, vulnscan.ScopeShared, f.envA, unscoredFinding("CVE-2024-0100", "odd"))
	f.scanningOn(t, f.envA, f.envB)

	check := func(label string, q url.Values) {
		t.Helper()
		code, body, got := f.cves(t, "admin", q)
		if code != http.StatusOK {
			t.Fatalf("%s: get = %d %s", label, code, body)
		}
		if len(got.Cves) != 1 || got.Cves[0].VulnID != "CVE-2024-0001" || got.Total != 1 || got.Chips.All != 1 || got.Chips.Critical != 1 {
			t.Errorf("%s: scored = %s, want the one scored CVE alone in the rows and the chips", label, body)
		}
		if got.Unscored.Total != 2 || len(got.Unscored.Cves) != 2 || got.Unscored.Truncated || len(got.Unscored.Images) != 0 {
			t.Fatalf("%s: unscored = %+v, want the two unscored CVEs and no image rows", label, got.Unscored)
		}
		u, v := got.Unscored.Cves[0], got.Unscored.Cves[1]
		if u.VulnID != "CVE-2024-0100" || u.Images != 2 || u.Environments != 2 || len(u.Affected) != 2 || u.WorstScore != 0 || u.Band != "" ||
			u.Affected[0].EnvName != "Home swarm" || len(u.Affected[0].Findings) != 1 || u.Affected[0].Findings[0].Effective.Kind != "unscored" {
			t.Errorf("%s: unscored row = %+v, want CVE-2024-0100 in two images of two environments, with no score", label, u)
		}
		if v.VulnID != "CVE-2024-0200" || v.Images != 1 || v.Environments != 1 {
			t.Errorf("%s: second unscored row = %+v, want CVE-2024-0200 in one image", label, v)
		}
	}
	check("no filter", nil)
	// The severity never filters an unscored finding.
	check("severity critical", url.Values{"severity": {"critical"}})
	// Every other filter does.
	if _, _, q := f.cves(t, "admin", url.Values{"q": {"redis"}}); q.Unscored.Total != 1 || q.Unscored.Cves[0].VulnID != "CVE-2024-0100" || q.Unscored.Cves[0].Images != 1 || q.Total != 0 {
		t.Errorf("q = redis: unscored %+v total %d, want CVE-2024-0100 in the redis image only and no scored row", q.Unscored, q.Total)
	}
}
