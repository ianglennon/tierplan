// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
)

// The token expiry warnings of the signed-in person, GET /api/me/warnings (plan 44-16, TADM-04, D-12, D-13,
// D-17, D-18).

type tokenWarningResp struct {
	TokenID   string `json:"tokenId"`
	Name      string `json:"name"`
	Threshold int    `json:"threshold"`
	ExpiresAt string `json:"expiresAt"`
	OwnerKind string `json:"ownerKind"`
	OwnerID   string `json:"ownerId"`
	OwnerName string `json:"ownerName"`
}

type tokenWarningsResp struct {
	// Items is nil when the key is absent or null, so a null answer is told from [].
	Items []tokenWarningResp `json:"items"`
}

// myWarnings reads GET /api/me/warnings with the headers and the session cookie given.
func (f *authFixture) myWarnings(t *testing.T, cookie string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodGet, path: "/api/me/warnings", cookie: cookie, headers: headers})
}

// mustMyWarnings is myWarnings for a read that must answer 200 with a list that is never null.
func (f *authFixture) mustMyWarnings(t *testing.T, cookie string) (tokenWarningsResp, *httptest.ResponseRecorder) {
	t.Helper()
	rec := f.myWarnings(t, cookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("my warnings: %d %s", rec.Code, rec.Body)
	}
	var raw struct {
		Items json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("not a warnings answer: %v: %s", err, rec.Body)
	}
	if string(raw.Items) == "null" || len(raw.Items) == 0 {
		t.Fatalf("items is %q, want a list: %s", raw.Items, rec.Body)
	}
	var out tokenWarningsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out, rec
}

// expiryIn is the body of a token that expires after d from the fixture's clock.
func (f *authFixture) expiryIn(name string, d time.Duration) string {
	return fmt.Sprintf(`{"name":%q,"expiresAt":%q}`, name, f.clk.now().Add(d).UTC().Format(time.RFC3339))
}

func TestMeWarnings(t *testing.T) {
	t.Parallel()

	t.Run("a token with 6 days left", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		// alice holds no role and no grant: the answer needs no permission (D-12).
		aliceID := f.addUser(t, "alice", false)
		cookie, csrf := f.signIn(t, "alice", false)
		made := f.mustCreateToken(t, cookie, csrf, f.expiryIn("homepage", 90*24*time.Hour))
		if out, _ := f.mustMyWarnings(t, cookie); len(out.Items) != 0 {
			t.Fatalf("a fresh token already warns: %+v", out.Items)
		}

		f.clk.t = f.clk.t.Add(84 * 24 * time.Hour)
		cookie, csrf = f.signIn(t, "alice", false)
		out, rec := f.mustMyWarnings(t, cookie)
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if len(out.Items) != 1 {
			t.Fatalf("items = %+v, want one", out.Items)
		}
		got := out.Items[0]
		wantExpiry, err := time.Parse(time.RFC3339, *made.Token.ExpiresAt)
		if err != nil {
			t.Fatal(err)
		}
		gotExpiry, err := time.Parse(time.RFC3339, got.ExpiresAt)
		if err != nil || !gotExpiry.Equal(wantExpiry) {
			t.Errorf("expiresAt = %q (%v), want %v", got.ExpiresAt, err, wantExpiry)
		}
		if got.TokenID != made.Token.ID || got.Name != "homepage" || got.Threshold != 7 ||
			got.OwnerKind != "user" || got.OwnerID != aliceID || got.OwnerName != "alice" {
			t.Errorf("item = %+v, want homepage at threshold 7 owned by alice (%s)", got, aliceID)
		}

		if rec := f.revokeToken(t, cookie, csrf, made.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
		}
		if out, _ := f.mustMyWarnings(t, cookie); len(out.Items) != 0 {
			t.Errorf("after the revoke items = %+v, want none", out.Items)
		}
	})
}
