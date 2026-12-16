// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package instance_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/store"
)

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
}
