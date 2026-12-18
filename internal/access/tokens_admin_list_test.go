// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"encoding/base64"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
)

// The admin token list: filters, search and the cursor (plan 44-05, TADM-01, D-08, AM-01).

// mkAdminToken makes a token of the owner for the list tests.
func (f *ownedFixture) mkAdminToken(t *testing.T, owner, name string, exp *time.Time, opts ...access.Option) access.TokenInfo {
	t.Helper()
	info, _, err := f.svc.CreateToken(f.ctx, testAdmin, owner, access.CreateTokenInput{Name: name, ExpiresAt: exp}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// adminList reads the admin list and fails the test on an error.
func (f *ownedFixture) adminList(t *testing.T, flt access.AdminTokenFilter) ([]access.AdminToken, string) {
	t.Helper()
	if flt.Limit == 0 {
		flt.Limit = 100
	}
	got, next, err := f.svc.ListAdminTokens(f.ctx, flt)
	if err != nil {
		t.Fatal(err)
	}
	return got, next
}

func adminTokenNames(items []access.AdminToken) []string {
	names := make([]string, 0, len(items))
	for _, it := range items {
		names = append(names, it.Name)
	}
	slices.Sort(names)
	return names
}

func adminTokenIDs(items []access.AdminToken) []string {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

func TestAdminTokenListPages(t *testing.T) {
	t.Run("three pages of 3, 3 and 1 with ties on the created time and no cursor on the last", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		var want []string
		// Three tokens at their own instants, then four at one instant.
		for i, name := range []string{"a", "b", "c"} {
			f.clk.t = testNow.Add(time.Duration(i) * time.Minute)
			want = append(want, f.mkAdminToken(t, "alice", name, nil).ID)
		}
		f.clk.t = testNow.Add(time.Hour)
		for _, name := range []string{"d", "e", "f", "g"} {
			want = append(want, f.mkAdminToken(t, "alice", name, nil).ID)
		}

		var seen []string
		cursor := ""
		var sizes []int
		for range 5 {
			page, next := f.adminList(t, access.AdminTokenFilter{Limit: 3, Cursor: cursor})
			sizes = append(sizes, len(page))
			seen = append(seen, adminTokenIDs(page)...)
			if next == "" {
				break
			}
			cursor = next
		}
		if !slices.Equal(sizes, []int{3, 3, 1}) {
			t.Fatalf("page sizes = %v, want [3 3 1]", sizes)
		}
		slices.Sort(want)
		got := slices.Clone(seen)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("saw %v, want each of %v exactly once", seen, want)
		}
		// Order: created time descending, then ID descending.
		all, _ := f.adminList(t, access.AdminTokenFilter{})
		for i := 1; i < len(all); i++ {
			a, b := all[i-1], all[i]
			if a.CreatedAt.Before(b.CreatedAt) || (a.CreatedAt.Equal(b.CreatedAt) && a.ID < b.ID) {
				t.Fatalf("row %d (%s %s) sorts before row %d (%s %s)", i-1, a.CreatedAt, a.ID, i, b.CreatedAt, b.ID)
			}
		}
		if !slices.Equal(seen, adminTokenIDs(all)) {
			t.Fatalf("paged order %v differs from the one page order %v", seen, adminTokenIDs(all))
		}
	})

	t.Run("a limit equal to the number of rows gives one page and no cursor", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		for _, name := range []string{"a", "b", "c"} {
			f.mkAdminToken(t, "alice", name, nil)
		}
		page, next := f.adminList(t, access.AdminTokenFilter{Limit: 3})
		if len(page) != 3 || next != "" {
			t.Fatalf("got %d rows and cursor %q, want 3 and none", len(page), next)
		}
		page, next = f.adminList(t, access.AdminTokenFilter{Limit: 2})
		if len(page) != 2 || next == "" {
			t.Fatalf("got %d rows and cursor %q, want 2 and a cursor", len(page), next)
		}
	})

	t.Run("a rotation, a use, a revoke and a new token between two pages move no row", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		var ids []string
		f.clk.t = testNow
		for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
			f.clk.t = f.clk.t.Add(time.Minute)
			ids = append(ids, f.mkAdminToken(t, "alice", name, nil).ID)
		}
		// Newest first, so the first page of 3 is g, f, e.
		first, cursor := f.adminList(t, access.AdminTokenFilter{Limit: 3})
		if cursor == "" || len(first) != 3 {
			t.Fatalf("first page = %d rows, cursor %q", len(first), cursor)
		}
		exp := f.clk.t.Add(48 * time.Hour)
		if _, _, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", ids[0], access.RotateTokenInput{ExpiresAt: &exp}); err != nil { // a: on the last page
			t.Fatal(err)
		}
		f.exec(t, `UPDATE api_tokens SET last_used_at = ?, last_used_ip = '10.0.0.1' WHERE id = ?`, f.clk.t.UnixNano(), ids[1]) // b
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", ids[3]); err != nil {                                            // d: on page 2
			t.Fatal(err)
		}
		f.clk.t = f.clk.t.Add(time.Minute)
		fresh := f.mkAdminToken(t, "alice", "fresh", nil)

		var rest []string
		for range 4 {
			page, next := f.adminList(t, access.AdminTokenFilter{Limit: 3, Cursor: cursor, Status: "all"})
			rest = append(rest, adminTokenIDs(page)...)
			if next == "" {
				break
			}
			cursor = next
		}
		// Page 2 and 3 hold d, c, b, a (the revoked d still counts under all), once each, and not the new one.
		want := []string{ids[3], ids[2], ids[1], ids[0]}
		if !slices.Equal(rest, want) {
			t.Fatalf("pages 2 and 3 = %v, want %v", rest, want)
		}
		if slices.Contains(rest, fresh.ID) {
			t.Fatal("the new token appears on a later page")
		}
		top, _ := f.adminList(t, access.AdminTokenFilter{Limit: 1})
		if len(top) != 1 || top[0].ID != fresh.ID {
			t.Fatalf("a fresh first page = %v, want the new token", adminTokenIDs(top))
		}
	})

	t.Run("a server with no tokens gives an empty, non-nil slice and no cursor", func(t *testing.T) {
		f := newOwnedFixture(t)
		got, next, err := f.svc.ListAdminTokens(f.ctx, access.AdminTokenFilter{Limit: 10})
		if err != nil || got == nil || len(got) != 0 || next != "" {
			t.Fatalf("got %#v, %q, %v; want an empty non-nil slice, no cursor", got, next, err)
		}
	})
}

func TestAdminTokenListFilters(t *testing.T) {
	// seeded has one token in each state: live "live", expiring "ends" (the clock is at its expiry), "gone"
	// (expired earlier), "stopped" (revoked) and "both" (expired and revoked).
	seeded := func(t *testing.T) *ownedFixture {
		t.Helper()
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.mkAdminToken(t, "alice", "live", nil)
		at := testNow.Add(time.Hour)
		f.mkAdminToken(t, "alice", "ends", &at)
		soon := testNow.Add(30 * time.Minute)
		f.mkAdminToken(t, "alice", "gone", &soon)
		f.mkAdminToken(t, "alice", "stopped", nil)
		both := f.mkAdminToken(t, "alice", "both", &soon)
		// Revoke "stopped" and "both" now, then move the clock to the instant "ends" expires.
		list, _ := f.adminList(t, access.AdminTokenFilter{})
		for _, it := range list {
			if it.Name == "stopped" || it.Name == both.Name {
				if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", it.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
		f.clk.t = at
		return f
	}

	t.Run("no status gives active and expired; each status gives its set", func(t *testing.T) {
		f := seeded(t)
		for _, c := range []struct {
			status string
			want   []string
		}{
			{"", []string{"ends", "gone", "live"}},
			{"active", []string{"live"}},
			{"expired", []string{"ends", "gone"}},
			{"revoked", []string{"both", "stopped"}},
			{"all", []string{"both", "ends", "gone", "live", "stopped"}},
		} {
			got, _ := f.adminList(t, access.AdminTokenFilter{Status: c.status})
			if names := adminTokenNames(got); !slices.Equal(names, c.want) {
				t.Errorf("status %q = %v, want %v", c.status, names, c.want)
			}
		}
	})

	t.Run("a token at its expiry instant is expired, and revoked wins over expired", func(t *testing.T) {
		f := seeded(t)
		got, _ := f.adminList(t, access.AdminTokenFilter{Status: "all"})
		byName := map[string]access.AdminToken{}
		for _, it := range got {
			byName[it.Name] = it
		}
		for name, want := range map[string]string{"live": "active", "ends": "expired", "gone": "expired", "stopped": "revoked", "both": "revoked"} {
			if byName[name].Status != want {
				t.Errorf("%s status = %q, want %q", name, byName[name].Status, want)
			}
		}
	})

	t.Run("kind user and kind service, with status and q", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addServiceAccount(t, "deploy-bot")
		f.mkAdminToken(t, "alice", "homepage", nil)
		f.mkAdminToken(t, "alice", "ci", nil)
		f.mkAdminToken(t, "deploy-bot", "ci", nil, access.ForServiceAccount())
		f.mkAdminToken(t, "deploy-bot", "backup", nil, access.ForServiceAccount())
		all, _ := f.adminList(t, access.AdminTokenFilter{})
		for _, it := range all {
			if it.Owner.Kind == "service" && it.Name == "backup" {
				if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, it.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, c := range []struct {
			name string
			flt  access.AdminTokenFilter
			want []string
		}{
			{"user", access.AdminTokenFilter{Kind: "user"}, []string{"ci", "homepage"}},
			{"service", access.AdminTokenFilter{Kind: "service"}, []string{"ci"}},
			{"service revoked", access.AdminTokenFilter{Kind: "service", Status: "revoked"}, []string{"backup"}},
			{"user with q", access.AdminTokenFilter{Kind: "user", Query: "home"}, []string{"homepage"}},
			{"q over the owner name", access.AdminTokenFilter{Query: "deploy"}, []string{"ci"}},
			{"q with a status that excludes it", access.AdminTokenFilter{Query: "backup"}, nil},
		} {
			got, _ := f.adminList(t, c.flt)
			names := adminTokenNames(got)
			if len(c.want) == 0 && len(names) == 0 {
				continue
			}
			if !slices.Equal(names, c.want) {
				t.Errorf("%s = %v, want %v", c.name, names, c.want)
			}
		}
	})

	t.Run("a revoked service account token shows when and by whom, wherever it was revoked (AM-01)", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addServiceAccount(t, "deploy-bot")
		viaOwnerRoute := f.mkAdminToken(t, "deploy-bot", "one", nil, access.ForServiceAccount())
		viaAdminRoute := f.mkAdminToken(t, "deploy-bot", "two", nil, access.ForServiceAccount())
		f.addUser(t, testAdmin.ID) // the revoker's name comes from users: addUser gives the ID as the username
		f.clk.t = testNow.Add(time.Minute)
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "deploy-bot", viaOwnerRoute.ID, access.ForServiceAccount()); err != nil {
			t.Fatal(err)
		}
		f.clk.t = testNow.Add(2 * time.Minute)
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, viaAdminRoute.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := f.adminList(t, access.AdminTokenFilter{Kind: "service", Status: "revoked"})
		if len(got) != 2 {
			t.Fatalf("got %d revoked service account tokens, want 2", len(got))
		}
		for _, it := range got {
			want := testNow.Add(time.Minute)
			if it.ID == viaAdminRoute.ID {
				want = testNow.Add(2 * time.Minute)
			}
			if it.RevokedAt == nil || !it.RevokedAt.Equal(want) || it.RevokedByName != testAdmin.ID {
				t.Errorf("%s: revoked at %v by %q, want %v by %s", it.Name, it.RevokedAt, it.RevokedByName, want, testAdmin.ID)
			}
		}
	})

	t.Run("q matches part of a token or owner name regardless of ASCII case and trims spaces", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "Alice-Ops")
		f.addUser(t, "bob")
		f.mkAdminToken(t, "Alice-Ops", "Homepage", nil)
		f.mkAdminToken(t, "bob", "backup", nil)
		for q, want := range map[string][]string{
			"home":      {"Homepage"},
			"  HOME  ":  {"Homepage"},
			"alice":     {"Homepage"},
			"OPS":       {"Homepage"},
			"bob":       {"backup"},
			"":          {"Homepage", "backup"},
			"   ":       {"Homepage", "backup"},
			"nomatch":   nil,
			"homepage2": nil,
		} {
			got, _ := f.adminList(t, access.AdminTokenFilter{Query: q})
			names := adminTokenNames(got)
			if len(want) == 0 && len(names) == 0 {
				continue
			}
			if !slices.Equal(names, want) {
				t.Errorf("q %q = %v, want %v", q, names, want)
			}
		}
	})

	t.Run("percent, underscore, quote and backslash match only themselves", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		for _, name := range []string{"100%", "a_b", "it's", `back\slash`, "plain", "aXb"} {
			f.mkAdminToken(t, "alice", name, nil)
		}
		for q, want := range map[string][]string{
			"%":        {"100%"},
			"_":        {"a_b"},
			"'":        {"it's"},
			`\`:        {`back\slash`},
			"a_b":      {"a_b"},
			"' OR 1=1": nil,
			"%' OR '1": nil,
		} {
			got, _ := f.adminList(t, access.AdminTokenFilter{Query: q})
			names := adminTokenNames(got)
			if len(want) == 0 && len(names) == 0 {
				continue
			}
			if !slices.Equal(names, want) {
				t.Errorf("q %q = %v, want %v", q, names, want)
			}
		}
	})

	t.Run("revoked rows carry RevokedAt and the revoker, an unknown revoker gives an empty name, a deleted owner is marked", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		known := f.mkAdminToken(t, "alice", "known", nil)
		unknown := f.mkAdminToken(t, "alice", "unknown", nil)
		f.mkAdminToken(t, "bob", "bobs", nil)
		f.addUser(t, testAdmin.ID)
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, known.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, unknown.ID); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE api_tokens SET revoked_by = 'nobody' WHERE id = ?`, unknown.ID)
		if err := f.svc.DeleteUser(f.ctx, testAdmin, "bob"); err != nil {
			t.Fatal(err)
		}
		got, _ := f.adminList(t, access.AdminTokenFilter{Status: "all"})
		byName := map[string]access.AdminToken{}
		for _, it := range got {
			byName[it.Name] = it
		}
		if k := byName["known"]; k.RevokedAt == nil || k.RevokedByName != testAdmin.ID {
			t.Errorf("known = %+v, want a revoke time and the admin's name", k)
		}
		if u := byName["unknown"]; u.RevokedAt == nil || u.RevokedByName != "" || u.Status != "revoked" {
			t.Errorf("unknown = %+v, want revoked with an empty revoker name", u)
		}
		if b := byName["bobs"]; !b.Owner.Deleted || b.Owner.Name != "bob" {
			t.Errorf("bobs owner = %+v, want deleted with its name kept", b.Owner)
		}
		if a := byName["known"]; a.Owner.Deleted || a.Owner.Disabled {
			t.Errorf("alice's owner = %+v, want live", a.Owner)
		}
	})
}

func TestAdminTokenListCursor(t *testing.T) {
	f := newOwnedFixture(t)
	f.addUser(t, "alice")
	f.mkAdminToken(t, "alice", "a", nil)
	f.mkAdminToken(t, "alice", "b", nil)

	t.Run("an empty string starts at the top", func(t *testing.T) {
		got, _ := f.adminList(t, access.AdminTokenFilter{Cursor: ""})
		if len(got) != 2 {
			t.Fatalf("got %d rows, want 2", len(got))
		}
	})

	t.Run("a cursor the server did not write is ErrTokenCursor", func(t *testing.T) {
		long := make([]byte, 65)
		for i := range long {
			long[i] = 'x'
		}
		enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
		for name, cur := range map[string]string{
			"not base64url":      "!!!not base64!!!",
			"padded":             "MTIzOmFiYw==",
			"no separator":       enc("123abc"),
			"non-numeric time":   enc("abc:id"),
			"empty id":           enc("123:"),
			"id over 64 chars":   enc("123:" + string(long)),
			"empty time":         enc(":id"),
			"negative time":      enc("-5:id"),
			"only whitespace":    "  ",
			"a plain number":     "42",
			"a very long string": string(long) + string(long) + string(long),
		} {
			_, _, err := f.svc.ListAdminTokens(f.ctx, access.AdminTokenFilter{Limit: 10, Cursor: cur})
			if !errors.Is(err, access.ErrTokenCursor) {
				t.Errorf("%s: err = %v, want ErrTokenCursor", name, err)
			}
		}
	})
}
