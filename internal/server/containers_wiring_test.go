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

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The containers routes read the server's own operation lock (Phase 48, D-19). A lock that is not wired, or another one
// than the updates take, would let a bulk remove delete the container a running update keeps as its way back, so it is
// asked of a built server: that container stays while an image update holds the lock, and goes once it is free.
func TestContainersRouteReadsTheLockImageUpdatesTake(t *testing.T) {
	const old = "web-tierplan-old-0123456789ab"
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{ID: "c-old", Names: []string{"/" + old}, Image: "app:1", State: "exited"}},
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
			NodeID string `json:"nodeId"`
		} `json:"items"`
	}
	// testsupport: external, the server's monitor probes the engine on its own goroutine and signals nothing here
	testsupport.WaitFor(t, "the engine to be read", func() bool {
		code, body = call(http.MethodGet, "/api/env/"+envID+"/containers", "")
		return code == http.StatusOK
	})
	if err := json.Unmarshal(body, &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("containers = %s (%v), want the one container", body, err)
	}

	bulkRemove := func() (result, resultCode string) {
		t.Helper()
		code, body := call(http.MethodPost, "/api/env/"+envID+"/containers/remove",
			`{"bulkId":"0190a0a0-1b2c-7d3e-8f40-5a6b7c8d9e0f","force":false,"removeVolumes":false,"targets":[{"nodeId":"`+list.Items[0].NodeID+`","id":"c-old"}]}`)
		var got struct {
			Results []struct {
				Result string `json:"result"`
				Code   string `json:"code"`
			} `json:"results"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Results) != 1 {
			t.Fatalf("remove: %d %s", code, body)
		}
		return got.Results[0].Result, got.Results[0].Code
	}

	release, holder, ok := srv.opLocks.TryAcquire(envID, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})
	if !ok {
		t.Fatalf("the lock is held by %+v", holder)
	}
	if result, code := bulkRemove(); result != "skipped" || code != "update_in_progress" {
		t.Fatalf("while an image update holds the lock: %s %s, want skipped update_in_progress", result, code)
	}
	release()
	if result, code := bulkRemove(); result != "done" {
		t.Fatalf("once the lock is free: %s %s, want done", result, code)
	}
}
