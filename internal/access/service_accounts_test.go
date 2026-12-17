// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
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
