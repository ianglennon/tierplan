// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// The service-account token routes (Phase 42, D-14, D-18, D-19, D-20, AM-03, AM-05). They take and answer the same
// bodies as /api/me/tokens and call the same token service, with the account as the owner and the signed-in
// instance admin as the actor. A read-write token asks for the admin's own password: the account has none.

// ServiceAccountTokensInput names one service account in the path.
type ServiceAccountTokensInput struct {
	ID string `path:"id" maxLength:"64" doc:"The service account's ID"`
}

// CreateServiceAccountTokenInput is a new token for a service account.
type CreateServiceAccountTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The service account's ID"`
	Body      CreateTokenBody
}

// RotateServiceAccountTokenInput is the rotate request for one of a service account's tokens.
type RotateServiceAccountTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The service account's ID"`
	TokenID   string `path:"tokenId" maxLength:"64" doc:"The token's ID, as the token list gives it"`
	Body      RotateMyTokenBody
}

// RevokeServiceAccountTokenInput names one of a service account's tokens.
type RevokeServiceAccountTokenInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	ID        string `path:"id" maxLength:"64" doc:"The service account's ID"`
	TokenID   string `path:"tokenId" maxLength:"64" doc:"The token's ID, as the token list gives it"`
}

// serviceAccountTokenError answers the errors the service-account token routes share: the kind and state of
// the owner first, then the token errors the personal routes answer.
func serviceAccountTokenError(d AccessDeps, op string, err error) error {
	var limit *access.TokenLimitError
	switch {
	case errors.Is(err, access.ErrNotFound):
		return httpx.Problem(http.StatusNotFound, problemServiceAccountNotFound, "That service account doesn't exist.")
	case errors.Is(err, access.ErrServiceAccountDisabled):
		return serviceAccountDisabledProblem()
	case errors.Is(err, access.ErrTokenNameTaken):
		return httpx.Problem(http.StatusConflict, problemTokenNameTaken, "This service account already has a token with that name. Choose another name.")
	case errors.As(err, &limit):
		return httpx.Problem(http.StatusConflict, problemTokenLimit,
			fmt.Sprintf("This service account has %d tokens. Revoke one it no longer uses, then try again.", limit.Live))
	}
	return tokenError(d, op, err)
}

func serviceAccountDisabledProblem() error {
	return httpx.Problem(http.StatusConflict, problemServiceAccountDisabled,
		"This service account is disabled. Enable it to create or rotate tokens.")
}

// registerServiceAccountTokens registers the four token routes of a service account. Each needs users.manage
// and is session-only, so a token never lists, mints or revokes tokens (D-18, AM-03).
func registerServiceAccountTokens(r *httpx.Router, d AccessDeps) {
	manage := serviceAccountManage()
	admin := func(ctx context.Context) (*rbac.Principal, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		return p, nil
	}
	// account reads the account first, so a person's ID or an unknown one is a clean 404 before any password
	// attempt is spent or any token is looked at (AM-05).
	account := func(ctx context.Context, op, id string) (access.ServiceAccountDetail, error) {
		a, err := d.Access.GetServiceAccount(ctx, id)
		if err != nil {
			return access.ServiceAccountDetail{}, serviceAccountTokenError(d, op, err)
		}
		return a, nil
	}

	httpx.Register(r, huma.Operation{
		OperationID: "listServiceAccountTokens",
		Method:      http.MethodGet,
		Path:        "/api/service-accounts/{id}/tokens",
		Summary:     "List a service account's API tokens",
		Description: "The account's unrevoked tokens, newest first, in the shape of the personal list: the last four characters " +
			"of each as a hint, its mode (read or write) and environment scope, when it was last used and whether it has expired, " +
			"whether API tokens and write tokens are on for this instance, and rotationOverlapSeconds. The secret is never listed. " +
			"Works for a disabled account. A person's ID or an unknown one: 404 service_account_not_found. " +
			"Instance admins only, and never with a token.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *ServiceAccountTokensInput) (*TokensOutput, error) {
		list, err := d.Access.ListTokens(ctx, in.ID, access.ForServiceAccount())
		if err != nil {
			return nil, serviceAccountTokenError(d, "list service account tokens", err)
		}
		out := &TokensOutput{CacheControl: "no-store", Body: TokensBody{
			Tokens: make([]TokenBody, 0, len(list)), APITokensEnabled: d.Instance.APITokensEnabled(),
			APITokenWritesEnabled:  d.Instance.APITokenWritesEnabled(),
			RotationOverlapSeconds: int(access.TokenRotationOverlap / time.Second),
		}}
		for _, t := range list {
			out.Body.Tokens = append(out.Body.Tokens, tokenBody(t))
		}
		return out, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "createServiceAccountToken",
		Method:        http.MethodPost,
		Path:          "/api/service-accounts/{id}/tokens",
		Summary:       "Create an API token for a service account",
		DefaultStatus: http.StatusCreated,
		Description: "Makes a token that acts as the service account and reaches only what the account reaches, and answers it " +
			"with its secret, which starts with tps_. The body is the personal create body. A write token needs the signed-in " +
			"admin's own currentPassword (the account has none) and the write switch on (409 api_writes_disabled otherwise); " +
			"a name, expiry or environment field that is refused is refused before the password, so it spends no attempt. " +
			"The secret is in this response only and cannot be read again. While API tokens are off: 409 api_tokens_disabled. " +
			"A disabled account: 409 service_account_disabled. A person's ID or an unknown one: 404 service_account_not_found. " +
			"A name a live token of the account already has: 409 token_name_taken. The 51st live token: 409 token_limit. " +
			"Audited as token.created with owner_kind service. Instance admins only, and never with a token.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *CreateServiceAccountTokenInput) (*CreatedTokenOutput, error) {
		p, err := admin(ctx)
		if err != nil {
			return nil, err
		}
		if !d.Instance.APITokensEnabled() {
			return nil, httpx.Problem(http.StatusConflict, problemTokensDisabled, "API tokens are turned off, so a new token can't be created.")
		}
		if len(in.Body.CurrentPassword) > maxTokenPassword {
			// Refused here, not by the schema, so the response never carries the value.
			return nil, validationProblem("body.currentPassword", "too_long")
		}
		a, err := account(ctx, "create service account token", in.ID)
		if err != nil {
			return nil, err
		}
		if a.Status == "disabled" {
			return nil, serviceAccountDisabledProblem()
		}
		input := access.CreateTokenInput{
			Name: in.Body.Name, ExpiresAt: in.Body.ExpiresAt, Mode: in.Body.Mode,
			EnvScope: in.Body.EnvScope, EnvIDs: envIDsRead(in.Body.EnvIDs),
		}
		if in.Body.Mode == access.TokenModeWrite {
			if !d.Instance.APITokenWritesEnabled() {
				return nil, httpx.Problem(http.StatusConflict, rbac.TokenWritesDisabled,
					"Write tokens are turned off, so a token that can write can't be created.")
			}
			// What does not depend on the password is checked first, so a request that is going to fail
			// anyway does not spend one of the attempts the password change shares (IN-04).
			if err := d.Access.ValidateCreateToken(input); err != nil {
				return nil, serviceAccountTokenError(d, "create service account token", err)
			}
			if err := checkTokenPassword(ctx, d, p, in.Body.CurrentPassword, audit.ActionTokenCreated, in.UserAgent, serviceOwnerDetails(a.ID)); err != nil {
				return nil, err
			}
		}
		info, secret, err := d.Access.CreateToken(ctx, p.AuditActor(), a.ID, input, access.ForServiceAccount(),
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent))
		if err != nil {
			return nil, serviceAccountTokenError(d, "create service account token", err)
		}
		return &CreatedTokenOutput{CacheControl: "no-store", Body: CreatedTokenBody{Token: tokenBody(info), Secret: secret}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "rotateServiceAccountToken",
		Method:      http.MethodPost,
		Path:        "/api/service-accounts/{id}/tokens/{tokenId}/rotate",
		Summary:     "Rotate the secret of one of a service account's API tokens",
		Description: "Replaces the token's secret in place: the ID, name, mode and environments stay. The answer carries the new " +
			"secret, shown this once and starting with tps_, and previousUntil, when the old secret keeps working: for 1 hour, or " +
			"until the token's old expiry if that comes first, unless stopPrevious is true. Rotating a read-write token needs the " +
			"signed-in admin's own currentPassword (422 current_password_incorrect; 429 after too many attempts) and the write " +
			"switch on (409 api_writes_disabled); a read token never asks. While API tokens are off: 409 api_tokens_disabled. " +
			"A disabled account: 409 service_account_disabled. A person's ID or an unknown one: 404 service_account_not_found. " +
			"An unknown, revoked or another owner's token: 404 token_not_found. An expiry that is not in the future: 422 " +
			"invalid_token_expiry, checked before the password. Leaving expiresAt out keeps the current expiry, unless it has " +
			"already passed (422 invalid_token_expiry, also checked before the password). Audited as token.rotated with owner_kind service. " +
			"Instance admins only, and never with a token.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *RotateServiceAccountTokenInput) (*RotatedMyTokenOutput, error) {
		p, err := admin(ctx)
		if err != nil {
			return nil, err
		}
		if !d.Instance.APITokensEnabled() {
			return nil, httpx.Problem(http.StatusConflict, problemTokensDisabled, "API tokens are turned off, so a token can't be rotated now.")
		}
		if len(in.Body.CurrentPassword) > maxTokenPassword {
			// Refused here, not by the schema, so the response never carries the value.
			return nil, validationProblem("body.currentPassword", "too_long")
		}
		a, err := account(ctx, "rotate service account token", in.ID)
		if err != nil {
			return nil, err
		}
		if a.Status == "disabled" {
			return nil, serviceAccountDisabledProblem()
		}
		// A body that leaves expiresAt out keeps the current expiry; null is the explicit never (IN-01).
		input := access.RotateTokenInput{
			ExpiresAt: in.Body.ExpiresAt.At, KeepExpiry: !in.Body.ExpiresAt.Present, StopPrevious: in.Body.StopPrevious,
		}
		// The stored mode decides the steps, never the request (research Pitfall 10).
		mode, err := d.Access.TokenMode(ctx, a.ID, in.TokenID)
		if err != nil {
			return nil, serviceAccountTokenError(d, "rotate service account token", err)
		}
		if mode == access.TokenModeWrite {
			if !d.Instance.APITokenWritesEnabled() {
				return nil, httpx.Problem(http.StatusConflict, rbac.TokenWritesDisabled,
					"Write tokens are turned off, so a token that can write can't be rotated now.")
			}
			// The expiry is checked before the password, against the stored row when the request keeps it, so
			// a request that is going to fail anyway spends none of the admin's attempts (IN-04, D-16).
			if err := d.Access.ValidateRotateTokenFor(ctx, a.ID, in.TokenID, input); err != nil {
				return nil, serviceAccountTokenError(d, "rotate service account token", err)
			}
			if err := checkTokenPassword(ctx, d, p, in.Body.CurrentPassword, audit.ActionTokenRotated, in.UserAgent, serviceOwnerDetails(a.ID)); err != nil {
				return nil, err
			}
		}
		info, secret, err := d.Access.RotateToken(ctx, p.AuditActor(), a.ID, in.TokenID, input, access.ForServiceAccount(),
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent))
		if err != nil {
			return nil, serviceAccountTokenError(d, "rotate service account token", err)
		}
		return &RotatedMyTokenOutput{CacheControl: "no-store", Body: RotatedMyTokenBody{
			Token: tokenBody(info), Secret: secret, PreviousUntil: info.PreviousUntil,
		}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "revokeServiceAccountToken",
		Method:        http.MethodDelete,
		Path:          "/api/service-accounts/{id}/tokens/{tokenId}",
		Summary:       "Revoke one of a service account's API tokens",
		DefaultStatus: http.StatusNoContent,
		Description: "The token stops working at once. Works for a disabled account and while API tokens are off. A person's ID " +
			"or an unknown one: 404 service_account_not_found. An unknown, already revoked or another owner's token: 404 " +
			"token_not_found. Audited as token.revoked with owner_kind service. Instance admins only, and never with a token.",
		Tags: []string{"service-accounts"},
	}, manage, func(ctx context.Context, in *RevokeServiceAccountTokenInput) (*struct{}, error) {
		p, err := admin(ctx)
		if err != nil {
			return nil, err
		}
		if err := d.Access.RevokeToken(ctx, p.AuditActor(), in.ID, in.TokenID, access.ForServiceAccount(),
			access.WithOrigin(httpx.ClientIP(ctx), in.UserAgent)); err != nil {
			return nil, serviceAccountTokenError(d, "revoke service account token", err)
		}
		return nil, nil
	})
}

// serviceOwnerDetails is what a refused password attempt on a service account's token route adds to
// its audit row: whose token it was for, the way the success rows say it. Neither value is a secret.
func serviceOwnerDetails(accountID string) map[string]string {
	return map[string]string{"owner_id": accountID, "owner_kind": access.KindService}
}
