// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulnscan"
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
		{ID: "c2", Name: "web_app.2", Service: "web_app", NodeID: "n1"},
		{ID: "c1", Name: "web_app.1", Service: "web_app", NodeID: "n1"},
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
		len(n.Containers) != 2 || n.Containers[0].Name != "web_app.1" || n.Containers[1].ID != "c2" || n.Containers[0].NodeID != "n1" {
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
