// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var cacheT0 = time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

// cacheFixture is a PolicyCache over a migrated database with the named environments present, and the
// changes its OnChange saw.
type cacheFixture struct {
	t       testing.TB
	ps      *PolicyStore
	cache   *PolicyCache
	closeDB func()
	mu      sync.Mutex
	changes []Change
}

func newCacheFixture(t testing.TB, envs ...string) *cacheFixture {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	f := &cacheFixture{t: t, ps: &PolicyStore{Q: st.Q, W: st.Write}}
	f.closeDB = func() { _ = st.Write.Close(); _ = st.Read.Close() }
	f.cache = &PolicyCache{
		Store: f.ps,
		Envs:  func(context.Context) ([]string, error) { return slices.Clone(envs), nil },
		OnChange: func(c Change) {
			f.mu.Lock()
			f.changes = append(f.changes, c)
			f.mu.Unlock()
		},
	}
	return f
}

func (f *cacheFixture) load() {
	f.t.Helper()
	if err := f.cache.Load(testsupport.Context(f.t)); err != nil {
		f.t.Fatal(err)
	}
}

// take returns the changes seen since the last take.
func (f *cacheFixture) take() []Change {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.changes
	f.changes = nil
	return out
}

func (f *cacheFixture) setEnv(envID string, o Overrides) {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	_, v, err := f.ps.Env(ctx, envID)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.ps.SetEnv(ctx, f.ps.Q, envID, o, v, "test", cacheT0); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cacheFixture) setDefaults(mod func(d *Defaults)) {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	d, v, err := f.ps.Defaults(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	mod(&d)
	if _, err := f.ps.SetDefaults(ctx, f.ps.Q, d, v, "test", cacheT0); err != nil {
		f.t.Fatal(err)
	}
}

func TestPolicyCacheScanSetting(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-1")
	f.load()
	if got := f.cache.ScanSetting("env-1"); got != tunnel.ScanSettingOff {
		t.Fatalf("defaults off: ScanSetting = %v, want Off", got)
	}
	f.setDefaults(func(d *Defaults) { d.Enabled = true })
	f.load()
	if got := f.cache.ScanSetting("env-1"); got != tunnel.ScanSettingOn {
		t.Fatalf("defaults on: ScanSetting = %v, want On", got)
	}
	// An environment's own setting beats the defaults.
	f.setEnv("env-1", Overrides{Enabled: ptr(false)})
	f.load()
	if got := f.cache.ScanSetting("env-1"); got != tunnel.ScanSettingOff {
		t.Fatalf("env override off: ScanSetting = %v, want Off", got)
	}
}

func TestPolicyCacheOnChange(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-a", "env-b", "env-c")
	f.setEnv("env-c", Overrides{Schedule: ptr("0 5 * * *")})
	f.load()
	if got := f.take(); len(got) != 0 {
		t.Fatalf("the first Load reported %+v", got)
	}

	// A load that changes nothing reports nothing.
	f.load()
	if got := f.take(); len(got) != 0 {
		t.Fatalf("an unchanged Load reported %+v", got)
	}

	f.setEnv("env-a", Overrides{Enabled: ptr(true)})
	f.load()
	got := f.take()
	if len(got) != 1 || got[0].EnvID != "env-a" || got[0].Before.Enabled || !got[0].After.Enabled {
		t.Fatalf("turning env-a on reported %+v", got)
	}

	// A default schedule change reaches every environment without its own schedule, in ID order.
	f.setDefaults(func(d *Defaults) { d.Schedule, d.Preset = "0 */2 * * *", "custom" })
	f.load()
	got = f.take()
	if len(got) != 2 || got[0].EnvID != "env-a" || got[1].EnvID != "env-b" {
		t.Fatalf("a default schedule change reported %+v, want env-a and env-b", got)
	}
	for _, c := range got {
		if c.Before.Schedule != "30 3 * * *" || c.After.Schedule != "0 */2 * * *" {
			t.Errorf("%s: schedule %q -> %q", c.EnvID, c.Before.Schedule, c.After.Schedule)
		}
	}

	// Caps are not part of an environment's policy: changing them reports nothing.
	f.setDefaults(func(d *Defaults) { d.EnvCap = 3 })
	f.load()
	if got := f.take(); len(got) != 0 {
		t.Fatalf("a cap change reported %+v", got)
	}
	if f.cache.Defaults().EnvCap != 3 {
		t.Fatalf("Defaults().EnvCap = %d, want 3", f.cache.Defaults().EnvCap)
	}
}

func TestPolicyCacheInUse(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-1", "env-2")
	if f.cache.InUse() {
		t.Fatal("InUse before the first Load")
	}
	f.load()
	if f.cache.InUse() || len(f.cache.EnabledEnvs()) != 0 {
		t.Fatal("InUse with everything off")
	}
	f.setEnv("env-2", Overrides{Enabled: ptr(true)})
	f.load()
	if !f.cache.InUse() {
		t.Fatal("not InUse with env-2 on")
	}
	if got := f.cache.EnabledEnvs(); !slices.Equal(got, []string{"env-2"}) {
		t.Fatalf("EnabledEnvs = %v", got)
	}
	f.setEnv("env-2", Overrides{Enabled: ptr(false)})
	f.load()
	if f.cache.InUse() {
		t.Fatal("still InUse after env-2 was turned off")
	}
	// Defaults on turn every known environment on.
	f.setEnv("env-2", Overrides{})
	f.setDefaults(func(d *Defaults) { d.Enabled = true })
	f.load()
	if got := f.cache.EnabledEnvs(); !slices.Equal(got, []string{"env-1", "env-2"}) {
		t.Fatalf("EnabledEnvs with defaults on = %v", got)
	}
}

func TestPolicyCacheNeverUnset(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-1")
	// Before any Load, and for an environment the cache has never seen, the answer comes from the defaults.
	if got := f.cache.ScanSetting("never-seen"); got != tunnel.ScanSettingOff {
		t.Fatalf("before Load: %v, want Off", got)
	}
	f.setDefaults(func(d *Defaults) { d.Enabled = true })
	f.load()
	if got := f.cache.ScanSetting("never-seen"); got != tunnel.ScanSettingOn {
		t.Fatalf("an unseen environment with defaults on: %v, want On", got)
	}
	// With the database gone, the answers still come, so none of them reads it.
	f.closeDB()
	for _, id := range []string{"env-1", "never-seen", ""} {
		if got := f.cache.ScanSetting(id); got == tunnel.ScanSettingUnset {
			t.Fatalf("ScanSetting(%q) is Unset", id)
		}
	}
	_ = f.cache.InUse()
	_ = f.cache.Effective("env-1")
	if err := f.cache.Load(testsupport.Context(t)); err == nil {
		t.Fatal("Load on a closed database succeeded")
	}
	if got := f.cache.ScanSetting("env-1"); got != tunnel.ScanSettingOn {
		t.Fatalf("after a failed Load the snapshot is lost: %v", got)
	}
}

func TestPolicyCacheConcurrent(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-1", "env-2")
	f.load()
	ctx := testsupport.Context(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				f.cache.ScanSetting("env-1")
				f.cache.InUse()
				f.cache.EnabledEnvs()
				f.cache.Defaults()
			}
		}()
	}
	for i := 0; i < 20; i++ {
		on := i%2 == 0
		f.setEnv("env-1", Overrides{Enabled: &on})
		if err := f.cache.Load(ctx); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	wg.Wait()
}

// TestPolicyCacheReadersOf is the D-03 rule for which environments may be sent a result's inventory, in the one place
// it lives (review IN-02).
func TestPolicyCacheReadersOf(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-a", "env-b", "env-c", "env-d")
	f.setEnv("env-a", Overrides{Enabled: ptr(true)})
	f.setEnv("env-b", Overrides{Enabled: ptr(true), ShareResults: ptr(false)})
	f.setEnv("env-c", Overrides{Enabled: ptr(false)})
	f.setEnv("env-d", Overrides{Enabled: ptr(true)})
	f.load()
	k := storeKey(1)

	for _, c := range []struct {
		name  string
		scope Scope
		want  []string
	}{
		{"shared goes to the environments that scan and share", ScopeShared, []string{"env-a", "env-d"}},
		{"an environment's own result goes to it when it scans", "env-b", []string{"env-b"}},
		{"and to nobody when it does not scan", "env-c", nil},
		{"an environment the cache does not know follows the defaults", "env-x", nil},
	} {
		if got := f.cache.ReadersOf(ResultRef{Key: k, Scope: c.scope}); !slices.Equal(got, c.want) {
			t.Errorf("%s: ReadersOf = %v, want %v", c.name, got, c.want)
		}
	}
	var none *PolicyCache
	if got := none.ReadersOf(ResultRef{Key: k, Scope: ScopeShared}); got != nil {
		t.Errorf("a nil cache has readers %v", got)
	}
}

// AP-05: InUse counts the environments of the last Load, so a Load after the set of environments moves (the API
// runs one after an add, a remove or a fold) is what keeps the mirror's predicate right.
func TestPolicyCacheInUseFollowsTheEnvironmentSet(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-1", "env-2")
	live := []string{"env-1", "env-2"}
	f.cache.Envs = func(context.Context) ([]string, error) { return slices.Clone(live), nil }

	// The only scanning environment is deleted.
	f.setEnv("env-2", Overrides{Enabled: ptr(true)})
	f.load()
	if !f.cache.InUse() {
		t.Fatal("not InUse with env-2 on")
	}
	live = []string{"env-1"}
	if !f.cache.InUse() {
		t.Fatal("InUse changed before the reload: the snapshot is the answer between loads")
	}
	f.load()
	if f.cache.InUse() {
		t.Fatal("still InUse after the only scanning environment was removed and the cache reloaded")
	}

	// Defaults on, every environment overridden off, then a new environment follows the defaults.
	f.setDefaults(func(d *Defaults) { d.Enabled = true })
	f.setEnv("env-1", Overrides{Enabled: ptr(false)})
	f.load()
	if f.cache.InUse() {
		t.Fatal("InUse with defaults on and the one environment off")
	}
	live = []string{"env-1", "env-3"}
	f.load()
	if !f.cache.InUse() || f.cache.ScanSetting("env-3") != tunnel.ScanSettingOn {
		t.Fatal("a new environment on the defaults did not make the cache InUse after the reload")
	}
}

func TestPolicyCacheThresholds(t *testing.T) {
	t.Parallel()
	f := newCacheFixture(t, "env-a", "env-b")
	f.setEnv("env-b", Overrides{NotifyMin: ptr(30)})
	f.load()
	f.take()

	f.setDefaults(func(d *Defaults) { d.Thresholds.NotifyMin = 50 })
	f.load()
	got := f.take()
	// env-b has its own notify threshold, so only env-a follows the change.
	if len(got) != 1 || got[0].EnvID != "env-a" {
		t.Fatalf("a default notify change reported %+v, want env-a only", got)
	}
	if got[0].Before.Thresholds == got[0].After.Thresholds || got[0].After.Thresholds.NotifyMin != 50 {
		t.Fatalf("Before %+v After %+v", got[0].Before.Thresholds, got[0].After.Thresholds)
	}
	if p := f.cache.Effective("env-a"); p.Thresholds.NotifyMin != 50 || p.NotifyOrigin != OriginGlobal {
		t.Fatalf("env-a effective = %+v", p)
	}
	if p := f.cache.Effective("env-b"); p.Thresholds.NotifyMin != 30 || p.NotifyOrigin != OriginEnvironment {
		t.Fatalf("env-b effective = %+v", p)
	}
}
