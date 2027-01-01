// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// What an update covers beside the server, GET /api/settings/self-update/rollout/plan (Phase 54, D-08, D-10).

const rolloutPlanPath = "/api/settings/self-update/rollout/plan"

// fakePlanner answers with plan or err and remembers the versions it was asked about.
type fakePlanner struct {
	mu    sync.Mutex
	plan  rollout.Plan
	err   error
	asked [][2]string
}

func (p *fakePlanner) Plan(_ context.Context, from, to string) (rollout.Plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, [2]string{from, to})
	return p.plan, p.err
}

func (p *fakePlanner) calls() [][2]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked
}

// planFixture is a server of v0.3.0 whose list is planner's. offer is the release on offer, empty for none.
func planFixture(t *testing.T, planner *fakePlanner, offer string) (f *authFixture, cookie string) {
	t.Helper()
	f = newAuthFixture(t, config.Config{PublicURL: "https://tierplan.example"})
	if planner != nil {
		f.rolloutPlanner = planner
	}
	f.h = f.build(t)
	cookie, _ = f.signIn(t, "admin", false)
	if offer != "" {
		f.storeReleases(t, offer, offer)
	}
	return f, cookie
}

func (f *authFixture) rolloutPlanBody(t *testing.T, cookie string) map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: rolloutPlanPath, cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("the list: %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var b map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode the list: %v", err)
	}
	delete(b, "$schema")
	return b
}

func TestRolloutPlan(t *testing.T) {
	t.Parallel()
	const emptyLists = `{"environments":[],"skipped":[],"manual":[]}`

	t.Run("the three lists and their commands", func(t *testing.T) {
		t.Parallel()
		planner := &fakePlanner{plan: rollout.Plan{
			Environments: []rollout.PlanEnvironment{
				{ID: "env-b", Name: "Beta", ProxyNodes: 3, VIP: true, AgentNodes: 2},
				{ID: "env-a", Name: "Alpha", ServesTierPlan: true, ProxyNodes: 1, VIP: true, VIPSingleNode: true, AgentNodes: 1},
			},
			Skipped: []rollout.PlanEntry{
				{EnvID: "env-b", Environment: "Beta", Swarm: true, NodeID: "n2", Node: "two", Kind: rollout.KindAgent, Reason: rollout.ReasonOffline},
				{EnvID: "env-c", Environment: "Gamma", Kind: rollout.KindAgent, Reason: rollout.ReasonAutoOff},
			},
			Manual: []rollout.PlanEntry{
				{EnvID: "env-b", Environment: "Beta", Swarm: true, NodeID: "n3", Node: "three", Kind: rollout.KindAgent, Reason: rollout.ReasonVersionWindow},
				{EnvID: "env-d", Environment: "Delta", NodeID: "h1", Node: "host", Kind: rollout.KindAgent, Reason: rollout.ReasonSelfUpdateOff},
				// A proxy whose host is read-only has no command of an agent.
				{EnvID: "env-e", Environment: "Epsilon", Kind: rollout.KindProxy, Reason: rollout.ReasonNotAllowed},
			},
		}}
		f, cookie := planFixture(t, planner, "v0.10.0")

		// The commands bring an agent to the release on offer, which the server runs when they are wanted.
		params := agents.InstallParams{Endpoint: f.inst.AgentEndpoint(), Pin: settingsTestPin, ServerVersion: "v0.10.0"}
		bySwarm := agents.ManualUpdateCommand(agents.EnvTypeSwarm, agents.AgentImage("v0.10.0"), params)
		byHost := agents.ManualUpdateCommand(agents.EnvTypeStandalone, agents.AgentImage("v0.10.0"), params)
		if !strings.Contains(bySwarm, ":0.10.0") || !strings.Contains(byHost, settingsTestPin) || params.Endpoint == "" {
			t.Fatalf("the fixture builds no command: %q %q", bySwarm, byHost)
		}
		quoted := func(s string) string {
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		want := jsonValue(t, `{
			"environments": [
				{"id":"env-b","name":"Beta","servesTierplan":false,"proxyNodes":3,"vip":true,"vipSingleNode":false,"agentNodes":2},
				{"id":"env-a","name":"Alpha","servesTierplan":true,"proxyNodes":1,"vip":true,"vipSingleNode":true,"agentNodes":1}
			],
			"skipped": [
				{"environment":"Beta","node":"two","reason":"offline"},
				{"environment":"Gamma","reason":"auto_off"}
			],
			"manual": [
				{"environment":"Beta","node":"three","reason":"version_window","command":`+quoted(bySwarm)+`},
				{"environment":"Delta","node":"host","reason":"self_update_off","command":`+quoted(byHost)+`},
				{"environment":"Epsilon","node":"","reason":"not_allowed"}
			]}`)
		if got := f.rolloutPlanBody(t, cookie); !reflect.DeepEqual(got, want) {
			text, _ := json.Marshal(got)
			t.Errorf("the list is\n%s", text)
		}
		if got, want := planner.calls(), [][2]string{{buildinfo.Get().Version, "v0.10.0"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("the planner was asked %q, want %q", got, want)
		}
	})

	t.Run("nothing to update", func(t *testing.T) {
		t.Parallel()
		planner := &fakePlanner{}
		f, cookie := planFixture(t, planner, "v0.10.0")
		if got := f.rolloutPlanBody(t, cookie); !reflect.DeepEqual(got, jsonValue(t, emptyLists)) {
			t.Errorf("the list is %v", got)
		}
		if n := len(planner.calls()); n != 1 {
			t.Errorf("the planner was asked %d times, want once", n)
		}
	})

	t.Run("no release on offer", func(t *testing.T) {
		t.Parallel()
		planner := &fakePlanner{plan: rollout.Plan{Environments: []rollout.PlanEnvironment{{ID: "env-a", Name: "Alpha"}}}}
		f, cookie := planFixture(t, planner, "")
		if got := f.rolloutPlanBody(t, cookie); !reflect.DeepEqual(got, jsonValue(t, emptyLists)) {
			t.Errorf("the list is %v", got)
		}
		if n := len(planner.calls()); n != 0 {
			t.Errorf("the planner was asked %d times without a release on offer", n)
		}
	})

	t.Run("a failed read", func(t *testing.T) {
		t.Parallel()
		f, cookie := planFixture(t, &fakePlanner{err: errors.New("dial tcp 10.9.8.7:2375: a host's own words")}, "v0.10.0")
		rec := f.call(t, authReq{method: http.MethodGet, path: rolloutPlanPath, cookie: cookie})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d %s, want 500", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "10.9.8.7") || strings.Contains(rec.Body.String(), "own words") {
			t.Errorf("the answer carries a host's text: %s", rec.Body)
		}
	})

	t.Run("without the permission", func(t *testing.T) {
		t.Parallel()
		planner := &fakePlanner{}
		f, _ := planFixture(t, planner, "v0.10.0")
		f.addEnvironmentRow(t, "env-a")
		for name, c := range map[string]struct {
			cookie string
			want   int
		}{
			"no sign-in":           {"", http.StatusUnauthorized},
			"a viewer":             {f.asRoleOn(t, "plan-viewer", "env-a", "viewer").cookie, http.StatusForbidden},
			"an environment admin": {f.asRoleOn(t, "plan-envadmin", "env-a", "admin").cookie, http.StatusForbidden},
		} {
			rec := f.call(t, authReq{method: http.MethodGet, path: rolloutPlanPath, cookie: c.cookie})
			if rec.Code != c.want {
				t.Errorf("%s: %d, want %d", name, rec.Code, c.want)
			}
		}
		if n := len(planner.calls()); n != 0 {
			t.Errorf("a refused request asked the planner %d times", n)
		}
	})

	t.Run("a server that cannot list", func(t *testing.T) {
		t.Parallel()
		f, cookie := planFixture(t, nil, "v0.10.0")
		refusedCheck(t, f.call(t, authReq{method: http.MethodGet, path: rolloutPlanPath, cookie: cookie}), "self_update_unavailable")
	})
}
