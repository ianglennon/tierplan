// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The bell's items of a rollout and their dismissal (Phase 54, FLEET-01, FLEET-02; D-33).

const (
	rolloutDismissPath = rolloutPath + "/dismiss"
	// unreadRollout is what the server logs when it cannot read the rollout for the bell.
	unreadRollout = "warnings: read the update of the proxies and agents"
)

var (
	rolloutHaltedAt = time.Date(2027, 1, 2, 10, 20, 0, 0, time.UTC)
	rolloutEndedAt  = time.Date(2027, 1, 2, 10, 30, 0, 0, time.UTC)
)

// bellRun is run-1, the rollout of the update up-1 from v0.5.0 to v0.5.1, in state.
func bellRun(state rollout.RunState) rollout.Run {
	run := rollout.Run{
		ID: "run-1", UpdateID: "up-1", ActorID: "id-admin", ActorName: "admin", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		State: state, CreatedAt: rolloutStarted, StartedAt: rolloutStarted, UpdatedAt: rolloutEndedAt,
	}
	switch state {
	case rollout.RunHalted:
		run.HaltedAt = rolloutHaltedAt
	case rollout.RunDone, rollout.RunFailed, rollout.RunSuperseded:
		run.EndedAt = rolloutEndedAt
	case rollout.RunEnded:
		run.HaltedAt, run.EndedAt, run.EndedBy = rolloutHaltedAt, rolloutEndedAt, "bob"
	}
	return run
}

// bellRow is one node of env, whose name is the capital of its ID's last word.
func bellRow(id, env string, kind rollout.Kind, state rollout.RowState, reason rollout.Reason) rollout.Row {
	name := strings.TrimPrefix(env, "env-")
	return rollout.Row{
		ID: id, EnvID: env, EnvName: strings.ToUpper(name[:1]) + name[1:], Kind: kind, NodeID: "node-" + id,
		NodeName: "host-" + id, State: state, Reason: reason, FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		FromImage: "ghcr.io/ianglennon/tierplan-proxy:0.5.0",
	}
}

// bellItems are the items of the bell whose ID begins with rollout_, as raw JSON.
func (f *authFixture) bellItems(t *testing.T, cookie string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, it := range f.rawBell(t, cookie) {
		if id, _ := it["id"].(string); strings.HasPrefix(id, "rollout_") {
			out = append(out, it)
		}
	}
	return out
}

// rawBell are the items of GET /api/warnings as JSON values.
func (f *authFixture) rawBell(t *testing.T, cookie string) []map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/warnings", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", rec.Code, rec.Body)
	}
	items, _ := jsonValue(t, rec.Body.String())["items"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			t.Fatalf("an item of the bell is %v", it)
		}
		out = append(out, m)
	}
	return out
}

// bellIDs are the IDs of the items, in the bell's order.
func (f *authFixture) bellIDs(t *testing.T, cookie string) []string {
	t.Helper()
	var ids []string
	for _, it := range f.rawBell(t, cookie) {
		id, _ := it["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// The whole of each item is compared: no node name, reason, command, image reference or text of a log is in one (D-33).
func TestRolloutWarnings(t *testing.T) {
	t.Parallel()

	row := bellRow
	failed := rollout.StateFailed
	done, skipped, manual, queued := rollout.StateDone, rollout.StateSkipped, rollout.StateManual, rollout.StateQueued
	proxy, vip, agent := rollout.KindProxy, rollout.KindKeepalived, rollout.KindAgent

	for _, tc := range []struct {
		name string
		run  rollout.Run
		rows []rollout.Row
		want string // the one item as JSON, or empty for none
	}{
		{
			name: "stopped in one environment", run: bellRun(rollout.RunHalted),
			rows: []rollout.Row{
				row("r1", "env-alpha", proxy, failed, rollout.ReasonNotReady),
				row("r2", "env-alpha", proxy, failed, rollout.ReasonNotStarted),
				row("r3", "env-beta", proxy, queued, ""),
			},
			want: `{"id":"rollout_stopped","since":"2027-01-02T10:20:00Z","rollout":{"to":"v0.5.1","environments":["Alpha"],"count":1}}`,
		},
		{
			// The page's order: the proxies and virtual IPs, then the agents, each with its environments as the rows first
			// name them. A row added when a stage opened has a higher ordinal than its environment's place.
			name: "stopped in three environments", run: bellRun(rollout.RunHalted),
			rows: []rollout.Row{
				row("r1", "env-charlie", proxy, done, ""),
				row("r2", "env-alpha", proxy, failed, rollout.ReasonNotReady),
				row("r3", "env-alpha", vip, failed, rollout.ReasonNoStandby),
				row("r4", "env-echo", proxy, skipped, rollout.ReasonAfterFailure),
				row("r5", "env-bravo", agent, failed, rollout.ReasonTimeout),
				row("r6", "env-charlie", vip, failed, rollout.ReasonTimeout),
			},
			want: `{"id":"rollout_stopped","since":"2027-01-02T10:20:00Z","rollout":{"to":"v0.5.1","environments":["Charlie","Alpha","Bravo"],"count":3}}`,
		},
		{
			name: "finished with everything updated", run: bellRun(rollout.RunDone),
			rows: []rollout.Row{row("r1", "env-alpha", proxy, done, ""), row("r2", "env-alpha", agent, done, "")},
			want: `{"id":"rollout_finished","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","notUpdated":0,"needsAttention":false}}`,
		},
		{
			name: "finished with nothing listed", run: bellRun(rollout.RunDone),
			want: `{"id":"rollout_finished","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","notUpdated":0,"needsAttention":false}}`,
		},
		{
			// A part is an environment's proxy, virtual IP or agents, however many nodes it has.
			name: "finished with only offline and switched-off parts left", run: bellRun(rollout.RunDone),
			rows: []rollout.Row{
				row("r1", "env-alpha", agent, skipped, rollout.ReasonOffline),
				row("r2", "env-alpha", agent, skipped, rollout.ReasonOffline),
				row("r3", "env-bravo", agent, skipped, rollout.ReasonAutoOff),
				row("r4", "env-bravo", proxy, done, ""),
			},
			want: `{"id":"rollout_finished","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","notUpdated":2,"needsAttention":false}}`,
		},
		{
			name: "finished with something to do by hand", run: bellRun(rollout.RunDone),
			rows: []rollout.Row{
				row("r1", "env-alpha", agent, manual, rollout.ReasonTooOld),
				row("r2", "env-alpha", agent, done, ""),
			},
			want: `{"id":"rollout_finished","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","notUpdated":1,"needsAttention":true}}`,
		},
		{
			name: "finished with a part skipped after a failure", run: bellRun(rollout.RunDone),
			rows: []rollout.Row{
				row("r1", "env-alpha", proxy, skipped, rollout.ReasonAfterFailure),
				row("r2", "env-alpha", vip, skipped, rollout.ReasonAfterFailure),
			},
			want: `{"id":"rollout_finished","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","notUpdated":2,"needsAttention":true}}`,
		},
		{
			name: "ended", run: bellRun(rollout.RunEnded),
			rows: []rollout.Row{row("r1", "env-alpha", proxy, failed, rollout.ReasonNotReady)},
			want: `{"id":"rollout_ended","since":"2027-01-02T10:30:00Z","rollout":{"runId":"run-1","to":"v0.5.1","endedBy":"bob"}}`,
		},
		{
			name: "running with a failure", run: bellRun(rollout.RunRunning),
			rows: []rollout.Row{row("r1", "env-alpha", proxy, failed, rollout.ReasonNotReady)},
		},
		{name: "in the server's step", run: bellRun(rollout.RunServer), rows: []rollout.Row{row("r1", "env-alpha", proxy, queued, "")}},
		{name: "failed at the server's step", run: bellRun(rollout.RunFailed)},
		{name: "superseded", run: bellRun(rollout.RunSuperseded), rows: []rollout.Row{row("r1", "env-alpha", proxy, failed, "")}},
		{name: "a state of a newer version", run: func() rollout.Run {
			run := bellRun(rollout.RunDone)
			run.State = "paused"
			return run
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, _ := f.signIn(t, "admin", false)
			if tc.run.State == "paused" {
				// The database takes only the states of this version; a newer one would have changed that too.
				if _, err := f.st.Write.Exec(`PRAGMA ignore_check_constraints = ON`); err != nil {
					t.Fatal(err)
				}
			}
			f.seedRollout(t, tc.run, tc.rows...)
			got := f.bellItems(t, cookie)
			if tc.want == "" {
				if len(got) != 0 {
					t.Errorf("the bell has %v, want no item of the rollout", got)
				}
				return
			}
			if want := []map[string]any{jsonValue(t, tc.want)}; !reflect.DeepEqual(got, want) {
				t.Errorf("the bell has %v, want %v", got, want)
			}
		})
	}

	t.Run("without a rollout there is none", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		if got := f.bellItems(t, cookie); len(got) != 0 {
			t.Errorf("the bell has %v", got)
		}
	})

	t.Run("a person who is no instance admin is told nothing", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "nobody", false)
		cookie, _ := f.signIn(t, "nobody", false)
		f.seedRollout(t, bellRun(rollout.RunHalted), row("r1", "env-alpha", proxy, failed, rollout.ReasonNotReady))
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/warnings", cookie: cookie})
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "Alpha") {
			t.Errorf("%d %s, want a refusal that names no environment", rec.Code, rec.Body)
		}
	})

	t.Run("a rollout that cannot be read is logged and takes nothing else away", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		f.releaseNotice = func(context.Context) (string, error) { return "v0.6.0", nil }
		f.h = f.build(t)
		f.seedRollout(t, bellRun(rollout.RunHalted), row("r1", "env-alpha", proxy, failed, rollout.ReasonNotReady))
		if _, err := f.st.Write.Exec(`ALTER TABLE rollout_components RENAME TO rollout_components_gone`); err != nil {
			t.Fatal(err)
		}
		if got := f.bellIDs(t, cookie); !slices.Equal(got, []string{"release_available"}) {
			t.Errorf("the items are %v", got)
		}
		if n := strings.Count(f.logs.String(), unreadRollout); n != 1 {
			t.Errorf("the failed read was logged %d times, want once: %s", n, f.logs.String())
		}
	})
}

// A finished or ended rollout takes the place of the item that says TierPlan was updated (UI-SPEC section 4).
func TestOneUpdateOneEntry(t *testing.T) {
	t.Parallel()

	other := func(state rollout.RunState) rollout.Run {
		run := bellRun(state)
		run.UpdateID = "up-0"
		return run
	}
	for _, tc := range []struct {
		name    string
		outcome selfupdatewire.Outcome
		run     rollout.Run
		want    []string
	}{
		{"in the server's step", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunServer), []string{"update_outcome"}},
		{"running", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunRunning), []string{"update_outcome"}},
		{"stopped", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunHalted), []string{"rollout_stopped", "update_outcome"}},
		{"superseded", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunSuperseded), []string{"update_outcome"}},
		{"finished", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunDone), []string{"rollout_finished"}},
		{"ended", selfupdatewire.OutcomeUpdated, bellRun(rollout.RunEnded), []string{"rollout_ended"}},
		// The entry of an update that the rollout is not of stays.
		{"another update's finished", selfupdatewire.OutcomeUpdated, other(rollout.RunDone), []string{"rollout_finished", "update_outcome"}},
		// An update that did not work is told, whatever a rollout says.
		{"rolled back", selfupdatewire.OutcomeRolledBack, bellRun(rollout.RunDone), []string{"rollout_finished", "update_outcome"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, _ := f.signIn(t, "admin", false)
			deliver(t, f.updateRecords(t), updateResult("up-1", tc.outcome))
			f.seedRollout(t, tc.run, bellRow("r1", "env-alpha", rollout.KindProxy, rollout.StateDone, ""))
			if got := f.bellIDs(t, cookie); !slices.Equal(got, tc.want) {
				t.Errorf("the items are %v, want %v", got, tc.want)
			}
		})
	}

	for _, state := range []rollout.RunState{rollout.RunDone, rollout.RunEnded} {
		t.Run("after the dismissal of one that is "+string(state), func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, csrf := f.signIn(t, "admin", false)
			deliver(t, f.updateRecords(t), updateResult("up-1", selfupdatewire.OutcomeUpdated))
			f.seedRollout(t, bellRun(state))
			rec := f.call(t, authReq{
				method: http.MethodPost, path: rolloutDismissPath, cookie: cookie, csrf: csrf, body: `{"runId":"run-1"}`,
			})
			if rec.Code != http.StatusNoContent {
				t.Fatalf("dismiss: %d %s", rec.Code, rec.Body)
			}
			if got := f.bellIDs(t, cookie); len(got) != 0 {
				t.Errorf("the items are %v, want none", got)
			}
		})
	}
}

func TestDismissRollout(t *testing.T) {
	t.Parallel()

	type fix struct {
		*authFixture
		cookie, csrf string
	}
	start := func(t *testing.T, run rollout.Run) fix {
		t.Helper()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.seedRollout(t, run, bellRow("r1", "env-alpha", rollout.KindProxy, rollout.StateFailed, rollout.ReasonNotReady))
		return fix{f, cookie, csrf}
	}
	send := func(t *testing.T, f fix, req authReq) (int, string) {
		t.Helper()
		req.method, req.path = http.MethodPost, rolloutDismissPath
		rec := f.call(t, req)
		if rec.Code == http.StatusNoContent {
			return rec.Code, ""
		}
		return rec.Code, problemType(t, rec)
	}
	admin := func(f fix, body string) authReq { return authReq{cookie: f.cookie, csrf: f.csrf, body: body} }

	for _, state := range []rollout.RunState{rollout.RunDone, rollout.RunEnded} {
		t.Run(string(state)+" is dismissed for every admin, also twice", func(t *testing.T) {
			t.Parallel()
			f := start(t, bellRun(state))
			f.addUser(t, "admin2", true)
			cookie2, csrf2 := f.signIn(t, "admin2", false)
			if got := f.bellItems(t, cookie2); len(got) != 1 {
				t.Fatalf("before the dismissal the second admin has %v", got)
			}
			// No password is asked for.
			if code, typ := send(t, f, admin(f, `{"runId":"run-1"}`)); code != http.StatusNoContent {
				t.Fatalf("dismiss: %d %q, want 204", code, typ)
			}
			for name, c := range map[string]string{"the one who dismissed": f.cookie, "another admin": cookie2} {
				if got := f.bellItems(t, c); len(got) != 0 {
					t.Errorf("%s still has %v", name, got)
				}
			}
			second := authReq{cookie: cookie2, csrf: csrf2, body: `{"runId":"run-1"}`}
			if code, typ := send(t, f, second); code != http.StatusNoContent {
				t.Errorf("a second dismissal: %d %q, want 204", code, typ)
			}
			want := []string{"id-admin rollout_notice run-1", "id-admin2 rollout_notice run-1"}
			if got := f.acknowledgements(t); !slices.Equal(got, want) {
				t.Errorf("audit = %v, want %v", got, want)
			}
		})
	}

	t.Run("a run that is not the one that is shown, or not closed, is not dismissed", func(t *testing.T) {
		t.Parallel()
		refused := func(t *testing.T, f fix, body string) {
			t.Helper()
			if code, typ := send(t, f, admin(f, body)); code != http.StatusConflict || typ != "rollout_moved_on" {
				t.Errorf("%s: %d %q, want 409 rollout_moved_on", body, code, typ)
			}
			if got := f.acknowledgements(t); len(got) != 0 {
				t.Errorf("a refused dismissal was audited: %v", got)
			}
		}
		for _, state := range []rollout.RunState{rollout.RunHalted, rollout.RunRunning, rollout.RunServer, rollout.RunFailed, rollout.RunSuperseded} {
			f := start(t, bellRun(state))
			refused(t, f, `{"runId":"run-1"}`)
		}
		f := start(t, bellRun(rollout.RunDone))
		refused(t, f, `{"runId":"run-0"}`)
		// A page that still shows the old notice does not take the newer one away.
		newer := bellRun(rollout.RunDone)
		newer.ID, newer.UpdateID, newer.CreatedAt = "run-2", "up-2", rolloutStarted.Add(time.Hour)
		f.seedRollout(t, newer)
		refused(t, f, `{"runId":"run-1"}`)
		if got := f.bellItems(t, f.cookie); len(got) != 1 {
			t.Errorf("after the refusals the bell has %v", got)
		}
	})

	t.Run("nobody else may, and no token", func(t *testing.T) {
		t.Parallel()
		f := start(t, bellRun(rollout.RunDone))
		f.addUser(t, "nobody", false)
		nobody, nobodyCSRF := f.signIn(t, "nobody", false)
		_, token := mintModeToken(t, f.authFixture, "admin", "write")
		body := `{"runId":"run-1"}`
		for name, req := range map[string]authReq{
			"no session":    {body: body},
			"no CSRF token": {cookie: f.cookie, body: body},
			"not an admin":  {cookie: nobody, csrf: nobodyCSRF, body: body},
		} {
			if code, typ := send(t, f, req); code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Errorf("%s: %d %q, want a refusal", name, code, typ)
			}
		}
		bearer := authReq{headers: map[string]string{"Authorization": "Bearer " + token}, body: body}
		if code, typ := send(t, f, bearer); code != http.StatusForbidden || typ != "token_not_permitted" {
			t.Errorf("an admin's token: %d %q, want 403 token_not_permitted", code, typ)
		}
		// The body is the run alone, of a bounded length.
		for _, b := range []string{`{}`, `{"runId":"run-1","currentPassword":"x"}`, `{"runId":"` + strings.Repeat("r", 65) + `"}`} {
			if code, typ := send(t, f, admin(f, b)); code != http.StatusUnprocessableEntity {
				t.Errorf("%.60s: %d %q, want 422", b, code, typ)
			}
		}
		if got := f.bellItems(t, f.cookie); len(got) != 1 {
			t.Errorf("after the refusals the bell has %v", got)
		}
		if got := f.acknowledgements(t); len(got) != 0 {
			t.Errorf("a refused dismissal was audited: %v", got)
		}
	})

	t.Run("an audit entry that cannot be written dismisses nothing", func(t *testing.T) {
		t.Parallel()
		f := start(t, bellRun(rollout.RunDone))
		if _, err := f.st.Write.Exec(`CREATE TRIGGER no_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'no audit'); END`); err != nil {
			t.Fatal(err)
		}
		if code, typ := send(t, f, admin(f, `{"runId":"run-1"}`)); code != http.StatusInternalServerError {
			t.Errorf("dismiss: %d %q, want 500", code, typ)
		}
		if got := f.bellItems(t, f.cookie); len(got) != 1 {
			t.Errorf("the bell has %v, want the item still there", got)
		}
	})
}
