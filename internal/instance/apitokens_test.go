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

func boolPtr(b bool) *bool { return &b }

// storedAPITokens returns the settings row for the switch and whether one exists.
func storedAPITokens(t *testing.T, st *store.Store) (string, bool) {
	t.Helper()
	v, err := st.RQ.GetSetting(context.Background(), instance.SettingAPITokensEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return v, true
}

func TestAPITokensLock(t *testing.T) {
	t.Run("locked off writes no row", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokens: boolPtr(false)})
		if inst.APITokensEnabled() {
			t.Error("APITokensEnabled = true, want false")
		}
		if !inst.APITokensLocked() {
			t.Error("APITokensLocked = false, want true")
		}
		if v, ok := storedAPITokens(t, server); ok {
			t.Errorf("a settings row exists (%q); the lock must never write", v)
		}
	})
	t.Run("unset is on and not locked", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		if !inst.APITokensEnabled() || !inst.APITokensStored() {
			t.Errorf("enabled %v, stored %v, want both true (default on)", inst.APITokensEnabled(), inst.APITokensStored())
		}
		if inst.APITokensLocked() {
			t.Error("APITokensLocked = true, want false")
		}
	})
}

// storeAPITokens stores the switch the way a caller does: in a write transaction, then Apply after
// the commit.
func storeAPITokens(t *testing.T, inst *instance.Instance, st *store.Store, on bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.SetAPITokensTx(ctx, tx, st.Q, on); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	inst.ApplyAPITokens(on)
}

func TestAPITokensStoredAndReload(t *testing.T) {
	ctx := context.Background()

	t.Run("set then apply turns it off and stores off", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		if !inst.APITokensEnabled() {
			t.Fatal("a fresh store must read on")
		}
		storeAPITokens(t, inst, server, false)
		if inst.APITokensEnabled() || inst.APITokensStored() {
			t.Errorf("enabled %v, stored %v, want both false", inst.APITokensEnabled(), inst.APITokensStored())
		}
		if v, ok := storedAPITokens(t, server); !ok || v != "off" {
			t.Errorf("row = %q, %v, want off", v, ok)
		}
		storeAPITokens(t, inst, server, true)
		if v, _ := storedAPITokens(t, server); v != "on" || !inst.APITokensEnabled() {
			t.Errorf("after on: row %q, enabled %v", v, inst.APITokensEnabled())
		}
	})

	t.Run("a stored value other than off reads as on", func(t *testing.T) {
		for _, v := range []string{"on", "garbage", ""} {
			server, other := watchDataDir(t)
			watchPut(t, other, instance.SettingAPITokensEnabled, v)
			inst := mustLoad(t, server, config.Config{})
			if !inst.APITokensEnabled() || !inst.APITokensStored() {
				t.Errorf("stored %q: enabled %v, stored %v, want on", v, inst.APITokensEnabled(), inst.APITokensStored())
			}
		}
	})

	t.Run("reload picks up another writer and reports the key", func(t *testing.T) {
		server, other := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		watchPut(t, other, instance.SettingAPITokensEnabled, "off")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 1 || changed[0] != instance.SettingAPITokensEnabled {
			t.Errorf("changed = %v, want [%s]", changed, instance.SettingAPITokensEnabled)
		}
		if inst.APITokensEnabled() {
			t.Error("still enabled after the store said off")
		}
		changed, err = inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 0 {
			t.Errorf("a second Reload reported %v, want nothing", changed)
		}
	})

	t.Run("locked on with off stored keeps the effective value", func(t *testing.T) {
		server, other := watchDataDir(t)
		watchPut(t, other, instance.SettingAPITokensEnabled, "off")
		inst := mustLoad(t, server, config.Config{APITokens: boolPtr(true)})
		if !inst.APITokensEnabled() || inst.APITokensStored() || !inst.APITokensLocked() {
			t.Fatalf("enabled %v, stored %v, locked %v, want true, false, true",
				inst.APITokensEnabled(), inst.APITokensStored(), inst.APITokensLocked())
		}
		// Another writer flips the stored value to on, then off again: Reload refreshes the stored
		// value and never moves the effective one.
		watchPut(t, other, instance.SettingAPITokensEnabled, "on")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 0 || !inst.APITokensEnabled() || !inst.APITokensStored() {
			t.Errorf("changed %v, enabled %v, stored %v; want nothing, true, true", changed, inst.APITokensEnabled(), inst.APITokensStored())
		}
		watchPut(t, other, instance.SettingAPITokensEnabled, "off")
		if _, err := inst.Reload(ctx, server); err != nil {
			t.Fatal(err)
		}
		if !inst.APITokensEnabled() || inst.APITokensStored() {
			t.Errorf("enabled %v, stored %v; want true, false", inst.APITokensEnabled(), inst.APITokensStored())
		}
	})

	t.Run("locked to the stored value is still locked", func(t *testing.T) {
		server, other := watchDataDir(t)
		watchPut(t, other, instance.SettingAPITokensEnabled, "off")
		inst := mustLoad(t, server, config.Config{APITokens: boolPtr(false)})
		if !inst.APITokensLocked() || inst.APITokensEnabled() || inst.APITokensStored() {
			t.Errorf("locked %v, enabled %v, stored %v; want true, false, false",
				inst.APITokensLocked(), inst.APITokensEnabled(), inst.APITokensStored())
		}
	})

	t.Run("apply while locked moves only the stored value", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokens: boolPtr(false)})
		storeAPITokens(t, inst, server, true)
		if inst.APITokensEnabled() || !inst.APITokensStored() {
			t.Errorf("enabled %v, stored %v; want false, true", inst.APITokensEnabled(), inst.APITokensStored())
		}
	})

	t.Run("a locked instance never writes the row on load or reload", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{APITokens: boolPtr(false)})
		if _, err := inst.Reload(ctx, server); err != nil {
			t.Fatal(err)
		}
		if v, ok := storedAPITokens(t, server); ok {
			t.Errorf("row %q written by a locked instance", v)
		}
	})
}
