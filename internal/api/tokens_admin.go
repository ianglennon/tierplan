// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// tokenAdminManage is the requirement every route over the tokens of other people shares: users.manage at
// the instance, which only an instance admin holds, and never a token (D-06).
func tokenAdminManage() rbac.Requirement {
	return rbac.Requirement{Perm: rbac.PermUsersManage, Scope: rbac.ScopeGlobal}.
		SessionOnlyForTokens("the tokens of other people are managed by a signed-in instance admin (D-06)")
}

// AdminRevokeTokenInput names one token on the server.
type AdminRevokeTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The token's ID, as the admin token list gives it"`
}

// registerTokenAdmin registers the routes an instance admin uses over every token on the server. They are
// session-only and need users.manage (D-06).
func registerTokenAdmin(r *httpx.Router, d AccessDeps) {
	admin := func(ctx context.Context) (*rbac.Principal, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		return p, nil
	}

	httpx.Register(r, huma.Operation{
		OperationID:   "revokeToken",
		Method:        http.MethodDelete,
		Path:          "/api/tokens/{id}",
		Summary:       "Revoke any API token on the server",
		DefaultStatus: http.StatusNoContent,
		Description: "An instance admin stops one token, a person's or a service account's. The token stops working at once and " +
			"streams it holds end. Asks for no password and no reason. Works while API tokens are off and while the owner is " +
			"disabled. An unknown, already revoked or malformed token ID answers 404 token_not_found. Audited as token.revoked " +
			"with reason admin and the admin as actor. Session only: a token is refused with session_required.",
		Tags: []string{"users"},
	}, tokenAdminManage(), func(ctx context.Context, in *AdminRevokeTokenInput) (*struct{}, error) {
		p, err := admin(ctx)
		if err != nil {
			return nil, err
		}
		if err := d.Access.AdminRevokeToken(ctx, p.AuditActor(), in.ID,
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, tokenError(d, "revoke token", err)
		}
		return nil, nil
	})
}
