// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package instance_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// storedReleaseCheck returns the settings row for the release check switch and whether one exists.
func storedReleaseCheck(t *testing.T, st *store.Store) (string, bool) {
	t.Helper()
	v, err := st.RQ.GetSetting(context.Background(), instance.SettingReleaseCheckEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return v, true
}

// storeReleaseCheck stores the switch the way a caller does: in a write transaction, then Apply
// after the commit.
func storeReleaseCheck(t *testing.T, inst *instance.Instance, st *store.Store, on bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.SetReleaseCheck(ctx, tx, st.Q, on); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	inst.ApplyReleaseCheck(on)
}

func TestReleaseCheck(t *testing.T) {
	for name, on := range map[string]bool{"locked off": false, "locked on": true} {
		t.Run(name+" writes no row", func(t *testing.T) {
			server, _ := watchDataDir(t)
			inst := mustLoad(t, server, config.Config{ReleaseCheck: boolPtr(on)})
			if inst.ReleaseCheckEnabled() != on {
				t.Errorf("ReleaseCheckEnabled = %v, want %v", inst.ReleaseCheckEnabled(), on)
			}
			if !inst.ReleaseCheckLocked() {
				t.Error("ReleaseCheckLocked = false, want true")
			}
			if v, ok := storedReleaseCheck(t, server); ok {
				t.Errorf("a settings row exists (%q); the lock must never write", v)
			}
		})
	}

	t.Run("unset is on and not locked", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		if !inst.ReleaseCheckEnabled() || !inst.ReleaseCheckStored() {
			t.Errorf("enabled %v, stored %v, want both true (default on)", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
		}
		if inst.ReleaseCheckLocked() {
			t.Error("ReleaseCheckLocked = true, want false")
		}
	})

	t.Run("stored off reads back off", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		storeReleaseCheck(t, inst, server, false)
		if inst.ReleaseCheckEnabled() || inst.ReleaseCheckStored() {
			t.Errorf("enabled %v, stored %v, want both false", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
		}
		if v, ok := storedReleaseCheck(t, server); !ok || v != "off" {
			t.Errorf("row = %q, %v, want off", v, ok)
		}
		fresh := mustLoad(t, server, config.Config{})
		if fresh.ReleaseCheckEnabled() || fresh.ReleaseCheckStored() {
			t.Errorf("a fresh Load: enabled %v, stored %v, want both false", fresh.ReleaseCheckEnabled(), fresh.ReleaseCheckStored())
		}
	})

	t.Run("lock on over stored off, and the reverse", func(t *testing.T) {
		for _, stored := range []bool{false, true} {
			server, _ := watchDataDir(t)
			storeReleaseCheck(t, mustLoad(t, server, config.Config{}), server, stored)
			locked := mustLoad(t, server, config.Config{ReleaseCheck: boolPtr(!stored)})
			if locked.ReleaseCheckEnabled() == stored || locked.ReleaseCheckStored() != stored || !locked.ReleaseCheckLocked() {
				t.Errorf("stored %v: enabled %v, stored %v, locked %v", stored,
					locked.ReleaseCheckEnabled(), locked.ReleaseCheckStored(), locked.ReleaseCheckLocked())
			}
			// Without the variable the stored choice is back.
			if back := mustLoad(t, server, config.Config{}); back.ReleaseCheckEnabled() != stored {
				t.Errorf("stored %v: enabled %v once the variable is gone", stored, back.ReleaseCheckEnabled())
			}
		}
	})

	t.Run("reload picks up another process's change", func(t *testing.T) {
		ctx := context.Background()
		server, other := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		watchPut(t, other, instance.SettingReleaseCheckEnabled, "off")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(changed, []string{instance.SettingReleaseCheckEnabled}) {
			t.Errorf("changed = %v, want [%s]", changed, instance.SettingReleaseCheckEnabled)
		}
		if inst.ReleaseCheckEnabled() || inst.ReleaseCheckStored() {
			t.Errorf("enabled %v, stored %v, want both false", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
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
		inst := mustLoad(t, server, config.Config{ReleaseCheck: boolPtr(true)})
		watchPut(t, other, instance.SettingReleaseCheckEnabled, "off")
		changed, err := inst.Reload(ctx, server)
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) != 0 {
			t.Errorf("changed = %v, want nothing while locked", changed)
		}
		if !inst.ReleaseCheckEnabled() || inst.ReleaseCheckStored() || !inst.ReleaseCheckLocked() {
			t.Errorf("enabled %v, stored %v, locked %v; want true, false, true",
				inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored(), inst.ReleaseCheckLocked())
		}
	})

	t.Run("apply while locked moves only the stored value", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{ReleaseCheck: boolPtr(true)})
		storeReleaseCheck(t, inst, server, false)
		if !inst.ReleaseCheckEnabled() || inst.ReleaseCheckStored() {
			t.Errorf("enabled %v, stored %v; want true, false", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
		}
	})

	t.Run("independent of the token switches", func(t *testing.T) {
		server, _ := watchDataDir(t)
		inst := mustLoad(t, server, config.Config{})
		storeReleaseCheck(t, inst, server, false)
		if !inst.APITokensEnabled() || !inst.APITokenWritesEnabled() {
			t.Error("turning the release check off changed a token switch")
		}
		locked := mustLoad(t, server, config.Config{APITokenWrites: boolPtr(true)})
		if locked.ReleaseCheckLocked() || locked.ReleaseCheckEnabled() {
			t.Errorf("a token lock moved the release check: locked %v, enabled %v (stored off)", locked.ReleaseCheckLocked(), locked.ReleaseCheckEnabled())
		}
	})

	t.Run("garbage reads as on", func(t *testing.T) {
		for _, v := range []string{"on", "maybe", ""} {
			server, other := watchDataDir(t)
			watchPut(t, other, instance.SettingReleaseCheckEnabled, v)
			inst := mustLoad(t, server, config.Config{})
			if !inst.ReleaseCheckEnabled() || !inst.ReleaseCheckStored() {
				t.Errorf("stored %q: enabled %v, stored %v, want on", v, inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
			}
		}
	})
}

// afterRead calls then once the row of key has been read and before the caller has it.
type afterRead struct {
	sqlc.DBTX
	key  string
	then func()
}

func (a afterRead) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := a.DBTX.QueryRowContext(ctx, query, args...)
	if len(args) == 1 && args[0] == a.key {
		a.then()
	}
	return row
}

// TestReleaseCheckReloadCrossesAChange: a Reload that read the switch before a change was stored and
// applied leaves the new value as it is, locked or not, and the next one reads the row again.
func TestReleaseCheckReloadCrossesAChange(t *testing.T) {
	for name, cfg := range map[string]config.Config{"not locked": {}, "locked on": {ReleaseCheck: boolPtr(true)}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			server, other := watchDataDir(t)
			inst := mustLoad(t, server, cfg)
			crossed := false
			polled := &store.Store{RQ: sqlc.New(afterRead{DBTX: server.Read, key: instance.SettingReleaseCheckEnabled, then: func() {
				crossed = true
				storeReleaseCheck(t, inst, server, false)
			}})}
			changed, err := inst.Reload(ctx, polled)
			if err != nil {
				t.Fatal(err)
			}
			if !crossed || len(changed) != 0 {
				t.Errorf("crossed %v, changed %v; want the change between the read and its use, and nothing reported", crossed, changed)
			}
			if inst.ReleaseCheckStored() || inst.ReleaseCheckEnabled() != inst.ReleaseCheckLocked() {
				t.Errorf("enabled %v, stored %v after a change to off; the poll put the old value back", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
			}

			watchPut(t, other, instance.SettingReleaseCheckEnabled, "on")
			if _, err := inst.Reload(ctx, server); err != nil {
				t.Fatal(err)
			}
			if !inst.ReleaseCheckStored() || !inst.ReleaseCheckEnabled() {
				t.Errorf("enabled %v, stored %v; the next poll has to follow the row again", inst.ReleaseCheckEnabled(), inst.ReleaseCheckStored())
			}
		})
	}
}
