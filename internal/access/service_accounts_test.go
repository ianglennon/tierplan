// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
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
