// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/ianglennon/tierplan/internal/tunnel"
)

var _ tunnel.ScanSettingSource = (*PolicyCache)(nil)

// Change is one environment whose effective scan policy is not what it was at the previous Load.
type Change struct {
	EnvID         string
	Before, After Policy
}

// PolicyCache is the scan policy in memory (D-24). The hub asks it for an environment's scan setting from
// the goroutine that reads an agent's control stream, and the mirror asks whether any environment scans,
// so both answer from a snapshot and never read the database. Load rebuilds the snapshot from the store;
// the API calls it after it saves a policy and after an environment is added, removed or folded away (the snapshot
// counts the environments it was loaded with), and the wiring calls it at start.
//
// The zero value of the snapshot is the default policy with no environment seen, so a cache that has not
// loaded yet answers "off" like a fresh database does.
type PolicyCache struct {
	// Store is where the policy is read from.
	Store *PolicyStore
	// Envs lists the IDs of the environments. Nil means the environments that have a policy row of their
	// own.
	Envs func(ctx context.Context) ([]string, error)
	// OnChange is called, outside the cache's lock and in the order of the environment IDs, for each
	// environment whose effective policy differs from the previous Load's. It is never called by the first
	// Load. The wiring uses it to cancel queued items, tell agents and start a first pass (D-19). It must
	// not call Load.
	OnChange func(Change)
	Log      *slog.Logger

	// loadMu serialises Load so two loads never report against each other's snapshots.
	loadMu sync.Mutex

	mu       sync.RWMutex
	loaded   bool
	defaults Defaults
	fallback Policy // an environment the snapshot has not seen follows the defaults
	envs     map[string]Policy
	enabled  int // environments in envs whose policy is on
}

func (c *PolicyCache) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Load reads the defaults, the overrides and the environments, swaps the snapshot in, and then reports each
// environment whose effective policy changed. A failed read keeps the snapshot as it was.
func (c *PolicyCache) Load(ctx context.Context) error {
	c.loadMu.Lock()
	defer c.loadMu.Unlock()

	defaults, _, err := c.Store.Defaults(ctx)
	if err != nil {
		return err
	}
	overrides, err := c.Store.ListEnv(ctx)
	if err != nil {
		return err
	}
	var ids []string
	if c.Envs != nil {
		if ids, err = c.Envs(ctx); err != nil {
			return fmt.Errorf("list the environments for the scan policy: %w", err)
		}
	} else {
		for id := range overrides {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)

	fallback := Effective(defaults, Overrides{})
	next := make(map[string]Policy, len(ids))
	enabled := 0
	for _, id := range ids {
		p := Effective(defaults, overrides[id])
		next[id] = p
		if p.Enabled {
			enabled++
		}
	}

	c.mu.Lock()
	first := !c.loaded
	oldFallback, old := c.fallback, c.envs
	c.loaded, c.defaults, c.fallback, c.envs, c.enabled = true, defaults, fallback, next, enabled
	c.mu.Unlock()

	if first || c.OnChange == nil {
		return nil
	}
	for _, id := range ids {
		before, seen := old[id]
		if !seen {
			// The cache answered with the defaults for it until now.
			before = oldFallback
		}
		if after := next[id]; before != after {
			c.log().Debug("the scan policy of an environment changed", "environment_id", id)
			c.OnChange(Change{EnvID: id, Before: before, After: after})
		}
	}
	return nil
}

// ScanSetting is what the policy says about an environment: on or off, never unset. An environment the
// cache has not seen follows the defaults. It reads the snapshot only and returns at once.
func (c *PolicyCache) ScanSetting(envID string) tunnel.ScanSetting {
	if c.Effective(envID).Enabled {
		return tunnel.ScanSettingOn
	}
	return tunnel.ScanSettingOff
}

// InUse is true while any known environment's effective policy is on. It is the mirror's ScanningInUse.
func (c *PolicyCache) InUse() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.enabled > 0
}

// Effective is the policy an environment follows in the snapshot: the defaults for one it has not seen.
func (c *PolicyCache) Effective(envID string) Policy {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if p, ok := c.envs[envID]; ok {
		return p
	}
	if !c.loaded {
		return Effective(DefaultPolicy(), Overrides{})
	}
	return c.fallback
}

// Defaults are the instance defaults in the snapshot, DefaultPolicy before the first Load.
func (c *PolicyCache) Defaults() Defaults {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.loaded {
		return DefaultPolicy()
	}
	return c.defaults
}

// ReadersOf are the environments a scan or re-match of the result may be queued for (D-03, T-32-32), and so the
// only ones its stored inventory may be sent for: for a shared result those that scan and share their results, for
// an environment's own result that environment if it scans. It is the one place that rule lives. A nil cache has
// no readers.
func (c *PolicyCache) ReadersOf(ref ResultRef) []string {
	if c == nil {
		return nil
	}
	if ref.Scope != ScopeShared {
		env := string(ref.Scope)
		if c.Effective(env).Enabled {
			return []string{env}
		}
		return nil
	}
	var out []string
	for _, env := range c.EnabledEnvs() {
		if c.Effective(env).ShareResults {
			out = append(out, env)
		}
	}
	return out
}

// EnabledEnvs is the sorted IDs of the environments whose effective policy is on.
func (c *PolicyCache) EnabledEnvs() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, c.enabled)
	for id, p := range c.envs {
		if p.Enabled {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
