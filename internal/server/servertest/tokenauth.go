// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package servertest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// TokenScopeHeader is the request header TokenAuth reads a token scope from. It is
// test-only: the production authenticator never reads it, and cmd/tierplan never
// imports this package.
const TokenScopeHeader = "X-Test-Token-Scope" //nolint:gosec // a header name, not a credential

// TokenHashlessHeader, sent as "1" beside TokenScopeHeader, makes TokenAuth clear
// the principal's SessionIDHash, the shape a bearer token's principal has in
// Phase 40: no session behind it. It is opt-in because the session-side checks a
// token still rides on in Phase 39 (the CSRF guard on a mutating request, the
// stream recheck) refuse an empty hash. Test-only, like TokenScopeHeader.
const TokenHashlessHeader = "X-Test-Token-Hashless" //nolint:gosec // a header name, not a credential

// WrapTokenAuth wraps inner in a TokenAuth. Tests pass it to
// server.WithAuthenticatorWrap so a session's principal can carry a token scope
// before a token credential exists (Phase 40).
func WrapTokenAuth(inner httpx.Authenticator) httpx.Authenticator {
	return TokenAuth{Inner: inner}
}

// TokenAuth is a test-only Authenticator: it authenticates through Inner and,
// when the request carries TokenScopeHeader and Inner found a principal, returns
// a copy of that principal with Token set from the header (and, with
// TokenHashlessHeader, no SessionIDHash). The header never
// creates a principal, so without a session it changes nothing. Never imported
// by cmd/tierplan.
type TokenAuth struct {
	Inner httpx.Authenticator
}

// tokenScopeJSON is the header's encoding of an rbac.TokenScope.
type tokenScopeJSON struct {
	ID       string   `json:"id"`
	Mode     string   `json:"mode"`
	EnvScope string   `json:"envScope"`
	Envs     []string `json:"envs"`
}

// Authenticate implements httpx.Authenticator. A header that does not parse is
// an error, so the request is refused. A mode or environment scope other than
// the known words is left as the zero value, which the token gate refuses.
func (a TokenAuth) Authenticate(r *http.Request) (*rbac.Principal, error) {
	p, err := a.Inner.Authenticate(r)
	if err != nil || p == nil {
		return p, err
	}
	raw := r.Header.Get(TokenScopeHeader)
	if raw == "" {
		return p, nil
	}
	var in tokenScopeJSON
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, fmt.Errorf("servertest: %s does not parse: %w", TokenScopeHeader, err)
	}
	scope := &rbac.TokenScope{ID: in.ID, Envs: append([]string(nil), in.Envs...)}
	switch in.Mode {
	case "read":
		scope.Mode = rbac.TokenModeRead
	case "write":
		scope.Mode = rbac.TokenModeWrite
	}
	switch in.EnvScope {
	case "all":
		scope.EnvScope = rbac.TokenEnvsAll
	case "listed":
		scope.EnvScope = rbac.TokenEnvsListed
	}
	cp := *p
	cp.Token = scope
	if r.Header.Get(TokenHashlessHeader) == "1" {
		cp.SessionIDHash = nil
	}
	return &cp, nil
}

// Recheck implements httpx.SessionRechecker by forwarding to Inner. An Inner that
// cannot recheck is taken as still valid, as the router takes an Authenticator
// that is not a SessionRechecker.
func (a TokenAuth) Recheck(ctx context.Context, p *rbac.Principal) (bool, error) {
	if rc, ok := a.Inner.(httpx.SessionRechecker); ok {
		return rc.Recheck(ctx, p)
	}
	return true, nil
}

// TokenScopeValue encodes s for TokenScopeHeader. A zero or unknown Mode or
// EnvScope is encoded as a word TokenAuth does not know, so it arrives as the zero
// value.
func TokenScopeValue(s rbac.TokenScope) string {
	out := tokenScopeJSON{ID: s.ID, Mode: s.Mode.String(), Envs: s.Envs}
	switch s.EnvScope {
	case rbac.TokenEnvsAll:
		out.EnvScope = "all"
	case rbac.TokenEnvsListed:
		out.EnvScope = "listed"
	}
	b, err := json.Marshal(out)
	if err != nil {
		panic(fmt.Sprintf("servertest: encode a token scope: %v", err))
	}
	return string(b)
}
