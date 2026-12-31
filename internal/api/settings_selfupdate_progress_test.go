// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
)

// The field progress of GET /api/settings/self-update (Phase 54): whether an update of TierPlan is on record beside the
// server's own, for those who may start one (D-31).

const selfUpdateStatePath = "/api/settings/self-update"

// stateFixture is a server that holds nothing yet. Its admin is signed in. With readsOnly, the settings routes' own
// question whether the caller may update TierPlan is answered no, while the route still admits them: a person who holds
// settings.read and not self_update.manage. Both are an instance admin's today, so no role gives that.
func stateFixture(t *testing.T, readsOnly bool) (f *authFixture, cookie string) {
	t.Helper()
	f = newAuthFixture(t, config.Config{})
	f.updateFiles = exchange.Open(t.TempDir())
	f.hold = httpx.NewHold()
	if readsOnly {
		registry := slices.DeleteFunc(rbac.DefaultRegistry(), func(p rbac.Permission) bool { return p.Name == rbac.PermSelfUpdateManage })
		f.settingsChecker = rbac.NewChecker(f.st, rbac.WithRegistry(registry))
	}
	f.h = f.build(t)
	cookie, _ = f.signIn(t, "admin", false)
	return f, cookie
}

// stateAnswer is the answer of the state of updates, as it was sent and as JSON values.
func (f *authFixture) stateAnswer(t *testing.T, cookie string) (string, map[string]any) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: selfUpdateStatePath, cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("the state of updates: %d %s", rec.Code, rec.Body)
	}
	var b map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode the state of updates: %v", err)
	}
	return rec.Body.String(), b
}

func TestSelfUpdateStateProgress(t *testing.T) {
	t.Parallel()
	row := rollout.Row{
		ID: "r1", EnvID: "env-a", EnvName: "Alpha", Kind: rollout.KindAgent, NodeID: "n1", NodeName: "one",
		State: rollout.StateQueued, FromVersion: "v0.5.0", ToVersion: "v0.5.1",
	}
	for _, c := range []struct {
		state   rollout.RunState
		rows    []rollout.Row
		hasRows bool
	}{
		// The server's own update is under way, and nothing is listed yet.
		{rollout.RunServer, nil, false},
		{rollout.RunRunning, []rollout.Row{row}, true},
		{rollout.RunHalted, []rollout.Row{row}, true},
		{rollout.RunDone, []rollout.Row{row}, true},
	} {
		t.Run(string(c.state), func(t *testing.T) {
			t.Parallel()
			run := rollout.Run{
				ID: "run-1", UpdateID: "up-1", ActorName: "admin", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
				State: c.state, CreatedAt: rolloutStarted, UpdatedAt: rolloutStarted,
			}
			want := map[string]any{"state": string(c.state), "hasRows": c.hasRows, "to": "v0.5.1"}

			f, cookie := stateFixture(t, false)
			if _, got := f.stateAnswer(t, cookie); got["progress"] != nil {
				t.Errorf("without a run: progress = %v, want no field", got["progress"])
			} else if _, there := got["progress"]; there {
				t.Error("without a run the answer has the field progress")
			}
			f.seedRollout(t, run, c.rows...)
			if _, got := f.stateAnswer(t, cookie); !reflect.DeepEqual(got["progress"], want) {
				t.Errorf("progress = %v, want %v", got["progress"], want)
			}
			// It comes from the database, so a server that holds every change tells it too.
			f.hold.Begin()
			if _, got := f.stateAnswer(t, cookie); !reflect.DeepEqual(got["progress"], want) {
				t.Errorf("while held: progress = %v, want %v", got["progress"], want)
			}

			// A person who may not start an update is told nothing of the run, neither that there is one.
			f, cookie = stateFixture(t, true)
			before, _ := f.stateAnswer(t, cookie)
			f.seedRollout(t, run, c.rows...)
			after, got := f.stateAnswer(t, cookie)
			if _, there := got["progress"]; there {
				t.Errorf("a person who may only read the settings is told progress = %v", got["progress"])
			}
			if before != after {
				t.Errorf("the answer to a person who may only read the settings tells of the run:\nwithout %s\nwith    %s", before, after)
			}
		})
	}
}

// TestSelfUpdateProgressUnread: a rollout that cannot be read is left out, as in the bell, and does not take the state of
// the server's own update with it.
func TestSelfUpdateProgressUnread(t *testing.T) {
	t.Parallel()
	f, cookie := stateFixture(t, false)
	before, _ := f.stateAnswer(t, cookie)
	if _, err := f.st.Write.Exec(`ALTER TABLE rollout_runs RENAME TO unread`); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.stateAnswer(t, cookie); after != before {
		t.Errorf("the answer is %s, want %s", after, before)
	}
}
