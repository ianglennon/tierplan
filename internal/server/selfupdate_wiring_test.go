// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

const (
	installPath  = "/api/settings/install"
	installImage = "ghcr.io/ianglennon/tierplan:0.3.0"
	// installCanary is the value of an environment variable of the server's container. It must not leave the server.
	installCanary = "canary-51-key"
)

// installSelfID is the ID of the container the server of these tests runs in.
var installSelfID = strings.Repeat("ab", 32)

// installServer is a built server whose Docker socket is a fake engine that knows one plain container: the server's own,
// as docker run starts it. An admin is signed in.
func installServer(t *testing.T, log *slog.Logger) (*Server, *httptest.Server, *http.Cookie) {
	t.Helper()
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/tierplan"}, Image: installImage, State: "running",
			Inspect: dockertest.FakeInspect{Env: []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary}},
		}},
	})
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, log, WithSelfContainerID(installSelfID))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)
	return srv, ts, cookie
}

// installGet asks GET path with the session cookie, when there is one, or the bearer token, when there is one.
func installGet(t *testing.T, ts *httptest.Server, path string, cookie *http.Cookie, token string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, b
}

// The one path of the install shape, end to end: a server in a plain container reads its own container through its own
// socket and says how it was started, and no value of a variable of that container is in the answer or the log.
func TestInstallEndToEnd(t *testing.T) {
	logs := &lockedBuffer{}
	_, ts, cookie := installServer(t, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	code, header, body := installGet(t, ts, installPath, cookie, "")
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s, want 200", installPath, code, body)
	}
	var got struct {
		Shape     string `json:"shape"`
		Container string `json:"container"`
		Image     string `json:"image"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("GET %s: %v in %s", installPath, err, body)
	}
	if got.Shape != "docker_run" || got.Container != "tierplan" || got.Image != installImage {
		t.Errorf("GET %s = shape %q, container %q, image %q, want docker_run, tierplan, %s",
			installPath, got.Shape, got.Container, got.Image, installImage)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if strings.Contains(string(body), installCanary) {
		t.Errorf("the answer holds the value of a variable of the container: %s", body)
	}
	if strings.Contains(logs.String(), installCanary) {
		t.Error("the log holds the value of a variable of the container")
	}
}

// The same answer says whether the install can be updated in one click, read for a compose project: here it can, and
// still no value of a variable of the container is in the answer or the log.
func TestInstallCapability(t *testing.T) {
	// The fake engine says where the data volume is mounted, so the test names the data directory itself.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "ops_tierplan-data"}},
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/ops-tierplan-1"}, Image: installImage, State: "running",
			Inspect: dockertest.FakeInspect{Document: &container.InspectResponse{
				ID: installSelfID, Name: "/ops-tierplan-1",
				Config: &container.Config{
					Image:  installImage,
					Env:    []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary},
					Labels: map[string]string{"com.docker.compose.project": "ops", "com.docker.compose.service": "tierplan"},
				},
				HostConfig: &container.HostConfig{},
				Mounts:     []container.MountPoint{{Type: mount.TypeVolume, Name: "ops_tierplan-data", Destination: dataDir, RW: true}},
			}},
		}},
	})
	logs := &lockedBuffer{}
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dataDir, "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		WithSelfContainerID(installSelfID))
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
		Shape      string `json:"shape"`
		Capability struct {
			Verdict string     `json:"verdict"`
			Reasons []struct{} `json:"reasons"`
			Partial bool       `json:"partial"`
		} `json:"capability"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("GET %s: %d %v %s", installPath, code, err, body)
	}
	if got.Shape != "compose" || got.Capability.Verdict != "yes" || got.Capability.Reasons == nil ||
		len(got.Capability.Reasons) != 0 || got.Capability.Partial {
		t.Errorf("GET %s = %s, want a compose install that can be updated, with an empty list of reasons", installPath, body)
	}
	if strings.Contains(string(body), installCanary) || strings.Contains(logs.String(), installCanary) {
		t.Error("the value of a variable of the container is in the answer or the log")
	}
}

// Only a signed-in person who may read settings is told how the server was installed: no other user, nobody without a
// session, and no API token, not even one of an instance admin (D-28).
func TestInstallRoutePermissions(t *testing.T) {
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	q := srv.Store().Q
	now := time.Now().UnixNano()

	if code, _, body := installGet(t, ts, installPath, admin, ""); code != http.StatusOK {
		t.Fatalf("an admin's session: %d %s, want 200", code, body)
	}
	if code, _, body := installGet(t, ts, installPath, nil, ""); code != http.StatusUnauthorized {
		t.Errorf("no session: %d %s, want 401", code, body)
	}

	// A user with no grant at all, so without settings.read.
	const password = "correct horse battery"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.InsertUser(ctx, sqlc.InsertUserParams{
		ID: "u2", Username: "nobody", PasswordHash: hash, CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Post(ts.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"nobody","password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	if code, _, body := installGet(t, ts, installPath, resp.Cookies()[0], ""); code != http.StatusForbidden {
		t.Errorf("a user without settings.read: %d %s, want 403", code, body)
	}

	// Tokens of the instance admin signInAdmin made. Each one works on a route that takes tokens, so the refusal is
	// the route's and not a token that works nowhere.
	for _, mode := range []string{"read", "write"} {
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.InsertAPIToken(ctx, sqlc.InsertAPITokenParams{
			ID: uuid.Must(uuid.NewV7()).String(), OwnerID: "u1", Name: mode, Hash: auth.HashToken(raw),
			Hint: auth.TokenHint(raw), Mode: mode, EnvScope: "all", CreatedAt: now, CreatedBy: "u1",
		}); err != nil {
			t.Fatal(err)
		}
		if code, _, body := installGet(t, ts, "/api/environments", nil, raw); code != http.StatusOK {
			t.Fatalf("a %s token on GET /api/environments: %d %s, want 200", mode, code, body)
		}
		code, _, body := installGet(t, ts, installPath, nil, raw)
		if code != http.StatusForbidden || !strings.Contains(string(body), "token_not_permitted") {
			t.Errorf("a %s token: %d %s, want 403 token_not_permitted", mode, code, body)
		}
	}
}
