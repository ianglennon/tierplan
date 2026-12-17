// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// An instance admin creates a service account: a users row of kind service with no password, no admin flag
// and the creating admin's ID, and one audit entry in the same transaction (D-01, D-03, D-10, AM-02).
func TestCreateServiceAccount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	u, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{
		Name: "ci-bot", Description: "deploys from CI", IP: "192.0.2.7", UserAgent: "test-agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	if u.Kind != access.KindService || u.Username != "ci-bot" || u.PasswordHash != "" || u.InstanceAdmin != 0 ||
		u.CreatedBy != testAdmin.ID || u.Description != "deploys from CI" || u.DeletedAt.Valid || u.Disabled != 0 {
		t.Fatalf("service account = %+v", u)
	}

	var kind, hash, createdBy, description string
	var admin int
	if err := f.st.Read.QueryRow(`SELECT kind, password_hash, instance_admin, created_by, description FROM users WHERE id = ?`, u.ID).
		Scan(&kind, &hash, &admin, &createdBy, &description); err != nil {
		t.Fatal(err)
	}
	if kind != "service" || hash != "" || admin != 0 || createdBy != "id-admin" || description != "deploys from CI" {
		t.Fatalf("stored row = %q %q %d %q %q", kind, hash, admin, createdBy, description)
	}

	var n int
	var actorID, actorName, targetType, targetID, ip, details string
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'service_account.created'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("service_account.created entries = %d, %v, want 1", n, err)
	}
	if err := f.st.Read.QueryRow(`SELECT actor_id, actor_name, target_type, target_id, ip, details FROM audit_log WHERE action = 'service_account.created'`).
		Scan(&actorID, &actorName, &targetType, &targetID, &ip, &details); err != nil {
		t.Fatal(err)
	}
	if actorID != "id-admin" || actorName != "admin" || targetType != "service_account" || targetID != u.ID || ip != "192.0.2.7" ||
		details != `{"username":"ci-bot"}` {
		t.Fatalf("audit entry = %q %q %q %q %q %s", actorID, actorName, targetType, targetID, ip, details)
	}
}

// D-10: a service account never gets a link. Copying CreateUser would issue an invite, and the 00056 trigger
// would refuse it; the access service must not even try.
func TestCreateServiceAccountIssuesNoLink(t *testing.T) {
	f := newFixture(t)
	u, err := f.svc.CreateServiceAccount(context.Background(), testAdmin, access.CreateServiceAccountInput{Name: "ci-bot"})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM user_links WHERE user_id = ?`, u.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("user_links rows for the service account = %d, want 0", n)
	}
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action LIKE 'user.%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("user.* audit entries = %d, %v, want 0", n, err)
	}
}

func TestCreateServiceAccountNameRules(t *testing.T) {
	ctx := context.Background()

	t.Run("an empty or blank name is invalid and writes nothing", func(t *testing.T) {
		f := newFixture(t)
		for _, name := range []string{"", "   "} {
			if _, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: name}); !errors.Is(err, access.ErrInvalidUsername) {
				t.Fatalf("name %q: err = %v, want ErrInvalidUsername", name, err)
			}
		}
		assertNoUsers(t, f)
	})

	t.Run("a name is stored as NormalizeUsername returns it", func(t *testing.T) {
		f := newFixture(t)
		u, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: " Deploy-Bot "})
		if err != nil {
			t.Fatal(err)
		}
		want, err := auth.NormalizeUsername("Deploy-Bot")
		if err != nil {
			t.Fatal(err)
		}
		if u.Username != want || want != "deploy-bot" {
			t.Fatalf("username = %q, want %q", u.Username, want)
		}
	})

	t.Run("a live human and a live service account hold their names", func(t *testing.T) {
		f := newFixture(t)
		if _, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "alice"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot"}); err != nil {
			t.Fatal(err)
		}
		var before int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"alice", "ALICE", "ci-bot"} {
			if _, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: name}); !errors.Is(err, access.ErrUsernameTaken) {
				t.Fatalf("name %q: err = %v, want ErrUsernameTaken", name, err)
			}
		}
		var after int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&after); err != nil || after != before {
			t.Fatalf("users = %d (was %d), %v: a refused create inserted", after, before, err)
		}
	})

	t.Run("the name of a deleted user stays reserved", func(t *testing.T) {
		f := newFixture(t)
		u, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "bob"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.DeleteUser(ctx, testAdmin, u.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "bob"}); !errors.Is(err, access.ErrUsernameReserved) {
			t.Fatalf("err = %v, want ErrUsernameReserved", err)
		}
	})

	t.Run("a description is capped at 200 characters and reported with a bad name", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot", Description: strings.Repeat("é", 201)}); !errors.Is(err, access.ErrDescriptionTooLong) {
			t.Fatalf("201 characters: err = %v, want ErrDescriptionTooLong", err)
		}
		assertNoUsers(t, f)
		// Padding does not count towards the cap.
		u, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot", Description: "  " + strings.Repeat("é", 200) + "  "})
		if err != nil {
			t.Fatalf("200 characters: %v", err)
		}
		if got := len([]rune(u.Description)); got != 200 {
			t.Fatalf("stored description has %d characters, want 200 (trimmed)", got)
		}
		_, err = f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "", Description: strings.Repeat("x", 201)})
		if !errors.Is(err, access.ErrInvalidUsername) || !errors.Is(err, access.ErrDescriptionTooLong) {
			t.Fatalf("err = %v, want both ErrInvalidUsername and ErrDescriptionTooLong", err)
		}
	})
}

// assertNoUsers fails when anything was inserted into users.
func assertNoUsers(t *testing.T, f *fixture) {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("users = %d, %v, want 0", n, err)
	}
}

// Two creates of one name at once leave one row; the other is told the name is taken.
func TestCreateServiceAccountConcurrentSameName(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const callers = 2
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot"})
		}()
	}
	close(start)
	wg.Wait()

	var ok, taken int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, access.ErrUsernameTaken):
			taken++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || taken != 1 {
		t.Fatalf("succeeded = %d, taken = %d, want 1 and 1 (errors %v)", ok, taken, errs)
	}
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'ci-bot'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows named ci-bot = %d, %v, want 1", n, err)
	}
}

// insertTeam adds a team and puts the given users in it.
func insertTeam(t *testing.T, f *fixture, id, name string, userIDs ...string) {
	t.Helper()
	if _, err := f.st.Write.Exec(`INSERT INTO teams (id, name, created_at, updated_at) VALUES (?, ?, 1, 1)`, id, name); err != nil {
		t.Fatal(err)
	}
	for _, u := range userIDs {
		if _, err := f.st.Write.Exec(`INSERT INTO team_members (team_id, user_id, created_at) VALUES (?, ?, 1)`, id, u); err != nil {
			t.Fatal(err)
		}
	}
}

// insertToken adds an API token owned by ownerID. expires and revoked are Unix nanoseconds, 0 for none.
func insertToken(t *testing.T, f *fixture, id, ownerID string, expires, revoked int64) {
	t.Helper()
	var exp, rev any
	if expires != 0 {
		exp = expires
	}
	if revoked != 0 {
		rev = revoked
	}
	if _, err := f.st.Write.Exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by, expires_at, revoked_at)
		VALUES (?, ?, ?, ?, 'abcd', 'read', 'all', 1, ?, ?, ?)`, id, ownerID, id, []byte(id), ownerID, exp, rev); err != nil {
		t.Fatal(err)
	}
}

func TestListServiceAccounts(t *testing.T) {
	ctx := context.Background()

	t.Run("an empty store lists an empty, non-nil slice", func(t *testing.T) {
		f := newFixture(t)
		got, err := f.svc.ListServiceAccounts(ctx)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("list = %#v, %v, want an empty non-nil slice", got, err)
		}
	})

	f := newFixture(t)
	creator, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "bob"}); err != nil {
		t.Fatal(err)
	}
	alice := audit.Actor{Type: audit.ActorUser, ID: creator.ID, Name: "alice"}
	zeta, err := f.svc.CreateServiceAccount(ctx, alice, access.CreateServiceAccountInput{Name: "zeta-bot", Description: "last one"})
	if err != nil {
		t.Fatal(err)
	}
	ci, err := f.svc.CreateServiceAccount(ctx, alice, access.CreateServiceAccountInput{Name: "ci-bot", Description: "deploys"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, zeta.ID); err != nil {
		t.Fatal(err)
	}
	insertTeam(t, f, "t1", "ops", ci.ID, creator.ID)
	insertTeam(t, f, "t2", "dev", ci.ID)
	past, future := testNow.Add(-time.Hour).UnixNano(), testNow.Add(time.Hour).UnixNano()
	insertToken(t, f, "live", ci.ID, future, 0)
	insertToken(t, f, "revoked", ci.ID, 0, past)
	insertToken(t, f, "expired", ci.ID, past, 0)

	got, err := f.svc.ListServiceAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "ci-bot" || got[1].Name != "zeta-bot" {
		t.Fatalf("list = %+v, want the two service accounts, ci-bot then zeta-bot, and no human", got)
	}
	c, z := got[0], got[1]
	if c.ID != ci.ID || c.Status != access.StatusActive || c.TeamCount != 2 || c.LiveTokens != 1 || c.CreatedBy != "alice" ||
		c.CreatorDeleted || c.Description != "deploys" || !c.CreatedAt.Equal(testNow) {
		t.Fatalf("ci-bot = %+v", c)
	}
	if z.Status != access.StatusDisabled || z.TeamCount != 0 || z.LiveTokens != 0 {
		t.Fatalf("zeta-bot = %+v, want disabled with no teams or tokens", z)
	}

	// Time moves on: the live token expires, so it no longer counts at the read.
	f.clk.t = testNow.Add(2 * time.Hour)
	if got, err = f.svc.ListServiceAccounts(ctx); err != nil || got[0].LiveTokens != 0 {
		t.Fatalf("live tokens after expiry = %+v, %v, want 0", got, err)
	}

	// The creator is deleted: the name stays, and the list says so.
	if err := f.svc.DeleteUser(ctx, testAdmin, creator.ID); err != nil {
		t.Fatal(err)
	}
	if got, err = f.svc.ListServiceAccounts(ctx); err != nil || !got[0].CreatorDeleted || got[0].CreatedBy != "alice" {
		t.Fatalf("after the creator is deleted: %+v, %v, want CreatorDeleted and the name kept", got, err)
	}
}

func TestGetServiceAccount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	human, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	sa, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot", Description: "deploys"})
	if err != nil {
		t.Fatal(err)
	}
	insertTeam(t, f, "t1", "Zulu", sa.ID)
	insertTeam(t, f, "t2", "alpha", sa.ID)
	insertToken(t, f, "live", sa.ID, 0, 0)
	insertToken(t, f, "revoked", sa.ID, 0, 5)
	f.clk.t = testNow.Add(time.Minute)

	// testAdmin is an actor with no users row, so the creator's name cannot be found and reads empty.
	d, err := f.svc.GetServiceAccount(ctx, sa.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != sa.ID || d.Name != "ci-bot" || d.Description != "deploys" || d.Status != access.StatusActive || d.LiveTokens != 1 ||
		d.TeamCount != 2 || !d.CreatedAt.Equal(testNow) || !d.UpdatedAt.Equal(testNow) || d.CreatedBy != "" {
		t.Fatalf("detail = %+v", d)
	}
	if len(d.Teams) != 2 || d.Teams[0].Name != "alpha" || d.Teams[1].Name != "Zulu" {
		t.Fatalf("teams = %+v, want alpha then Zulu", d.Teams)
	}

	for name, id := range map[string]string{"a human": human.ID, "an unknown ID": "nope"} {
		if _, err := f.svc.GetServiceAccount(ctx, id); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	if _, err := f.st.Write.Exec(`UPDATE users SET deleted_at = 1, disabled = 1 WHERE id = ?`, sa.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GetServiceAccount(ctx, sa.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted account: err = %v, want ErrNotFound", err)
	}
}

func TestUpdateServiceAccountDescription(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	human, _, err := f.svc.CreateUser(ctx, testAdmin, access.CreateUserInput{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	sa, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot", Description: "old"})
	if err != nil {
		t.Fatal(err)
	}
	v0 := time.Unix(0, sa.UpdatedAt).UTC()
	f.clk.t = testNow.Add(time.Minute)

	if err := f.svc.UpdateServiceAccountDescription(ctx, testAdmin, sa.ID, " new text ", v0, access.WithOrigin("192.0.2.9", "ua")); err != nil {
		t.Fatal(err)
	}
	d, err := f.svc.GetServiceAccount(ctx, sa.ID)
	if err != nil || d.Description != "new text" || !d.UpdatedAt.After(v0) {
		t.Fatalf("after save: %+v, %v, want the trimmed description and a newer version", d, err)
	}
	var n int
	var details, ip string
	if err := f.st.Read.QueryRow(`SELECT COUNT(*), MAX(details), MAX(ip) FROM audit_log WHERE action = 'service_account.updated'`).Scan(&n, &details, &ip); err != nil {
		t.Fatal(err)
	}
	if n != 1 || details != `{"fields":"description","username":"ci-bot"}` || ip != "192.0.2.9" {
		t.Fatalf("audit = %d %s %s", n, details, ip)
	}

	// The old version is stale and changes nothing.
	if err := f.svc.UpdateServiceAccountDescription(ctx, testAdmin, sa.ID, "other", v0); !errors.Is(err, access.ErrStaleChange) {
		t.Fatalf("stale save: err = %v, want ErrStaleChange", err)
	}
	if d2, _ := f.svc.GetServiceAccount(ctx, sa.ID); d2.Description != "new text" {
		t.Fatalf("description = %q after a stale save, want it unchanged", d2.Description)
	}
	// An unchanged description writes nothing.
	if err := f.svc.UpdateServiceAccountDescription(ctx, testAdmin, sa.ID, "new text", d.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'service_account.updated'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("updated entries = %d, %v, want still 1", n, err)
	}

	if err := f.svc.UpdateServiceAccountDescription(ctx, testAdmin, human.ID, "x", time.Unix(0, human.UpdatedAt).UTC()); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a human: err = %v, want ErrNotFound", err)
	}
	if err := f.svc.UpdateServiceAccountDescription(ctx, testAdmin, sa.ID, strings.Repeat("x", 201), d.UpdatedAt); !errors.Is(err, access.ErrDescriptionTooLong) {
		t.Fatalf("201 characters: err = %v, want ErrDescriptionTooLong", err)
	}
	if err := f.st.Read.QueryRow(`SELECT description FROM users WHERE id = ?`, sa.ID).Scan(&details); err != nil || details != "new text" {
		t.Fatalf("description = %q, %v, want it unchanged", details, err)
	}
}

// AM-06: a service account has an empty hash and never an invite, so Status must not read it as invited.
func TestStatusOfAServiceAccount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sa, err := f.svc.CreateServiceAccount(ctx, testAdmin, access.CreateServiceAccountInput{Name: "ci-bot"})
	if err != nil {
		t.Fatal(err)
	}
	if sa.PasswordHash != "" {
		t.Fatal("the premise fails: a service account has a password hash")
	}
	if got := access.Status(sa, testNow, false); got != access.StatusActive {
		t.Fatalf("status = %q, want active (not invite_expired for no live link)", got)
	}
	if got := access.Status(sa, testNow, true); got != access.StatusActive {
		t.Fatalf("status with a live link = %q, want active", got)
	}
	sa.Disabled = 1
	if got := access.Status(sa, testNow, false); got != access.StatusDisabled {
		t.Fatalf("status = %q, want disabled", got)
	}
	sa.DeletedAt = sql.NullInt64{Int64: 1, Valid: true}
	if got := access.Status(sa, testNow, false); got != access.StatusDeleted {
		t.Fatalf("status = %q, want deleted", got)
	}
	// A human with an empty hash is still an invite.
	human := sqlc.User{Kind: access.KindUser}
	if got := access.Status(human, testNow, true); got != access.StatusInvitePending {
		t.Fatalf("a human's status = %q, want invite_pending", got)
	}
}
