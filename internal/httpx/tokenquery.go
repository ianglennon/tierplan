// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/ianglennon/tierplan/internal/redact"
)

// ProblemTokenInQuery is the problem type of the 400 that refuses a token in the URL. The API reference names it.
const ProblemTokenInQuery = "token_in_query"

// rejectTokenInQuery refuses, with 400 token_in_query, every request whose query string holds a
// token shape, raw or percent-decoded, in any parameter (D-05, TOK-02). A URL lands in proxy logs,
// browser history and Referer headers, so a token there is treated as leaked and is never looked
// up. It runs before authentication on every route, Public, Exempt and fallback included, and it
// never echoes the value.
func rejectTokenInQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.RawQuery; q != "" {
			if queryHoldsToken(q) {
				writeProblemType(w, http.StatusBadRequest, ProblemTokenInQuery,
					"Send the API token in an Authorization: Bearer header, never in the URL.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// queryHoldsToken reports whether the raw query carries a token shape, raw or percent-decoded.
// It decodes each key and value on its own, so one malformed escape (bad=%zz) cannot switch the
// decoded check off for the rest of the query; a piece that does not decode is checked raw only.
func queryHoldsToken(raw string) bool {
	if redact.ContainsToken(raw) {
		return true
	}
	for _, pair := range strings.FieldsFunc(raw, func(r rune) bool { return r == '&' || r == ';' }) {
		for _, part := range strings.SplitN(pair, "=", 2) {
			if dec, err := url.QueryUnescape(part); err == nil && redact.ContainsToken(dec) {
				return true
			}
		}
	}
	return false
}
