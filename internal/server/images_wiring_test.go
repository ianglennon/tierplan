// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The images routes are told what the server's own scan service is exporting (Phase 48, D-01). A set that is not
// wired keeps every image, and another set than the service's would let an image go while a scan reads it out, so
// both are asked of a built server: an image under export is in use, and one that is not is removed.
func TestImagesRouteIsToldWhatTheScanServiceExports(t *testing.T) {
	image := "sha256:" + strings.Repeat("a", 64)
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images: []dockertest.FakeImage{{ID: image, RepoTags: []string{"app:1"}, Created: 40, LastTagTime: time.Now().Add(-2 * time.Hour)}},
	})
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, csrf := signInAdmin(t, srv, ts)
	call := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(cookie)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	var created struct {
		ID string `json:"id"`
	}
	code, body := call(http.MethodPost, "/api/environments", `{"kind":"local"}`)
	if code/100 != 2 || json.Unmarshal(body, &created) != nil || created.ID == "" {
		t.Fatalf("POST /api/environments: %d %s", code, body)
	}
	envID := created.ID

	var list struct {
		Items []struct {
			ID     string `json:"id"`
			NodeID string `json:"nodeId"`
		} `json:"items"`
	}
	// testsupport: external, the server's monitor probes the engine on its own goroutine and signals nothing here
	testsupport.WaitFor(t, "the engine to be read", func() bool {
		code, body = call(http.MethodGet, "/api/env/"+envID+"/images", "")
		return code == http.StatusOK
	})
	if err := json.Unmarshal(body, &list); err != nil || len(list.Items) != 1 || list.Items[0].ID != image {
		t.Fatalf("images = %s (%v), want the one image", body, err)
	}
	nodeID := list.Items[0].NodeID

	deleteUnused := func() (result, resultCode string, users []string) {
		t.Helper()
		code, body := call(http.MethodPost, "/api/env/"+envID+"/images/remove",
			`{"scope":"unused","targets":[{"nodeId":"`+nodeID+`","imageId":"`+image+`"}]}`)
		var got struct {
			Results []struct {
				Result string `json:"result"`
				Code   string `json:"code"`
				Users  []struct {
					Kind string `json:"kind"`
				} `json:"users"`
			} `json:"results"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Results) != 1 {
			t.Fatalf("remove: %d %s", code, body)
		}
		for _, u := range got.Results[0].Users {
			users = append(users, u.Kind)
		}
		return got.Results[0].Result, got.Results[0].Code, users
	}

	exports := srv.scans.service.InFlight()
	exports.Add(envID, nodeID, image)
	if result, code, users := deleteUnused(); result != "skipped" || code != "image_in_use" || len(users) != 1 || users[0] != "scan" {
		t.Fatalf("while the scan service exports the image: %s %s by %v, want skipped image_in_use by a scan", result, code, users)
	}
	exports.Remove(envID, nodeID, image)
	if result, code, _ := deleteUnused(); result != "done" {
		t.Fatalf("once nothing exports it: %s %s, want done", result, code)
	}
}
