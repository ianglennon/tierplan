// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Service accounts never sign in (D-09, AM-06, SVC-01): a service row has an
// empty password hash and no session, so Login, the session authenticator and
// Recheck each refuse it, and a service account's token audit rows say so (D-22).

// addServiceAccount inserts a kind 'service' row by raw SQL, bypassing the
// access package so these tests stay about the auth package alone.
func (f *loginFixture) addServiceAccount(t *testing.T, name string, disabled bool) string {
	t.Helper()
	n := f.clk.now().UnixNano()
	id := "svc-" + name
	d := 0
	if disabled {
		d = 1
	}
	if _, err := f.st.Write.Exec(`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at, disabled, kind)
		VALUES (?, ?, '', ?, ?, ?, ?, 'service')`, id, name, n, n, n, d); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLoginRefusesAServiceAccount(t *testing.T) {
	f := newLoginFixture(t)
	f.addServiceAccount(t, "ci-bot", false)
	f.addServiceAccount(t, "old-bot", true)

	// The answer to an unknown name is the reference the service account must match.
	_, unknownErr := f.attempt("nobody-here", "whatever it is")
	if unknownErr != auth.ErrInvalidCredentials { //nolint:errorlint // the point is that it is the one sentinel, unwrapped
		t.Fatalf("unknown user: %v", unknownErr)
	}
	refused := f.dummy.Load()
	if refused != 1 {
		t.Fatalf("dummy verifications after one unknown-user try = %d, want 1", refused)
	}

	const tries = 5
	for _, name := range []string{"ci-bot", "old-bot"} {
		before := f.dummy.Load()
		for i := range tries {
			// Any password, including an empty one: a service row has an empty hash.
			pw := []string{"", loginPassword, "x", "another one", "ci-bot"}[i]
			_, err := f.attempt(name, pw)
			if err != unknownErr { //nolint:errorlint // same sentinel as the unknown-user answer
				t.Fatalf("%s try %d: %v, want exactly the unknown-user refusal", name, i, err)
			}
		}
		if got := f.dummy.Load() - before; got != tries {
			t.Fatalf("%s: %d dummy verifications for %d tries, want one each", name, got, tries)
		}
		u := f.user(t, name)
		if u.FailedCount != 0 || u.LockedUntil.Valid {
			t.Fatalf("%s row = failed_count %d, locked_until %v: a service account never counts toward a lock", name, u.FailedCount, u.LockedUntil)
		}
	}

	byTarget := map[string]int{}
	rows := f.audits(t, audit.ActionAuthLoginFailed)
	if len(rows) != 1+2*tries {
		t.Fatalf("auth.login_failed rows = %d, want %d", len(rows), 1+2*tries)
	}
	for _, r := range rows[1:] { // the first row is the unknown-user try
		if r.Reason != "service_account" || r.ActorType != "anonymous" {
			t.Fatalf("auth.login_failed = %+v, want reason service_account", r)
		}
		byTarget[r.TargetID]++
	}
	if byTarget["ci-bot"] != tries || byTarget["old-bot"] != tries {
		t.Fatalf("service_account rows by target = %v, want %d each (a disabled one is still service_account, not disabled)", byTarget, tries)
	}
	if len(f.audits(t, audit.ActionAuthLocked)) != 0 {
		t.Fatal("a service account was locked")
	}
	if f.sessionCount(t) != 0 {
		t.Fatal("a session exists after a refused service sign-in")
	}
}

// addSessionRow writes a session row by raw SQL, the "stray row" case: nothing
// in the product creates one for a service account.
func (f *loginFixture) addSessionRow(t *testing.T, raw, userID string) []byte {
	t.Helper()
	h := hashOf(raw)
	n := f.clk.now().UnixNano()
	if _, err := f.st.Write.Exec(`INSERT INTO sessions (id_hash, user_id, created_at, last_seen_at, remember, ip, user_agent)
		VALUES (?, ?, ?, ?, 0, ?, ?)`, h, userID, n, n, loginIP, loginUA); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSessionOfAServiceAccountIsDropped(t *testing.T) {
	f := newLoginFixture(t)
	f.addUser(t, "admin")
	svcID := f.addServiceAccount(t, "ci-bot", false)
	name := auth.CookieName(auth.CookieScope{})

	// A human's session still works, for both Authenticate and Recheck (no regression).
	human := f.mustLogin(t, "admin", false)
	p, err := f.authenticator().Authenticate(cookieRequest(name, human.RawSessionID))
	if err != nil || p == nil || p.ID != "id-admin" {
		t.Fatalf("human session: %v, %v", p, err)
	}
	if ok, err := f.rechecker().Recheck(context.Background(), p); err != nil || !ok {
		t.Fatalf("human Recheck = %v, %v; want true", ok, err)
	}

	// A stray session row of a service account is not trusted: Recheck says no
	// before it is dropped, and Authenticate drops it.
	hash := f.addSessionRow(t, "service-session-raw-id", svcID)
	stray := &rbac.Principal{Type: rbac.PrincipalUser, ID: svcID, Name: "ci-bot", SessionIDHash: hash}
	if ok, err := f.rechecker().Recheck(context.Background(), stray); err != nil || ok {
		t.Fatalf("service Recheck = %v, %v; want false with no error", ok, err)
	}
	if _, ok := f.sessionRow(t, hash); !ok {
		t.Fatal("Recheck deleted the row; it must never write")
	}
	p, err = f.authenticator().Authenticate(cookieRequest(name, "service-session-raw-id"))
	if err != nil || p != nil {
		t.Fatalf("service session: %v, %v; want anonymous", p, err)
	}
	if _, ok := f.sessionRow(t, hash); ok {
		t.Fatal("the service account's session row survived Authenticate")
	}
}

// addToken stores a token owned by ownerID with a fresh secret of the given
// prefix and returns the raw value. expiresAt is zero for no expiry.
func (f *loginFixture) addToken(t *testing.T, id, ownerID, prefix string, expiresAt time.Time) string {
	t.Helper()
	raw, err := auth.NewToken(prefix, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := sqlc.InsertAPITokenParams{
		ID: id, OwnerID: ownerID, Name: id, Hash: auth.HashToken(raw), Hint: auth.TokenHint(raw),
		Mode: "read", EnvScope: "all", CreatedAt: f.clk.now().UnixNano(), CreatedBy: ownerID,
	}
	if !expiresAt.IsZero() {
		p.ExpiresAt.Valid, p.ExpiresAt.Int64 = true, expiresAt.UnixNano()
	}
	if err := f.st.Q.InsertAPIToken(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return raw
}

func (f *loginFixture) bearer() *auth.Bearer {
	log := slog.New(slog.DiscardHandler)
	return auth.NewBearer(f.st, auth.BearerOptions{
		Now: f.clk.now, Usage: auth.NewTokenUsage(f.st, log, f.clk.now), Audit: f.aud, Log: log,
	})
}

// tokenAudit decodes the details of the one audit row of action.
func (f *loginFixture) tokenAudit(t *testing.T, action string) map[string]string {
	t.Helper()
	rows := f.audits(t, action)
	if len(rows) != 1 {
		t.Fatalf("%s rows = %d, want 1", action, len(rows))
	}
	d := map[string]string{}
	if err := json.Unmarshal([]byte(rows[0].Details), &d); err != nil {
		t.Fatalf("%s details %q: %v", action, rows[0].Details, err)
	}
	return d
}

func TestServiceAccountTokenUseCarriesOwnerKind(t *testing.T) {
	t.Run("a tps_ token of a service account authenticates and its use names the kind", func(t *testing.T) {
		f := newLoginFixture(t)
		svcID := f.addServiceAccount(t, "ci-bot", false)
		raw := f.addToken(t, "tok-svc", svcID, auth.PrefixService, time.Time{})
		p, err := f.bearer().Authenticate(request(false, "Bearer "+raw), raw)
		if err != nil || p == nil || p.Token == nil {
			t.Fatalf("Authenticate = %+v, %v; want the token principal", p, err)
		}
		if p.Type != rbac.PrincipalUser || p.ID != svcID || p.Name != "ci-bot" || p.Token.ID != "tok-svc" {
			t.Fatalf("principal = %+v, want type user, ID %s", p, svcID)
		}
		if d := f.tokenAudit(t, audit.ActionTokenUsed); d["owner_kind"] != "service" || d["credential_id"] != "tok-svc" {
			t.Fatalf("token.used details = %v, want owner_kind=service", d)
		}
	})

	t.Run("an expired tps_ token is refused and its token.expired names the kind", func(t *testing.T) {
		f := newLoginFixture(t)
		svcID := f.addServiceAccount(t, "ci-bot", false)
		raw := f.addToken(t, "tok-old", svcID, auth.PrefixService, f.clk.now().Add(-time.Hour))
		p, err := f.bearer().Authenticate(request(false, "Bearer "+raw), raw)
		if err == nil || p != nil {
			t.Fatalf("Authenticate = %+v, %v; want a refusal", p, err)
		}
		if d := f.tokenAudit(t, audit.ActionTokenExpired); d["owner_kind"] != "service" || d["credential_id"] != "tok-old" {
			t.Fatalf("token.expired details = %v, want owner_kind=service", d)
		}
	})

	t.Run("a human's tpu_ token carries no owner_kind key", func(t *testing.T) {
		f := newLoginFixture(t)
		humanID := f.addUser(t, "admin")
		raw := f.addToken(t, "tok-human", humanID, auth.PrefixPersonal, time.Time{})
		if p, err := f.bearer().Authenticate(request(false, "Bearer "+raw), raw); err != nil || p == nil {
			t.Fatalf("Authenticate = %+v, %v", p, err)
		}
		d := f.tokenAudit(t, audit.ActionTokenUsed)
		if _, has := d["owner_kind"]; has {
			t.Fatalf("token.used details = %v, want no owner_kind key", d)
		}
		expired := f.addToken(t, "tok-human-old", humanID, auth.PrefixPersonal, f.clk.now().Add(-time.Hour))
		if p, err := f.bearer().Authenticate(request(false, "Bearer "+expired), expired); err == nil || p != nil {
			t.Fatalf("expired Authenticate = %+v, %v", p, err)
		}
		if _, has := f.tokenAudit(t, audit.ActionTokenExpired)["owner_kind"]; has {
			t.Fatal("a human's token.expired has an owner_kind key")
		}
	})
}
