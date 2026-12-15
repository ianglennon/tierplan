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
