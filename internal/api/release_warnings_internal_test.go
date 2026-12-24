// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestReleaseWarningActor: the item function asks who is calling itself, as the other instance items do. The route asks
// settings.read, which only an instance admin holds, so no request to it can show that the function does: it is asked
// here through a route that lets anyone in.
func TestReleaseWarningActor(t *testing.T) {
	t.Parallel()
	d := AccountDeps{
		Checker:       jobsVisibilityFixture(t).Checker,
		ReleaseNotice: func(context.Context) (string, error) { return "v0.6.0", nil },
		Log:           slog.New(slog.DiscardHandler),
	}
	type probeOutput struct{ Body WarningsBody }
	r := httpx.New(httpx.Options{Authenticator: headerAuth{}, Logger: slog.New(slog.DiscardHandler)})
	httpx.Register(r, huma.Operation{OperationID: "releaseProbe", Method: http.MethodGet, Path: "/probe"}, rbac.Public,
		func(ctx context.Context, _ *struct{}) (*probeOutput, error) {
			items, err := releaseItems(ctx, d)
			return &probeOutput{Body: WarningsBody{Items: items}}, err
		})
	h := r.Handler()

	for _, c := range []struct {
		name, user, token string
		items             int
	}{
		{name: "an instance admin", user: "root", items: 1},
		{name: "a disabled instance admin", user: "rootoff"},
		{name: "an environment admin", user: "envadmin"},
		{name: "an operator", user: "owner"},
		{name: "a viewer", user: "viewer"},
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
