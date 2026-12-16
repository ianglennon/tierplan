// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package instance_test

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// insertTokenRow inserts an owner user and one write token for it, and returns the token's id.
func insertTokenRow(t *testing.T, st *store.Store) string {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	if err := st.Q.InsertUser(ctx, sqlc.InsertUserParams{
		ID: "owner-1", Username: "owner", PasswordHash: "x", CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Q.InsertAPIToken(ctx, sqlc.InsertAPITokenParams{
		ID: "token-1", OwnerID: "owner-1", Name: "ci", Hash: []byte("hash-1"), Hint: "abcd",
		Mode: "write", EnvScope: "all", CreatedAt: now, CreatedBy: "owner-1",
		ExpiresAt: sql.NullInt64{Int64: now + int64(time.Hour), Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	return "token-1"
}

// tokenRowSnapshot reads every column of every api_tokens row, in id order, as raw values.
func tokenRowSnapshot(t *testing.T, st *store.Store) [][]any {
	t.Helper()
	rows, err := st.Write.QueryContext(context.Background(), `SELECT * FROM api_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// storedAPITokenWrites returns the settings row for the write-tokens switch and whether one exists.
func storedAPITokenWrites(t *testing.T, st *store.Store) (string, bool) {
	t.Helper()
	v, err := st.RQ.GetSetting(context.Background(), instance.SettingAPITokenWritesEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return v, true
}

// storeAPITokenWrites stores the switch the way a caller does: in a write transaction, then Apply
// after the commit.
func storeAPITokenWrites(t *testing.T, inst *instance.Instance, st *store.Store, on bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.SetAPITokenWritesTx(ctx, tx, st.Q, on); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	inst.ApplyAPITokenWrites(on)
}

func TestAPITokenWrites(t *testing.T) {
	t.Run("locked off writes no row", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokenWrites: boolPtr(false)})
		if inst.APITokenWritesEnabled() {
			t.Error("APITokenWritesEnabled = true, want false")
		}
		if !inst.APITokenWritesLocked() {
			t.Error("APITokenWritesLocked = false, want true")
		}
		if v, ok := storedAPITokenWrites(t, server); ok {
			t.Errorf("a settings row exists (%q); the lock must never write", v)
		}
	})

	t.Run("unset is on and not locked", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		if !inst.APITokenWritesEnabled() || !inst.APITokenWritesStored() {
			t.Errorf("enabled %v, stored %v, want both true (default on)", inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
		}
		if inst.APITokenWritesLocked() {
			t.Error("APITokenWritesLocked = true, want false")
		}
	})

	t.Run("stored off reads back off", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		storeAPITokenWrites(t, inst, server, false)
		if inst.APITokenWritesEnabled() || inst.APITokenWritesStored() {
			t.Errorf("enabled %v, stored %v, want both false", inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
		}
		if v, ok := storedAPITokenWrites(t, server); !ok || v != "off" {
			t.Errorf("row = %q, %v, want off", v, ok)
		}
		fresh := mustLoad(t, server, config.Config{})
		if fresh.APITokenWritesEnabled() || fresh.APITokenWritesStored() {
			t.Errorf("a fresh Load: enabled %v, stored %v, want both false", fresh.APITokenWritesEnabled(), fresh.APITokenWritesStored())
		}
	})

	t.Run("reload picks up another process's change", func(t *testing.T) {
		ctx := context.Background()
		server, other := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		watchPut(t, other, instance.SettingAPITokenWritesEnabled, "off")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(changed, []string{instance.SettingAPITokenWritesEnabled}) {
			t.Errorf("changed = %v, want [%s]", changed, instance.SettingAPITokenWritesEnabled)
		}
		if inst.APITokenWritesEnabled() || inst.APITokenWritesStored() {
			t.Errorf("enabled %v, stored %v, want both false", inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
		}
		changed, err = inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 0 {
			t.Errorf("a second Reload reported %v, want nothing", changed)
		}
	})

	t.Run("locked keeps the effective value across reload", func(t *testing.T) {
		ctx := context.Background()
		server, other := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokenWrites: boolPtr(true)})
		watchPut(t, other, instance.SettingAPITokenWritesEnabled, "off")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 0 {
			t.Errorf("changed = %v, want nothing while locked", changed)
		}
		if !inst.APITokenWritesEnabled() || inst.APITokenWritesStored() || !inst.APITokenWritesLocked() {
			t.Errorf("enabled %v, stored %v, locked %v; want true, false, true",
				inst.APITokenWritesEnabled(), inst.APITokenWritesStored(), inst.APITokenWritesLocked())
		}
	})

	t.Run("apply while locked moves only the stored value", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokenWrites: boolPtr(true)})
		storeAPITokenWrites(t, inst, server, false)
		if !inst.APITokenWritesEnabled() || inst.APITokenWritesStored() {
			t.Errorf("enabled %v, stored %v; want true, false", inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
		}
		if v, ok := storedAPITokenWrites(t, server); !ok || v != "off" {
			t.Errorf("row = %q, %v, want off", v, ok)
		}
	})

	t.Run("the two switches are independent", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		storeAPITokens(t, inst, server, false)
		if inst.APITokensEnabled() || !inst.APITokenWritesEnabled() || !inst.APITokenWritesStored() {
			t.Errorf("tokens off: tokens %v, writes %v, writes stored %v; want false, true, true",
				inst.APITokensEnabled(), inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
		}
		storeAPITokens(t, inst, server, true)
		storeAPITokenWrites(t, inst, server, false)
		if inst.APITokenWritesEnabled() || !inst.APITokensEnabled() || !inst.APITokensStored() {
			t.Errorf("writes off: writes %v, tokens %v, tokens stored %v; want false, true, true",
				inst.APITokenWritesEnabled(), inst.APITokensEnabled(), inst.APITokensStored())
		}
		// A lock on one switch leaves the other free.
		locked := mustLoad(t, server, config.Config{APITokens: boolPtr(false)})
		if locked.APITokenWritesLocked() || locked.APITokenWritesEnabled() {
			t.Errorf("a tokens lock moved the writes switch: locked %v, enabled %v (stored off)", locked.APITokenWritesLocked(), locked.APITokenWritesEnabled())
		}
	})

	t.Run("no token row touched", func(t *testing.T) {
		server, _ := watchDataDir(t)
		insertTokenRow(t, server)
		before := tokenRowSnapshot(t, server)
		if len(before) != 1 {
			t.Fatalf("snapshot has %d rows, want 1", len(before))
		}
		inst := mustLoad(t, server, config.Config{})
		storeAPITokenWrites(t, inst, server, false)
		storeAPITokenWrites(t, inst, server, true)
		if _, err := inst.Reload(context.Background(), server); err != nil {
			t.Fatal(err)
		}
		if after := tokenRowSnapshot(t, server); !reflect.DeepEqual(before, after) {
			t.Errorf("api_tokens changed:\nbefore %v\nafter  %v", before, after)
		}
	})

	t.Run("garbage reads as on", func(t *testing.T) {
		for _, v := range []string{"on", "maybe", ""} {
			server, other := watchDataDir(t)
			watchPut(t, other, instance.SettingAPITokenWritesEnabled, v)
			inst := mustLoad(t, server, config.Config{})
			if !inst.APITokenWritesEnabled() || !inst.APITokenWritesStored() {
				t.Errorf("stored %q: enabled %v, stored %v, want on", v, inst.APITokenWritesEnabled(), inst.APITokenWritesStored())
			}
		}
	})
}
