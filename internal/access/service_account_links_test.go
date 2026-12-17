// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
)

// D-10, AM-06: a service account never gets an invite or reset link, and no link that somehow names one is ever
// accepted. RegenerateInvite used to pass an account whose password hash is empty, which is exactly a service
// account's state.
func TestNoLinkForAServiceAccount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sa, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot"})
	if err != nil {
		t.Fatal(err)
	}
	links := func() int {
		var n int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM user_links WHERE user_id = ?`, sa.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	audits := func() int {
		var n int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action LIKE 'user.%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Issuing: both refuse with ErrServiceAccount and issue nothing.
	if _, _, err := f.svc.RegenerateInvite(ctx, testAdmin, sa.ID); !errors.Is(err, access.ErrServiceAccount) {
		t.Fatalf("RegenerateInvite = %v, want ErrServiceAccount", err)
	}
	if _, _, err := f.svc.IssueReset(ctx, testAdmin, sa.ID); !errors.Is(err, access.ErrServiceAccount) {
		t.Fatalf("IssueReset = %v, want ErrServiceAccount", err)
	}
	if n := links(); n != 0 {
		t.Fatalf("user_links rows for the service account = %d, want 0", n)
	}
	if n := audits(); n != 0 {
		t.Fatalf("user.* audit entries = %d after refused calls, want 0", n)
	}

	// The refusals are about the kind: a person's invite and reset still work.
	u, link, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.RegenerateInvite(ctx, testAdmin, u.ID); err != nil {
		t.Fatalf("a person's RegenerateInvite = %v", err)
	}
	if err := f.svc.AcceptLink(ctx, link.Token, "a long chosen passphrase", "203.0.113.9", "ua"); !errors.Is(err, access.ErrInvalidLink) {
		t.Fatalf("the replaced invite = %v, want ErrInvalidLink", err)
	}
	if _, _, err := f.svc.IssueReset(ctx, testAdmin, u.ID); err != nil {
		t.Fatalf("a person's IssueReset = %v", err)
	}

	// Lookup and accept: the 00056 trigger is the first guard, so this fixture store alone drops it to plant a
	// link row for the service account and prove the service refuses it too.
	if _, err := f.st.Write.ExecContext(ctx, `DROP TRIGGER user_links_human_only`); err != nil {
		t.Fatal(err)
	}
	raw := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	sum := sha256.Sum256([]byte(raw))
	if _, err := f.st.Write.ExecContext(ctx,
		`INSERT INTO user_links (id, user_id, kind, token_hash, created_at, expires_at, created_by) VALUES ('l-svc', ?, 'invite', ?, ?, ?, 'id-admin')`,
		sa.ID, sum[:], testNow.UnixNano(), testNow.Add(access.DefaultInviteTTL).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.LookupLink(ctx, raw); !errors.Is(err, access.ErrInvalidLink) {
		t.Fatalf("LookupLink = %v, want ErrInvalidLink", err)
	}
	if err := f.svc.AcceptLink(ctx, raw, "a long chosen passphrase", "203.0.113.9", "ua"); !errors.Is(err, access.ErrInvalidLink) {
		t.Fatalf("AcceptLink = %v, want ErrInvalidLink", err)
	}
	var hash string
	if err := f.st.Read.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, sa.ID).Scan(&hash); err != nil || hash != "" {
		t.Fatalf("service account password hash = %q, %v, want none", hash, err)
	}
	if n := links(); n != 1 {
		t.Fatalf("planted link rows = %d, want it left in place and unspent", n)
	}
}
