// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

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

	got, err := cli.SelfInspect(testsupport.Context(t), id)
	if err != nil {
		t.Fatal(err)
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

	if _, err := cli.SelfInspect(testsupport.Context(t), strings.Repeat("cd", 32)); !dockerx.IsNotFound(err) {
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
