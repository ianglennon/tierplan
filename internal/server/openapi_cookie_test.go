// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
)

// TestOpenAPISessionCookieIsTheOneAuthSets: internal/httpx cannot import internal/auth, so it writes the
// session cookie's two names itself. This holds them to the names the sign-in really sets.
func TestOpenAPISessionCookieIsTheOneAuthSets(t *testing.T) {
	scheme := httpx.New(httpx.Options{}).API().OpenAPI().Components.SecuritySchemes[httpx.SchemeSession]
	if scheme == nil {
		t.Fatalf("the document has no scheme %s", httpx.SchemeSession)
	}
	if want := auth.CookieName(auth.CookieScope{}); scheme.Name != want {
		t.Errorf("the document names the cookie %q, the sign-in sets %q", scheme.Name, want)
	}
	if want := auth.CookieName(auth.CookieScope{BasePath: "/x"}); !strings.Contains(scheme.Description, "`"+want+"`") {
		t.Errorf("the scheme's description does not name %q, the cookie under a subpath", want)
	}
}
