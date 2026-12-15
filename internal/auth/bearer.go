// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
)

// Refusal reasons of the bearer path. They are what the audit log records (D-06);
// the client sees one fixed answer whatever the reason.
const (
	ReasonInvalidFormat       = "invalid_format"
	ReasonUnknownToken        = "unknown_token"
	ReasonTokenRevoked        = "token_revoked"
	ReasonTokenExpired        = "token_expired"
	ReasonOwnerDisabled       = "owner_disabled"
	ReasonUnsupportedScope    = "unsupported_scope"
	ReasonAmbiguousCredential = "ambiguous_credential"
)

// invalidTokenType and invalidTokenDetail are what every refused bearer is
// answered with, so a refusal never says why (D-06).
const (
	invalidTokenType   = "invalid_token"
	invalidTokenDetail = "The API token is not valid."
)

// BearerOptions are the optional parts of a Bearer. Every field may be left zero:
// later plans add a rate limiter, a usage recorder, an enable switch, an audit
// writer and a logger, each nil-safe, so a Bearer built with no options works.
type BearerOptions struct {
	// Now is the clock tokens expire by. A nil Now means time.Now.
	Now func() time.Time
}

// Bearer authenticates a personal API token (Phase 40). It reads the token and its
// owner in one read-pool query per request, caches nothing and never writes, so a
// revocation or a disabled owner takes effect on the next request (D-07).
type Bearer struct {
	st  *store.Store
	now func() time.Time
}

// NewBearer builds a Bearer over st.
func NewBearer(st *store.Store, o BearerOptions) *Bearer {
	b := &Bearer{st: st, now: o.Now}
	if b.now == nil {
		b.now = time.Now
	}
	return b
}

// invalidToken builds the one refusal of the bearer path: 401 invalid_token, a
// fixed detail and a WWW-Authenticate challenge, with the real cause in Reason for
// the audit. tokenID is the row that matched, "" when none did.
func invalidToken(reason, tokenID string) *httpx.AuthRefusal {
	details := map[string]string{"via": "bearer"}
	if tokenID != "" {
		details["credential_id"] = tokenID
	}
	challenge := http.Header{}
	challenge.Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	return &httpx.AuthRefusal{
		Status:  http.StatusUnauthorized,
		Type:    invalidTokenType,
		Reason:  reason,
		Detail:  invalidTokenDetail,
		Header:  challenge,
		Details: details,
	}
}

// Authenticate resolves raw, the credential of a request's Authorization header,
// to the token's owner narrowed by the token's scope. A credential that cannot be
// accepted is a *httpx.AuthRefusal; any other error is a failed lookup.
//
// The principal is the owner (Type user, ID the owner's user ID) with a Token
// scope and no SessionIDHash, so the Checker applies the owner's current access
// narrowed by the scope (D-07).
func (b *Bearer) Authenticate(r *http.Request, raw string) (*rbac.Principal, error) {
	if err := CheckToken(raw); err != nil {
		return nil, invalidToken(ReasonInvalidFormat, "")
	}
	hash := HashToken(raw)
	row, err := b.st.RQ.GetAPITokenForAuth(r.Context(), hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidToken(ReasonUnknownToken, "")
	}
	if err != nil {
		return nil, fmt.Errorf("auth: look up api token: %w", err)
	}
	if subtle.ConstantTimeCompare(row.Hash, hash) != 1 {
		return nil, invalidToken(ReasonUnknownToken, "")
	}
	if reason := b.refusal(tokenState(row)); reason != "" {
		return nil, invalidToken(reason, row.ID)
	}
	return &rbac.Principal{
		Type: rbac.PrincipalUser,
		ID:   row.OwnerID,
		Name: row.Username,
		Token: &rbac.TokenScope{
			ID:       row.ID,
			Mode:     rbac.TokenModeRead,
			EnvScope: rbac.TokenEnvsAll,
		},
	}, nil
}

// Recheck reports whether the token behind p is still valid: the row exists, it is
// not revoked or expired, it belongs to p's user, the owner is neither disabled nor
// deleted and the scope is still one this build honours (D-10). Like the session
// Recheck it never writes, so an open stream cannot keep a token alive.
func (b *Bearer) Recheck(ctx context.Context, p *rbac.Principal) (bool, error) {
	if p == nil || p.Token == nil {
		return false, nil
	}
	row, err := b.st.RQ.GetAPITokenForRecheck(ctx, p.Token.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auth: recheck api token: %w", err)
	}
	if row.OwnerID != p.ID {
		return false, nil
	}
	return b.refusal(tokenState(row)) == "", nil
}

// tokenState is the part of a token row and its owner that decides whether the
// token may be used. Both lookups return it in the same columns.
type tokenState struct {
	ID        string
	OwnerID   string
	Hash      []byte
	Mode      string
	EnvScope  string
	ExpiresAt sql.NullInt64
	RevokedAt sql.NullInt64
	Username  string
	Disabled  int64
	DeletedAt sql.NullInt64
}

// refusal is the reason a token in state s is not accepted now, "" when it is. A
// token that expires at exactly now is expired (TOK-03). A mode or environment
// scope this build does not honour is refused until Phase 41 widens it, so a
// token can never act with more than it was understood to have.
func (b *Bearer) refusal(s tokenState) string {
	now := b.now().UTC().UnixNano()
	switch {
	case s.RevokedAt.Valid:
		return ReasonTokenRevoked
	case s.ExpiresAt.Valid && now >= s.ExpiresAt.Int64:
		return ReasonTokenExpired
	case s.Disabled != 0 || s.DeletedAt.Valid:
		return ReasonOwnerDisabled
	case s.Mode != "read" || s.EnvScope != "all":
		return ReasonUnsupportedScope
	}
	return ""
}
