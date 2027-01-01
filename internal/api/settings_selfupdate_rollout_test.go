// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// The progress of an update, GET /api/settings/self-update/rollout (Phase 54, FLEET-02, D-31, D-32).

const rolloutPath = "/api/settings/self-update/rollout"

// settingsTestPin is the certificate pin the fixture gives the settings routes.
const settingsTestPin = "sha256/rollout-test-pin"

var rolloutStarted = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// seedRollout writes a run and its rows in their order.
func (f *authFixture) seedRollout(t *testing.T, run rollout.Run, rows ...rollout.Row) {
	t.Helper()
	ctx := context.Background()
	s := rollout.NewStore(f.st)
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for i, r := range rows {
			r.RunID, r.Ordinal = run.ID, int64(i+1)
			if err := s.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// rolloutBody is the answer to cookie as JSON values, without huma's $schema.
func (f *authFixture) rolloutBody(t *testing.T, cookie string) map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: rolloutPath, cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("the progress: %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var b map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode the progress: %v", err)
	}
	delete(b, "$schema")
	return b
}

func jsonValue(t *testing.T, text string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("the expected body: %v", err)
	}
	return v
}

func TestRolloutRead(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)

	if got, want := f.rolloutBody(t, cookie), jsonValue(t, `{"run":null,"rows":[]}`); !reflect.DeepEqual(got, want) {
		t.Errorf("without a rollout: %v", got)
	}

	proxy := rollout.Row{EnvID: "env-a", EnvName: "Alpha", Kind: rollout.KindProxy, FromVersion: "v0.5.0", ToVersion: "v0.5.1"}
	row := func(base rollout.Row, id, node string, state rollout.RowState, change func(*rollout.Row)) rollout.Row {
		base.ID, base.NodeID, base.NodeName, base.State = id, "id-"+node, node, state
		if change != nil {
			change(&base)
		}
		return base
	}
	vip, agent := proxy, proxy
	vip.Kind, agent.Kind = rollout.KindKeepalived, rollout.KindAgent
	// An environment that is not in the database any more stays readable by its recorded name.
	agent.EnvID, agent.EnvName = "env-gone", "Gone"
	f.seedRollout(t, rollout.Run{
		ID: "run-1", UpdateID: "up-1", JobID: "job-1", ActorID: "u1", ActorName: "admin", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		State: rollout.RunHalted, CreatedAt: rolloutStarted, StartedAt: rolloutStarted.Add(time.Minute),
		HaltedAt: rolloutStarted.Add(2 * time.Minute), UpdatedAt: rolloutStarted.Add(2 * time.Minute),
	},
		row(proxy, "r1", "one", rollout.StateDone, func(r *rollout.Row) { r.ServesTierPlan = true }),
		row(proxy, "r2", "two", rollout.StateFailed, func(r *rollout.Row) {
			r.Reason, r.Rollback, r.ServiceName = rollout.ReasonNotReady, rollout.RolledBackDone, "tierplan-ingress"
			r.FromImage, r.ToImage = "registry.example/proxy:0.5.0", "registry.example/proxy:0.5.1"
		}),
		row(vip, "r3", "one", rollout.StateUpdating, func(r *rollout.Row) { r.Note = rollout.NoteWaitingStandby }),
		row(vip, "r4", "two", rollout.StateVerifying, nil),
		row(agent, "r5", "one", rollout.StateQueued, nil),
		row(agent, "r6", "two", rollout.StateSkipped, func(r *rollout.Row) { r.Reason, r.Scanner = rollout.ReasonOffline, "0.76.2" }),
		row(agent, "r7", "three", rollout.StateManual, func(r *rollout.Row) { r.Reason = "a_later_reason" }),
	)

	want := jsonValue(t, `{
		"run": {"id":"run-1","updateId":"up-1","state":"halted","from":"v0.5.0","to":"v0.5.1","startedBy":"admin",
			"startedAt":"2026-01-02T03:04:05Z","endedAt":null,"endedBy":null,"stoppedAt":"2026-01-02T03:06:05Z"},
		"rows": [
			{"id":"r1","kind":"proxy","environmentId":"env-a","environment":"Alpha","node":"one","state":"done","reason":"","note":"","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":true},
			{"id":"r2","kind":"proxy","environmentId":"env-a","environment":"Alpha","node":"two","state":"failed","reason":"not_ready","note":"","rollback":"done","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":false},
			{"id":"r3","kind":"keepalived","environmentId":"env-a","environment":"Alpha","node":"one","state":"updating","reason":"","note":"waiting_standby","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":false},
			{"id":"r4","kind":"keepalived","environmentId":"env-a","environment":"Alpha","node":"two","state":"verifying","reason":"","note":"","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":false},
			{"id":"r5","kind":"agent","environmentId":"env-gone","environment":"Gone","node":"one","state":"queued","reason":"","note":"","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":false},
			{"id":"r6","kind":"agent","environmentId":"env-gone","environment":"Gone","node":"two","state":"skipped","reason":"offline","note":"","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"0.76.2","servesTierplan":false},
			{"id":"r7","kind":"agent","environmentId":"env-gone","environment":"Gone","node":"three","state":"manual","reason":"a_later_reason","note":"","rollback":"","command":"","fromVersion":"v0.5.0","toVersion":"v0.5.1","scanner":"","servesTierplan":false}
		]}`)
	got := f.rolloutBody(t, cookie)
	if !reflect.DeepEqual(got, want) {
		text, _ := json.Marshal(got)
		t.Errorf("the progress is\n%s", text)
	}
	if again := f.rolloutBody(t, cookie); !reflect.DeepEqual(got, again) {
		t.Error("a second read differs")
	}

	f.addEnvironmentRow(t, "env-a")
	for name, c := range map[string]struct {
		req  authReq
		want int
	}{
		"no sign-in":           {authReq{}, http.StatusUnauthorized},
		"a viewer":             {authReq{cookie: f.asRoleOn(t, "roll-viewer", "env-a", "viewer").cookie}, http.StatusForbidden},
		"an environment admin": {authReq{cookie: f.asRoleOn(t, "roll-envadmin", "env-a", "admin").cookie}, http.StatusForbidden},
	} {
		c.req.method, c.req.path = http.MethodGet, rolloutPath
		rec := f.call(t, c.req)
		if rec.Code != c.want || strings.Contains(rec.Body.String(), "Alpha") {
			t.Errorf("%s: %d, want %d and no name of an environment", name, rec.Code, c.want)
		}
	}
}

func TestRolloutReadCommands(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://tierplan.example"})
	cookie, _ := f.signIn(t, "admin", false)
	for id, envType := range map[string]string{"env-swarm": "swarm", "env-host": "standalone"} {
		f.addEnvironmentRow(t, id)
		if _, err := f.st.Write.Exec(`UPDATE environments SET env_type = ? WHERE id = ?`, envType, id); err != nil {
			t.Fatal(err)
		}
	}

	const before = "registry.example/proxy:0.5.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	version := buildinfo.Get().Version
	params := agents.InstallParams{Endpoint: f.inst.AgentEndpoint(), Pin: settingsTestPin, ServerVersion: version}
	previous := agents.PreviousImageCommand(before, "tierplan-ingress")
	bySwarm := agents.ManualUpdateCommand(agents.EnvTypeSwarm, agents.AgentImage(version), params)
	byHost := agents.ManualUpdateCommand(agents.EnvTypeStandalone, agents.AgentImage(version), params)
	if previous == "" || bySwarm == "" || !strings.Contains(byHost, settingsTestPin) || params.Endpoint == "" {
		t.Fatalf("the fixture builds no command: %q %q %q", previous, bySwarm, byHost)
	}

	cases := []struct {
		id, envID string
		kind      rollout.Kind
		state     rollout.RowState
		rollback  rollout.Rollback
		service   string
		want      string
	}{
		{"not-done", "env-swarm", rollout.KindProxy, rollout.StateFailed, rollout.RolledBackNotDone, "tierplan-ingress", previous},
		{"not-done-agent", "env-swarm", rollout.KindAgent, rollout.StateFailed, rollout.RolledBackNotDone, "tierplan-ingress", previous},
		{"not-done-no-service", "env-host", rollout.KindProxy, rollout.StateFailed, rollout.RolledBackNotDone, "", ""},
		{"rolled-back", "env-swarm", rollout.KindProxy, rollout.StateFailed, rollout.RolledBackDone, "tierplan-ingress", ""},
		{"unchanged", "env-swarm", rollout.KindProxy, rollout.StateFailed, rollout.RolledBackUnchanged, "tierplan-ingress", ""},
		{"unknown", "env-swarm", rollout.KindProxy, rollout.StateFailed, rollout.RolledBackUnknown, "tierplan-ingress", ""},
		{"unanswered", "env-swarm", rollout.KindProxy, rollout.StateFailed, "", "tierplan-ingress", ""},
		{"skipped", "env-swarm", rollout.KindProxy, rollout.StateSkipped, rollout.RolledBackNotDone, "tierplan-ingress", ""},
		{"queued", "env-swarm", rollout.KindAgent, rollout.StateQueued, "", "tierplan-agent", ""},
		{"by-hand-swarm", "env-swarm", rollout.KindAgent, rollout.StateManual, "", "", bySwarm},
		{"by-hand-host", "env-host", rollout.KindAgent, rollout.StateManual, "", "", byHost},
		{"by-hand-removed", "env-gone", rollout.KindAgent, rollout.StateManual, "", "", ""},
		{"by-hand-proxy", "env-host", rollout.KindProxy, rollout.StateManual, "", "", ""},
	}
	var rows []rollout.Row
	for _, c := range cases {
		rows = append(rows, rollout.Row{
			ID: c.id, EnvID: c.envID, Kind: c.kind, NodeID: c.id, State: c.state, Rollback: c.rollback, ServiceName: c.service,
			FromImage: before, ToImage: "registry.example/proxy:0.5.1",
		})
	}
	f.seedRollout(t, rollout.Run{ID: "run-1", UpdateID: "up-1", ToVersion: "v0.5.1", State: rollout.RunHalted, CreatedAt: rolloutStarted}, rows...)

	raw, err := json.Marshal(f.rolloutBody(t, cookie))
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Rows []struct{ ID, Command string }
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range body.Rows {
		got[r.ID] = r.Command
	}
	for _, c := range cases {
		if command, there := got[c.id]; !there || command != c.want {
			t.Errorf("%s: the command is %q, want %q", c.id, command, c.want)
		}
	}
}
