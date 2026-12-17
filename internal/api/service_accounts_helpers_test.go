// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import "testing"

// addServiceAccount makes an enabled service account (a users row of kind
// 'service': an empty password hash, not an instance admin) and returns its ID,
// "id-" plus the name, as addUser does, so addEnvRole and addTeam take the name.
// It stands in for the create route until the route exists (plan 42-13) and is
// used by every Phase 42 api test.
func (f *authFixture) addServiceAccount(t *testing.T, name, description string) string {
	t.Helper()
	id := "id-" + name
	n := f.clk.now().UnixNano()
	if _, err := f.st.Write.Exec(`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at, kind, description)
		VALUES (?, ?, '', ?, ?, ?, 'service', ?)`, id, name, n, n, n, description); err != nil {
		t.Fatal(err)
	}
	return id
}
