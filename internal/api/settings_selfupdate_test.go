// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// A server with nothing to read its own install with still has the route, so that the document is complete, and says
// so.
func TestInstallWithoutTheService(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)

	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/install", cookie: cookie})

	refusedCheck(t, rec, "self_update_unavailable")
}

// stackOnASwarm is a self-update service on a fake manager that runs the recorded stack install, with its data on an
// NFS export, changed by change.
func stackOnASwarm(t *testing.T, change func(*dockertest.FakeConfig)) *selfupdate.Service {
	t.Helper()
	const nodeID = "gxi0n6rfp7cfif5ng6jt9efqa"
	b, err := os.ReadFile(filepath.Join("..", "selfupdate", "testdata", "swarm-stack.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc container.InspectResponse
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	cfg := dockertest.FakeConfig{
		Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: nodeID,
		Containers: []dockertest.FakeContainer{{
			ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &doc},
		}},
		ServiceRows: []dockertest.FakeService{{
			ID: doc.Config.Labels["com.docker.swarm.service.id"], Name: doc.Config.Labels["com.docker.swarm.service.name"],
			Replicas: 1, Desired: 1, Constraints: []string{"node.hostname == node-1"},
		}},
		NodeRows: []dockertest.FakeNode{{ID: nodeID, Hostname: "node-1", Role: "manager"}},
	}
	for _, m := range doc.Mounts {
		if m.Name != "" {
			cfg.Volumes = append(cfg.Volumes, dockertest.FakeVolume{Name: m.Name, Driver: "local",
				Options: map[string]string{"type": "nfs", "o": "addr=10.0.0.5", "device": ":/tierplan"}})
		}
	}
	change(&cfg)
	fake := dockertest.NewFake(t, cfg)
	return selfupdate.New(selfupdate.Options{
		SocketPath: fake.SocketPath(), SelfID: doc.ID, DataDir: "/data",
		Log: slog.New(slog.DiscardHandler), Timeout: time.Minute,
	})
}

// The swarm's check reaches the page with the node or the service it names, the install answer says that the data is not
// the node's own and where it is, and the document lists every check, reason of the swarm and reason of an install
// (D-12, D-13).
func TestReadinessBodyOfASwarm(t *testing.T) {
	t.Parallel()
	check := func(reason, node, service string) string {
		return `{"id":"swarm","state":"failed","reason":"` + reason + `","free":0,"needed":0,"dir":"","path":"",` +
			`"node":"` + node + `","service":"` + service + `","command":"","busy":[]}`
	}
	for _, tc := range []struct {
		name   string
		change func(*dockertest.FakeConfig)
		want   string
	}{
		{"a drained node", func(c *dockertest.FakeConfig) { c.NodeRows[0].Availability = "drain" },
			check("node_not_active", "node-1", "")},
		{"an update that runs", func(c *dockertest.FakeConfig) { c.ServiceRows[0].UpdateState = "updating" },
			check("update_running", "", "tp51-rec-stack_tierplan")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service := stackOnASwarm(t, tc.change)
			f := newAuthFixture(t, config.Config{})
			f.selfUpdate = service
			f.h = f.build(t)
			cookie, _ := f.signIn(t, "admin", false)
			get := func(path string, into any) {
				t.Helper()
				rec := f.call(t, authReq{method: http.MethodGet, path: path, cookie: cookie})
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
				}
				if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
					t.Fatal(err)
				}
			}

			var ready struct {
				Checks []map[string]any `json:"checks"`
			}
			get("/api/settings/update-readiness", &ready)
			var want map[string]any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if len(ready.Checks) != 6 || !reflect.DeepEqual(ready.Checks[1], want) {
				t.Errorf("checks = %v,\n want six with %v listed second", ready.Checks, want)
			}

			var install struct {
				Capability struct {
					Reasons []api.InstallReasonBody `json:"reasons"`
				} `json:"capability"`
			}
			get("/api/settings/install", &install)
			reasons := []api.InstallReasonBody{{Code: "data_not_local", Dir: "/data"}}
			if !reflect.DeepEqual(install.Capability.Reasons, reasons) {
				t.Errorf("reasons = %+v, want %+v", install.Capability.Reasons, reasons)
			}
		})
	}

	doc := func(of any, field string) string {
		f, ok := reflect.TypeOf(of).FieldByName(field)
		if !ok {
			t.Fatalf("%T has no field %s", of, field)
		}
		return f.Tag.Get("doc")
	}
	says := func(where, text string, words ...string) {
		t.Helper()
		for _, word := range words {
			if !strings.Contains(text, word) {
				t.Errorf("the doc of %s does not name %s: %s", where, word, text)
			}
		}
	}
	for _, id := range selfupdate.CheckIDs {
		says("a check's id", doc(api.ReadinessCheckBody{}, "ID"), string(id))
	}
	says("a check's reason", doc(api.ReadinessCheckBody{}, "Reason"),
		"swarm: "+string(selfupdate.CheckNoQuorum), string(selfupdate.CheckNodeNotReady),
		string(selfupdate.CheckNodeNotActive), string(selfupdate.CheckUpdateRunning))
	for _, code := range selfupdate.CapabilityCodes {
		says("an install's reason", doc(api.InstallReasonBody{}, "Code"), string(code))
	}
}
