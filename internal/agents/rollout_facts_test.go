// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/wire"
)

var (
	oldDigest = "sha256:" + strings.Repeat("a", 64)
	newDigest = "sha256:" + strings.Repeat("b", 64)
	pinDigest = "sha256:" + strings.Repeat("c", 64)
	// factsSeen is when the agents of these facts were last heard from.
	factsSeen = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
)

// agentsEngine is the engines of one environment: one behind the cluster read and one for each agent's host.
type agentsEngine struct {
	cluster *dockerx.Client
	hosts   map[string]*dockerx.Client // by agent ID
	err     error
	// asked is each read that was made, and unbounded is set by one without a deadline.
	asked     []string
	unbounded bool
}

func (e *agentsEngine) note(ctx context.Context, what string) {
	e.asked = append(e.asked, what)
	if _, ok := ctx.Deadline(); !ok {
		e.unbounded = true
	}
}

func (e *agentsEngine) ClusterRead(ctx context.Context, _ string, fn func(*dockerx.Client) error) error {
	e.note(ctx, "cluster")
	if e.err != nil {
		return e.err
	}
	return fn(e.cluster)
}

func (e *agentsEngine) OnNode(ctx context.Context, _, agentID string, fn func(*dockerx.Client) error) error {
	e.note(ctx, "node "+agentID)
	cli := e.hosts[agentID]
	if e.err != nil || cli == nil {
		return errors.New("the engine does not answer")
	}
	return fn(cli)
}

func factsClient(t *testing.T, cfg dockertest.FakeConfig) *dockerx.Client {
	t.Helper()
	cli, err := dockerx.New(dockertest.NewFake(t, cfg))
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func (r *updRig) seen(t *testing.T) {
	t.Helper()
	if _, err := r.st.Write.Exec(`UPDATE agents SET last_seen_at = ? WHERE env_id = ?`, factsSeen.UnixNano(), r.env); err != nil {
		t.Fatal(err)
	}
}

func (r *updRig) facts(t *testing.T) rollout.AgentFacts {
	t.Helper()
	f, err := r.upd.AgentFacts(r.ctx, r.env)
	if err != nil {
		t.Fatalf("AgentFacts: %v", err)
	}
	return f
}

// agentFact is the agent at place i of the facts.
func (r *updRig) agentFact(t *testing.T, i int) rollout.AgentFact {
	t.Helper()
	f := r.facts(t)
	if len(f.Agents) <= i {
		t.Fatalf("facts name %d agents, want one at place %d", len(f.Agents), i)
	}
	return f.Agents[i]
}

// agentTask is a task of the agent service; the newest has the highest age number.
func agentTask(id, node, image string, age int, state, desired swarm.TaskState, errText, containerID string) swarm.Task {
	t := swarm.Task{
		ID: id, ServiceID: "svc-agent", NodeID: node, DesiredState: desired,
		Meta:   swarm.Meta{CreatedAt: factsSeen.Add(time.Duration(age) * time.Second)},
		Spec:   swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: image}},
		Status: swarm.TaskStatus{State: state, Err: errText},
	}
	if containerID != "" {
		t.Status.ContainerStatus = &swarm.ContainerStatus{ContainerID: containerID}
	}
	return t
}

func agentServiceRow(image, updateState string) dockertest.FakeService {
	return dockertest.FakeService{
		ID: "svc-agent", Name: "tierplan-agent", Mode: "global", Image: image, Version: 42, UpdateState: updateState,
		Labels: map[string]string{"tierplan.agent": "true"},
	}
}

func agentHost(containers ...dockertest.FakeContainer) dockertest.FakeConfig {
	return dockertest.FakeConfig{Containers: containers, Images: []dockertest.FakeImage{{
		ID: "sha256:image-old", RepoDigests: []string{"ghcr.io/ianglennon/other@" + newDigest, ownRepo + "@" + oldDigest},
	}}}
}

func agentContainerRow(id, image, state string, labels ...string) dockertest.FakeContainer {
	l := map[string]string{"tierplan.agent": "true"}
	for _, k := range labels {
		l[k] = "true"
	}
	return dockertest.FakeContainer{ID: id, Names: []string{"/" + id}, Image: image, ImageID: "sha256:image-old", State: state, Labels: l,
		Inspect: dockertest.FakeInspect{ImageID: "sha256:image-old"}}
}

// swarmRig is a swarm of four enrolled nodes: m1 on the new version, w1 on the old with self-update off, w2 away, and one
// whose agent is revoked. The first two are connected.
type swarmRig struct {
	*updRig
	engine     *agentsEngine
	m1, w1, w2 agents.Agent
	// manager is what the manager's engine holds.
	manager dockertest.FakeConfig
}

func newSwarmFactsRig(t *testing.T, image, updateState string, tasks ...swarm.Task) *swarmRig {
	t.Helper()
	r := &swarmRig{updRig: newBackRig(t)}
	h := &holdRig{updRig: r.updRig}
	r.m1, r.w1, r.w2 = h.swarmNode(t, "n1", "manager"), h.swarmNode(t, "n2", "worker"), h.swarmNode(t, "n3", "worker")
	gone := h.swarmNode(t, "n4", "worker")
	if err := r.svc.Revoke(r.ctx, audit.SystemCLI, r.env, gone.ID, "gone", "", ""); err != nil {
		t.Fatal(err)
	}
	r.seen(t)
	r.m1.Version, r.m1.ScannerDigest = backFrom, pinDigest
	r.w1.Version, r.w1.SelfUpdate = backTo, false
	r.hub.set(r.env, r.m1, r.w1)
	r.manager = dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true,
		NodeRows: []dockertest.FakeNode{
			{ID: "n1", Hostname: "n1", Role: "manager", Leader: true}, {ID: "n2", Hostname: "n2"},
			{ID: "n3", Hostname: "n3", State: "down"}, {ID: "n5", Hostname: "n5", Availability: "drain"},
		},
		ServiceRows: []dockertest.FakeService{agentServiceRow(image, updateState), {ID: "svc-web", Name: "web", Image: "nginx"}},
		Tasks:       tasks,
	}
	r.engine = &agentsEngine{hosts: map[string]*dockerx.Client{}}
	r.engine.cluster = factsClient(t, r.manager)
	r.upd.WithEngine(r.engine)
	return r
}

func TestAgentFacts(t *testing.T) {
	newImage, oldImage := ownRepo+":"+backFrom+"@"+newDigest, ownRepo+":"+backTo+"@"+oldDigest

	t.Run("a swarm in a paused roll", func(t *testing.T) {
		r := newSwarmFactsRig(t, newImage, "paused",
			agentTask("t1", "n1", oldImage, 1, swarm.TaskStateRunning, swarm.TaskStateRunning, "", "c1"),
			agentTask("t2", "n2", newImage, 2, swarm.TaskStateFailed, swarm.TaskStateShutdown, "dockerexec: unhealthy container", "c2"),
			agentTask("t3", "n3", oldImage, 3, swarm.TaskStateRunning, swarm.TaskStateRunning, "", "c3"),
		)
		got := r.facts(t)
		want := rollout.AgentFacts{
			Swarm: true, AutoUpdateOff: true,
			Agents: []rollout.AgentFact{
				{ID: r.m1.ID, Name: "n1", SwarmNodeID: "n1", Connected: true, Version: backFrom, SelfUpdate: true,
					ScannerDigest: pinDigest, Update: agents.UpdateIdle},
				{ID: r.w1.ID, Name: "n2", SwarmNodeID: "n2", Connected: true, Version: backTo, Update: agents.UpdateIdle},
				// Of an agent that is away only what is on record is told.
				{ID: r.w2.ID, Name: "n3", SwarmNodeID: "n3", Version: "0.2.0", Update: agents.UpdateIdle},
			},
			ServiceKnown: true,
			Service: rollout.ServiceFacts{
				ID: "svc-agent", Name: "tierplan-agent", Version: 42, Image: newImage, Digest: newDigest, Update: rollout.UpdatePaused,
				Tasks: []rollout.TaskFact{
					{NodeID: "n2", Image: newImage, State: rollout.TaskNeverHealthy, Started: true},
					{NodeID: "n1", Image: oldImage, State: rollout.TaskRunning, WantedRunning: true, Running: true, Started: true},
				},
				Nodes: []rollout.NodeFact{
					{ID: r.m1.ID, SwarmNodeID: "n1", Name: "n1", Connected: true, Version: backFrom, Ready: true, LastSeen: factsSeen},
					{ID: r.w1.ID, SwarmNodeID: "n2", Name: "n2", Connected: true, Version: backTo, Ready: true, LastSeen: factsSeen},
					{ID: r.w2.ID, SwarmNodeID: "n3", Name: "n3", Version: "0.2.0", LastSeen: factsSeen, Away: true},
					{SwarmNodeID: "n5", Name: "n5", Away: true},
				},
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("facts =\n%+v\nwant\n%+v", got, want)
		}
		if r.engine.unbounded {
			t.Error("a read of an engine had no deadline")
		}
		if !slices.Equal(r.engine.asked, []string{"cluster"}) {
			t.Errorf("reads = %v, want the cluster alone: the spec names the digest", r.engine.asked)
		}
	})

	t.Run("the updater's last state and reason", func(t *testing.T) {
		r := newSwarmFactsRig(t, newImage, "")
		r.hub.set(r.env, r.m1)
		if err := r.upd.PutBack(r.ctx, r.env, "", ownRepo+":"+backTo, backTo); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if a := r.agentFact(t, 0); a.Update != agents.UpdateUpdating || a.UpdateReason != "" {
			t.Fatalf("while it is pending: %+v", a)
		}
		r.answer(r.hub.last(t), false, wire.UpdateErrBusy)
		if a := r.agentFact(t, 0); a.Update != agents.UpdateFailed || a.UpdateReason != wire.UpdateErrBusy {
			t.Fatalf("after a refusal: %+v", a)
		}
	})

	t.Run("a spec without a digest takes the running task's", func(t *testing.T) {
		tagged := ownRepo + ":" + backTo
		r := newSwarmFactsRig(t, tagged, "rollback_completed",
			agentTask("t1", "n1", tagged, 1, swarm.TaskStateRunning, swarm.TaskStateRunning, "", "c1"))
		r.engine.hosts[r.m1.ID] = factsClient(t, agentHost(agentContainerRow("c1", tagged, "running")))
		f := r.facts(t)
		if f.Service.Image != tagged || f.Service.Digest != oldDigest || f.Service.Update != rollout.UpdateRolledBack {
			t.Fatalf("service = %+v, want the image as written with the digest of what runs", f.Service)
		}
		if got := rollout.PinnedImage(f.Service.Image, f.Service.Digest); got != tagged+"@"+oldDigest {
			t.Errorf("pinned = %s", got)
		}
		if got := rollout.PinnedImage(newImage, oldDigest); got != newImage {
			t.Errorf("an image with a digest keeps its own: %s", got)
		}
		if got := rollout.PinnedImage(tagged, ""); got != tagged {
			t.Errorf("without a digest the image stays: %s", got)
		}

		delete(r.engine.hosts, r.m1.ID)
		if f := r.facts(t); !f.ServiceKnown || f.Service.Image != tagged || f.Service.Digest != "" {
			t.Errorf("with a host that cannot be read: %+v, want the service without a digest", f.Service)
		}
	})

	t.Run("a swarm without a connected manager", func(t *testing.T) {
		r := newSwarmFactsRig(t, newImage, "")
		r.hub.set(r.env, r.w1)
		f := r.facts(t)
		if !f.Swarm || len(f.Agents) != 3 || f.ServiceKnown || !reflect.DeepEqual(f.Service, rollout.ServiceFacts{Update: rollout.UpdateNone}) {
			t.Fatalf("facts = %+v, want the agents and an unknown service", f)
		}
		if len(r.engine.asked) != 0 {
			t.Errorf("reads = %v, want none", r.engine.asked)
		}
		r.hub.set(r.env)
		if f := r.facts(t); !f.Swarm || len(f.Agents) != 3 || f.ServiceKnown {
			t.Fatalf("with no agent connected: %+v", f)
		}
	})

	t.Run("a service that cannot be told", func(t *testing.T) {
		second := agentServiceRow(newImage, "")
		second.ID, second.Name = "svc-two", "tierplan-agent-two"
		for name, services := range map[string][]dockertest.FakeService{
			"two with the label": {agentServiceRow(newImage, ""), second},
			"none":               {{ID: "svc-web", Name: "tierplan-agent", Image: newImage}},
		} {
			r := newSwarmFactsRig(t, newImage, "")
			r.manager.ServiceRows = services
			r.engine.cluster = factsClient(t, r.manager)
			if f := r.facts(t); f.ServiceKnown || f.Service.ID != "" || f.Service.Image != "" || len(f.Agents) != 3 {
				t.Errorf("%s: %+v, want an unknown service", name, f)
			}
		}
		r := newSwarmFactsRig(t, newImage, "")
		r.engine.err = errors.New("the manager does not answer")
		if f := r.facts(t); f.ServiceKnown || len(f.Agents) != 3 {
			t.Errorf("a read that fails: %+v, want an unknown service and no error", f)
		}
	})

	t.Run("standalone hosts", func(t *testing.T) {
		r := newBackRig(t)
		h := &holdRig{updRig: r}
		s1, s2 := h.host(t, "s1", backTo), h.host(t, "s2", "0.4.0")
		s1.ScannerDigest = pinDigest
		r.hub.set(r.env, s1)
		tagged := ownRepo + ":" + backTo
		engine := &agentsEngine{hosts: map[string]*dockerx.Client{}}
		r.upd.WithEngine(engine)
		onHost := func(containers ...dockertest.FakeContainer) rollout.AgentFacts {
			engine.hosts[s1.ID] = factsClient(t, agentHost(containers...))
			return r.facts(t)
		}

		got := onHost(
			agentContainerRow("helper", ownRepo+":"+backFrom, "running", "tierplan.agent.helper"),
			agentContainerRow("old", ownRepo+":0.4.0", "exited"),
			agentContainerRow("agent", tagged, "running"),
		)
		want := rollout.AgentFacts{
			AutoUpdateOff: true,
			Agents: []rollout.AgentFact{
				{ID: s1.ID, Name: "s1", Connected: true, Version: backTo, SelfUpdate: true, ScannerDigest: pinDigest,
					Update: agents.UpdateIdle, Image: tagged, Digest: oldDigest},
				{ID: s2.ID, Name: "s2", Version: "0.4.0", Update: agents.UpdateIdle},
			},
			Service: rollout.ServiceFacts{Update: rollout.UpdateNone},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("facts =\n%+v\nwant\n%+v", got, want)
		}
		if engine.unbounded || !slices.Equal(engine.asked, []string{"node " + s1.ID}) {
			t.Errorf("reads = %v (unbounded %v), want the connected host's alone", engine.asked, engine.unbounded)
		}

		pinned := ownRepo + "@" + newDigest
		onHost(agentContainerRow("agent", pinned, "running"))
		if a := r.agentFact(t, 0); a.Image != pinned || a.Digest != newDigest {
			t.Errorf("a container made from a digest: %+v", a)
		}
		onHost(agentContainerRow("agent", tagged, "exited"))
		if a := r.agentFact(t, 0); a.Image != tagged {
			t.Errorf("the only agent container, stopped: %+v", a)
		}
		for name, containers := range map[string][]dockertest.FakeContainer{
			"two that run": {agentContainerRow("one", tagged, "running"), agentContainerRow("two", tagged, "running")},
			"none":         {agentContainerRow("helper", tagged, "running", "tierplan.agent.helper")},
		} {
			onHost(containers...)
			if a := r.agentFact(t, 0); a.Image != "" || a.Digest != "" {
				t.Errorf("%s: image %q, want unknown", name, a.Image)
			}
		}
		delete(engine.hosts, s1.ID)
		if a := r.agentFact(t, 0); !a.Connected || a.Image != "" {
			t.Errorf("a host that cannot be read: %+v, want the agent's facts without an image", a)
		}
	})

	t.Run("no agent environment", func(t *testing.T) {
		r := newBackRig(t)
		if _, err := r.upd.AgentFacts(r.ctx, "no-such-environment"); !errors.Is(err, agents.ErrEnvironmentNotFound) {
			t.Fatalf("err = %v, want ErrEnvironmentNotFound", err)
		}
	})
}
