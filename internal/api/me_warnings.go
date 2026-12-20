// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// TokenWarningBody is one API token that is about to expire or has just expired.
type TokenWarningBody struct {
	TokenID   string    `json:"tokenId" doc:"The token's ID"`
	Name      string    `json:"name" doc:"The name the owner gave the token"`
	Threshold int       `json:"threshold" enum:"14,7,1,0" doc:"The days left that the token has reached: 14, 7 or 1 days, or 0 when it has expired"`
	ExpiresAt time.Time `json:"expiresAt" doc:"When the token stops working, or stopped"`
	OwnerKind string    `json:"ownerKind" enum:"user,service" doc:"user for a person's own token, service for a service account's"`
	OwnerID   string    `json:"ownerId" doc:"The owner's ID"`
	OwnerName string    `json:"ownerName" doc:"The owner's username"`
}

// TokenWarningsBody is the answer of GET /api/me/warnings.
type TokenWarningsBody struct {
	Items []TokenWarningBody `json:"items" doc:"The tokens about to expire, nearest expiry first; [] when there are none"`
}

// TokenWarningsOutput wraps TokenWarningsBody for huma.
type TokenWarningsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         TokenWarningsBody
}

// registerMeWarnings registers the signed-in person's token expiry warnings. Any signed-in person may read
// them, with or without a role, and no token may: they are the owner's to see (D-12).
func registerMeWarnings(r *httpx.Router, d AccessDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "listMyWarnings",
		Method:      http.MethodGet,
		Path:        "/api/me/warnings",
		Summary:     "List the signed-in user's API tokens that are about to expire",
		Description: "The caller's own live tokens that expire within 14 days, or expired less than 7 days ago, one item per token at the " +
			"tightest of 14, 7 and 1 days it has reached (threshold 0 once expired), nearest expiry first. An active instance admin " +
			"also gets the tokens of every service account; nobody gets another person's token. A token whose life was no longer than " +
			"the threshold never warns at it. Worked out on every read from the tokens as they are, so a revoke or a later expiry " +
			"removes the item at once, and the same with API tokens or write tokens off. No permission is needed; " +
			"items is [] when there is nothing to report. Session only: a token is refused with session_required.",
		Tags: []string{"account"},
	}, rbac.SelfServiceSessionOnly, func(ctx context.Context, _ *struct{}) (*TokenWarningsOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		// The service accounts' tokens are for an active instance admin, judged on this request from the
		// database and never from the session (D-18). The caller's ID is the session's: none is read from
		// the request.
		includeService := false
		if d.Checker != nil {
			a, err := d.Checker.Access(ctx, p)
			if err != nil {
				return nil, tokenError(d, "list token warnings", err)
			}
			includeService = a.Active && a.InstanceAdmin
		}
		list, err := d.Access.TokenWarnings(ctx, p.ID, includeService)
		if err != nil {
			return nil, tokenError(d, "list token warnings", err)
		}
		body := TokenWarningsBody{Items: make([]TokenWarningBody, 0, len(list))}
		for _, w := range list {
			body.Items = append(body.Items, TokenWarningBody{
				TokenID: w.TokenID, Name: w.Name, Threshold: w.Threshold, ExpiresAt: w.ExpiresAt,
				OwnerKind: w.OwnerKind, OwnerID: w.OwnerID, OwnerName: w.OwnerName,
			})
		}
		return &TokenWarningsOutput{CacheControl: "no-store", Body: body}, nil
	})
}
