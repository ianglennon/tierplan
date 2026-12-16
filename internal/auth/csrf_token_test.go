// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestCSRFGuardTokenPrincipal pins D-04: the exemption belongs to a principal
// with a token scope and no session, and to nothing else. It is keyed on the
// principal, never on a header, so a session principal keeps needing its own
// session's CSRF token whether or not it carries a token scope.
func TestCSRFGuardTokenPrincipal(t *testing.T) {
	f := newLoginFixture(t)
	f.addUser(t, "admin")
	s := f.mustLogin(t, "admin", false)
	guard := auth.NewCSRFGuard(f.sess)
	scope := &rbac.TokenScope{ID: "tok-1", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}

	post := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/x", nil)
		if token != "" {
			r.Header.Set(auth.CSRFHeader, token)
		}
		return r
	}
	user := func(hash []byte, tok *rbac.TokenScope) *rbac.Principal {
		return &rbac.Principal{Type: rbac.PrincipalUser, ID: "id-admin", Name: "admin", SessionIDHash: hash, Token: tok}
	}

	for name, tc := range map[string]struct {
		req  *http.Request
		p    *rbac.Principal
		want error
	}{
		"token and no hash, no header":          {post(""), user(nil, scope), nil},
		"token and no hash, a bogus header":     {post("not-a-token"), user(nil, scope), nil},
		"token and a hash, no header":           {post(""), user(s.IDHash, scope), auth.ErrCSRF},
		"token and a hash, the wrong header":    {post("not-a-token"), user(s.IDHash, scope), auth.ErrCSRF},
		"token and a hash, the right header":    {post(f.sess.CSRFToken(s.IDHash)), user(s.IDHash, scope), nil},
		"no token and no hash":                  {post(""), user(nil, nil), auth.ErrCSRF},
		"no token and no hash, a bogus header":  {post("not-a-token"), user(nil, nil), auth.ErrCSRF},
		"no token and a hash, no header":        {post(""), user(s.IDHash, nil), auth.ErrCSRF},
		"no token and a hash, the right header": {post(f.sess.CSRFToken(s.IDHash)), user(s.IDHash, nil), nil},
		"anonymous":                             {post(""), nil, nil},
	} {
		err := guard.Check(tc.req, tc.p)
		if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
