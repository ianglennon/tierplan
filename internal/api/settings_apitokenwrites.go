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

// problemAPITokenWritesLocked is the 409 every write to the switch answers with while
// TIERPLAN_API_TOKEN_WRITES fixes it (D-14).
const problemAPITokenWritesLocked = "api_token_writes_locked" //nolint:gosec // G101: a problem type, not a credential

// APITokenWriteSettingsBody is the server-wide write-tokens switch (D-14).
type APITokenWriteSettingsBody struct {
	Enabled       bool   `json:"enabled" doc:"Whether read-write API tokens may write now: TIERPLAN_API_TOKEN_WRITES when it is set, otherwise the stored choice. While false read-write tokens act as read-only and their writes are refused with 403 api_writes_disabled"`
	StoredEnabled bool   `json:"storedEnabled" doc:"The choice kept in the database, which TIERPLAN_API_TOKEN_WRITES overrides without changing and which comes back when the variable is removed"`
	Locked        bool   `json:"locked" doc:"True while the TIERPLAN_API_TOKEN_WRITES environment variable fixes the switch"`
	LockVar       string `json:"lockVar,omitempty" doc:"The environment variable that fixes the switch; left out when it is not locked"`
}

// APITokenWriteSettingsOutput wraps APITokenWriteSettingsBody for huma.
type APITokenWriteSettingsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         APITokenWriteSettingsBody
}

// UpdateAPITokenWriteSettingsInput turns write tokens on or off.
type UpdateAPITokenWriteSettingsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Enabled bool `json:"enabled" required:"true" doc:"True to let read-write API tokens write, false to make them act as read-only"`
	}
}

// RegisterAPITokenWriteSettings registers GET and PUT /api/settings/api-token-writes: the
// server-wide switch for read-write API tokens (D-14), a route pair of its own beside the
// API tokens switch. Both routes need a global settings permission, which no token ever
// holds, so a token can neither read nor change the switch. The Checker reads the switch
// from memory on every decision (D-15).
func RegisterAPITokenWriteSettings(r *httpx.Router, d SettingsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	current := func() APITokenWriteSettingsBody {
		b := APITokenWriteSettingsBody{
			Enabled:       d.Instance.APITokenWritesEnabled(),
			StoredEnabled: d.Instance.APITokenWritesStored(),
			Locked:        d.Instance.APITokenWritesLocked(),
		}
		if b.Locked {
			b.LockVar = config.EnvAPITokenWrites
		}
		return b
	}
	// The stored value and the cache must change together, one writer at a time.
	var mu sync.Mutex

	httpx.Register(r, huma.Operation{
		OperationID: "getAPITokenWriteSettings",
		Method:      http.MethodGet,
		Path:        "/api/settings/api-token-writes",
		Summary:     "Get the write tokens switch",
		Description: "enabled is whether read-write API tokens may write now. storedEnabled is the choice in the database, which " + config.EnvAPITokenWrites +
			" overrides without changing. locked is true while that variable fixes the switch and lockVar names it. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(_ context.Context, _ *struct{}) (*APITokenWriteSettingsOutput, error) {
		return &APITokenWriteSettingsOutput{CacheControl: "no-store", Body: current()}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateAPITokenWriteSettings",
		Method:      http.MethodPut,
		Path:        "/api/settings/api-token-writes",
		Summary:     "Turn write tokens on or off",
		Description: "While off, read-write API tokens act as read-only: their writes are refused with 403 api_writes_disabled on the next request and open token streams that need a write scope end at their next recheck. " +
			"Tokens are kept and write again when the switch is turned back on. Takes effect at once. A request for the value already stored answers 200 and is not audited. " +
			"Each change is audited as settings.updated with api_writes_from and api_writes_to (on or off). " +
			"While " + config.EnvAPITokenWrites + " fixes the switch every write is refused with 409 " + problemAPITokenWritesLocked +
			", the fixed value included, and nothing is stored or audited. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UpdateAPITokenWriteSettingsInput) (*APITokenWriteSettingsOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		fail := func(what string, err error) error {
			d.Log.Error("api token writes settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		mu.Lock()
		defer mu.Unlock()

		// Before any comparison, store or audit: the lock refuses every write, the fixed value
		// included, like the API tokens switch (AM-01).
		if d.Instance.APITokenWritesLocked() {
			return nil, httpx.Problem(http.StatusConflict, problemAPITokenWritesLocked, "Set by the "+config.EnvAPITokenWrites+" environment variable.")
		}
		before := d.Instance.APITokenWritesStored()
		if in.Body.Enabled == before {
			return &APITokenWriteSettingsOutput{CacheControl: "no-store", Body: current()}, nil
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		if err := d.Instance.SetAPITokenWritesTx(ctx, tx, d.Store.Q, in.Body.Enabled); err != nil {
			return nil, fail("store the switch", err)
		}
		// The keys must not contain the word token: the audit writer rejects keys that name a secret.
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionSettingsUpdated, TargetType: targetSettings, TargetID: targetSettings,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
			Details: map[string]string{"api_writes_from": onOff(before), "api_writes_to": onOff(in.Body.Enabled)},
		}); err != nil {
			return nil, fail("audit the switch", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fail("commit", err)
		}
		d.Instance.ApplyAPITokenWrites(in.Body.Enabled)
		return &APITokenWriteSettingsOutput{CacheControl: "no-store", Body: current()}, nil
	})
}
