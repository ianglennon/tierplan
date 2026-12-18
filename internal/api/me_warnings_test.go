// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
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

	// Each person's own list is told by the token IDs, so an item that should not be there fails by name.
	t.Run("each person reads only their own, and an instance admin also the service accounts'", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		for who, want := range map[string][]string{
			"alice": {w.ids["alice"]},
			"bob":   {w.ids["bob"]},
			"admin": {w.ids["admin"], w.ids["sa-90"], w.ids["sa-88"]},
		} {
			out, _ := w.f.mustMyWarnings(t, w.cookies[who])
			if got := warnedIDs(out); !slices.Equal(got, sortedCopy(want)) {
				t.Errorf("%s reads %v, want %v", who, got, sortedCopy(want))
			}
			for _, it := range out.Items {
				if it.Threshold != 7 {
					t.Errorf("%s: %s at threshold %d, want 7", who, it.Name, it.Threshold)
				}
			}
		}
		out, _ := w.f.mustMyWarnings(t, w.cookies["admin"])
		for _, it := range out.Items {
			switch it.TokenID {
			case w.ids["admin"]:
				if it.OwnerKind != "user" || it.OwnerID != "id-admin" || it.OwnerName != "admin" {
					t.Errorf("the admin's own item names %+v", it)
				}
			case w.ids["sa-90"], w.ids["sa-88"]:
				if it.OwnerKind != "service" || it.OwnerID != w.saID || it.OwnerName != "deploy-bot" {
					t.Errorf("a service account item names %+v, want service %s deploy-bot", it, w.saID)
				}
			default:
				t.Errorf("the admin reads another person's token %+v", it)
			}
		}
	})

	t.Run("an Admin of every environment who is no instance admin gets no service-account item", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		out, _ := w.f.mustMyWarnings(t, w.cookies["envadmin"])
		if got := warnedIDs(out); !slices.Equal(got, []string{w.ids["envadmin"]}) {
			t.Errorf("an environment Admin reads %v, want only %v", got, []string{w.ids["envadmin"]})
		}
	})

	t.Run("the next read after the admin loses the instance-admin flag holds no service-account item", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		cookie := w.cookies["root2"]
		want := sortedCopy([]string{w.ids["root2"], w.ids["sa-90"], w.ids["sa-88"]})
		out, _ := w.f.mustMyWarnings(t, cookie)
		if got := warnedIDs(out); !slices.Equal(got, want) {
			t.Fatalf("before the demotion root2 reads %v, want %v", got, want)
		}
		// The flag goes in the database; the same session reads again.
		if _, err := w.f.st.Write.Exec(`UPDATE users SET instance_admin = 0 WHERE id = 'id-root2'`); err != nil {
			t.Fatal(err)
		}
		out, _ = w.f.mustMyWarnings(t, cookie)
		if got := warnedIDs(out); !slices.Equal(got, []string{w.ids["root2"]}) {
			t.Errorf("after the demotion root2 reads %v, want only %v", got, []string{w.ids["root2"]})
		}
	})

	t.Run("a disabled service account's tokens are absent for the admin", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		cookie, csrf := w.f.signIn(t, "admin", false)
		if rec := w.f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts/"+w.saID+"/disable", ""); rec.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", rec.Code, rec.Body)
		}
		out, _ := w.f.mustMyWarnings(t, cookie)
		if got := warnedIDs(out); !slices.Equal(got, []string{w.ids["admin"]}) {
			t.Errorf("with the account disabled the admin reads %v, want only %v", got, []string{w.ids["admin"]})
		}
		if rec := w.f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts/"+w.saID+"/enable", ""); rec.Code != http.StatusOK {
			t.Fatalf("enable: %d %s", rec.Code, rec.Body)
		}
		out, _ = w.f.mustMyWarnings(t, cookie)
		if len(out.Items) != 3 {
			t.Errorf("with the account enabled again the admin reads %v, want 3 items", warnedIDs(out))
		}
	})

	t.Run("the answers are the same with API tokens off and with write tokens off", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		base := map[string][]tokenWarningResp{}
		for who, cookie := range w.cookies {
			out, _ := w.f.mustMyWarnings(t, cookie)
			if len(out.Items) == 0 {
				t.Fatalf("%s has nothing to compare", who)
			}
			base[who] = out.Items
		}
		for _, sw := range []struct {
			name   string
			tokens bool
			writes bool
		}{{"API tokens off", false, true}, {"write tokens off", true, false}, {"both off", false, false}} {
			w.f.inst.ApplyAPITokens(sw.tokens)
			w.f.inst.ApplyAPITokenWrites(sw.writes)
			for who, cookie := range w.cookies {
				out, _ := w.f.mustMyWarnings(t, cookie)
				if !reflect.DeepEqual(out.Items, base[who]) {
					t.Errorf("%s: %s reads %+v, want %+v", sw.name, who, out.Items, base[who])
				}
			}
		}
	})

	t.Run("a token of any kind is refused with session_required and a signed-out caller with 401", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		saID := f.addServiceAccount(t, "deploy-bot", "")
		adminCookie, adminCSRF := f.signIn(t, "admin", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		bearer := func(secret string) map[string]string { return map[string]string{"Authorization": "Bearer " + secret} }
		read := f.mustCreateToken(t, aliceCookie, aliceCSRF, f.expiryIn("alice-read", 90*24*time.Hour))
		adminRead := f.mustCreateToken(t, adminCookie, adminCSRF, f.expiryIn("admin-read", 90*24*time.Hour))
		write := f.mustCreateToken(t, adminCookie, adminCSRF,
			fmt.Sprintf(`{"name":"admin-write","mode":"write","currentPassword":%q,"expiresAt":%q}`, goodPassword, f.clk.now().Add(90*24*time.Hour).UTC().Format(time.RFC3339)))
		sa := f.mustCreateSAToken(t, adminCookie, adminCSRF, saID, f.expiryIn("ci", 90*24*time.Hour))
		// Day 84: every token has 6 days left and is still good, so a refusal is the route's and no token's.
		f.clk.t = f.clk.t.Add(84 * 24 * time.Hour)
		aliceCookie, _ = f.signIn(t, "alice", false)
		for _, c := range []struct {
			name        string
			cookie      string
			headers     map[string]string
			status      int
			problemType string
		}{
			{"a person's read token", "", bearer(read.Secret), http.StatusForbidden, "session_required"},
			{"an instance admin's read token", "", bearer(adminRead.Secret), http.StatusForbidden, "session_required"},
			{"an instance admin's write token", "", bearer(write.Secret), http.StatusForbidden, "session_required"},
			{"a service account's token", "", bearer(sa.Secret), http.StatusForbidden, "session_required"},
			{"signed out", "", nil, http.StatusUnauthorized, ""},
		} {
			rec := f.myWarnings(t, c.cookie, c.headers)
			if rec.Code != c.status {
				t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
				continue
			}
			if c.problemType != "" && problemType(t, rec) != c.problemType {
				t.Errorf("%s: problem %q, want %q", c.name, problemType(t, rec), c.problemType)
			}
			if strings.Contains(rec.Body.String(), `"items"`) || strings.Contains(rec.Body.String(), "alice-read") {
				t.Errorf("%s: a refusal carries warnings: %s", c.name, rec.Body)
			}
		}
		// The sessions still read.
		if out, _ := f.mustMyWarnings(t, aliceCookie); len(out.Items) != 1 {
			t.Errorf("alice reads %v, want her one token", warnedIDs(out))
		}
	})

	t.Run("the answers hold no secret, hash or hint", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		serviceShape := regexp.MustCompile(`tps_[A-Za-z0-9_-]{20,}`)
		keys := regexp.MustCompile(`"(hint|hash|prev[A-Za-z]*|secret|previousHint)"\s*:`)
		var hints []string
		for _, id := range w.ids {
			var hint string
			if err := w.f.st.Read.QueryRow(`SELECT hint FROM api_tokens WHERE id = ?`, id).Scan(&hint); err != nil {
				t.Fatal(err)
			}
			hints = append(hints, hint)
		}
		for who, cookie := range w.cookies {
			_, rec := w.f.mustMyWarnings(t, cookie)
			body := rec.Body.String()
			if secretShape.MatchString(body) || serviceShape.MatchString(body) || keys.MatchString(body) {
				t.Errorf("%s: the body carries a secret shape or a forbidden key: %s", who, body)
			}
			for _, h := range hints {
				if strings.Contains(body, h) {
					t.Errorf("%s: the body carries the hint %q", who, h)
				}
			}
			for name, secret := range w.secrets {
				if strings.Contains(body, secret) {
					t.Errorf("%s: the body carries the secret of %s", who, name)
				}
			}
		}
		logs := w.f.logs.String()
		for name, secret := range w.secrets {
			if strings.Contains(logs, secret) {
				t.Errorf("the server log carries the secret of %s", name)
			}
		}
	})

	t.Run("a person with no token at all gets items []", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "carol", false)
		cookie, _ := f.signIn(t, "carol", false)
		out, rec := f.mustMyWarnings(t, cookie)
		if len(out.Items) != 0 {
			t.Errorf("carol reads %+v, want none", out.Items)
		}
		if !strings.Contains(strings.ReplaceAll(rec.Body.String(), " ", ""), `"items":[]`) {
			t.Errorf("body = %s, want items []", rec.Body)
		}
	})

	t.Run("a token that has just expired, a revoke by an admin and a rotation to a later expiry", func(t *testing.T) {
		t.Parallel()
		w := newWarnWorld(t)
		// An hour past day 90 alice's token has expired, inside the week an expired token still warns: threshold 0.
		w.f.clk.t = w.f.clk.t.Add(6*24*time.Hour + time.Hour)
		cookie, _ := w.f.signIn(t, "alice", false)
		out, _ := w.f.mustMyWarnings(t, cookie)
		if len(out.Items) != 1 || out.Items[0].Threshold != 0 || out.Items[0].TokenID != w.ids["alice"] {
			t.Fatalf("alice reads %+v, want her token expired at threshold 0", out.Items)
		}
		// The admin revokes it: the next read of alice no longer holds it.
		adminCookie, adminCSRF := w.f.signIn(t, "admin", false)
		if rec := w.f.adminRevokeToken(t, adminCookie, adminCSRF, w.ids["alice"]); rec.Code != http.StatusNoContent {
			t.Fatalf("admin revoke: %d %s", rec.Code, rec.Body)
		}
		if out, _ := w.f.mustMyWarnings(t, cookie); len(out.Items) != 0 {
			t.Errorf("after the admin's revoke alice reads %+v, want none", out.Items)
		}
		// A rotation of bob's token to a far expiry takes it out too.
		bobCookie, bobCSRF := w.f.signIn(t, "bob", false)
		if rec := w.f.rotateToken(t, bobCookie, bobCSRF, w.ids["bob"],
			fmt.Sprintf(`{"expiresAt":%q}`, w.f.clk.now().Add(60*24*time.Hour).UTC().Format(time.RFC3339))); rec.Code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
		}
		if out, _ := w.f.mustMyWarnings(t, bobCookie); len(out.Items) != 0 {
			t.Errorf("after the rotation bob reads %+v, want none", out.Items)
		}
	})
}

// warnWorld is alice, bob, an Admin of every environment, a second instance admin and the first admin, each with one personal token, and a service account with two,
// all read at day 84 of their life: each has fewer than 7 days left, so each is at threshold 7.
type warnWorld struct {
	f    *authFixture
	saID string
	// ids is each token's ID by name: alice, bob, envadmin, root2, admin, sa-90 and sa-88.
	ids     map[string]string
	secrets map[string]string
	// cookies and csrfs are the sessions signed in after the clock moved, by person.
	cookies, csrfs map[string]string
}

func newWarnWorld(t *testing.T) *warnWorld {
	t.Helper()
	f := newAuthFixture(t, config.Config{})
	f.addUser(t, "alice", false)
	f.addUser(t, "bob", false)
	// envadmin is Admin of every environment and root2 a second instance admin, neither the first admin.
	f.addAllEnvAdmin(t, "envadmin")
	f.addUser(t, "root2", true)
	saID := f.addServiceAccount(t, "deploy-bot", "")
	w := &warnWorld{f: f, saID: saID, ids: map[string]string{}, secrets: map[string]string{}, cookies: map[string]string{}, csrfs: map[string]string{}}
	cookies := map[string][2]string{}
	for _, who := range []string{"alice", "bob", "envadmin", "root2", "admin"} {
		c, csrf := f.signIn(t, who, false)
		cookies[who] = [2]string{c, csrf}
		made := f.mustCreateToken(t, c, csrf, f.expiryIn(who+"-token", 90*24*time.Hour))
		w.ids[who], w.secrets[who] = made.Token.ID, made.Secret
	}
	for name, days := range map[string]time.Duration{"sa-90": 90, "sa-88": 88} {
		made := f.mustCreateSAToken(t, cookies["admin"][0], cookies["admin"][1], saID, f.expiryIn(name, days*24*time.Hour))
		w.ids[name], w.secrets[name] = made.Token.ID, made.Secret
	}
	f.clk.t = f.clk.t.Add(84 * 24 * time.Hour)
	for who := range cookies {
		w.cookies[who], w.csrfs[who] = f.signIn(t, who, false)
	}
	return w
}

// warnedIDs is the token IDs of an answer, sorted, so a list is compared whole whatever the order of equal
// expiries.
func warnedIDs(out tokenWarningsResp) []string {
	ids := make([]string, 0, len(out.Items))
	for _, it := range out.Items {
		ids = append(ids, it.TokenID)
	}
	slices.Sort(ids)
	return ids
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}
