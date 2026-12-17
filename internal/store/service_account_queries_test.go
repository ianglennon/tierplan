// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// The no-access screen names whom to ask, so it must name a person: a service account is never offered as an admin,
// even if its row were forced past the 00056 CHECK to instance_admin = 1 (Phase 42 D-08).
func TestWhomToAskListsHumanAdminsOnly(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('u-ada', 'ada', 'hash', 1, 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, kind, created_at, updated_at, password_changed_at) VALUES ('u-bot', 'a-bot', '', 'service', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	storetest.ExecUnchecked(t, s, `UPDATE users SET instance_admin = 1 WHERE id = 'u-bot'`)

	var flag int
	if err := s.Write.QueryRowContext(ctx, `SELECT instance_admin FROM users WHERE id = 'u-bot'`).Scan(&flag); err != nil || flag != 1 {
		t.Fatalf("forced instance_admin = %d, %v; want 1", flag, err)
	}

	got, err := s.RQ.ListActiveInstanceAdmins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"ada"}) {
		t.Fatalf("ListActiveInstanceAdmins = %v, want [ada]", got)
	}
}
