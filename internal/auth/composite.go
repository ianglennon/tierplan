// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// Composite is the Authenticator the router uses once bearer tokens exist. It
// picks exactly one credential per request (D-02, D-03): a TierPlan bearer, or
// else the session cookie. It holds no per-request state, so concurrent requests
// from one browser each keep their own credential.
type Composite struct {
	bearer  *Bearer
	session httpx.Authenticator
}

// NewCompositeAuthenticator joins the bearer authenticator and the session one.
func NewCompositeAuthenticator(b *Bearer, session httpx.Authenticator) *Composite {
	return &Composite{bearer: b, session: session}
}

// Authenticate implements httpx.Authenticator.
//
// A TierPlan bearer is an Authorization value whose scheme is Bearer (any case),
// followed by one space, then a credential that starts tpu_ or tps_. The marker
// alone claims the request: the bearer's answer stands, and the session
// authenticator is not consulted even when a cookie is present, so a bad token is
// never rescued by a cookie. Two such values are refused. Anything else (no
// header, Basic, a foreign bearer such as a JWT, an empty value) goes to the
// session authenticator unchanged.
func (c *Composite) Authenticate(r *http.Request) (*rbac.Principal, error) {
	var token string
	var found int
	for _, v := range r.Header.Values("Authorization") {
		if cred, ok := tierPlanBearer(v); ok {
			token = cred
			found++
		}
	}
	switch {
	case found == 0:
		return c.session.Authenticate(r)
	case found > 1:
		// Refused as ambiguous, and never rescued by a cookie.
		return nil, invalidToken(ReasonAmbiguousCredential, "")
	}
	// A *httpx.AuthRefusal is returned as it is: the router answers it (D-02), so
	// the cookie never rescues a refused token.
	return c.bearer.Authenticate(r, token)
}

// tierPlanBearer returns the credential of an Authorization value that is a
// TierPlan bearer. The scheme is matched without regard to case and is followed by
// one or more spaces or tabs (RFC 7235), so `Bearer  tpu_...` is a bearer and is
// never mistaken for no bearer and sent to the cookie. An empty credential has no
// marker and is not a bearer (AM-05).
func tierPlanBearer(v string) (string, bool) {
	i := strings.IndexAny(v, " \t")
	if i < 0 {
		return "", false
	}
	cred := strings.TrimLeft(v[i:], " \t")
	if !strings.EqualFold(v[:i], "Bearer") || !HasTokenMarker(cred) {
		return "", false
	}
	return cred, true
}

// Recheck implements httpx.SessionRechecker. A principal that carries a token and
// no session (the bearer's shape) is re-validated by the bearer's write-free
// Recheck (D-10); every other principal, including the token-on-a-session shape
// the Phase 39 tests build, goes to the session authenticator exactly as before.
// A session authenticator that cannot recheck fails closed.
func (c *Composite) Recheck(ctx context.Context, p *rbac.Principal) (bool, error) {
	if p != nil && p.Token != nil && len(p.SessionIDHash) == 0 {
		return c.bearer.Recheck(ctx, p)
	}
	if rc, ok := c.session.(httpx.SessionRechecker); ok {
		return rc.Recheck(ctx, p)
	}
	return false, nil
}
