// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"database/sql"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func ptr[T any](v T) *T { return &v }

// newPolicyStore is a PolicyStore over a migrated database, with the environments it names present.
func newPolicyStore(t testing.TB, envs ...string) (*PolicyStore, func() []string) {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	return &PolicyStore{Q: st.Q, W: st.Write}, func() []string { return envs }
}

func TestPolicyEffective(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t)
	ctx := testsupport.Context(t)
	d, version, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("the seeded defaults have version %d, want 1", version)
	}
	got := Effective(d, Overrides{})
	want := Policy{
		Enabled: false, Schedule: "30 3 * * *", Preset: schedule.PresetDaily, ShareResults: true,
		Thresholds: vulns.Thresholds{NotifyMin: 70, BlockMin: 90}, NotifyOrigin: OriginGlobal, BlockOrigin: OriginGlobal,
		OverrideAllowed: true, BlockingOrigin: OriginGlobal, OverrideOrigin: OriginGlobal,
	}
	if got != want {
		t.Fatalf("seeded effective policy = %+v, want %+v", got, want)
	}
	on := Effective(d, Overrides{Enabled: ptr(true)})
	if !on.Enabled || on.Schedule != "30 3 * * *" || on.Preset != schedule.PresetDaily {
		t.Fatalf("an Enabled override alone = %+v, want on with the default schedule", on)
	}
}

// DefaultPolicy is what the migration seeds, so the two cannot drift.
func TestPolicyDefaultsMatchMigration(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t)
	d, _, err := ps.Defaults(testsupport.Context(t))
	if err != nil {
		t.Fatal(err)
	}
	if d != DefaultPolicy() {
		t.Fatalf("the seeded row is %+v but DefaultPolicy is %+v", d, DefaultPolicy())
	}
	if err := ValidateDefaults(DefaultPolicy()); err != nil {
		t.Fatalf("DefaultPolicy does not validate: %v", err)
	}
}

func TestPolicyEffectiveEveryField(t *testing.T) {
	t.Parallel()
	d := DefaultPolicy()
	base := Effective(d, Overrides{})
	cases := []struct {
		name string
		o    Overrides
		want func(p *Policy)
	}{
		{"enabled", Overrides{Enabled: ptr(true)}, func(p *Policy) { p.Enabled = true }},
		{"schedule", Overrides{Schedule: ptr("0 */2 * * *")}, func(p *Policy) { p.Schedule, p.Preset = "0 */2 * * *", schedule.PresetCustom }},
		{"schedule with preset", Overrides{Schedule: ptr("0 4 * * 1"), Preset: ptr(schedule.PresetWeekly)}, func(p *Policy) { p.Schedule, p.Preset = "0 4 * * 1", schedule.PresetWeekly }},
		{"share", Overrides{ShareResults: ptr(false)}, func(p *Policy) { p.ShareResults = false }},
		{"memory", Overrides{MemoryBytes: ptr(int64(1 << 30))}, func(p *Policy) { p.Limits.MemoryBytes = 1 << 30 }},
		{"cpus", Overrides{NanoCPUs: ptr(int64(2e9))}, func(p *Policy) { p.Limits.NanoCPUs = 2e9 }},
		{"image", Overrides{MaxImageBytes: ptr(int64(5 << 30))}, func(p *Policy) { p.Limits.MaxImageBytes = 5 << 30 }},
		{"budget", Overrides{BudgetSeconds: ptr(int64(300))}, func(p *Policy) { p.Limits.BudgetSeconds = 300 }},
	}
	for _, tc := range cases {
		want := base
		tc.want(&want)
		if got := Effective(d, tc.o); got != want {
			t.Errorf("%s: effective = %+v, want %+v", tc.name, got, want)
		}
	}
	// A nil field follows a changed default, which an override that copied the old value would not.
	d.Limits.MemoryBytes = 7
	if got := Effective(d, Overrides{Enabled: ptr(true)}); got.Limits.MemoryBytes != 7 {
		t.Errorf("a nil memory override gave %d, want the default 7", got.Limits.MemoryBytes)
	}
	// A zero override is an override, not a nil.
	if got := Effective(d, Overrides{MemoryBytes: ptr(int64(0))}); got.Limits.MemoryBytes != 0 {
		t.Errorf("a zero memory override gave %d, want 0", got.Limits.MemoryBytes)
	}
}

func TestPolicyValidate(t *testing.T) {
	t.Parallel()
	bad := []struct {
		name string
		err  error
		got  error
	}{
		{"5 minute cron", ErrTooFrequent, Validate(Overrides{Schedule: ptr("*/5 * * * *")})},
		{"garbage schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("not a schedule")})},
		{"preset without schedule", ErrInvalidSchedule, Validate(Overrides{Preset: ptr(schedule.PresetDaily)})},
		{"unknown preset", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("0 4 * * *"), Preset: ptr("fortnightly")})},
		{"negative memory", ErrInvalidPolicy, Validate(Overrides{MemoryBytes: ptr(int64(-1))})},
		{"negative budget", ErrInvalidPolicy, Validate(Overrides{BudgetSeconds: ptr(int64(-1))})},
		{"daily over a 7 hour schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("0 */7 * * *"), Preset: ptr(schedule.PresetDaily)})},
		{"hourly over a daily schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("30 3 * * *"), Preset: ptr(schedule.PresetHourly)})},
		{"every_6h over an hourly schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("0 * * * *"), Preset: ptr(schedule.PresetEvery6h)})},
		{"weekly over a daily schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("30 3 * * *"), Preset: ptr(schedule.PresetWeekly)})},
		{"daily over a weekly schedule", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("30 3 * * 1"), Preset: ptr(schedule.PresetDaily)})},
		{"daily at hour 24", ErrInvalidSchedule, Validate(Overrides{Schedule: ptr("0 24 * * *"), Preset: ptr(schedule.PresetDaily)})},
		{"budget past a day", ErrInvalidPolicy, Validate(Overrides{BudgetSeconds: ptr(int64(MaxBudgetSeconds + 1))})},
		{"budget that overflows a duration", ErrInvalidPolicy, Validate(Overrides{BudgetSeconds: ptr(int64(math.MaxInt64))})},
	}
	for _, tc := range bad {
		if !errors.Is(tc.got, tc.err) {
			t.Errorf("%s: got %v, want %v", tc.name, tc.got, tc.err)
		}
	}
	if err := Validate(Overrides{Schedule: ptr("0 */2 * * *"), Preset: ptr(schedule.PresetCustom)}); err != nil {
		t.Errorf("0 */2 * * * with preset custom: %v", err)
	}
	if err := Validate(Overrides{}); err != nil {
		t.Errorf("empty overrides: %v", err)
	}
	for preset, cron := range map[string]string{
		schedule.PresetHourly: "0 * * * *", schedule.PresetEvery6h: "0 */6 * * *", schedule.PresetDaily: "30 3 * * *",
		schedule.PresetWeekly: "0 4 * * 0", schedule.PresetCustom: "0 */7 * * *",
	} {
		if err := Validate(Overrides{Schedule: ptr(cron), Preset: ptr(preset)}); err != nil {
			t.Errorf("preset %s over %q: %v", preset, cron, err)
		}
	}
	if err := Validate(Overrides{BudgetSeconds: ptr(int64(MaxBudgetSeconds))}); err != nil {
		t.Errorf("a budget of exactly a day: %v", err)
	}

	mut := func(f func(d *Defaults)) error {
		d := DefaultPolicy()
		f(&d)
		return ValidateDefaults(d)
	}
	badDefaults := []struct {
		name string
		got  error
	}{
		{"env cap 0", mut(func(d *Defaults) { d.EnvCap = 0 })},
		{"env cap 17", mut(func(d *Defaults) { d.EnvCap = 17 })},
		{"global cap 0", mut(func(d *Defaults) { d.GlobalCap = 0 })},
		{"global cap 17", mut(func(d *Defaults) { d.GlobalCap = 17 })},
		{"rematch 0", mut(func(d *Defaults) { d.RematchConcurrency = 0 })},
		{"rematch 9", mut(func(d *Defaults) { d.RematchConcurrency = 9 })},
		{"negative CPU", mut(func(d *Defaults) { d.Limits.NanoCPUs = -5 })},
		{"5 minute cron", mut(func(d *Defaults) { d.Schedule = "*/5 * * * *" })},
	}
	for _, tc := range badDefaults {
		if tc.got == nil {
			t.Errorf("defaults with %s were accepted", tc.name)
		}
	}
	for _, ok := range []func(d *Defaults){
		func(d *Defaults) { d.EnvCap, d.GlobalCap, d.RematchConcurrency = 16, 16, 8 },
		func(d *Defaults) { d.EnvCap, d.GlobalCap, d.RematchConcurrency = 1, 1, 1 },
	} {
		if err := mut(ok); err != nil {
			t.Errorf("a cap at its limit was refused: %v", err)
		}
	}
}

func TestPolicyStoreEnv(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t, "env-1")
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

	o, v, err := ps.Env(ctx, "env-1")
	if err != nil || v != 0 || o != (Overrides{}) {
		t.Fatalf("an environment with no row: %+v, version %d, %v", o, v, err)
	}
	want := Overrides{Enabled: ptr(true), Schedule: ptr("0 */2 * * *"), ShareResults: ptr(false), MemoryBytes: ptr(int64(1 << 30))}
	changed, err := ps.SetEnv(ctx, ps.Q, "env-1", want, v, "alice", now)
	if err != nil || !changed {
		t.Fatalf("first save: changed %v, %v", changed, err)
	}
	got, v2, err := ps.Env(ctx, "env-1")
	if err != nil || v2 != 1 {
		t.Fatalf("after the first save: version %d, %v", v2, err)
	}
	if *got.Enabled != true || *got.Schedule != "0 */2 * * *" || *got.Preset != schedule.PresetCustom ||
		*got.ShareResults != false || *got.MemoryBytes != 1<<30 || got.NanoCPUs != nil || got.BudgetSeconds != nil {
		t.Fatalf("stored overrides = %+v", got)
	}

	// Identical values write nothing and keep the version.
	changed, err = ps.SetEnv(ctx, ps.Q, "env-1", got, v2, "bob", now)
	if err != nil || changed {
		t.Fatalf("identical save: changed %v, %v", changed, err)
	}
	if _, v3, _ := ps.Env(ctx, "env-1"); v3 != v2 {
		t.Fatalf("an identical save moved the version to %d", v3)
	}

	// A save from the read before the first one is stale; so is a first save that finds a row.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{Enabled: ptr(false)}, 0, "bob", now); !errors.Is(err, ErrVersionChanged) {
		t.Fatalf("stale version 0 save: %v, want ErrVersionChanged", err)
	}
	// A save with the current version bumps it, and a nil field goes back to following the default.
	changed, err = ps.SetEnv(ctx, ps.Q, "env-1", Overrides{Enabled: ptr(false)}, v2, "carol", now)
	if err != nil || !changed {
		t.Fatalf("second save: changed %v, %v", changed, err)
	}
	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{Enabled: ptr(true)}, v2, "dave", now); !errors.Is(err, ErrVersionChanged) {
		t.Fatalf("stale save: %v, want ErrVersionChanged", err)
	}
	got, v4, _ := ps.Env(ctx, "env-1")
	if v4 != 2 || got.Schedule != nil || got.MemoryBytes != nil || got.ShareResults != nil || *got.Enabled != false {
		t.Fatalf("after the second save: %+v, version %d", got, v4)
	}
	// A refused value writes nothing.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{Schedule: ptr("*/5 * * * *")}, v4, "erin", now); !errors.Is(err, ErrTooFrequent) {
		t.Fatalf("too frequent: %v", err)
	}
	if _, v5, _ := ps.Env(ctx, "env-1"); v5 != v4 {
		t.Fatalf("a refused save moved the version to %d", v5)
	}
	list, err := ps.ListEnv(ctx)
	if err != nil || len(list) != 1 || list["env-1"].Enabled == nil {
		t.Fatalf("ListEnv = %+v, %v", list, err)
	}
	eff, err := ps.Effective(ctx, "env-1")
	if err != nil || eff.Enabled || !eff.ShareResults {
		t.Fatalf("PolicyStore.Effective = %+v, %v", eff, err)
	}
}

func TestPolicyStoreDefaults(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t)
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	d, v, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}

	next := d
	next.Enabled = true
	next.Schedule, next.Preset = "0 */2 * * *", schedule.PresetCustom
	next.Limits = Limits{MemoryBytes: 1 << 30, NanoCPUs: 2e9, MaxImageBytes: 4 << 30, BudgetSeconds: 600}
	next.EnvCap, next.GlobalCap, next.RematchConcurrency = 3, 8, 5
	changed, err := ps.SetDefaults(ctx, ps.Q, next, v, "alice", now)
	if err != nil || !changed {
		t.Fatalf("first save: changed %v, %v", changed, err)
	}
	got, v2, err := ps.Defaults(ctx)
	if err != nil || v2 != v+1 || got != next {
		t.Fatalf("after the save: %+v, version %d, %v", got, v2, err)
	}

	changed, err = ps.SetDefaults(ctx, ps.Q, next, v2, "bob", now)
	if err != nil || changed {
		t.Fatalf("identical save: changed %v, %v", changed, err)
	}
	if _, v3, _ := ps.Defaults(ctx); v3 != v2 {
		t.Fatalf("an identical save moved the version to %d", v3)
	}

	if _, err := ps.SetDefaults(ctx, ps.Q, d, v, "carol", now); !errors.Is(err, ErrVersionChanged) {
		t.Fatalf("stale save: %v, want ErrVersionChanged", err)
	}
	bad := next
	bad.RematchConcurrency = 9
	if _, err := ps.SetDefaults(ctx, ps.Q, bad, v2, "dave", now); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("rematch concurrency 9: %v, want ErrInvalidPolicy", err)
	}
	bad = next
	bad.EnvCap = 0
	if _, err := ps.SetDefaults(ctx, ps.Q, bad, v2, "dave", now); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("env cap 0: %v, want ErrInvalidPolicy", err)
	}
	if _, v4, _ := ps.Defaults(ctx); v4 != v2 {
		t.Fatalf("a refused save moved the version to %d", v4)
	}
}

func TestPolicyStoreThresholdsRoundTrip(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t, "env-1")
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	changed, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{NotifyMin: ptr(40)}, 0, "alice", now)
	if err != nil || !changed {
		t.Fatalf("save: changed %v, %v", changed, err)
	}
	eff, err := ps.Effective(ctx, "env-1")
	if err != nil {
		t.Fatal(err)
	}
	if eff.Thresholds != (vulns.Thresholds{NotifyMin: 40, BlockMin: 90}) || eff.NotifyOrigin != OriginEnvironment || eff.BlockOrigin != OriginGlobal {
		t.Fatalf("effective = %+v, want 40/90 environment/global", eff)
	}
	var notify, block sql.NullInt64
	if err := ps.W.QueryRowContext(ctx, `SELECT notify_min, block_min FROM vuln_scan_env_policy WHERE env_id = 'env-1'`).Scan(&notify, &block); err != nil {
		t.Fatal(err)
	}
	if !notify.Valid || notify.Int64 != 40 || block.Valid {
		t.Fatalf("stored notify_min %+v block_min %+v, want 40 and NULL", notify, block)
	}
}

func TestPolicyThresholdsValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		o    Overrides
		ok   bool
	}{
		{"notify 0", Overrides{NotifyMin: ptr(0)}, false},
		{"notify 101", Overrides{NotifyMin: ptr(101)}, false},
		{"block 0", Overrides{BlockMin: ptr(0)}, false},
		{"block 101", Overrides{BlockMin: ptr(101)}, false},
		{"notify 1", Overrides{NotifyMin: ptr(1)}, true},
		{"notify 100", Overrides{NotifyMin: ptr(100)}, true},
		{"block 1", Overrides{BlockMin: ptr(1)}, true},
		{"block 100", Overrides{BlockMin: ptr(100)}, true},
	} {
		err := Validate(tc.o)
		if tc.ok && err != nil {
			t.Errorf("%s: %v, want accepted", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("%s: %v, want ErrInvalidPolicy", tc.name, err)
		}
	}
	mut := func(f func(d *Defaults)) error {
		d := DefaultPolicy()
		f(&d)
		return ValidateDefaults(d)
	}
	for name, f := range map[string]func(d *Defaults){
		"notify 0":   func(d *Defaults) { d.Thresholds.NotifyMin = 0 },
		"notify 101": func(d *Defaults) { d.Thresholds.NotifyMin = 101 },
		"block 0":    func(d *Defaults) { d.Thresholds.BlockMin = 0 },
		"block 101":  func(d *Defaults) { d.Thresholds.BlockMin = 101 },
	} {
		if err := mut(f); !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("defaults with %s: %v, want ErrInvalidPolicy", name, err)
		}
	}
	// Independent: notify above block is accepted.
	if err := mut(func(d *Defaults) { d.Thresholds = vulns.Thresholds{NotifyMin: 95, BlockMin: 90} }); err != nil {
		t.Errorf("notify 95 with block 90: %v", err)
	}
	if err := Validate(Overrides{NotifyMin: ptr(95), BlockMin: ptr(90)}); err != nil {
		t.Errorf("override notify 95 with block 90: %v", err)
	}
}

func TestPolicyThresholdsEffectiveWithOrigin(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t, "env-null", "env-block")
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	global := func(p Policy, notify, block int) {
		t.Helper()
		if p.Thresholds != (vulns.Thresholds{NotifyMin: notify, BlockMin: block}) {
			t.Fatalf("thresholds = %+v, want %d/%d", p.Thresholds, notify, block)
		}
	}

	// No row at all.
	p, err := ps.Effective(ctx, "env-none")
	if err != nil {
		t.Fatal(err)
	}
	global(p, 70, 90)
	if p.NotifyOrigin != OriginGlobal || p.BlockOrigin != OriginGlobal {
		t.Fatalf("no row origins = %s/%s", p.NotifyOrigin, p.BlockOrigin)
	}
	// A row whose thresholds are both NULL.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-null", Overrides{Enabled: ptr(true)}, 0, "alice", now); err != nil {
		t.Fatal(err)
	}
	if p, err = ps.Effective(ctx, "env-null"); err != nil {
		t.Fatal(err)
	}
	global(p, 70, 90)
	if p.NotifyOrigin != OriginGlobal || p.BlockOrigin != OriginGlobal {
		t.Fatalf("NULL columns origins = %s/%s", p.NotifyOrigin, p.BlockOrigin)
	}
	// A block override only.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-block", Overrides{BlockMin: ptr(80)}, 0, "alice", now); err != nil {
		t.Fatal(err)
	}
	if p, err = ps.Effective(ctx, "env-block"); err != nil {
		t.Fatal(err)
	}
	global(p, 70, 80)
	if p.NotifyOrigin != OriginGlobal || p.BlockOrigin != OriginEnvironment {
		t.Fatalf("block override origins = %s/%s", p.NotifyOrigin, p.BlockOrigin)
	}
	// New defaults move only the fields that follow them.
	d, v, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d.Thresholds = vulns.Thresholds{NotifyMin: 50, BlockMin: 95}
	if _, err := ps.SetDefaults(ctx, ps.Q, d, v, "alice", now); err != nil {
		t.Fatal(err)
	}
	if p, err = ps.Effective(ctx, "env-block"); err != nil {
		t.Fatal(err)
	}
	global(p, 50, 80)
	if p, err = ps.Effective(ctx, "env-null"); err != nil {
		t.Fatal(err)
	}
	global(p, 50, 95)
}

func TestPolicyStoreThresholdsVersioned(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t, "env-1")
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{NotifyMin: ptr(40)}, 0, "alice", now); err != nil {
		t.Fatal(err)
	}
	// A stale save writes nothing.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{NotifyMin: ptr(20)}, 0, "bob", now); !errors.Is(err, ErrVersionChanged) {
		t.Fatalf("stale env save: %v, want ErrVersionChanged", err)
	}
	cur, v, err := ps.Env(ctx, "env-1")
	if err != nil || v != 1 || *cur.NotifyMin != 40 {
		t.Fatalf("after the stale save: %+v, version %d, %v", cur, v, err)
	}
	// The stored values again change nothing.
	if changed, err := ps.SetEnv(ctx, ps.Q, "env-1", cur, v, "carol", now); err != nil || changed {
		t.Fatalf("identical save: changed %v, %v", changed, err)
	}
	// A refused value writes nothing.
	if _, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{NotifyMin: ptr(0)}, v, "carol", now); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("notify 0: %v", err)
	}

	d, dv, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := ps.SetDefaults(ctx, ps.Q, d, dv, "alice", now); err != nil || changed {
		t.Fatalf("identical defaults save: changed %v, %v", changed, err)
	}
	next := d
	next.Thresholds.NotifyMin = 60
	if _, err := ps.SetDefaults(ctx, ps.Q, next, dv-1, "bob", now); !errors.Is(err, ErrVersionChanged) {
		t.Fatalf("stale defaults save: %v, want ErrVersionChanged", err)
	}
	if got, v2, _ := ps.Defaults(ctx); got != d || v2 != dv {
		t.Fatalf("a stale save wrote %+v at version %d", got, v2)
	}
	if changed, err := ps.SetDefaults(ctx, ps.Q, next, dv, "alice", now); err != nil || !changed {
		t.Fatalf("defaults save: changed %v, %v", changed, err)
	}
	if got, v2, _ := ps.Defaults(ctx); got != next || v2 != dv+1 {
		t.Fatalf("after the save: %+v at version %d", got, v2)
	}
}

// The gate switches are fields of the same policy as the thresholds: an environment's own or the default's, with the
// origin saying which, and an environment blocks only while its scanning is on (D-01, D-02).
func TestPolicyGateSwitchesEffective(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		d            Defaults
		o            Overrides
		block, over  bool
		blockOrigin  string
		overOrigin   string
		wantBlocking bool
	}{
		{"defaults", func() Defaults { d := DefaultPolicy(); d.Enabled = true; return d }(), Overrides{},
			false, true, OriginGlobal, OriginGlobal, false},
		{"environment blocks", func() Defaults { d := DefaultPolicy(); d.Enabled = true; return d }(), Overrides{BlockEnabled: ptr(true)},
			true, true, OriginEnvironment, OriginGlobal, true},
		{"environment refuses overrides", func() Defaults { d := DefaultPolicy(); d.Enabled = true; return d }(), Overrides{OverrideAllowed: ptr(false)},
			false, false, OriginGlobal, OriginEnvironment, false},
		{"the default blocks", func() Defaults { d := DefaultPolicy(); d.Enabled, d.BlockEnabled = true, true; return d }(), Overrides{},
			true, true, OriginGlobal, OriginGlobal, true},
		{"the environment turns the default's blocking off", func() Defaults { d := DefaultPolicy(); d.Enabled, d.BlockEnabled = true, true; return d }(),
			Overrides{BlockEnabled: ptr(false)}, false, true, OriginEnvironment, OriginGlobal, false},
		{"the default's overrides off", func() Defaults { d := DefaultPolicy(); d.Enabled, d.OverrideAllowed = true, false; return d }(), Overrides{},
			false, false, OriginGlobal, OriginGlobal, false},
		{"scanning off never blocks", DefaultPolicy(), Overrides{BlockEnabled: ptr(true)},
			true, true, OriginEnvironment, OriginGlobal, false},
		{"scanning turned off by the environment", func() Defaults { d := DefaultPolicy(); d.Enabled, d.BlockEnabled = true, true; return d }(),
			Overrides{Enabled: ptr(false)}, true, true, OriginGlobal, OriginGlobal, false},
	} {
		got := Effective(tc.d, tc.o)
		if got.BlockEnabled != tc.block || got.OverrideAllowed != tc.over || got.BlockingOrigin != tc.blockOrigin || got.OverrideOrigin != tc.overOrigin {
			t.Errorf("%s: block %v (%s), override %v (%s); want %v (%s), %v (%s)", tc.name,
				got.BlockEnabled, got.BlockingOrigin, got.OverrideAllowed, got.OverrideOrigin, tc.block, tc.blockOrigin, tc.over, tc.overOrigin)
		}
		if got.Blocking() != tc.wantBlocking {
			t.Errorf("%s: Blocking() = %v, want %v", tc.name, got.Blocking(), tc.wantBlocking)
		}
	}
}

func TestPolicyStoreGateSwitchesRoundTrip(t *testing.T) {
	t.Parallel()
	ps, _ := newPolicyStore(t, "env-1", "env-2")
	ctx := testsupport.Context(t)
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)

	d, v, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d.BlockEnabled || !d.OverrideAllowed {
		t.Fatalf("a fresh database reads block %v, override %v; want off and on", d.BlockEnabled, d.OverrideAllowed)
	}
	d.BlockEnabled, d.OverrideAllowed = true, false
	if changed, err := ps.SetDefaults(ctx, ps.Q, d, v, "alice", now); err != nil || !changed {
		t.Fatalf("save the defaults: changed %v, %v", changed, err)
	}
	got, _, err := ps.Defaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.BlockEnabled || got.OverrideAllowed {
		t.Fatalf("the defaults read block %v, override %v after the save; want on and off", got.BlockEnabled, got.OverrideAllowed)
	}

	// Insert: an environment that sets one switch and follows the default for the other.
	if changed, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{BlockEnabled: ptr(false)}, 0, "alice", now); err != nil || !changed {
		t.Fatalf("save env-1: changed %v, %v", changed, err)
	}
	o, v1, err := ps.Env(ctx, "env-1")
	if err != nil {
		t.Fatal(err)
	}
	if o.BlockEnabled == nil || *o.BlockEnabled || o.OverrideAllowed != nil {
		t.Fatalf("env-1 overrides = block %v, override %v; want false and nil", o.BlockEnabled, o.OverrideAllowed)
	}
	// Update: the other switch is set, and the first is cleared back to NULL.
	if changed, err := ps.SetEnv(ctx, ps.Q, "env-1", Overrides{OverrideAllowed: ptr(true)}, v1, "bob", now); err != nil || !changed {
		t.Fatalf("update env-1: changed %v, %v", changed, err)
	}
	o, _, err = ps.Env(ctx, "env-1")
	if err != nil {
		t.Fatal(err)
	}
	if o.BlockEnabled != nil || o.OverrideAllowed == nil || !*o.OverrideAllowed {
		t.Fatalf("env-1 overrides = block %v, override %v; want nil and true", o.BlockEnabled, o.OverrideAllowed)
	}
	var blockCol, overCol sql.NullInt64
	if err := ps.W.QueryRowContext(ctx, `SELECT block_enabled, override_allowed FROM vuln_scan_env_policy WHERE env_id = 'env-1'`).Scan(&blockCol, &overCol); err != nil {
		t.Fatal(err)
	}
	if blockCol.Valid || !overCol.Valid || overCol.Int64 != 1 {
		t.Fatalf("stored block_enabled %+v override_allowed %+v, want NULL and 1", blockCol, overCol)
	}
	// Saving what is stored changes nothing.
	if changed, err := ps.SetEnv(ctx, ps.Q, "env-1", o, mustVersion(t, ps, "env-1"), "carol", now); err != nil || changed {
		t.Fatalf("an unchanged save: changed %v, %v", changed, err)
	}
	// An environment with no row follows the defaults, now blocking on and overrides off.
	eff, err := ps.Effective(ctx, "env-2")
	if err != nil {
		t.Fatal(err)
	}
	if !eff.BlockEnabled || eff.OverrideAllowed || eff.BlockingOrigin != OriginGlobal || eff.OverrideOrigin != OriginGlobal {
		t.Fatalf("env-2 effective = %+v, want the defaults' switches", eff)
	}
}

func mustVersion(t *testing.T, ps *PolicyStore, env string) int64 {
	t.Helper()
	_, v, err := ps.Env(testsupport.Context(t), env)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
