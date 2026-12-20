// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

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

// tokenPageDefault and tokenPageMax are the page sizes of GET /api/tokens, the same as the audit list (D-08).
const (
	tokenPageDefault = 50
	tokenPageMax     = 100
)

// AdminTokenOwnerBody is the owner of a token in the admin list.
type AdminTokenOwnerBody struct {
	ID       string `json:"id" doc:"The owner's ID"`
	Name     string `json:"name" doc:"The owner's username, kept when the account was deleted"`
	Kind     string `json:"kind" doc:"user for a person, service for a service account"`
	Disabled bool   `json:"disabled" doc:"True while the account is disabled"`
	Deleted  bool   `json:"deleted" doc:"True when the account was deleted"`
}

// AdminTokenEnvBody is one environment of a listed token in the admin list.
type AdminTokenEnvBody struct {
	ID   string `json:"id" doc:"The environment's ID"`
	Name string `json:"name" doc:"The environment's name"`
}

// AdminTokenBody is one token of the server as an instance admin sees it. The secret, its hash and the
// previous secret's hash and hint never appear.
type AdminTokenBody struct {
	ID         string     `json:"id" doc:"The token's ID, to revoke it by"`
	Name       string     `json:"name" doc:"The name the owner gave the token"`
	Hint       string     `json:"hint" doc:"The token's prefix and last four characters, to recognise it by"`
	Mode       string     `json:"mode" doc:"What the token may do: read or write"`
	EnvScope   string     `json:"envScope" doc:"Which environments the token reaches: all or listed"`
	CreatedAt  time.Time  `json:"createdAt" doc:"When the token was created"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty" doc:"When the token stops working; absent when it never expires"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" doc:"When the token last authenticated a request; absent when it never has"`
	LastUsedIP string     `json:"lastUsedIp,omitempty" doc:"The address of that request; absent when the token was never used"`
	Status     string     `json:"status" enum:"active,expired,revoked" doc:"active, expired (its expiry has passed) or revoked. A revoked token that is also past its expiry is revoked"`
	// Envs is present for a listed token only. omitzero, not omitempty, keeps a listed token whose
	// environments were all deleted showing [] while an all-environments token has no key.
	Envs      []AdminTokenEnvBody `json:"envs,omitzero" doc:"The environments of a listed token, ordered by name; [] when all of them were deleted. Absent for a token that reaches every environment"`
	RevokedAt *time.Time          `json:"revokedAt,omitempty" doc:"When the token was revoked, by whoever revoked it; present only for a revoked token"`
	RevokedBy string              `json:"revokedBy,omitempty" doc:"The username of whoever revoked the token; present only together with revokedAt, absent when that user is no longer known"`
	Owner     AdminTokenOwnerBody `json:"owner" doc:"Who owns the token"`
}

// AdminTokensBody is one page of the admin token list.
type AdminTokensBody struct {
	Items            []AdminTokenBody `json:"items" doc:"The tokens of this page, newest first"`
	NextCursor       string           `json:"nextCursor,omitempty" doc:"Pass this as cursor for the next page; absent on the last page"`
	APITokensEnabled bool             `json:"apiTokensEnabled" doc:"Whether API tokens are on for this instance. The list is readable while they are off"`
}

// AdminTokensOutput wraps AdminTokensBody for huma.
type AdminTokensOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AdminTokensBody
}

// ListAdminTokensInput is the query of GET /api/tokens.
type ListAdminTokensInput struct {
	Status string `query:"status" enum:"active,expired,revoked,all" doc:"Which tokens: active, expired, revoked or all. Without it, every token that is not revoked, active and expired together. A token that is both expired and revoked is revoked"`
	Kind   string `query:"kind" enum:"user,service" doc:"Only the tokens of people (user) or of service accounts (service); both without it"`
	Query  string `query:"q" maxLength:"100" doc:"Only the tokens whose name or owner's name contains this text. Letters match without regard to case for ASCII only; every other character, including % and _, matches only itself. Leading and trailing spaces are ignored"`
	Cursor string `query:"cursor" maxLength:"200" doc:"The nextCursor of the previous page; opaque"`
	Limit  int    `query:"limit" minimum:"1" doc:"Page size; 50 by default, at most 100"`
}

// adminTokenBodyOf is the wire shape of one token of the admin list.
func adminTokenBodyOf(t access.AdminToken) AdminTokenBody {
	b := AdminTokenBody{
		ID: t.ID, Name: t.Name, Hint: t.Hint, Mode: t.Mode, EnvScope: t.EnvScope, CreatedAt: t.CreatedAt,
		ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt, LastUsedIP: t.LastUsedIP, Status: t.Status,
		RevokedAt: t.RevokedAt, RevokedBy: t.RevokedByName,
		Owner: AdminTokenOwnerBody{ID: t.Owner.ID, Name: t.Owner.Name, Kind: t.Owner.Kind, Disabled: t.Owner.Disabled, Deleted: t.Owner.Deleted},
	}
	if t.Envs != nil {
		b.Envs = make([]AdminTokenEnvBody, 0, len(t.Envs))
		for _, e := range t.Envs {
			b.Envs = append(b.Envs, AdminTokenEnvBody{ID: e.ID, Name: e.Name})
		}
	}
	return b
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
	registerTokenAdminList(r, d)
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
			"disabled. An unknown or already revoked token ID answers 404 token_not_found; an ID of more than 64 characters is " +
			"refused by validation with 422. Audited as token.revoked " +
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

// registerTokenAdminList registers the admin token list.
func registerTokenAdminList(r *httpx.Router, d AccessDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listTokens",
		Method:      http.MethodGet,
		Path:        "/api/tokens",
		Summary:     "List every API token on the server",
		Description: "An instance admin lists the tokens of every person and service account, newest first, 50 per page by default " +
			"and 100 at most. Without a status the list holds every token that is not revoked; status, kind and a search over the " +
			"token name and the owner's name narrow it on the server, together. Each token carries its owner and, once revoked, " +
			"when and by whom, wherever it was revoked. Pages are cut by the pair created time and ID, so tokens made at the same " +
			"instant are never repeated or skipped; pass nextCursor back as cursor for the next page. 422 for a cursor the server " +
			"did not write. The list works while API tokens are off (apiTokensEnabled says so). The secret, its hash and the " +
			"previous secret are never listed. Session only: a token is refused with session_required.",
		Tags: []string{"users"},
	}, tokenAdminManage(), func(ctx context.Context, in *ListAdminTokensInput) (*AdminTokensOutput, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = tokenPageDefault
		}
		limit = min(limit, tokenPageMax)
		items, next, err := d.Access.ListAdminTokens(ctx, access.AdminTokenFilter{
			Status: in.Status, Kind: in.Kind, Query: in.Query, Cursor: in.Cursor, Limit: limit,
		})
		if errors.Is(err, access.ErrTokenCursor) {
			return nil, validationProblem("query.cursor", "invalid_cursor")
		}
		if err != nil {
			return nil, tokenError(d, "list tokens", err)
		}
		body := AdminTokensBody{Items: make([]AdminTokenBody, 0, len(items)), NextCursor: next, APITokensEnabled: d.Instance.APITokensEnabled()}
		for _, t := range items {
			body.Items = append(body.Items, adminTokenBodyOf(t))
		}
		return &AdminTokensOutput{CacheControl: "no-store", Body: body}, nil
	})
}
