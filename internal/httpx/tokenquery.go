// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"net/http"
	"net/url"

	"github.com/ianglennon/tierplan/internal/redact"
)

// rejectTokenInQuery refuses, with 400 token_in_query, every request whose query string holds a
// token shape, raw or percent-decoded, in any parameter (D-05, TOK-02). A URL lands in proxy logs,
// browser history and Referer headers, so a token there is treated as leaked and is never looked
// up. It runs before authentication on every route, Public, Exempt and fallback included, and it
// never echoes the value.
func rejectTokenInQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.RawQuery; q != "" {
			leaked := redact.ContainsToken(q)
			if !leaked {
				if dec, err := url.QueryUnescape(q); err == nil {
					leaked = redact.ContainsToken(dec)
				}
			}
			if leaked {
				writeProblemType(w, http.StatusBadRequest, "token_in_query",
					"Send the API token in an Authorization: Bearer header, never in the URL.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
