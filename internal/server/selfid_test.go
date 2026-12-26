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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// selfIDStep names the one warning of the check of the own container ID.
const selfIDStep = "check the own container ID"

// selfRig is what a server that was built in a container says of the container its ID names.
type selfRig struct {
	selfKind string
	// stop is what a stop of that container without its name typed answers: done, or confirmation_required.
	stop    string
	install selfInstall
	log     string
}

// selfInstall is what these tests read of GET /api/settings/install.
type selfInstall struct{ Shape, Reason string }

// dataDirectory is a data directory to be, by its real path, which a mount table names it by.
func dataDirectory(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "data")
}

// mountsOfVolume is the mount table of a process whose data directory is the volume.
func mountsOfVolume(volume, dataDir string) string {
	return "710 700 8:1 /var/lib/docker/volumes/" + volume + "/_data " + dataDir + " rw,relatime - ext4 /dev/sda1 rw\n"
}

// startInContainer builds a server that knows self, over an engine whose container of installSelfID has theirVolume at
// the data directory, and reads what it makes of that container.
func startInContainer(t *testing.T, dataDir, theirVolume string, opts ...Option) selfRig {
	t.Helper()
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: theirVolume, Driver: "local"}},
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/answered"}, Image: installImage, State: "running",
			Inspect: dockertest.FakeInspect{Document: &container.InspectResponse{
				ID: installSelfID, Name: "/answered",
				Config:     &container.Config{Image: installImage, Env: []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary}},
				HostConfig: &container.HostConfig{},
				Mounts:     []container.MountPoint{{Type: mount.TypeVolume, Name: theirVolume, Destination: dataDir, RW: true}},
			}},
		}},
	})
	logs := &lockedBuffer{}
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dataDir, "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		append(noSchedules(), opts...)...)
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
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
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

	var got selfRig
	code, body := call(http.MethodGet, installPath, "")
	if err := json.Unmarshal(body, &got.install); code != http.StatusOK || err != nil {
		t.Fatalf("GET %s: %d %v %s", installPath, code, err, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	code, body = call(http.MethodPost, "/api/environments", `{"kind":"local"}`)
	if code/100 != 2 || json.Unmarshal(body, &created) != nil || created.ID == "" {
		t.Fatalf("POST /api/environments: %d %s", code, body)
	}
	env, err := srv.monitor.AwaitStatus(testsupport.Context(t), created.ID, func(st envs.Status) bool { return st.State == envs.StateOnline })
	if err != nil {
		t.Fatalf("the environment is %+v: %v", env, err)
	}
	var list struct {
		Items []struct {
			NodeID   string `json:"nodeId"`
			SelfKind string `json:"selfKind"`
		} `json:"items"`
	}
	code, body = call(http.MethodGet, "/api/env/"+created.ID+"/containers", "")
	if err := json.Unmarshal(body, &list); code != http.StatusOK || err != nil || len(list.Items) != 1 {
		t.Fatalf("containers: %d %v %s", code, err, body)
	}
	got.selfKind = list.Items[0].SelfKind
	code, body = call(http.MethodPost, "/api/env/"+created.ID+"/containers/actions",
		`{"action":"stop","targets":[{"nodeId":"`+list.Items[0].NodeID+`","id":"`+installSelfID+`"}]}`)
	// A refusal for the name answers the whole request with a problem, and an action answers with its results.
	var acted struct {
		Type    string `json:"type"`
		Results []struct {
			Result string `json:"result"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &acted); err != nil {
		t.Fatalf("stop: %d %v %s", code, err, body)
	}
	switch {
	case code == http.StatusOK && len(acted.Results) == 1:
		got.stop = acted.Results[0].Result
	case code == http.StatusUnprocessableEntity:
		got.stop = acted.Type
	default:
		t.Fatalf("stop: %d %s", code, body)
	}
	got.log = logs.String()
	if strings.Contains(got.log, installCanary) {
		t.Error("the log holds the value of a variable of the container")
	}
	return got
}

// Under --network container:X the engine knows the server's ID as X. The ID is then forgotten: X gets no badge and no
// guard, the install is one whose container is not known, and the log says so once.
func TestSelfIDCleared(t *testing.T) {
	dataDir := dataDirectory(t)
	got := startInContainer(t, dataDir, "caddy-data", WithSelfProcess(envs.SelfProcess{
		ContainerID: installSelfID, InContainer: true, MountInfo: mountsOfVolume("tierplan-data", dataDir),
	}))
	if got.selfKind != "" {
		t.Errorf("selfKind of the other container = %q, want none", got.selfKind)
	}
	if got.stop != "done" {
		t.Errorf("stop of the other container = %q, want done", got.stop)
	}
	if want := (selfInstall{Shape: "unmanaged", Reason: "container_unknown"}); got.install != want {
		t.Errorf("the install = %+v, want %+v", got.install, want)
	}
	if n := warnings(got.log, selfIDStep); n != 1 {
		t.Errorf("%d warnings of the check, want 1:\n%s", n, got.log)
	}
}

// An ID that is confirmed, or that cannot be checked, is kept: the container is badged and guarded as before.
func TestSelfIDKept(t *testing.T) {
	kept := func(t *testing.T, got selfRig) {
		t.Helper()
		if got.selfKind != "server" {
			t.Errorf("selfKind = %q, want server", got.selfKind)
		}
		if got.stop != "confirmation_required" {
			t.Errorf("stop without the name typed = %q, want confirmation_required", got.stop)
		}
		if want := (selfInstall{Shape: "docker_run"}); got.install != want {
			t.Errorf("the install = %+v, want %+v", got.install, want)
		}
		if n := warnings(got.log, selfIDStep); n != 0 {
			t.Errorf("%d warnings of the check, want none:\n%s", n, got.log)
		}
	}
	t.Run("confirmed", func(t *testing.T) {
		dataDir := dataDirectory(t)
		kept(t, startInContainer(t, dataDir, "tierplan-data", WithSelfProcess(envs.SelfProcess{
			ContainerID: installSelfID, InContainer: true, MountInfo: mountsOfVolume("tierplan-data", dataDir),
		})))
	})
	t.Run("not known without a mount table", func(t *testing.T) {
		kept(t, startInContainer(t, dataDirectory(t), "caddy-data", WithSelfContainerID(installSelfID)))
	})
	// The engine takes the connection and never answers. The start waits for the check no longer than the time limit,
	// which the context of the test is far beyond, and keeps what it knew.
	t.Run("not known from a silent engine", func(t *testing.T) {
		fake := dockertest.NewFake(t, dockertest.FakeConfig{ProbeHold: make(chan struct{})})
		dataDir := dataDirectory(t)
		self := envs.SelfProcess{ContainerID: installSelfID, InContainer: true, MountInfo: mountsOfVolume("tierplan-data", dataDir)}
		got := checkedSelfID(testsupport.Context(t), fake.SocketPath(), self, dataDir, 100*time.Millisecond, slog.New(slog.DiscardHandler))
		if got != self {
			t.Errorf("checkedSelfID = container %q, want %q kept", got.ContainerID, self.ContainerID)
		}
		if len(fake.RequestLines()) == 0 {
			t.Error("the engine was not asked")
		}
	})
}
