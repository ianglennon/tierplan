// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// TestRolloutWarningActor: the item function asks who is calling itself, as the other instance items do. The route asks
// settings.read, which only an instance admin holds, so no request to it can show that the function does (T-54-59).
func TestRolloutWarningActor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	for id, admin := range map[string][2]int{"root": {1, 0}, "rootoff": {1, 1}, "outsider": {0, 0}} {
		if _, err := st.Write.ExecContext(ctx,
			`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at, instance_admin, disabled) VALUES (?, ?, 'x', 1, 1, 1, ?, ?)`,
			id, id, admin[0], admin[1]); err != nil {
			t.Fatal(err)
		}
	}
	runs := rollout.NewStore(st)
	if err := runs.InTx(ctx, func(tx *sql.Tx) error {
		if err := runs.InsertRun(ctx, tx, rollout.Run{ID: "run-1", UpdateID: "up-1", ToVersion: "v0.5.1", State: rollout.RunHalted}); err != nil {
			return err
		}
		return runs.InsertRow(ctx, tx, rollout.Row{
			ID: "r1", RunID: "run-1", Ordinal: 1, EnvID: "env-a", EnvName: "Alpha", Kind: rollout.KindProxy, State: rollout.StateFailed,
		})
	}); err != nil {
		t.Fatal(err)
	}
	d := AccountDeps{Store: st, Checker: rbac.NewChecker(st), Log: slog.New(slog.DiscardHandler)}

	type probeOutput struct{ Body WarningsBody }
	r := httpx.New(httpx.Options{Authenticator: headerAuth{}, Logger: slog.New(slog.DiscardHandler)})
	httpx.Register(r, huma.Operation{OperationID: "rolloutProbe", Method: http.MethodGet, Path: "/probe"}, rbac.Public,
		func(ctx context.Context, _ *struct{}) (*probeOutput, error) {
			items, err := rolloutItems(ctx, d)
			return &probeOutput{Body: WarningsBody{Items: items}}, err
		})
	h := r.Handler()

	for _, c := range []struct {
		name, user, token string
		items             int
	}{
		{name: "an instance admin", user: "root", items: 1},
		{name: "a disabled instance admin", user: "rootoff"},
		{name: "a user with no role", user: "outsider"},
		{name: "a user that is not there", user: "nobody"},
		{name: "a token of an instance admin", user: "root", token: "t1"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/probe", nil)
		req.Header.Set("X-Probe-User", c.user)
		if c.token != "" {
			req.Header.Set("X-Probe-Token", c.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var got WarningsBody
		if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if len(got.Items) != c.items {
			t.Errorf("%s was given %d items, want %d", c.name, len(got.Items), c.items)
		}
	}
}
