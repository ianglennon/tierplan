// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
)

// fakeSnaps answers Snapshot with a fixed aggregate per environment.
type fakeSnaps struct {
	aggs map[string]envs.Aggregate
	err  error
}

func (f *fakeSnaps) Snapshot(_ context.Context, envID string) (envs.Aggregate, envs.Health, error) {
	return f.aggs[envID], envs.Health{}, f.err
}

// fakeInputs answers Input with a fixed rollup input per environment.
type fakeInputs struct{ ins map[string]envs.RollupInput }

func (f *fakeInputs) Input(_ context.Context, envID string, _ time.Time) (envs.RollupInput, error) {
	in, ok := f.ins[envID]
	if !ok {
		return envs.RollupInput{}, envs.ErrNotFound
	}
	return in, nil
}

// fakeIdentity answers Identity from a table keyed by image ID.
type fakeIdentity struct {
	ids map[string]dockerx.ImageIdentity
}

func (f *fakeIdentity) Identity(_ context.Context, _, _, imageID string) (dockerx.ImageIdentity, error) {
	id, ok := f.ids[imageID]
	if !ok {
		return dockerx.ImageIdentity{}, context.DeadlineExceeded
	}
	return id, nil
}

func amd64(imageID string, layers ...string) dockerx.ImageIdentity {
	return dockerx.ImageIdentity{ID: imageID, OS: "linux", Architecture: "amd64", Platform: "linux/amd64", Layers: layers}
}

// swarmAgg is the aggregate of a swarm environment of the given nodes, each with the images
// and containers given.
func imageRow(nodeID, id string, tags ...string) envs.ImageRow {
	return envs.ImageRow{ImageRow: dockerx.ImageRow{ID: id, RepoTags: tags, RepoDigests: []string{}}, Node: nodeID, NodeID: nodeID}
}

func containerRow(nodeID, imageID, state string, labels map[string]string) envs.ContainerRow {
	return envs.ContainerRow{ContainerRow: dockerx.ContainerRow{ID: "c-" + imageID + nodeID, State: state, ImageID: imageID, Labels: labels}, Node: nodeID, NodeID: nodeID}
}

func TestHoldersOneImageOnOneSwarmNode(t *testing.T) {
	agg := envs.Aggregate{
		Nodes:      []envs.NodeRef{{ID: "A", Name: "a", Role: "worker"}},
		Images:     []envs.ImageRow{imageRow("A", "sha256:i1", "nginx:1")},
		Containers: []envs.ContainerRow{containerRow("A", "sha256:i1", "running", nil)},
	}
	src := &HolderSource{
		Snaps: &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": agg}},
		Inputs: &fakeInputs{ins: map[string]envs.RollupInput{"e1": {
			EnvID: "e1", Kind: envs.KindAgent, EnvType: "swarm",
			Agents: []envs.AgentView{{ID: "A", Role: "worker", Connected: true}},
		}}},
		Identity: &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1", "sha256:l1")}},
	}
	got, err := src.Holders(t.Context(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d holders, want 1: %+v", len(got), got)
	}
	h := got[0]
	if h.EnvID != "e1" || h.AgentID != "A" || h.NodeID != "A" || h.Role != "worker" || h.InspectID != "sha256:i1" ||
		h.Platform != "linux/amd64" || !h.Used || !h.Connected || h.Revoked || h.Local {
		t.Errorf("holder = %+v", h)
	}
	if want := HintOf("linux/amd64", []string{"sha256:l1"}); h.Hint != want {
		t.Errorf("Hint = %q, want %q", h.Hint, want)
	}
}

func TestHoldersEmptyEnvironment(t *testing.T) {
	src := &HolderSource{
		Snaps:    &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": {}}},
		Inputs:   &fakeInputs{},
		Identity: &fakeIdentity{},
	}
	got, err := src.Holders(t.Context(), "e1")
	if err != nil || len(got) != 0 {
		t.Fatalf("Holders = %v, %v; want none and no error", got, err)
	}
}

func TestHoldersUsedStacksAndNames(t *testing.T) {
	agg := envs.Aggregate{
		Nodes: []envs.NodeRef{{ID: "A", Role: "manager"}, {ID: "B", Role: "worker"}},
		Images: []envs.ImageRow{
			{ImageRow: dockerx.ImageRow{ID: "sha256:i1", RepoTags: []string{"web:1", "<none>:<none>"}, RepoDigests: []string{"web@sha256:ff"}}, Node: "A", NodeID: "A"},
			imageRow("B", "sha256:i1"),
			imageRow("A", "sha256:i2"),
		},
		Containers: []envs.ContainerRow{
			containerRow("A", "sha256:i1", "running", map[string]string{"com.docker.stack.namespace": "shop"}),
			containerRow("A", "sha256:i1", "exited", map[string]string{"com.docker.compose.project": "blog"}),
			containerRow("A", "sha256:i1", "dead", map[string]string{"com.docker.stack.namespace": "ghost"}),
			containerRow("A", "sha256:i2", "dead", nil),
		},
	}
	src := &HolderSource{
		Snaps: &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": agg}},
		Inputs: &fakeInputs{ins: map[string]envs.RollupInput{"e1": {
			EnvID: "e1", Kind: envs.KindAgent,
			Agents: []envs.AgentView{{ID: "A", Connected: true}, {ID: "B", Connected: true}},
		}}},
		Identity: &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1"), "sha256:i2": amd64("sha256:i2")}},
	}
	got, err := src.Holders(t.Context(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d holders: %+v", len(got), got)
	}
	// Ordered by node and then image ID: A i1, A i2, B i1.
	a1, a2, b1 := got[0], got[1], got[2]
	if a1.NodeID != "A" || a1.InspectID != "sha256:i1" || a2.InspectID != "sha256:i2" || b1.NodeID != "B" {
		t.Fatalf("order = %+v", got)
	}
	if a1.Role != "manager" || b1.Role != "worker" {
		t.Errorf("roles = %q, %q", a1.Role, b1.Role)
	}
	if !a1.Used || a2.Used || b1.Used {
		t.Errorf("Used = %v, %v, %v; want true, false (only a dead container), false", a1.Used, a2.Used, b1.Used)
	}
	if len(a1.Stacks) != 2 || a1.Stacks[0] != "blog" || a1.Stacks[1] != "shop" {
		t.Errorf("Stacks = %v, want [blog shop] and not the dead container's", a1.Stacks)
	}
	if len(a1.Names) != 2 || a1.Names[0] != "web:1" || a1.Names[1] != "web@sha256:ff" {
		t.Errorf("Names = %v, want the tag and the digest and no placeholder", a1.Names)
	}
}
