// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// composeServer is a server in the container of a compose project whose file named image, with an instance admin who is
// signed in. Its data directory is dataDir, which a later server can be given again, as after a recreated container.
func composeServer(t *testing.T, dataDir, image string) (*Server, func(path string) []byte) {
	t.Helper()
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "ops_tierplan-data", Driver: "local"}},
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/ops-tierplan-1"}, Image: image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &container.InspectResponse{
				ID: installSelfID, Name: "/ops-tierplan-1",
				Config: &container.Config{Image: image, Labels: map[string]string{
					"com.docker.compose.project": "ops", "com.docker.compose.service": "tierplan",
					"com.docker.compose.container-number": "1",
				}},
				HostConfig: &container.HostConfig{},
				Mounts:     []container.MountPoint{{Type: mount.TypeVolume, Name: "ops_tierplan-data", Destination: dataDir, RW: true}},
			}},
		}},
	})
	cfg := testConfig(t, map[string]string{
		"TIERPLAN_DATA_DIR": dataDir, "DOCKER_HOST": "unix://" + fake.SocketPath(), "TIERPLAN_RELEASE_CHECK": "off",
	})
	srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler),
		append(noSchedules(), WithSelfContainerID(installSelfID))...)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)
	return srv, func(path string) []byte {
		t.Helper()
		code, _, body := installGet(t, ts, path, cookie, "")
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, body)
		}
		return body
	}
}

// fileItemsOf are the file_outdated items of a body of GET /api/warnings.
func fileItemsOf(t *testing.T, body []byte) []any {
	t.Helper()
	var got struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode the warnings: %v in %s", err, body)
	}
	items := []any{}
	for _, it := range got.Items {
		if it["id"] == "file_outdated" {
			items = append(items, it)
		}
	}
	return items
}

// The bell of a wired server reads the install by itself, agrees with what About read, keeps quiet during an update and
// has nothing left once the container was made again from the corrected file.
func TestFileOutdatedGoes(t *testing.T) {
	prev := buildinfo.Version
	buildinfo.Version = "v0.5.1"
	t.Cleanup(func() { buildinfo.Version = prev })

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	const (
		older     = "ghcr.io/ianglennon/tierplan:0.4"
		corrected = "ghcr.io/ianglennon/tierplan:0.5"
		warnings  = "/api/warnings"
	)
	listed := []any{map[string]any{
		"id": "file_outdated", "file": map[string]any{"kind": "compose", "state": "older", "named": "0.4"},
	}}
	want := func(t *testing.T, when string, body []byte, items []any) {
		t.Helper()
		if got := fileItemsOf(t, body); !reflect.DeepEqual(got, items) {
			t.Errorf("%s: the file items are %v, want %v", when, got, items)
		}
	}

	t.Run("the bell reads it, and About tells it at once", func(t *testing.T) {
		srv, get := composeServer(t, dataDir, older)
		want(t, "before the install is read", get(warnings), []any{})
		srv.fileFacts.Wait()
		want(t, "once it is read", get(warnings), listed)

		folder := exchange.Open(dataDir)
		if err := folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
			t.Fatal(err)
		}
		want(t, "during an update", get(warnings), []any{})
		if err := folder.Clear(); err != nil {
			t.Fatal(err)
		}
		want(t, "after it", get(warnings), listed)
	})

	t.Run("a read of About is enough", func(t *testing.T) {
		_, get := composeServer(t, filepath.Join(dir, "about"), older)
		get("/api/settings/install")
		want(t, "after About was read", get(warnings), listed)
	})

	t.Run("gone with the corrected file", func(t *testing.T) {
		srv, get := composeServer(t, filepath.Join(dir, "corrected"), corrected)
		want(t, "before the install is read", get(warnings), []any{})
		srv.fileFacts.Wait()
		want(t, "once it is read", get(warnings), []any{})
	})
}
