// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The decisions about a halted rollout are for a person at a browser, on a server that is not being updated: no API
// token, no request of another site and no held server takes one (T-54-55, T-54-56). What each decision does is
// internal/api's to test; here the session, the token and the hold are the server's own.
func TestRolloutActionsNeedASession(t *testing.T) {
	setServerVersion(t, "v0.5.1")
	srv := buildOn(t, dataDir(t), emptyEngine(t))
	ts := serve(t, srv)
	cookie, csrf := signInAdmin(t, srv, ts)

	// A write token of the same instance admin, for every environment: the most that a token can be.
	token, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
	check(t, err)
	check(t, srv.Store().Q.InsertAPIToken(testsupport.Context(t), sqlc.InsertAPITokenParams{
		ID: "token-1", OwnerID: "u1", Name: "script", Hash: auth.HashToken(token), Hint: auth.TokenHint(token),
		Mode: "write", EnvScope: "all", CreatedAt: time.Now().UnixNano(), CreatedBy: "u1",
	}))

	// Three failed parts, so that each of the three decisions can be taken in turn.
	failed := func(id string, kind rollout.Kind) rollout.Row {
		return rollout.Row{ID: id, EnvID: "env-a", EnvName: "Alpha", Kind: kind, NodeID: id, State: rollout.StateFailed, Reason: rollout.ReasonNotReady}
	}
	seedRollout(t, srv.Store(), rollout.Run{ID: "run-1", UpdateID: "up-1", FromVersion: "v0.5.0", ToVersion: "v0.5.1", State: rollout.RunHalted},
		failed("r1", rollout.KindProxy), failed("r2", rollout.KindKeepalived), failed("r3", rollout.KindAgent))

	// stored is the state of the run and of its rows.
	stored := func() []string {
		t.Helper()
		v, err := rollout.NewStore(srv.Store()).Current(testsupport.Context(t))
		check(t, err)
		out := []string{string(v.Run.State)}
		for _, r := range v.Rows {
			out = append(out, r.ID+" "+string(r.State))
		}
		return out
	}
	// decisions are the audit entries of the three actions.
	decisions := func() (n int) {
		t.Helper()
		check(t, srv.Store().Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action IN (?, ?, ?)`,
			audit.ActionRolloutRetried, audit.ActionRolloutSkipped, audit.ActionRolloutEnded).Scan(&n))
		return n
	}
	halted := []string{"halted", "r1 failed", "r2 failed", "r3 failed"}

	actions := []struct{ path, row string }{{"retry", "r1"}, {"skip", "r2"}, {"end", ""}}
	post := func(who caller, path, row string) answer {
		t.Helper()
		members := map[string]string{"runId": "run-1", "currentPassword": ownPassword}
		if row != "" {
			members["rowId"] = row
		}
		body, err := json.Marshal(members)
		check(t, err)
		return send(t, ts.Client(), http.MethodPost, ts.URL+"/api/settings/self-update/rollout/"+path, who, string(body))
	}
	session := caller{cookie: cookie, csrf: csrf}
	refused := func(what, path, row string, who caller, code int, problem string) {
		t.Helper()
		a := post(who, path, row)
		if typ, _ := a.problem(t); a.code != code || typ != problem {
			t.Errorf("%s, %s: %d %s, want %d %q", path, what, a.code, a.body, code, problem)
		}
	}

	// The token is a good one: what refuses it below is the route.
	if a := send(t, ts.Client(), http.MethodGet, ts.URL+"/api/me", caller{token: token}, ""); a.code != http.StatusOK {
		t.Fatalf("the token is not taken at all: %d %s", a.code, a.body)
	}
	for _, c := range actions {
		refused("with a token", c.path, c.row, caller{token: token}, http.StatusForbidden, "token_not_permitted")
		refused("without the CSRF header", c.path, c.row, caller{cookie: cookie}, http.StatusForbidden, "csrf_failed")
	}
	srv.hold.Begin()
	for _, c := range actions {
		refused("while changes are held", c.path, c.row, session, http.StatusServiceUnavailable, httpx.ProblemUpdating)
	}
	srv.hold.Lift()
	if got := stored(); !slices.Equal(got, halted) {
		t.Errorf("after the refused requests the rollout is %q, want %q", got, halted)
	}
	if n := decisions(); n != 0 {
		t.Errorf("%d audit entries of a decision after requests that never reached one", n)
	}

	// The same requests from the session alone are taken, so nothing else was wrong with them.
	for _, c := range actions {
		if a := post(session, c.path, c.row); a.code != http.StatusNoContent {
			t.Fatalf("%s from the session: %d %s, want 204", c.path, a.code, a.body)
		}
	}
	if got, want := stored(), []string{"ended", "r1 queued", "r2 skipped", "r3 failed"}; !slices.Equal(got, want) {
		t.Errorf("after the decisions the rollout is %q, want %q", got, want)
	}
	if n := decisions(); n != 3 {
		t.Errorf("%d audit entries of three decisions", n)
	}
}
