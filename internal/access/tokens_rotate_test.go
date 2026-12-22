// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
)

// Token rotation (Phase 41, plan 41-11, TOK-05, D-09 to D-11).

// bearerAt authenticates secret through a bearer that reads the fixture clock.
func (f *ownedFixture) bearerAt(secret string) error {
	req := httptest.NewRequest("GET", "/api/fleet/summary", nil)
	_, err := auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now, Enabled: func() bool { return true }}).Authenticate(req, secret)
	return err
}

func TestRotateToken(t *testing.T) {
	t.Run("both secrets until the overlap ends", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, oldSecret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		exp := testNow.Add(90 * 24 * time.Hour)
		rotated, newSecret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", info.ID, access.RotateTokenInput{ExpiresAt: &exp})
		if err != nil {
			t.Fatal(err)
		}
		if rotated.ID != info.ID || newSecret == oldSecret {
			t.Fatalf("rotated id %q, secrets equal %v; want the same token with a new secret", rotated.ID, newSecret == oldSecret)
		}
		for name, secret := range map[string]string{"old": oldSecret, "new": newSecret} {
			if err := f.bearerAt(secret); err != nil {
				t.Fatalf("%s secret inside the overlap: %v", name, err)
			}
		}

		var prevUntil int64
		if err := f.st.Read.QueryRow(`SELECT prev_expires_at FROM api_tokens WHERE id = ?`, info.ID).Scan(&prevUntil); err != nil {
			t.Fatal(err)
		}
		if want := testNow.Add(access.TokenRotationOverlap).UnixNano(); prevUntil != want {
			t.Fatalf("prev_expires_at = %d, want now + 1h (%d)", prevUntil, want)
		}
		f.clk.t = time.Unix(0, prevUntil).UTC() // the window is half-open: the overlap is over at this instant
		var ref *httpx.AuthRefusal
		if err := f.bearerAt(oldSecret); !errors.As(err, &ref) || ref.Reason != auth.ReasonTokenRotated {
			t.Fatalf("old secret at the end of the overlap: %v, want a rotated refusal", err)
		}
		if err := f.bearerAt(newSecret); err != nil {
			t.Fatalf("new secret after the overlap: %v", err)
		}
	})

	// setup is alice with an operator role on env-a and a viewer role on env-b.
	setup := func(t *testing.T) *ownedFixture {
		t.Helper()
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		f.addEnv(t, "env-a", "Alpha")
		f.addEnv(t, "env-b", "Bravo")
		f.assign(t, "alice", "operator", "env-a")
		f.assign(t, "alice", "viewer", "env-b")
		return f
	}
	create := func(t *testing.T, f *ownedFixture, in access.CreateTokenInput) (access.TokenInfo, string) {
		t.Helper()
		info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", in)
		if err != nil {
			t.Fatalf("create %+v: %v", in, err)
		}
		return info, secret
	}
	rotate := func(t *testing.T, f *ownedFixture, id string, in access.RotateTokenInput) (access.TokenInfo, string) {
		t.Helper()
		info, secret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", id, in)
		if err != nil {
			t.Fatalf("rotate: %v", err)
		}
		return info, secret
	}
	// prevOf reads the hash and the previous-secret columns directly; the previous ones are nil when NULL.
	prevOf := func(t *testing.T, f *ownedFixture, id string) (hash []byte, prevHash []byte, prevHint *string, prevUntil *int64) {
		t.Helper()
		if err := f.st.Read.QueryRow(`SELECT hash, prev_hash, prev_hint, prev_expires_at FROM api_tokens WHERE id = ?`, id).
			Scan(&hash, &prevHash, &prevHint, &prevUntil); err != nil {
			t.Fatal(err)
		}
		return hash, prevHash, prevHint, prevUntil
	}
	refusedAs := func(t *testing.T, f *ownedFixture, secret, reason string) {
		t.Helper()
		var ref *httpx.AuthRefusal
		if err := f.bearerAt(secret); !errors.As(err, &ref) || ref.Reason != reason {
			t.Fatalf("bearer = %v, want a %s refusal", err, reason)
		}
	}
	at := func(d time.Duration) *time.Time { v := testNow.Add(d); return &v }

	t.Run("keeps scope", func(t *testing.T) {
		f := setup(t)
		info, oldSecret := create(t, f, access.CreateTokenInput{Name: "deployer", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-a", "env-b"}})
		const cols = `SELECT id, owner_id, name, mode, env_scope, created_at, created_by FROM api_tokens WHERE id = ?`
		type scope struct {
			ID, Owner, Name, Mode, EnvScope, CreatedBy string
			CreatedAt                                  int64
		}
		read := func() (s scope) {
			if err := f.st.Read.QueryRow(cols, info.ID).Scan(&s.ID, &s.Owner, &s.Name, &s.Mode, &s.EnvScope, &s.CreatedAt, &s.CreatedBy); err != nil {
				t.Fatal(err)
			}
			return s
		}
		envRows := func() []string {
			rows, err := f.st.Read.Query(`SELECT env_id FROM api_token_envs WHERE token_id = ? ORDER BY env_id`, info.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var e string
				if err := rows.Scan(&e); err != nil {
					t.Fatal(err)
				}
				out = append(out, e)
			}
			return out
		}
		before, beforeEnvs := read(), envRows()
		oldHash, _, _, _ := prevOf(t, f, info.ID)
		var oldHint string
		if err := f.st.Read.QueryRow(`SELECT hint FROM api_tokens WHERE id = ?`, info.ID).Scan(&oldHint); err != nil {
			t.Fatal(err)
		}

		f.clk.t = testNow.Add(time.Minute)
		exp := at(90 * 24 * time.Hour)
		rotated, newSecret := rotate(t, f, info.ID, access.RotateTokenInput{ExpiresAt: exp})
		if after := read(); after != before {
			t.Fatalf("row after = %+v, want unchanged %+v", after, before)
		}
		if got := envRows(); !slices.Equal(got, beforeEnvs) {
			t.Fatalf("environments after = %v, want %v", got, beforeEnvs)
		}
		newHash, prevHash, prevHint, _ := prevOf(t, f, info.ID)
		if !bytes.Equal(newHash, auth.HashToken(newSecret)) || bytes.Equal(newHash, oldHash) {
			t.Fatal("the stored hash is not the new secret's")
		}
		if !bytes.Equal(prevHash, oldHash) || prevHint == nil || *prevHint != oldHint {
			t.Fatal("the previous hash and hint are not the old secret's")
		}
		if rotated.Hint != auth.TokenHint(newSecret) || rotated.Hint == oldHint {
			t.Fatalf("hint = %q, want the new secret's", rotated.Hint)
		}
		var stored int64
		if err := f.st.Read.QueryRow(`SELECT expires_at FROM api_tokens WHERE id = ?`, info.ID).Scan(&stored); err != nil || stored != exp.UnixNano() {
			t.Fatalf("expires_at = %d, %v; want %d", stored, err, exp.UnixNano())
		}
		if err := f.bearerAt(oldSecret); err != nil {
			t.Fatalf("old secret in the overlap: %v", err)
		}

		// Never: a nil expiry stores NULL.
		_, _ = rotate(t, f, info.ID, access.RotateTokenInput{})
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND expires_at IS NULL`, info.ID); n != 1 {
			t.Fatal("a nil expiry did not store NULL")
		}
		if after := read(); after != before {
			t.Fatalf("row after the second rotation = %+v, want unchanged %+v", after, before)
		}
	})

	t.Run("expires within the hour", func(t *testing.T) {
		f := setup(t)
		oldExpiry := testNow.Add(10 * time.Minute)
		info, oldSecret := create(t, f, access.CreateTokenInput{Name: "short", ExpiresAt: &oldExpiry})
		_, newSecret := rotate(t, f, info.ID, access.RotateTokenInput{ExpiresAt: at(24 * time.Hour)})
		_, _, _, until := prevOf(t, f, info.ID)
		if until == nil || *until != oldExpiry.UnixNano() {
			t.Fatalf("prev_expires_at = %v, want the old expiry %d, not now + 1h", until, oldExpiry.UnixNano())
		}
		f.clk.t = oldExpiry.Add(-time.Nanosecond)
		if err := f.bearerAt(oldSecret); err != nil {
			t.Fatalf("old secret just before the old expiry: %v", err)
		}
		f.clk.t = oldExpiry
		refusedAs(t, f, oldSecret, auth.ReasonTokenRotated)
		if err := f.bearerAt(newSecret); err != nil {
			t.Fatalf("new secret: %v", err)
		}
	})

	t.Run("stop now", func(t *testing.T) {
		f := setup(t)
		info, oldSecret := create(t, f, access.CreateTokenInput{Name: "ci"})
		rotated, newSecret := rotate(t, f, info.ID, access.RotateTokenInput{StopPrevious: true})
		_, prevHash, prevHint, until := prevOf(t, f, info.ID)
		if prevHash != nil || prevHint != nil || until != nil {
			t.Fatalf("prev columns = %v %v %v, want all NULL", prevHash, prevHint, until)
		}
		if rotated.PreviousUntil != nil {
			t.Fatalf("PreviousUntil = %v, want nil", rotated.PreviousUntil)
		}
		refusedAs(t, f, oldSecret, auth.ReasonUnknownToken)
		if err := f.bearerAt(newSecret); err != nil {
			t.Fatalf("new secret: %v", err)
		}
	})

	t.Run("expired token", func(t *testing.T) {
		f := setup(t)
		info, oldSecret := create(t, f, access.CreateTokenInput{Name: "old", ExpiresAt: at(time.Hour)})
		f.clk.t = testNow.Add(2 * time.Hour) // expired an hour ago
		refusedAs(t, f, oldSecret, auth.ReasonTokenExpired)
		exp := f.clk.t.Add(24 * time.Hour)
		_, newSecret := rotate(t, f, info.ID, access.RotateTokenInput{ExpiresAt: &exp})
		_, prevHash, prevHint, until := prevOf(t, f, info.ID)
		if prevHash != nil || prevHint != nil || until != nil {
			t.Fatalf("prev columns = %v %v %v, want all NULL for an expired token", prevHash, prevHint, until)
		}
		if err := f.bearerAt(newSecret); err != nil {
			t.Fatalf("the revived token's new secret: %v", err)
		}
		refusedAs(t, f, oldSecret, auth.ReasonUnknownToken)
	})

	t.Run("expired name reused", func(t *testing.T) {
		f := setup(t)
		old, _ := create(t, f, access.CreateTokenInput{Name: "ci", ExpiresAt: at(time.Hour)})
		f.clk.t = testNow.Add(2 * time.Hour)
		create(t, f, access.CreateTokenInput{Name: "ci"}) // the name is free now, a newer live token takes it
		oldHash, _, _, _ := prevOf(t, f, old.ID)
		audits := f.count(t, `SELECT COUNT(*) FROM audit_log`)
		if _, secret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", old.ID, access.RotateTokenInput{}); !errors.Is(err, access.ErrTokenNameTaken) || secret != "" {
			t.Fatalf("err = %v, secret %q; want ErrTokenNameTaken and no secret", err, secret)
		}
		if h, _, _, _ := prevOf(t, f, old.ID); !bytes.Equal(h, oldHash) {
			t.Fatal("a refused rotation changed the hash")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != audits {
			t.Fatalf("audit rows %d -> %d, want no change", audits, n)
		}
	})

	t.Run("a live token keeps its own name", func(t *testing.T) {
		f := setup(t)
		info, _ := create(t, f, access.CreateTokenInput{Name: "ci"})
		rotate(t, f, info.ID, access.RotateTokenInput{}) // its own row never counts as a collision
	})

	fill := func(t *testing.T, f *ownedFixture, n int) {
		t.Helper()
		for i := range n {
			create(t, f, access.CreateTokenInput{Name: "t" + string(rune('A'+i/26)) + string(rune('a'+i%26))})
		}
	}

	t.Run("expired over the cap", func(t *testing.T) {
		f := setup(t)
		old, _ := create(t, f, access.CreateTokenInput{Name: "old", ExpiresAt: at(time.Hour)})
		f.clk.t = testNow.Add(2 * time.Hour)
		fill(t, f, access.MaxLiveTokens)
		oldHash, _, _, _ := prevOf(t, f, old.ID)
		audits := f.count(t, `SELECT COUNT(*) FROM audit_log`)
		_, _, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", old.ID, access.RotateTokenInput{})
		var lim *access.TokenLimitError
		if !errors.Is(err, access.ErrTokenLimit) || !errors.As(err, &lim) || lim.Live != access.MaxLiveTokens {
			t.Fatalf("err = %v, want a TokenLimitError for %d live tokens", err, access.MaxLiveTokens)
		}
		if h, _, _, _ := prevOf(t, f, old.ID); !bytes.Equal(h, oldHash) {
			t.Fatal("a refused rotation changed the hash")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != audits {
			t.Fatalf("audit rows %d -> %d, want no change", audits, n)
		}
	})

	t.Run("a live token at the cap rotates", func(t *testing.T) {
		f := setup(t)
		info, _ := create(t, f, access.CreateTokenInput{Name: "first"})
		fill(t, f, access.MaxLiveTokens-1)
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != access.MaxLiveTokens {
			t.Fatalf("tokens = %d, want %d", n, access.MaxLiveTokens)
		}
		rotate(t, f, info.ID, access.RotateTokenInput{})
	})

	t.Run("first rotation and twice", func(t *testing.T) {
		f := setup(t)
		info, a := create(t, f, access.CreateTokenInput{Name: "ci"})
		hashA, _, _, _ := prevOf(t, f, info.ID)
		if _, prevHash, _, until := prevOf(t, f, info.ID); prevHash != nil || until != nil {
			t.Fatal("a fresh token has stale previous values")
		}
		_, b := rotate(t, f, info.ID, access.RotateTokenInput{})
		hashB, prevHash, _, _ := prevOf(t, f, info.ID)
		if !bytes.Equal(prevHash, hashA) {
			t.Fatal("the first rotation did not store the original secret as previous")
		}

		f.clk.t = testNow.Add(10 * time.Minute)
		_, c := rotate(t, f, info.ID, access.RotateTokenInput{})
		hashC, prevHash, _, until := prevOf(t, f, info.ID)
		if !bytes.Equal(prevHash, hashB) || bytes.Equal(hashC, hashB) {
			t.Fatal("the second rotation did not store the first rotation's secret as previous")
		}
		if want := f.clk.t.Add(access.TokenRotationOverlap).UnixNano(); until == nil || *until != want {
			t.Fatalf("prev_expires_at = %v, want %d", until, want)
		}
		refusedAs(t, f, a, auth.ReasonUnknownToken)
		for name, secret := range map[string]string{"b": b, "c": c} {
			if err := f.bearerAt(secret); err != nil {
				t.Fatalf("secret %s: %v", name, err)
			}
		}
	})

	t.Run("not found", func(t *testing.T) {
		f := setup(t)
		mine, _ := create(t, f, access.CreateTokenInput{Name: "mine"})
		revoked, _ := create(t, f, access.CreateTokenInput{Name: "gone"})
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", revoked.ID); err != nil {
			t.Fatal(err)
		}
		hashBefore, _, _, _ := prevOf(t, f, mine.ID)
		audits := f.count(t, `SELECT COUNT(*) FROM audit_log`)
		for name, c := range map[string]struct{ owner, id string }{
			"unknown":     {"alice", "no-such-token"},
			"revoked":     {"alice", revoked.ID},
			"other owner": {"bob", mine.ID},
		} {
			if _, secret, err := f.svc.RotateToken(f.ctx, testAdmin, c.owner, c.id, access.RotateTokenInput{}); !errors.Is(err, access.ErrTokenNotFound) || secret != "" {
				t.Fatalf("%s: err = %v, secret %q; want ErrTokenNotFound", name, err, secret)
			}
			if mode, err := f.svc.TokenMode(f.ctx, c.owner, c.id); !errors.Is(err, access.ErrTokenNotFound) || mode != "" {
				t.Fatalf("%s: TokenMode = %q, %v; want ErrTokenNotFound", name, mode, err)
			}
		}
		if h, _, _, _ := prevOf(t, f, mine.ID); !bytes.Equal(h, hashBefore) {
			t.Fatal("a refused rotation changed the token")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != audits {
			t.Fatalf("audit rows %d -> %d, want no change", audits, n)
		}
	})

	t.Run("token mode", func(t *testing.T) {
		f := setup(t)
		w, _ := create(t, f, access.CreateTokenInput{Name: "w", Mode: "write"})
		r, _ := create(t, f, access.CreateTokenInput{Name: "r"})
		for id, want := range map[string]string{w.ID: "write", r.ID: "read"} {
			if got, err := f.svc.TokenMode(f.ctx, "alice", id); err != nil || got != want {
				t.Fatalf("TokenMode(%s) = %q, %v; want %q", id, got, err, want)
			}
		}
	})

	t.Run("bad expiry", func(t *testing.T) {
		f := setup(t)
		info, _ := create(t, f, access.CreateTokenInput{Name: "ci"})
		hashBefore, _, _, _ := prevOf(t, f, info.ID)
		audits := f.count(t, `SELECT COUNT(*) FROM audit_log`)
		far := testNow.AddDate(access.MaxTokenYears+1, 0, 0)
		for _, exp := range []time.Time{testNow, testNow.Add(-time.Hour), far} {
			if _, secret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", info.ID, access.RotateTokenInput{ExpiresAt: &exp}); !errors.Is(err, access.ErrTokenExpiry) || secret != "" {
				t.Fatalf("expiry %v: err = %v, secret %q; want ErrTokenExpiry", exp, err, secret)
			}
		}
		if h, _, _, _ := prevOf(t, f, info.ID); !bytes.Equal(h, hashBefore) {
			t.Fatal("a refused rotation changed the token")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != audits {
			t.Fatalf("audit rows %d -> %d, want no change", audits, n)
		}
	})

	t.Run("keep expiry", func(t *testing.T) {
		f := setup(t)
		exp := testNow.Add(90 * 24 * time.Hour).UTC()
		info, _ := create(t, f, access.CreateTokenInput{Name: "ci", ExpiresAt: &exp})
		got, _ := rotate(t, f, info.ID, access.RotateTokenInput{KeepExpiry: true, ExpiresAt: at(time.Hour)})
		if got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
			t.Fatalf("ExpiresAt = %v, want the kept %v (KeepExpiry ignores ExpiresAt)", got.ExpiresAt, exp)
		}
		never, _ := create(t, f, access.CreateTokenInput{Name: "never"})
		if got, _ := rotate(t, f, never.ID, access.RotateTokenInput{KeepExpiry: true}); got.ExpiresAt != nil {
			t.Fatalf("a never-expiring token kept ExpiresAt = %v, want nil", got.ExpiresAt)
		}
		if err := f.svc.ValidateRotateToken(access.RotateTokenInput{KeepExpiry: true}); err != nil {
			t.Fatalf("ValidateRotateToken(KeepExpiry) = %v, want nil", err)
		}
		short, _ := create(t, f, access.CreateTokenInput{Name: "short", ExpiresAt: at(time.Hour)})
		f.clk.t = testNow.Add(2 * time.Hour)
		hashBefore, _, _, _ := prevOf(t, f, short.ID)
		if _, secret, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", short.ID, access.RotateTokenInput{KeepExpiry: true}); !errors.Is(err, access.ErrTokenExpiry) || secret != "" {
			t.Fatalf("keeping a passed expiry: err = %v, secret %q; want ErrTokenExpiry", err, secret)
		}
		if h, _, _, _ := prevOf(t, f, short.ID); !bytes.Equal(h, hashBefore) {
			t.Fatal("a refused rotation changed the token")
		}
	})

	// ValidateRotateTokenFor lets a handler refuse before the password is asked (D-16).
	t.Run("validate for a known token", func(t *testing.T) {
		f := setup(t)
		live, _ := create(t, f, access.CreateTokenInput{Name: "live", ExpiresAt: at(24 * time.Hour)})
		never, _ := create(t, f, access.CreateTokenInput{Name: "never"})
		short, _ := create(t, f, access.CreateTokenInput{Name: "short", ExpiresAt: at(time.Hour)})
		keep := access.RotateTokenInput{KeepExpiry: true}
		check := func(name, owner, id string, in access.RotateTokenInput, want error) {
			t.Helper()
			if err := f.svc.ValidateRotateTokenFor(f.ctx, owner, id, in); !errors.Is(err, want) {
				t.Errorf("%s: err = %v, want %v", name, err, want)
			}
		}
		check("live, keep", "alice", live.ID, keep, nil)
		check("never, keep", "alice", never.ID, keep, nil)
		check("unknown, keep", "alice", "no-such-token", keep, access.ErrTokenNotFound)
		check("other owner, keep", "bob", live.ID, keep, access.ErrTokenNotFound)
		check("explicit past expiry", "alice", live.ID, access.RotateTokenInput{ExpiresAt: at(-time.Hour)}, access.ErrTokenExpiry)
		check("explicit future expiry", "alice", short.ID, access.RotateTokenInput{ExpiresAt: at(time.Hour)}, nil)
		f.clk.t = testNow.Add(2 * time.Hour)
		check("passed, keep", "alice", short.ID, keep, access.ErrTokenExpiry)
		check("passed, new expiry", "alice", short.ID, access.RotateTokenInput{ExpiresAt: at(3 * time.Hour)}, nil)
		check("live after the clock moved, keep", "alice", live.ID, keep, nil)
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.rotated'`); n != 0 {
			t.Errorf("token.rotated rows = %d, want 0: validating writes nothing", n)
		}
	})

	t.Run("audit", func(t *testing.T) {
		f := setup(t)
		info, oldSecret := create(t, f, access.CreateTokenInput{Name: "deployer", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-b", "env-a"}})
		exp := at(90 * 24 * time.Hour)
		_, newSecret := rotate(t, f, info.ID, access.RotateTokenInput{ExpiresAt: exp})
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.rotated'`); n != 1 {
			t.Fatalf("token.rotated rows = %d, want 1", n)
		}
		want := map[string]string{
			"credential_id": info.ID, "owner_id": "alice", "name": "deployer", "mode": "write", "env_scope": "listed",
			"env_count": "2", "env_ids": "env-a,env-b", "expires_at": exp.UTC().Format(time.RFC3339),
			"previous_until": testNow.Add(time.Hour).UTC().Format(time.RFC3339),
		}
		got := f.detailsMap(t, "token.rotated")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("details = %v, want %v", got, want)
		}
		for k, v := range got {
			if v == oldSecret || v == newSecret {
				t.Fatalf("details[%s] is a secret", k)
			}
		}
		var tt, tid string
		if err := f.st.Read.QueryRow(`SELECT target_type, target_id FROM audit_log WHERE action = 'token.rotated'`).Scan(&tt, &tid); err != nil || tt != "api_token" || tid != info.ID {
			t.Fatalf("target = %q %q (%v), want api_token %s", tt, tid, err, info.ID)
		}
	})

	t.Run("audit of stop now and of an all token", func(t *testing.T) {
		f := setup(t)
		info, _ := create(t, f, access.CreateTokenInput{Name: "ci"})
		rotate(t, f, info.ID, access.RotateTokenInput{StopPrevious: true})
		want := map[string]string{
			"credential_id": info.ID, "owner_id": "alice", "name": "ci", "mode": "read", "env_scope": "all",
			"env_count": "0", "expires_at": "never", "previous_until": "now",
		}
		if got := f.detailsMap(t, "token.rotated"); !reflect.DeepEqual(got, want) {
			t.Fatalf("details = %v, want %v", got, want)
		}
	})

	t.Run("results carry envs and previousUntil", func(t *testing.T) {
		f := setup(t)
		listed, _ := create(t, f, access.CreateTokenInput{Name: "deployer", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-b", "env-a"}})
		plain, _ := create(t, f, access.CreateTokenInput{Name: "plain"})
		listOf := func(id string) access.TokenInfo {
			t.Helper()
			all, err := f.svc.ListTokens(f.ctx, "alice")
			if err != nil {
				t.Fatal(err)
			}
			for _, ti := range all {
				if ti.ID == id {
					return ti
				}
			}
			t.Fatalf("token %s is not listed", id)
			return access.TokenInfo{}
		}
		wantEnvs := []access.TokenEnv{{ID: "env-a", Name: "Alpha", Reachable: true}, {ID: "env-b", Name: "Bravo", Reachable: true}}
		if got := listOf(listed.ID); !reflect.DeepEqual(got.Envs, wantEnvs) || got.PreviousUntil != nil {
			t.Fatalf("listed before rotation: envs %v, previous %v; want %v and none", got.Envs, got.PreviousUntil, wantEnvs)
		}
		if !reflect.DeepEqual(listed.Envs, wantEnvs) || listed.PreviousUntil != nil || plain.Envs != nil || plain.PreviousUntil != nil {
			t.Fatalf("create results: %+v and %+v", listed, plain)
		}

		until := testNow.Add(time.Hour)
		rotatedListed, _ := rotate(t, f, listed.ID, access.RotateTokenInput{})
		rotatedPlain, _ := rotate(t, f, plain.ID, access.RotateTokenInput{})
		if !reflect.DeepEqual(rotatedListed.Envs, wantEnvs) || rotatedPlain.Envs != nil {
			t.Fatalf("rotate envs: %v and %v; want %v and nil", rotatedListed.Envs, rotatedPlain.Envs, wantEnvs)
		}
		for name, ti := range map[string]access.TokenInfo{"rotate listed": rotatedListed, "rotate plain": rotatedPlain, "list listed": listOf(listed.ID), "list plain": listOf(plain.ID)} {
			if ti.PreviousUntil == nil || !ti.PreviousUntil.Equal(until) {
				t.Fatalf("%s: PreviousUntil = %v, want %v", name, ti.PreviousUntil, until)
			}
		}
		// The window is half-open, as the bearer's: one nanosecond before its end the result still shows it,
		// and at its end and after, the list no longer reports a secret that stopped working (IN-02).
		f.clk.t = until.Add(-time.Nanosecond)
		if got := listOf(plain.ID); got.PreviousUntil == nil || !got.PreviousUntil.Equal(until) {
			t.Fatalf("PreviousUntil one nanosecond before the overlap ends = %v, want %v", got.PreviousUntil, until)
		}
		for name, at := range map[string]time.Time{"at the end": until, "after the end": until.Add(time.Hour)} {
			f.clk.t = at
			if got := listOf(plain.ID); got.PreviousUntil != nil {
				t.Fatalf("PreviousUntil %s of the overlap = %v, want none", name, got.PreviousUntil)
			}
		}
		stopped, _ := rotate(t, f, plain.ID, access.RotateTokenInput{StopPrevious: true})
		if stopped.PreviousUntil != nil || listOf(plain.ID).PreviousUntil != nil {
			t.Fatal("PreviousUntil is set after a stop-now rotation")
		}
		if got := listOf(listed.ID); !reflect.DeepEqual(got.Envs, rotatedListed.Envs) {
			t.Fatalf("list envs %v differ from the rotate result's %v", got.Envs, rotatedListed.Envs)
		}
	})
}
