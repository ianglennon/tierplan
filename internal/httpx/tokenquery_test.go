// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"net/http"
	"strings"
	"testing"
)

// tokenQueryValue is a token-shaped string: tpu_ and 49 base62 characters. It is not a real token.
const tokenQueryValue = "tpu_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKlM" //nolint:gosec // G101: a made-up token shape for a test

// TestTokenInQuery: a token shape in the query string is refused 400 token_in_query on every route
// and method before authentication, and never echoed (D-05, T-40-07).
func TestTokenInQuery(t *testing.T) {
	f := newFixture(t, func(o *Options) {
		o.Fallback = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("spa")) })
	})
	h := f.r.Handler()
	tps := "tps_" + strings.TrimPrefix(tokenQueryValue, "tpu_")
	enc := "%74pu_" + strings.TrimPrefix(tokenQueryValue, "tpu_")

	paths := []string{"/api/public", "/api/audit", "/api/env/env-on/summary", "/api/stream", "/healthz", "/some/spa/page", "/nowhere"}
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}

	refused := map[string]string{
		"token":                         "token=" + tokenQueryValue,
		"access_token":                  "access_token=" + tokenQueryValue,
		"later parameter":               "x=1&t=" + tokenQueryValue,
		"percent-encoded":               "t=" + enc,
		"tps":                           "t=" + tps,
		"after a separator":             "q=a-" + tokenQueryValue,
		"glued to a letter":             "q=x" + tokenQueryValue,
		"glued to a word":               "q=abc123" + tokenQueryValue,
		"bad escape":                    "bad=%zz&t=" + tokenQueryValue,
		"encoded beside a bad escape":   "bad=%zz&t=" + enc,
		"encoded key beside bad escape": "bad=%zz&" + enc + "=1",
		"encoded separator":             "q=a%2D" + tokenQueryValue,
	}
	for name, query := range refused {
		for _, p := range paths {
			for _, m := range methods {
				rec := do(h, m, p+"?"+query)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("%s %s?%s: status = %d, want 400", m, p, name, rec.Code)
					continue
				}
				if got := problemType(t, rec); got != "token_in_query" {
					t.Errorf("%s %s?%s: problem type = %q, want token_in_query", m, p, name, got)
				}
				for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy"} {
					if rec.Header().Get(h) == "" {
						t.Errorf("%s %s?%s: the 400 carries no %s header", m, p, name, h)
					}
				}
				if body := rec.Body.String(); strings.Contains(body, "AbCdEfGh") {
					t.Errorf("%s %s?%s: the 400 body echoes the value", m, p, name)
				}
			}
		}
	}

	passes := map[string]string{
		"bare prefix": "q=tpu_",
		"too short":   "q=tpu_short",
		"no token":    "q=1&r=two",
		"empty":       "",
	}
	for name, query := range passes {
		path := "/api/public"
		if query != "" {
			path += "?" + query
		}
		if rec := do(h, http.MethodGet, path); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200; %s", name, rec.Code, rec.Body)
		}
	}
	if rec := do(h, http.MethodGet, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("healthz without a query: status = %d, want 200", rec.Code)
	}
}
