// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

// TestSchemaRefusalsEchoNoSecret sends bodies that huma's own schema checks refuse before any
// handler runs: a missing required property, an unexpected property, an over-long list and an
// over-long password. Each refusal must name the field but never carry the password, the whole
// body or the submitted list back (T-41-30, T-41-41, T-41-52).
func TestSchemaRefusalsEchoNoSecret(t *testing.T) {
	t.Parallel()
	const marker = "echo-marker-not-a-real-password-7f3a"
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)

	rec := f.createToken(t, cookie, csrf, `{"name":"rotate-me"}`)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var made tokenCreatedResp
	if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 101)
	for i := range ids {
		ids[i] = fmt.Sprintf("%q", fmt.Sprintf("env-%03d-%s", i, marker))
	}
	long := strings.Repeat("x", 1100) + marker

	for _, c := range []struct {
		name, method, path, body string
	}{
		{"create without a name", http.MethodPost, "/api/me/tokens", `{"mode":"write","currentPassword":"` + marker + `"}`},
		{"create with an extra key", http.MethodPost, "/api/me/tokens", `{"name":"x","mode":"write","currentPassword":"` + marker + `","extra":1}`},
		{"create with environments as a string", http.MethodPost, "/api/me/tokens", `{"name":"x","envScope":"listed","envIds":"env-` + marker + `"}`},
		{"create with too many environments", http.MethodPost, "/api/me/tokens", `{"name":"x","envScope":"listed","envIds":[` + strings.Join(ids, ",") + `]}`},
		{"rotate with an extra key", http.MethodPost, "/api/me/tokens/" + made.Token.ID + "/rotate", `{"currentPassword":"` + marker + `","extra":1}`},
		{"password change with an over-long password", http.MethodPost, "/api/me/password", `{"currentPassword":"` + long + `","newPassword":"` + long + `"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := f.call(t, authReq{method: c.method, path: c.path, body: c.body, cookie: cookie, csrf: csrf})
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d %s, want 422", rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), marker) {
				t.Fatal("the refusal echoes the submitted secret or list")
			}
			var p struct {
				Errors []struct {
					Location string `json:"location"`
				} `json:"errors"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || len(p.Errors) == 0 || p.Errors[0].Location == "" {
				t.Fatalf("the refusal does not say where the problem is: %s", rec.Body)
			}
		})
	}
}
