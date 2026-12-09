// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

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

func TestVulnFindingsByImage(t *testing.T) {
	t.Parallel()
	f := newScanImagesFix(t, nil)
	f.findingsSeeded(t)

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
