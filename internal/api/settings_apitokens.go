// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// problemAPITokensLocked is the 409 every write to the switch answers with while
// TIERPLAN_API_TOKENS fixes it (D-11, AM-01).
const problemAPITokensLocked = "api_tokens_locked"

// APITokenSettingsBody is the server-wide API token switch (D-11).
type APITokenSettingsBody struct {
	Enabled       bool   `json:"enabled" doc:"Whether API tokens work now: TIERPLAN_API_TOKENS when it is set, otherwise the stored choice. While false every token is refused with 403 api_tokens_disabled"`
	StoredEnabled bool   `json:"storedEnabled" doc:"The choice kept in the database, which TIERPLAN_API_TOKENS overrides without changing and which comes back when the variable is removed"`
	Locked        bool   `json:"locked" doc:"True while the TIERPLAN_API_TOKENS environment variable fixes the switch"`
	LockVar       string `json:"lockVar,omitempty" doc:"The environment variable that fixes the switch; left out when it is not locked"`
}

// APITokenSettingsOutput wraps APITokenSettingsBody for huma.
type APITokenSettingsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         APITokenSettingsBody
}

// UpdateAPITokenSettingsInput turns API tokens on or off.
type UpdateAPITokenSettingsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Enabled bool `json:"enabled" required:"true" doc:"True to let API tokens work, false to refuse every token"`
	}
}

// RegisterAPITokenSettings registers GET and PUT /api/settings/api-tokens: the
// server-wide switch for personal API tokens (D-11). Both routes need a global
// settings permission, which no token ever holds, so a token cannot change the
// switch. The bearer reads the switch from memory on every request.
func RegisterAPITokenSettings(r *httpx.Router, d SettingsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	current := func() APITokenSettingsBody {
		b := APITokenSettingsBody{
			Enabled:       d.Instance.APITokensEnabled(),
			StoredEnabled: d.Instance.APITokensStored(),
			Locked:        d.Instance.APITokensLocked(),
		}
		if b.Locked {
			b.LockVar = config.EnvAPITokens
		}
		return b
	}
	// The stored value and the cache must change together, one writer at a time.
	var mu sync.Mutex

	httpx.Register(r, huma.Operation{
		OperationID: "getAPITokenSettings",
		Method:      http.MethodGet,
		Path:        "/api/settings/api-tokens",
		Summary:     "Get the API token switch",
		Description: "enabled is whether API tokens work now. storedEnabled is the choice in the database, which " + config.EnvAPITokens +
			" overrides without changing. locked is true while that variable fixes the switch and lockVar names it. Needs settings.read.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(_ context.Context, _ *struct{}) (*APITokenSettingsOutput, error) {
		return &APITokenSettingsOutput{CacheControl: "no-store", Body: current()}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateAPITokenSettings",
		Method:      http.MethodPut,
		Path:        "/api/settings/api-tokens",
		Summary:     "Turn API tokens on or off",
		Description: "While off, every API token is refused with 403 api_tokens_disabled on its next request and open token streams end at their next recheck. " +
			"Tokens are kept and work again when the switch is turned back on. Takes effect at once. A request for the value already stored answers 200 and is not audited. " +
			"Each change is audited as settings.updated with api_access_from and api_access_to (on or off). " +
			"While " + config.EnvAPITokens + " fixes the switch every write is refused with 409 " + problemAPITokensLocked +
			", the fixed value included, and nothing is stored or audited. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UpdateAPITokenSettingsInput) (*APITokenSettingsOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		fail := func(what string, err error) error {
			d.Log.Error("api token settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		mu.Lock()
		defer mu.Unlock()

		// Before any comparison, store or audit: the lock refuses every write, the fixed value
		// included (AM-01). This deliberately differs from the HSTS switch, which accepts an echo.
		if d.Instance.APITokensLocked() {
			return nil, httpx.Problem(http.StatusConflict, problemAPITokensLocked, "Set by the "+config.EnvAPITokens+" environment variable.")
		}
		before := d.Instance.APITokensStored()
		if in.Body.Enabled == before {
			return &APITokenSettingsOutput{CacheControl: "no-store", Body: current()}, nil
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		if err := d.Instance.SetAPITokensTx(ctx, tx, d.Store.Q, in.Body.Enabled); err != nil {
			return nil, fail("store the switch", err)
		}
		// The keys must not contain the word token: the audit writer rejects keys that name a secret.
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionSettingsUpdated, TargetType: targetSettings, TargetID: targetSettings,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
			Details: map[string]string{"api_access_from": onOff(before), "api_access_to": onOff(in.Body.Enabled)},
		}); err != nil {
			return nil, fail("audit the switch", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fail("commit", err)
		}
		d.Instance.ApplyAPITokens(in.Body.Enabled)
		return &APITokenSettingsOutput{CacheControl: "no-store", Body: current()}, nil
	})
}
