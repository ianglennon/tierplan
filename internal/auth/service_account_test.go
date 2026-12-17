// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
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
