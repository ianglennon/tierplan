// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
)

// fakeSnaps answers Snapshot with a fixed aggregate per environment.
type fakeSnaps struct {
	aggs map[string]envs.Aggregate
	// health is the health Snapshot returns per environment; the zero value when unset.
	health map[string]envs.Health
	err    error
}

func (f *fakeSnaps) Snapshot(_ context.Context, envID string) (envs.Aggregate, envs.Health, error) {
	return f.aggs[envID], f.health[envID], f.err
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

// fakeIdentity answers Identity from a table keyed by image ID, and counts the reads of
// each (environment, node, image) and whether each carried a bound of at most ten seconds.
type fakeIdentity struct {
	ids map[string]dockerx.ImageIdentity

	mu       sync.Mutex
	calls    map[string]int
	unbound  int
	tooLarge int
}

func (f *fakeIdentity) Identity(ctx context.Context, envID, nodeID, imageID string) (dockerx.ImageIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[envID+"/"+nodeID+"/"+imageID]++
	dl, ok := ctx.Deadline()
	switch {
	case !ok:
		f.unbound++
	case time.Until(dl) > 10*time.Second:
		f.tooLarge++
	}
	id, ok := f.ids[imageID]
	if !ok {
		return dockerx.ImageIdentity{}, errors.New("no such image")
	}
	return id, nil
}

func (f *fakeIdentity) reads(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[key]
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

// oneNodeSource is a HolderSource over a single environment e1 whose agents are given.
func oneNodeSource(agg envs.Aggregate, kind string, agents []envs.AgentView, ids *fakeIdentity) *HolderSource {
	return &HolderSource{
		Snaps:    &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": agg}},
		Inputs:   &fakeInputs{ins: map[string]envs.RollupInput{"e1": {EnvID: "e1", Kind: kind, Agents: agents}}},
		Identity: ids,
	}
}

func TestHoldersIdentityCache(t *testing.T) {
	agg := envs.Aggregate{
		Images: []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2"), imageRow("B", "sha256:i1"), imageRow("A", "sha256:gone")},
	}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{
		"sha256:i1": amd64("sha256:i1", "sha256:l1"), "sha256:i2": amd64("sha256:i2", "sha256:l2"),
	}}
	src := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{ID: "A", Connected: true}, {ID: "B", Connected: true}}, ids)

	var first []Holder
	for call := range 2 {
		got, err := src.Holders(t.Context(), "e1")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 4 {
			t.Fatalf("call %d: %d holders, want all 4 including the one whose identity failed: %+v", call, len(got), got)
		}
		if call == 0 {
			first = got
		}
		for _, h := range got {
			if h.InspectID == "sha256:gone" {
				if h.Platform != "" || h.Hint != "" {
					t.Errorf("call %d: the holder whose read failed has platform %q and hint %q, want none", call, h.Platform, h.Hint)
				}
				continue
			}
			if h.Platform != "linux/amd64" || h.Hint == "" {
				t.Errorf("call %d: holder %s/%s = %+v, want its platform and hint", call, h.NodeID, h.InspectID, h)
			}
		}
	}
	for _, key := range []string{"e1/A/sha256:i1", "e1/A/sha256:i2", "e1/B/sha256:i1"} {
		if n := ids.reads(key); n != 1 {
			t.Errorf("%s was read %d times over two calls, want once", key, n)
		}
	}
	if n := ids.reads("e1/A/sha256:gone"); n != 2 {
		t.Errorf("the failed read was made %d times, want 2: a failure is not cached", n)
	}
	if ids.unbound != 0 || ids.tooLarge != 0 {
		t.Errorf("%d reads had no deadline and %d had more than ten seconds", ids.unbound, ids.tooLarge)
	}
	if first[0].Hint == first[1].Hint {
		t.Error("two different images have the same hint")
	}
}

func TestHoldersIdentityCacheDropsWhatIsNotSeen(t *testing.T) {
	snaps := &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": {Images: []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2")}}}}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1"), "sha256:i2": amd64("sha256:i2")}}
	src := &HolderSource{
		Snaps:    snaps,
		Inputs:   &fakeInputs{ins: map[string]envs.RollupInput{"e1": {EnvID: "e1", Kind: envs.KindAgent, Agents: []envs.AgentView{{ID: "A", Connected: true}}}}},
		Identity: ids,
	}
	read := func() {
		t.Helper()
		if _, err := src.Holders(t.Context(), "e1"); err != nil {
			t.Fatal(err)
		}
	}
	read()
	snaps.aggs["e1"] = envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}
	read() // i2 is not seen: its entry is dropped
	snaps.aggs["e1"] = envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2")}}
	read()
	if n := ids.reads("e1/A/sha256:i1"); n != 1 {
		t.Errorf("i1 was read %d times, want once", n)
	}
	if n := ids.reads("e1/A/sha256:i2"); n != 2 {
		t.Errorf("i2 was read %d times, want twice: its entry was dropped when it was not listed", n)
	}
}

func TestHoldersIdentityCacheIsBounded(t *testing.T) {
	agg := envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2"), imageRow("A", "sha256:i3")}}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{
		"sha256:i1": amd64("sha256:i1"), "sha256:i2": amd64("sha256:i2"), "sha256:i3": amd64("sha256:i3"),
	}}
	src := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{ID: "A", Connected: true}}, ids)
	src.cacheMax = 2
	for range 2 {
		got, err := src.Holders(t.Context(), "e1")
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range got {
			if h.Platform == "" {
				t.Errorf("holder %s has no platform: an uncached read must still be answered", h.InspectID)
			}
		}
	}
	total := 0
	for _, key := range []string{"e1/A/sha256:i1", "e1/A/sha256:i2", "e1/A/sha256:i3"} {
		total += ids.reads(key)
	}
	if total != 4 { // two cached once, the third read on both calls
		t.Errorf("%d reads over two calls, want 4: a cache of 2 keeps two identities", total)
	}
	if src.size != 2 {
		t.Errorf("cache size = %d, want 2", src.size)
	}
}

func TestHoldersStoreKind(t *testing.T) {
	for _, kind := range []string{dockerx.StoreKindContainerd, dockerx.StoreKindClassic} {
		t.Run(kind, func(t *testing.T) {
			agg := envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}
			ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1")}}
			src := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{
				ID: "A", Connected: true, Target: envs.Status{Probe: dockerx.ProbeResult{StoreKind: kind}},
			}}, ids)
			got, err := src.Holders(t.Context(), "e1")
			if err != nil || len(got) != 1 {
				t.Fatalf("Holders = %v, %v", got, err)
			}
			if got[0].StoreKind != kind {
				t.Errorf("StoreKind = %q, want %q", got[0].StoreKind, kind)
			}
		})
	}
}

// TestHoldersEngineAPI is the wiring behind the D-05 platform check: a connected agent's holder carries the engine
// API its probe reported, and one with no probe carries none (review CR-02).
func TestHoldersEngineAPI(t *testing.T) {
	for _, c := range []struct {
		name  string
		agent envs.AgentView
		want  string
	}{
		{"a connected agent", envs.AgentView{ID: "A", Connected: true, Target: envs.Status{Probe: dockerx.ProbeResult{APIVersion: "1.52"}}}, "1.52"},
		{"a connected agent with no probe yet", envs.AgentView{ID: "A", Connected: true}, ""},
		{"a disconnected agent", envs.AgentView{ID: "A", Target: envs.Status{Probe: dockerx.ProbeResult{APIVersion: "1.52"}}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			agg := envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}
			ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1")}}
			got, err := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{c.agent}, ids).Holders(t.Context(), "e1")
			if err != nil || len(got) != 1 {
				t.Fatalf("Holders = %v, %v", got, err)
			}
			if got[0].EngineAPI != c.want {
				t.Errorf("EngineAPI = %q, want %q", got[0].EngineAPI, c.want)
			}
		})
	}
}

func TestHoldersStoreKindUnknown(t *testing.T) {
	probed := envs.Status{Probe: dockerx.ProbeResult{StoreKind: dockerx.StoreKindContainerd}}
	for _, c := range []struct {
		name   string
		kind   string
		nodeID string
		agents []envs.AgentView
	}{
		{"a disconnected agent", envs.KindAgent, "A", []envs.AgentView{{ID: "A", Connected: false}}},
		{"a disconnected agent with a stale target", envs.KindAgent, "A", []envs.AgentView{{ID: "A", Connected: false, Target: probed}}},
		{"a probe with no store kind", envs.KindAgent, "A", []envs.AgentView{{ID: "A", Connected: true, Target: envs.Status{Probe: dockerx.ProbeResult{Reachable: true, Supported: true}}}}},
		{"a connected agent with no probe yet", envs.KindAgent, "A", []envs.AgentView{{ID: "A", Connected: true}}},
		{"the local socket", envs.KindLocal, "e1", nil},
		{"the host folded into a swarm", envs.KindAgent, "socket:e1", []envs.AgentView{{ID: "socket:e1", Socket: true, Connected: true, Target: probed}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			agg := envs.Aggregate{Images: []envs.ImageRow{imageRow(c.nodeID, "sha256:i1")}}
			ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1", "sha256:l1")}}
			got, err := oneNodeSource(agg, c.kind, c.agents, ids).Holders(t.Context(), "e1")
			if err != nil || len(got) != 1 {
				t.Fatalf("Holders = %v, %v; want the holder to be listed", got, err)
			}
			h := got[0]
			if h.StoreKind != StoreKindUnknown {
				t.Errorf("StoreKind = %q, want unknown (empty), never classic", h.StoreKind)
			}
			if h.InspectID != "sha256:i1" || h.Platform != "linux/amd64" || h.Hint == "" {
				t.Errorf("holder = %+v, want its inspect ID, platform and hint", h)
			}
		})
	}
}

func TestHoldersLocalAndRevoked(t *testing.T) {
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1")}}
	local, err := oneNodeSource(envs.Aggregate{Images: []envs.ImageRow{imageRow("e1", "sha256:i1")}}, envs.KindLocal, nil, ids).Holders(t.Context(), "e1")
	if err != nil || len(local) != 1 || !local[0].Local || local[0].AgentID != "" {
		t.Errorf("local environment: %+v, %v; want one Local holder with no agent", local, err)
	}
	folded, err := oneNodeSource(envs.Aggregate{Images: []envs.ImageRow{imageRow("socket:e1", "sha256:i1")}}, envs.KindAgent,
		[]envs.AgentView{{ID: "socket:e1", Socket: true, Connected: true}}, ids).Holders(t.Context(), "e1")
	if err != nil || len(folded) != 1 || !folded[0].Local {
		t.Errorf("folded host: %+v, %v; want one Local holder", folded, err)
	}
	rev, err := oneNodeSource(envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}, envs.KindAgent,
		[]envs.AgentView{{ID: "A", Revoked: true}}, ids).Holders(t.Context(), "e1")
	if err != nil || len(rev) != 1 || !rev[0].Revoked || rev[0].Connected || rev[0].Local {
		t.Errorf("revoked agent: %+v, %v; want a holder marked Revoked", rev, err)
	}
	// The standalone host named by the environment's own ID is reached by its agent.
	stand, err := oneNodeSource(envs.Aggregate{Images: []envs.ImageRow{imageRow("e1", "sha256:i1")}}, envs.KindAgent,
		[]envs.AgentView{{ID: "old", Revoked: true}, {ID: "S", Connected: true}}, ids).Holders(t.Context(), "e1")
	if err != nil || len(stand) != 1 || stand[0].AgentID != "S" || !stand[0].Connected {
		t.Errorf("standalone: %+v, %v; want agent S", stand, err)
	}
}

func TestHoldersErrors(t *testing.T) {
	snaps := &fakeSnaps{err: envs.ErrNotFound}
	src := &HolderSource{Snaps: snaps, Inputs: &fakeInputs{}, Identity: &fakeIdentity{}}
	if _, err := src.Holders(t.Context(), "e1"); !errors.Is(err, envs.ErrNotFound) {
		t.Errorf("err = %v, want the snapshot's", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ok := oneNodeSource(envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}, envs.KindAgent,
		[]envs.AgentView{{ID: "A", Connected: true}}, &fakeIdentity{})
	if _, err := ok.Holders(ctx, "e1"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// reentrantIdentity runs again on the first read it is asked for, as a second Holders call of the same environment
// that reads and stores the same identity while the first one is still reading it.
type reentrantIdentity struct {
	inner  IdentityReader
	during func()
	armed  atomic.Bool
}

func (r *reentrantIdentity) Identity(ctx context.Context, envID, nodeID, imageID string) (dockerx.ImageIdentity, error) {
	if r.armed.CompareAndSwap(true, false) {
		r.during()
	}
	return r.inner.Identity(ctx, envID, nodeID, imageID)
}

// TestHoldersCacheSizeCountsAnEntryOnce: two Holders calls that both found an identity missing and both stored it keep
// one entry, so the size does not drift upward until the cache stops caching (review WR-08).
func TestHoldersCacheSizeCountsAnEntryOnce(t *testing.T) {
	agg := envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1")}}
	src := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{ID: "A", Connected: true}}, ids)
	re := &reentrantIdentity{inner: ids}
	re.during = func() {
		if _, err := src.Holders(t.Context(), "e1"); err != nil {
			t.Error(err)
		}
	}
	re.armed.Store(true)
	src.Identity = re

	if _, err := src.Holders(t.Context(), "e1"); err != nil {
		t.Fatal(err)
	}
	if src.size != 1 || len(src.cache["e1"]) != 1 {
		t.Errorf("cache size = %d for %d entries, want 1 and 1", src.size, len(src.cache["e1"]))
	}
	// The count matches the entries when they are dropped, too.
	snaps, ok := src.Snaps.(*fakeSnaps)
	if !ok {
		t.Fatalf("the snapshotter is a %T", src.Snaps)
	}
	snaps.aggs["e1"] = envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:other")}}
	if _, err := src.Holders(t.Context(), "e1"); err != nil {
		t.Fatal(err)
	}
	if src.size != 0 || len(src.cache) != 0 {
		t.Errorf("after the image went: cache size = %d, environments cached %d, want 0 and 0", src.size, len(src.cache))
	}
}

func namedContainer(id, name, nodeID, imageID, state string, labels map[string]string) envs.ContainerRow {
	return envs.ContainerRow{ContainerRow: dockerx.ContainerRow{ID: id, Name: name, State: state, ImageID: imageID, Labels: labels}, Node: nodeID, NodeID: nodeID}
}

func TestHoldersContainers(t *testing.T) {
	agg := envs.Aggregate{
		Images: []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2")},
		Containers: []envs.ContainerRow{
			namedContainer("c2", "zeta", "A", "sha256:i1", "exited", map[string]string{"com.docker.compose.project": "proj"}),
			namedContainer("c1", "web.1", "A", "sha256:i1", "running", map[string]string{"com.docker.swarm.service.name": "web_app", "com.docker.stack.namespace": "web"}),
			namedContainer("c3", "ghost", "A", "sha256:i1", "dead", nil),
			namedContainer("c4", "gone", "A", "sha256:i2", "dead", nil),
		},
	}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1"), "sha256:i2": amd64("sha256:i2")}}
	got, err := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{ID: "A", Connected: true}}, ids).Holders(t.Context(), "e1")
	if err != nil || len(got) != 2 {
		t.Fatalf("Holders = %+v, %v", got, err)
	}
	want := []HolderContainer{{ID: "c1", Name: "web.1", Service: "web_app", Stack: "web", NodeID: "A"}, {ID: "c2", Name: "zeta", Service: "", Stack: "proj", NodeID: "A"}}
	if len(got[0].Containers) != 2 || got[0].Containers[0] != want[0] || got[0].Containers[1] != want[1] {
		t.Errorf("A/i1 containers = %+v, want %+v", got[0].Containers, want)
	}
	if got[1].Containers == nil || len(got[1].Containers) != 0 {
		t.Errorf("A/i2 containers = %#v, want an empty non-nil slice", got[1].Containers)
	}
}

func TestHoldersCompleteOnlyWhenEveryNodeReported(t *testing.T) {
	oneImage := envs.Aggregate{Images: []envs.ImageRow{imageRow("A", "sha256:i1")}}
	for _, c := range []struct {
		name   string
		agg    envs.Aggregate
		health envs.Health
		snapEr error
		want   bool
	}{
		{"online and every node reported", oneImage, envs.Health{State: envs.StateOnline}, nil, true},
		{"degraded", oneImage, envs.Health{State: envs.StateDegraded}, nil, false},
		{"a node not reporting", envs.Aggregate{Images: oneImage.Images, NotReporting: []string{"b"}}, envs.Health{State: envs.StateOnline}, nil, false},
		{"an unreachable node", envs.Aggregate{Images: oneImage.Images, Unreachable: []envs.NodeRef{{ID: "B", Name: "b"}}}, envs.Health{State: envs.StateOnline}, nil, false},
		{"no images and online", envs.Aggregate{}, envs.Health{State: envs.StateOnline}, nil, true},
		{"no images and degraded", envs.Aggregate{}, envs.Health{State: envs.StateDegraded}, nil, false},
		{"a snapshot error", envs.Aggregate{}, envs.Health{State: envs.StateOnline}, envs.ErrNotFound, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := &HolderSource{
				Snaps:    &fakeSnaps{aggs: map[string]envs.Aggregate{"e1": c.agg}, health: map[string]envs.Health{"e1": c.health}, err: c.snapEr},
				Inputs:   &fakeInputs{ins: map[string]envs.RollupInput{"e1": {EnvID: "e1", Kind: envs.KindAgent, Agents: []envs.AgentView{{ID: "A", Connected: true}}}}},
				Identity: &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1")}},
			}
			hs, complete, err := src.HoldersComplete(t.Context(), "e1")
			if c.snapEr != nil {
				if !errors.Is(err, c.snapEr) || complete {
					t.Fatalf("HoldersComplete = %v, %v, %v; want the error and false", hs, complete, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if complete != c.want {
				t.Errorf("complete = %v, want %v", complete, c.want)
			}
			if len(c.agg.Images) == 0 && len(hs) != 0 {
				t.Errorf("holders = %+v, want none", hs)
			}
		})
	}
}

func TestHoldersIsHoldersCompleteWithoutTheFlag(t *testing.T) {
	agg := envs.Aggregate{
		Images:     []envs.ImageRow{imageRow("A", "sha256:i1"), imageRow("A", "sha256:i2")},
		Containers: []envs.ContainerRow{namedContainer("c1", "web", "A", "sha256:i1", "running", nil)},
	}
	ids := &fakeIdentity{ids: map[string]dockerx.ImageIdentity{"sha256:i1": amd64("sha256:i1"), "sha256:i2": amd64("sha256:i2")}}
	src := oneNodeSource(agg, envs.KindAgent, []envs.AgentView{{ID: "A", Connected: true}}, ids)
	a, err := src.Holders(t.Context(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := src.HoldersComplete(t.Context(), "e1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("Holders = %+v, HoldersComplete = %+v; want the same", a, b)
	}
}
