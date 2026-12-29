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
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// A reader of the settings is told what the compose file named, also with the release check off (D-32): the fact needs
// the server's own container and version only.
func TestFileImageRoute(t *testing.T) {
	prev := buildinfo.Version
	buildinfo.Version = "v0.5.1"
	t.Cleanup(func() { buildinfo.Version = prev })

	// The fake engine says where the data volume is mounted, so the test names the data directory itself.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	const image = "ghcr.io/ianglennon/tierplan:0.4"
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "ops_tierplan-data", Driver: "local"}},
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/ops-tierplan-1"}, Image: image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &container.InspectResponse{
				ID: installSelfID, Name: "/ops-tierplan-1",
				Config: &container.Config{
					Image: image,
					Env:   []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary},
					Labels: map[string]string{
						"com.docker.compose.project": "ops", "com.docker.compose.service": "tierplan",
						"com.docker.compose.container-number": "1",
					},
				},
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

	code, _, body := installGet(t, ts, installPath, cookie, "")
	var got struct {
		NoCommand string `json:"noCommand"`
		FileImage *struct {
			Kind         string `json:"kind"`
			State        string `json:"state"`
			Image        string `json:"image"`
			Running      string `json:"running"`
			ProposedLine string `json:"proposedLine"`
		} `json:"fileImage"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("GET %s: %d %v %s", installPath, code, err, body)
	}
	if got.NoCommand != "check_off" {
		t.Errorf("noCommand = %q, want check_off: the release check is not off", got.NoCommand)
	}
	f := got.FileImage
	if f == nil {
		t.Fatalf("there is no fileImage in %s", body)
	}
	if f.Kind != "compose" || f.State != "older" || f.Image != image || f.Running != "v0.5.1" ||
		f.ProposedLine != "image: ghcr.io/ianglennon/tierplan:0.5" {
		t.Errorf("fileImage = %+v, want an older compose file with the line of 0.5", *f)
	}
	if strings.Contains(string(body), installCanary) {
		t.Errorf("the answer holds the value of a variable of the container: %s", body)
	}
}
