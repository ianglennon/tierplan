// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The swarm stack or Compose project TierPlan runs in is not adopted on an environment of any kind (SELF-06, D-55). Adopted,
// it would be a managed stack that nothing can be done with. On a swarm that was added with agents the server's own Docker
// host says nothing about it, so it is the identity and the swarm's own answer that do.

const ownStackReason = "This is TierPlan's own stack."

// ownAgentFix is an agent environment that holds a stack tp with the server in it and a stack legacy that does not.
type ownAgentFix struct {
	*agentFix
	envID string
	fake  *dockertest.Fake
	// unanswered makes the engine fail the read of the own service.
	unanswered *atomic.Bool
}

// ownAgentEnv serves a server that runs as id with one agent, whose engine cfg is and whose facts are facts.
func ownAgentEnv(t *testing.T, id selfid.Identity, cfg dockertest.FakeConfig, facts *wire.Facts) *ownAgentFix {
	t.Helper()
	f := newAgentFix(t)
	f.clusters = envs.NewClusters(f.svc, f.snaps, envs.ClusterOptions{Now: f.tclk.Now, Publisher: f.brk, Events: f.hub})
	f.svc.WithClusters(f.clusters)
	f.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) { return id, nil }, f.tclk.Now)
	f.h = f.build(t)
	env := f.srv.NewEnvironment(t, "Added with agents")

	o := &ownAgentFix{agentFix: f, envID: env.ID, unanswered: &atomic.Bool{}}
	cfg.FailRead = func(p string) string {
		if o.unanswered.Load() && p == "/services/svc-own" {
			return "the engine does not answer"
		}
		return ""
	}
	o.fake = f.connect(t, env, cfg, facts).fake
	f.whenState(t, env.ID, "online")
	return o
}

// ownAgentSwarm is a swarm added with agents. Its service svc-own, in the stack tp, is the server's when id says so.
func ownAgentSwarm(t *testing.T, id selfid.Identity) *ownAgentFix {
	t.Helper()
	cfg := swarmManagerEngine(
		selfService("svc-own", "tp_tierplan", map[string]string{"com.docker.stack.namespace": "tp"}),
		foreignSecretService("legacy", "app", 1, 1, nil),
	)
	return ownAgentEnv(t, id, cfg, &wire.Facts{
		EngineID: "ENG:mgr-1", Hostname: "mgr-1", EngineReachable: true,
		Swarm: &wire.SwarmFacts{State: "active", NodeID: "node-1", ClusterID: "cluster-1", Control: true},
	})
}

var ownSwarmIdentity = selfid.Identity{ContainerID: ownContainerID, ServiceID: "svc-own", ServiceName: "tp_tierplan", StackNamespace: "tp"}

func (o *ownAgentFix) env(t *testing.T, method, path, body string) *envRec {
	t.Helper()
	return o.req(t, method, "/api/env/"+o.envID+"/"+path, body)
}

// unmanaged is the page of the unmanaged stack name.
func (o *ownAgentFix) unmanaged(t *testing.T, name string) unmanagedAnswer {
	t.Helper()
	rec := o.env(t, http.MethodGet, unmanagedPath(name, ""), "")
	if rec.code != http.StatusOK {
		t.Fatalf("unmanaged stack %s: %d %s", name, rec.code, rec.body)
	}
	return decode[unmanagedAnswer](t, rec)
}

// wantNotAdoptable asserts the refusal of the adopt check and of the adoption, and that nothing was stored or written.
func (o *ownAgentFix) wantNotAdoptable(t *testing.T, name string) {
	t.Helper()
	writes := len(o.fake.Writes())
	for what, ask := range map[string]struct{ tail, body string }{
		"adopt check": {"/adopt-check", ""},
		"adopt":       {"/adopt", adoptBody("anything")},
	} {
		rec := o.env(t, http.MethodPost, unmanagedPath(name, ask.tail), ask.body)
		var p problemAnswer
		if err := json.Unmarshal(rec.body, &p); err != nil {
			t.Fatalf("%s: decode %s: %v", what, rec.body, err)
		}
		if rec.code != http.StatusConflict || p.Type != "stack_not_adoptable" || p.Detail != ownStackReason {
			t.Errorf("%s = %d %s, want 409 stack_not_adoptable %q", what, rec.code, rec.body, ownStackReason)
		}
	}
	o.wantNothingAdopted(t, writes)
}

func (o *ownAgentFix) wantNothingAdopted(t *testing.T, writes int) {
	t.Helper()
	var stored int
	if err := o.st.Read.QueryRow(`SELECT count(*) FROM stacks`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if after := len(o.fake.Writes()); stored != 0 || after != writes {
		t.Errorf("stored %d stacks and sent %d writes, want none of either", stored, after-writes)
	}
}

func TestOwnStackNotAdoptableOnAnyEnvironment(t *testing.T) {
	t.Parallel()

	t.Run("a swarm added with agents", func(t *testing.T) {
		t.Parallel()
		o := ownAgentSwarm(t, ownSwarmIdentity)

		for what, path := range map[string]string{"list": "/api/env/" + o.envID + "/stacks", "fleet list": "/api/stacks"} {
			own, owner := ownFlags(t, what, o.req(t, http.MethodGet, path, ""))
			if !own["tp"] || owner["tp"] != "tierplan" || own["legacy"] || owner["legacy"] != "" {
				t.Errorf("%s: own %v owners %v, want tp alone as TierPlan's", what, own, owner)
			}
		}

		if got := o.unmanaged(t, "tp"); got.Owner != "tierplan" || got.Adoptable || got.Reason != ownStackReason {
			t.Errorf("page of tp = owner %q adoptable %v reason %q, want it not adoptable as TierPlan's own", got.Owner, got.Adoptable, got.Reason)
		}
		if got := o.unmanaged(t, "legacy"); got.Owner != "" || !got.Adoptable {
			t.Errorf("page of legacy = owner %q adoptable %v, want it adoptable", got.Owner, got.Adoptable)
		}

		o.wantNotAdoptable(t, "tp")

		// Reads are never refused (D-55): the file and what the stack uses are still shown.
		for _, tail := range []string{"/compose", "/resources"} {
			if rec := o.env(t, http.MethodGet, unmanagedPath("tp", tail), ""); rec.code != http.StatusOK {
				t.Errorf("GET %s of the own stack = %d %s, want 200", tail, rec.code, rec.body)
			}
		}
	})

	t.Run("a standalone host added with an agent", func(t *testing.T) {
		t.Parallel()
		id := selfid.Identity{ContainerID: ownContainerID, ComposeProject: "tp", ComposeService: "web"}
		o := ownAgentEnv(t, id, ownComposeEngine("tp", ""), nil)

		if got := o.unmanaged(t, "tp"); got.Owner != "tierplan" || got.Adoptable {
			t.Errorf("page of tp = owner %q adoptable %v, want it not adoptable as TierPlan's own", got.Owner, got.Adoptable)
		}
		o.wantNotAdoptable(t, "tp")
	})

	// A swarm that does not hold the own service has a stack of that name that is somebody else's.
	t.Run("the same name on another swarm", func(t *testing.T) {
		t.Parallel()
		id := ownSwarmIdentity
		id.ServiceID = "svc-of-another-swarm"
		o := ownAgentSwarm(t, id)

		got := o.unmanaged(t, "tp")
		if got.Owner != "" || !got.Adoptable {
			t.Fatalf("page of tp = owner %q adoptable %v, want it adoptable", got.Owner, got.Adoptable)
		}
		rec := o.env(t, http.MethodPost, unmanagedPath("tp", "/adopt-check"), "")
		if rec.code != http.StatusOK {
			t.Fatalf("adopt check = %d %s, want 200", rec.code, rec.body)
		}
		check := decode[struct {
			Fingerprint string `json:"fingerprint"`
		}](t, rec)
		if rec := o.env(t, http.MethodPost, unmanagedPath("tp", "/adopt"), adoptBody(check.Fingerprint)); rec.code != http.StatusCreated {
			t.Errorf("adopt = %d %s, want 201", rec.code, rec.body)
		}
	})

	// A swarm that does not say whether it holds the own service is never taken to have said no.
	t.Run("a question the engine does not answer", func(t *testing.T) {
		t.Parallel()
		o := ownAgentSwarm(t, ownSwarmIdentity)
		o.unanswered.Store(true)
		writes := len(o.fake.Writes())

		for what, ask := range map[string]struct{ tail, body string }{
			"adopt check": {"/adopt-check", ""},
			"adopt":       {"/adopt", adoptBody("anything")},
		} {
			rec := o.env(t, http.MethodPost, unmanagedPath("tp", ask.tail), ask.body)
			if rec.code != http.StatusServiceUnavailable || rec.ptyp != "environment_offline" {
				t.Errorf("%s = %d %s, want 503 environment_offline", what, rec.code, rec.body)
			}
		}
		o.wantNothingAdopted(t, writes)
		// A stack of another name asks no such question, so it is not held up.
		if rec := o.env(t, http.MethodPost, unmanagedPath("legacy", "/adopt-check"), ""); rec.code != http.StatusOK {
			t.Errorf("adopt check of legacy = %d %s, want 200", rec.code, rec.body)
		}
	})

	// The server that does not know its own container marks nothing.
	t.Run("a server that does not know itself", func(t *testing.T) {
		t.Parallel()
		o := ownAgentSwarm(t, selfid.Identity{})
		o.self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) {
			return selfid.Identity{}, errors.New("the engine did not answer")
		}, o.tclk.Now)
		o.h = o.build(t)

		if got := o.unmanaged(t, "tp"); got.Owner != "" || !got.Adoptable {
			t.Errorf("page of tp = owner %q adoptable %v, want it adoptable", got.Owner, got.Adoptable)
		}
	})
}
