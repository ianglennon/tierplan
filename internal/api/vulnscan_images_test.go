// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scan result read routes (Phase 32, D-22, D-01): GET /api/env/{envId}/vulns/images and its key route.

// fakeImages is a VulnImageReader that answers from a table.
type fakeImages struct {
	views map[string][]vulnscan.ImageState
}

func (f *fakeImages) View(_ context.Context, envID string) ([]vulnscan.ImageState, error) {
	return f.views[envID], nil
}

func (f *fakeImages) Detail(context.Context, string, vulnscan.Key) (vulnscan.ImageState, []scanwire.Finding, bool, error) {
	return vulnscan.ImageState{}, nil, false, nil
}

// vulnImagesBody is the answer of the list route.
type vulnImagesBody struct {
	Images []struct {
		Key       string   `json:"key"`
		Platform  string   `json:"platform"`
		Names     []string `json:"names"`
		State     string   `json:"state"`
		Code      string   `json:"code"`
		Reason    string   `json:"reason"`
		NextRetry string   `json:"nextRetry"`
		HasResult bool     `json:"hasResult"`
		Via       string   `json:"via"`
		DBSchema  int      `json:"dbSchema"`
		DBBuiltAt string   `json:"dbBuiltAt"`
		ScannedAt string   `json:"scannedAt"`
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
