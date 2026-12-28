// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func TestSelfInspect(t *testing.T) {
	id := strings.Repeat("ab", 32)
	doc := container.InspectResponse{
		Config: &container.Config{Labels: map[string]string{"com.docker.compose.project": "shop"}},
		HostConfig: &container.HostConfig{
			Binds:         []string{"tierplan-data:/data"},
			RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
		},
		Mounts: []container.MountPoint{{Type: "volume", Name: "tierplan-data", Destination: "/data", RW: true}},
	}
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Containers: []dockertest.FakeContainer{{
		ID: id, Names: []string{"/tierplan"}, State: "running", Inspect: dockertest.FakeInspect{Document: &doc},
	}}})
	cli := newClient(t, fake)

	got, raw, err := cli.SelfInspect(testsupport.Context(t), id)
	if err != nil {
		t.Fatal(err)
	}
	// The engine's own text is given too, which holds the fields that this build's types do not know.
	var asSent struct{ HostConfig map[string]any }
	if err := json.Unmarshal(raw, &asSent); err != nil {
		t.Errorf("the raw answer: %v", err)
	}
	if binds := fmt.Sprint(asSent.HostConfig["Binds"]); binds != "[tierplan-data:/data]" {
		t.Errorf("the raw answer's binds = %s", binds)
	}
	if got.HostConfig == nil || !reflect.DeepEqual(got.HostConfig.Binds, doc.HostConfig.Binds) ||
		got.HostConfig.RestartPolicy.Name != doc.HostConfig.RestartPolicy.Name {
		t.Errorf("host config = %+v, want the document's", got.HostConfig)
	}
	if !reflect.DeepEqual(got.Mounts, doc.Mounts) {
		t.Errorf("mounts = %+v, want %+v", got.Mounts, doc.Mounts)
	}
	if got.Config == nil || got.Config.Labels["com.docker.compose.project"] != "shop" {
		t.Errorf("config = %+v, want the document's labels", got.Config)
	}

	if _, _, err := cli.SelfInspect(testsupport.Context(t), strings.Repeat("cd", 32)); !dockerx.IsNotFound(err) {
		t.Errorf("an unknown container: %v, want a not-found error", err)
	}
}

// The node of a swarm shape is read from /info and from nothing else: the client's own ping apart, no other request
// is made, /version among them.
func TestSelfHost(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  dockertest.FakeConfig
		want dockerx.SelfHost
	}{
		{
			"manager",
			dockertest.FakeConfig{Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: "n1"},
			dockerx.SelfHost{Name: "node-1", NodeID: "n1", SwarmState: "active", Control: true},
		},
		{
			"a manager whose swarm has no leader",
			dockertest.FakeConfig{Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: "n1",
				SwarmError: "The swarm does not have a leader."},
			dockerx.SelfHost{Name: "node-1", NodeID: "n1", SwarmState: "active", Control: true,
				SwarmError: "The swarm does not have a leader."},
		},
		{
			"worker",
			dockertest.FakeConfig{Hostname: "node-2", SwarmState: "active", SwarmNodeID: "n2"},
			dockerx.SelfHost{Name: "node-2", NodeID: "n2", SwarmState: "active"},
		},
		{
			"locked",
			dockertest.FakeConfig{Hostname: "node-3", SwarmState: "locked", SwarmNodeID: "n3"},
			dockerx.SelfHost{Name: "node-3", NodeID: "n3", SwarmState: "locked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := dockertest.NewFake(t, tc.cfg)
			got, err := newClient(t, fake).SelfHost(testsupport.Context(t))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("SelfHost = %+v, want %+v", got, tc.want)
			}
			asked := slices.DeleteFunc(fake.Requests(), func(p string) bool { return strings.HasSuffix(p, "/_ping") })
			if len(asked) != 1 || !strings.HasSuffix(asked[0], "/info") {
				t.Errorf("requests besides the ping = %v, want /info alone", asked)
			}
		})
	}

	fake := dockertest.NewFake(t, dockertest.FakeConfig{FailInfo: true})
	if got, err := newClient(t, fake).SelfHost(testsupport.Context(t)); err == nil {
		t.Errorf("SelfHost of a failing /info = %+v, want an error", got)
	}
}

// An image is read by its ID and by a reference with its digest, with what it gives every container made from it.
func TestSelfImage(t *testing.T) {
	var (
		imageID = "sha256:" + strings.Repeat("ab", 32)
		digest  = "ghcr.io/ianglennon/tierplan@sha256:" + strings.Repeat("cd", 32)
	)
	cfg := dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{
			ID: imageID, RepoTags: []string{"ghcr.io/ianglennon/tierplan:0.4"}, RepoDigests: []string{digest},
			Env: []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}, Entrypoint: []string{"/usr/local/bin/tierplan"},
			Cmd: []string{"serve"}, User: "0", WorkingDir: "/", StopSignal: "SIGINT",
			Labels:       map[string]string{"org.opencontainers.image.title": "TierPlan"},
			ExposedPorts: []string{"9000/udp", "7480/tcp"}, Volumes: []string{"/data", "/cache"},
			Healthcheck: &container.HealthConfig{
				Test: []string{"CMD", "/usr/local/bin/tierplan", "healthcheck"}, Interval: 30 * time.Second,
				// wall-clock: a health check setting of an image, data that nothing waits for
				Timeout: 5 * time.Second, StartPeriod: 20 * time.Second, StartInterval: time.Second, Retries: 3,
			},
		},
		{ID: "sha256:" + strings.Repeat("ef", 32)},
	}}
	want := dockerx.SelfImage{
		ID: imageID, RepoDigests: []string{digest},
		Config: dockerx.ImageConfig{
			Env: []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}, Entrypoint: []string{"/usr/local/bin/tierplan"},
			Cmd: []string{"serve"}, User: "0", WorkingDir: "/", StopSignal: "SIGINT",
			Labels:       map[string]string{"org.opencontainers.image.title": "TierPlan"},
			ExposedPorts: []string{"7480/tcp", "9000/udp"}, Volumes: []string{"/cache", "/data"},
			Healthcheck: &dockerx.HealthCheck{
				Test: []string{"CMD", "/usr/local/bin/tierplan", "healthcheck"}, Interval: 30 * time.Second,
				// wall-clock: a health check setting of an image, data that nothing waits for
				Timeout: 5 * time.Second, StartPeriod: 20 * time.Second, StartInterval: time.Second, Retries: 3,
			},
		},
	}
	cli := newClient(t, dockertest.NewFake(t, cfg))
	for _, ref := range []string{imageID, digest, "ghcr.io/ianglennon/tierplan:0.4.0@sha256:" + strings.Repeat("cd", 32)} {
		got, err := cli.SelfImage(testsupport.Context(t), ref)
		if err != nil {
			t.Errorf("SelfImage(%s): %v", ref, err)
		} else if !reflect.DeepEqual(got, want) {
			t.Errorf("SelfImage(%s) = %+v (health check %+v), want %+v", ref, got, got.Config.Healthcheck, want)
		}
	}
	// An image that says nothing of itself is read as that.
	bare, err := cli.SelfImage(testsupport.Context(t), "sha256:"+strings.Repeat("ef", 32))
	if err != nil || bare.RepoDigests == nil || len(bare.RepoDigests) != 0 || bare.Config.Healthcheck != nil ||
		len(bare.Config.Env)+len(bare.Config.Volumes)+len(bare.Config.ExposedPorts)+len(bare.Config.Labels) != 0 {
		t.Errorf("an image without a configuration = %+v, %v", bare, err)
	}

	if _, err := cli.SelfImage(testsupport.Context(t), "ghcr.io/ianglennon/tierplan@sha256:"+strings.Repeat("01", 32)); !dockerx.IsNotFound(err) {
		t.Errorf("an image the engine does not have: %v, want a not-found error", err)
	}
	for name, broken := range map[string]dockertest.FakeConfig{
		"a refusal": {Images: cfg.Images, DenyRead: func(p string) bool { return strings.HasPrefix(p, "/images/") }},
		"a failure": {Images: cfg.Images, FailRead: func(p string) string { return "the disk is gone" }},
	} {
		got, err := newClient(t, dockertest.NewFake(t, broken)).SelfImage(testsupport.Context(t), imageID)
		if err == nil || dockerx.IsNotFound(err) {
			t.Errorf("%s: %+v, %v, want an error that is no not-found", name, got, err)
		}
	}
}
