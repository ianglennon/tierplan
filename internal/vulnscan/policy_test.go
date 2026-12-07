// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/store/storetest"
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
	want := Policy{Enabled: false, Schedule: "30 3 * * *", Preset: schedule.PresetDaily, ShareResults: true}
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
