// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/vulns"
)

// When and how an environment is scanned (D-17, D-17a). The policy has two levels, like the update checks'
// and the janitor's: the instance defaults, and each environment's overrides, where a nil field follows
// the default and is never a copy of it.

const (
	// MinInterval is the shortest gap between two scheduled scans a schedule may have: a scan is heavy, so a
	// schedule that fires more often than every hour is refused.
	MinInterval = time.Hour
	// DefaultSchedule is the cron expression of the default: every day at 03:30 in the server's time zone,
	// moved a little per environment so they do not all start together.
	DefaultSchedule = "30 3 * * *"
	// DefaultSchedulePreset names DefaultSchedule in the UI.
	DefaultSchedulePreset = schedule.PresetDaily
	// DefaultEnvCap, DefaultGlobalCap and DefaultRematchConcurrency are the instance's queue caps (D-10):
	// scans running at once in one environment, scans running at once everywhere, and re-matches at once.
	DefaultEnvCap             = 2
	DefaultGlobalCap          = 4
	DefaultRematchConcurrency = 2
	// MaxRematchConcurrency is the largest re-match concurrency; the caps are bounded by MinCap and MaxCap.
	MaxRematchConcurrency = 8
)

// ErrVersionChanged means the policy was saved by someone else since the caller read it, so nothing was
// written.
var ErrVersionChanged = errors.New("vulnscan: the scan policy was changed since it was read")

// ErrInvalidPolicy is wrapped by every error a policy value that cannot be saved gives, apart from a
// schedule, which gives the shared schedule package's errors.
var ErrInvalidPolicy = errors.New("vulnscan: invalid scan policy")

// ErrInvalidSchedule and ErrTooFrequent are the errors of a schedule that cannot be used, as the shared
// schedule package answers them.
var (
	ErrInvalidSchedule = schedule.ErrInvalidSchedule
	ErrTooFrequent     = schedule.ErrTooFrequent
)

// Limits are the resource limits a scan runs under. They only lower the agent's own ceiling (30 D-07): the
// agent clamps, so the server sends them as they are. 0 means no lowering.
type Limits struct {
	MemoryBytes   int64
	NanoCPUs      int64
	MaxImageBytes int64
	BudgetSeconds int64
}

// Policy is how an environment is scanned.
type Policy struct {
	// Enabled says whether scanning is on for the environment. While it is off the agents run no
	// scanner, so an on-demand scan is refused too (ErrScanningOff).
	Enabled bool
	// Schedule is a cron expression; Preset names it for the UI ("daily", "custom").
	Schedule, Preset string
	// ShareResults says whether the environment's results may be shared with other environments (D-03). It
	// is per environment only and on unless set off.
	ShareResults bool
	Limits       Limits
	// Thresholds are the notify and block scores in tenths, each the environment's own or the default's
	// (D-05, D-07); NotifyOrigin and BlockOrigin say which (OriginGlobal or OriginEnvironment).
	Thresholds                vulns.Thresholds
	NotifyOrigin, BlockOrigin string
	// BlockEnabled says whether a finding at or above the block threshold refuses a deploy or an update, and
	// OverrideAllowed whether a person with the permission may deploy it anyway with a reason (D-01); each is the
	// environment's own or the default's, and BlockingOrigin and OverrideOrigin say which. BlockEnabled is the stored
	// switch: whether the environment blocks is Blocking.
	BlockEnabled, OverrideAllowed  bool
	BlockingOrigin, OverrideOrigin string
}

// Blocking says whether the environment blocks: blocking is on and scanning is on (D-02). An environment whose
// scanning is off never blocks, whatever its block_enabled says, and the stored value is kept so that turning scanning
// back on restores it.
func (p Policy) Blocking() bool { return p.Enabled && p.BlockEnabled }

// Where a threshold of an effective policy came from (D-07).
const (
	OriginGlobal      = "global"
	OriginEnvironment = "environment"
)

// Defaults are the instance defaults: a Policy's fields except ShareResults, which has no instance level,
// and the queue caps, which have no environment level.
type Defaults struct {
	Enabled          bool
	Schedule, Preset string
	Limits           Limits
	// EnvCap and GlobalCap are the scans that may run at once in one environment and everywhere (1 to 16);
	// RematchConcurrency is how many re-matches run at once (1 to 8) (D-10).
	EnvCap, GlobalCap, RematchConcurrency int
	// Thresholds are the instance notify and block scores in tenths (D-05, D-06). They are independent: a
	// notify threshold above the block threshold is allowed.
	Thresholds vulns.Thresholds
	// BlockEnabled and OverrideAllowed are the instance gate switches (D-01): blocking is off and overrides are
	// allowed until a person changes them (D-26).
	BlockEnabled, OverrideAllowed bool
}

// DefaultPolicy is the instance defaults of a fresh database: scanning off, daily at 03:30, no limits
// below the agent's ceiling, caps 2 and 4, re-match concurrency 2, blocking off and overrides allowed. It is what the migration seeds, and a
// test holds the two together.
func DefaultPolicy() Defaults {
	return Defaults{
		Schedule: DefaultSchedule, Preset: DefaultSchedulePreset,
		EnvCap: DefaultEnvCap, GlobalCap: DefaultGlobalCap, RematchConcurrency: DefaultRematchConcurrency,
		Thresholds:   vulns.DefaultThresholds(),
		BlockEnabled: false, OverrideAllowed: true,
	}
}

// Overrides are the fields an environment sets itself. A nil field follows the instance default.
type Overrides struct {
	Enabled          *bool
	Schedule, Preset *string
	// ShareResults has no instance default: nil means on (D-03).
	ShareResults                                        *bool
	MemoryBytes, NanoCPUs, MaxImageBytes, BudgetSeconds *int64
	// NotifyMin and BlockMin are the environment's own thresholds in tenths; nil follows the default (D-07).
	NotifyMin, BlockMin *int
	// BlockEnabled and OverrideAllowed are the environment's own gate switches; nil follows the default (D-01).
	BlockEnabled, OverrideAllowed *bool
}

// Effective is the policy of an environment: each field of its overrides, or the default where the
// override is nil. A schedule override brings its preset with it ("custom" when it names none); a preset
// without a schedule is ignored, so the two always describe one schedule.
func Effective(d Defaults, env Overrides) Policy {
	p := Policy{Enabled: d.Enabled, Schedule: d.Schedule, Preset: d.Preset, ShareResults: true, Limits: d.Limits,
		Thresholds: d.Thresholds, NotifyOrigin: OriginGlobal, BlockOrigin: OriginGlobal,
		BlockEnabled: d.BlockEnabled, OverrideAllowed: d.OverrideAllowed, BlockingOrigin: OriginGlobal, OverrideOrigin: OriginGlobal}
	if env.Enabled != nil {
		p.Enabled = *env.Enabled
	}
	if env.Schedule != nil {
		p.Schedule = *env.Schedule
		p.Preset = schedule.PresetCustom
		if env.Preset != nil {
			p.Preset = *env.Preset
		}
	}
	if env.ShareResults != nil {
		p.ShareResults = *env.ShareResults
	}
	if env.MemoryBytes != nil {
		p.Limits.MemoryBytes = *env.MemoryBytes
	}
	if env.NanoCPUs != nil {
		p.Limits.NanoCPUs = *env.NanoCPUs
	}
	if env.MaxImageBytes != nil {
		p.Limits.MaxImageBytes = *env.MaxImageBytes
	}
	if env.BudgetSeconds != nil {
		p.Limits.BudgetSeconds = *env.BudgetSeconds
	}
	if env.NotifyMin != nil {
		p.Thresholds.NotifyMin, p.NotifyOrigin = *env.NotifyMin, OriginEnvironment
	}
	if env.BlockMin != nil {
		p.Thresholds.BlockMin, p.BlockOrigin = *env.BlockMin, OriginEnvironment
	}
	if env.BlockEnabled != nil {
		p.BlockEnabled, p.BlockingOrigin = *env.BlockEnabled, OriginEnvironment
	}
	if env.OverrideAllowed != nil {
		p.OverrideAllowed, p.OverrideOrigin = *env.OverrideAllowed, OriginEnvironment
	}
	return p
}

func validPreset(name string) bool {
	switch name {
	case schedule.PresetHourly, schedule.PresetEvery6h, schedule.PresetDaily, schedule.PresetWeekly, schedule.PresetCustom:
		return true
	}
	return false
}

// timedCron is the expression the daily and weekly presets write: minute, hour, any day of the month and month, and
// then any day of the week (daily) or one day from 0 to 6 (weekly). The janitor's form and the web form read the same.
var timedCron = regexp.MustCompile(`^(\d{1,2}) (\d{1,2}) \* \* (\*|[0-6])$`)

// presetNames reports whether cron is an expression the preset writes, so the preset, which is a label for the
// schedule, is never false: "daily" over "0 */7 * * *" is refused. custom names any expression.
func presetNames(preset, cron string) bool {
	switch preset {
	case schedule.PresetHourly:
		return cron == "0 * * * *"
	case schedule.PresetEvery6h:
		return cron == "0 */6 * * *"
	case schedule.PresetDaily, schedule.PresetWeekly:
		m := timedCron.FindStringSubmatch(cron)
		if m == nil {
			return false
		}
		if minute, _ := strconv.Atoi(m[1]); minute > 59 {
			return false
		}
		if hour, _ := strconv.Atoi(m[2]); hour > 23 {
			return false
		}
		return (preset == schedule.PresetDaily) == (m[3] == "*")
	}
	return true
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidPolicy, fmt.Sprintf(format, args...))
}

// MaxBudgetSeconds is the longest time budget a policy may set: 24 hours. The budget only lowers the agent's own
// ceiling (D-17), so a day is far past any scan, and a bound keeps the budget in seconds from overflowing a
// time.Duration (about 9.2e9 s) when the service turns it into a deadline.
const MaxBudgetSeconds = 24 * 60 * 60

func validLimits(l Limits) error {
	for _, f := range []struct {
		name string
		v    int64
	}{{"memory limit", l.MemoryBytes}, {"CPU limit", l.NanoCPUs}, {"image size limit", l.MaxImageBytes}, {"time budget", l.BudgetSeconds}} {
		if f.v < 0 {
			return invalid("the %s must not be negative", f.name)
		}
	}
	if l.BudgetSeconds > MaxBudgetSeconds {
		return invalid("the time budget must not be more than %d seconds (24 hours)", MaxBudgetSeconds)
	}
	return nil
}

func validThresholds(notify, block int) error {
	if !vulns.ValidThreshold(notify) {
		return invalid("the notify threshold must be from 0.1 to 10.0")
	}
	if !vulns.ValidThreshold(block) {
		return invalid("the block threshold must be from 0.1 to 10.0")
	}
	return nil
}

// Validate checks the values an environment would save: the schedule through schedule.ParseSchedule with
// the one hour floor (ErrInvalidSchedule, ErrTooFrequent), a preset that names a schedule, and limits that
// are not negative, with a time budget of at most MaxBudgetSeconds. A nil field is not checked: it follows the default.
func Validate(o Overrides) error {
	if o.Schedule != nil {
		if _, err := schedule.ParseSchedule(*o.Schedule, MinInterval); err != nil {
			return err
		}
	}
	if o.Preset != nil {
		if !validPreset(*o.Preset) {
			return fmt.Errorf("%w: %q is not a schedule preset", ErrInvalidSchedule, *o.Preset)
		}
		if o.Schedule == nil {
			return fmt.Errorf("%w: a preset needs the schedule it names", ErrInvalidSchedule)
		}
		if !presetNames(*o.Preset, *o.Schedule) {
			return fmt.Errorf("%w: the schedule %q is not one the %s preset writes", ErrInvalidSchedule, *o.Schedule, *o.Preset)
		}
	}
	l := Limits{}
	if o.MemoryBytes != nil {
		l.MemoryBytes = *o.MemoryBytes
	}
	if o.NanoCPUs != nil {
		l.NanoCPUs = *o.NanoCPUs
	}
	if o.MaxImageBytes != nil {
		l.MaxImageBytes = *o.MaxImageBytes
	}
	if o.BudgetSeconds != nil {
		l.BudgetSeconds = *o.BudgetSeconds
	}
	if o.NotifyMin != nil && !vulns.ValidThreshold(*o.NotifyMin) {
		return invalid("the notify threshold must be from 0.1 to 10.0")
	}
	if o.BlockMin != nil && !vulns.ValidThreshold(*o.BlockMin) {
		return invalid("the block threshold must be from 0.1 to 10.0")
	}
	return validLimits(l)
}

// ValidateDefaults checks the instance defaults: what Validate checks of an environment's, and caps from 1
// to 16 and a re-match concurrency from 1 to 8 (D-10).
func ValidateDefaults(d Defaults) error {
	if err := Validate(Overrides{Schedule: &d.Schedule, Preset: &d.Preset}); err != nil {
		return err
	}
	if err := validLimits(d.Limits); err != nil {
		return err
	}
	if d.EnvCap < MinCap || d.EnvCap > MaxCap {
		return invalid("the per environment cap must be from 1 to %d", MaxCap)
	}
	if d.GlobalCap < MinCap || d.GlobalCap > MaxCap {
		return invalid("the global cap must be from 1 to %d", MaxCap)
	}
	if d.RematchConcurrency < 1 || d.RematchConcurrency > MaxRematchConcurrency {
		return invalid("the re-match concurrency must be from 1 to %d", MaxRematchConcurrency)
	}
	return validThresholds(d.Thresholds.NotifyMin, d.Thresholds.BlockMin)
}

// PolicyStore keeps the scan policy in SQLite at two levels: the instance defaults and each environment's
// overrides. Q runs on the write connection W, like Store.
type PolicyStore struct {
	Q *sqlc.Queries
	W *sql.DB
}

// Defaults are the instance defaults and the version of the row.
func (p PolicyStore) Defaults(ctx context.Context) (Defaults, int64, error) {
	return readDefaults(ctx, p.Q)
}

// DefaultsOn is Defaults read on the caller's transaction q, so that a save reads the defaults it replaces
// in the same transaction that writes the new ones.
func (p PolicyStore) DefaultsOn(ctx context.Context, q *sqlc.Queries) (Defaults, int64, error) {
	return readDefaults(ctx, q)
}

func readDefaults(ctx context.Context, q *sqlc.Queries) (Defaults, int64, error) {
	row, err := q.GetVulnScanDefaults(ctx)
	if err != nil {
		return Defaults{}, 0, fmt.Errorf("read the scan defaults: %w", err)
	}
	return Defaults{
		Enabled: row.Enabled != 0, Schedule: row.Schedule, Preset: row.SchedulePreset,
		Limits: Limits{MemoryBytes: row.MemoryBytes, NanoCPUs: row.NanoCpus, MaxImageBytes: row.MaxImageBytes, BudgetSeconds: row.BudgetSeconds},
		EnvCap: int(row.EnvCap), GlobalCap: int(row.GlobalCap), RematchConcurrency: int(row.RematchConcurrency),
		Thresholds:   vulns.Thresholds{NotifyMin: int(row.NotifyMin), BlockMin: int(row.BlockMin)},
		BlockEnabled: row.BlockEnabled != 0, OverrideAllowed: row.OverrideAllowed != 0,
	}, row.Version, nil
}

// Env is an environment's overrides and the version they were read at. An environment with no row follows
// every default and has version 0.
func (p PolicyStore) Env(ctx context.Context, envID string) (Overrides, int64, error) {
	return readEnv(ctx, p.Q, envID)
}

// EnvOn is Env read on the caller's transaction q.
func (p PolicyStore) EnvOn(ctx context.Context, q *sqlc.Queries, envID string) (Overrides, int64, error) {
	return readEnv(ctx, q, envID)
}

func readEnv(ctx context.Context, q *sqlc.Queries, envID string) (Overrides, int64, error) {
	row, err := q.GetVulnScanEnvPolicy(ctx, envID)
	if errors.Is(err, sql.ErrNoRows) {
		return Overrides{}, 0, nil
	}
	if err != nil {
		return Overrides{}, 0, fmt.Errorf("read the scan policy of an environment: %w", err)
	}
	return fromRow(row), row.Version, nil
}

func fromRow(row sqlc.VulnScanEnvPolicy) Overrides {
	return Overrides{
		Enabled: boolPtr(row.Enabled), Schedule: stringPtr(row.Schedule), Preset: stringPtr(row.SchedulePreset),
		ShareResults: boolPtr(row.ShareResults),
		MemoryBytes:  intPtr(row.MemoryBytes), NanoCPUs: intPtr(row.NanoCpus),
		MaxImageBytes: intPtr(row.MaxImageBytes), BudgetSeconds: intPtr(row.BudgetSeconds),
		NotifyMin: smallPtr(row.NotifyMin), BlockMin: smallPtr(row.BlockMin),
		BlockEnabled: boolPtr(row.BlockEnabled), OverrideAllowed: boolPtr(row.OverrideAllowed),
	}
}

// ListEnv is the overrides of every environment that has a row. An environment with none follows every
// default and is not in the map.
func (p PolicyStore) ListEnv(ctx context.Context) (map[string]Overrides, error) {
	rows, err := p.Q.ListVulnScanEnvPolicies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the scan policies of the environments: %w", err)
	}
	out := make(map[string]Overrides, len(rows))
	for _, r := range rows {
		out[r.EnvID] = fromRow(r)
	}
	return out, nil
}

// Effective is the policy an environment follows now: its overrides over the defaults.
func (p PolicyStore) Effective(ctx context.Context, envID string) (Policy, error) {
	def, _, err := p.Defaults(ctx)
	if err != nil {
		return Policy{}, err
	}
	env, _, err := p.Env(ctx, envID)
	if err != nil {
		return Policy{}, err
	}
	return Effective(def, env), nil
}

// SetEnv saves the overrides of an environment on the caller's transaction q, which also records the audit
// row. version is the one Env answered when the caller read the policy: a save made since is
// ErrVersionChanged and writes nothing. Saving what is already stored writes nothing and answers changed
// false. Every value passes Validate first. A nil field is stored as NULL, so it follows the default again.
func (p PolicyStore) SetEnv(ctx context.Context, q *sqlc.Queries, envID string, o Overrides, version int64, by string, now time.Time) (changed bool, err error) {
	if err := Validate(o); err != nil {
		return false, err
	}
	cur, curVersion, err := readEnv(ctx, q, envID)
	if err != nil {
		return false, err
	}
	if curVersion != version {
		return false, ErrVersionChanged
	}
	want := toRow(o)
	if toRow(cur) == want {
		return false, nil
	}
	at := now.UTC().UnixNano()
	var n int64
	if curVersion == 0 {
		n, err = q.InsertVulnScanEnvPolicy(ctx, sqlc.InsertVulnScanEnvPolicyParams{
			EnvID: envID, Enabled: want.enabled, Schedule: want.schedule, SchedulePreset: want.preset,
			ShareResults: want.share, MemoryBytes: want.memory, NanoCpus: want.cpus, MaxImageBytes: want.image,
			BudgetSeconds: want.budget, NotifyMin: want.notify, BlockMin: want.block,
			BlockEnabled: want.blockOn, OverrideAllowed: want.override, UpdatedBy: by, UpdatedAt: at,
		})
	} else {
		n, err = q.UpdateVulnScanEnvPolicy(ctx, sqlc.UpdateVulnScanEnvPolicyParams{
			Enabled: want.enabled, Schedule: want.schedule, SchedulePreset: want.preset,
			ShareResults: want.share, MemoryBytes: want.memory, NanoCpus: want.cpus, MaxImageBytes: want.image,
			BudgetSeconds: want.budget, NotifyMin: want.notify, BlockMin: want.block,
			BlockEnabled: want.blockOn, OverrideAllowed: want.override,
			UpdatedBy: by, UpdatedAt: at, EnvID: envID, Version: version,
		})
	}
	if err != nil {
		return false, fmt.Errorf("save the scan policy of an environment: %w", err)
	}
	if n == 0 {
		return false, ErrVersionChanged
	}
	return true, nil
}

// SetDefaults saves the instance defaults on the caller's transaction q, which also records the audit row.
// version is the one Defaults answered when the caller read them: a save made since is ErrVersionChanged
// and writes nothing. Saving what is already stored writes nothing and answers changed false. Every value
// passes ValidateDefaults first.
func (p PolicyStore) SetDefaults(ctx context.Context, q *sqlc.Queries, d Defaults, version int64, by string, now time.Time) (changed bool, err error) {
	if err := ValidateDefaults(d); err != nil {
		return false, err
	}
	cur, curVersion, err := readDefaults(ctx, q)
	if err != nil {
		return false, err
	}
	if curVersion != version {
		return false, ErrVersionChanged
	}
	if cur == d {
		return false, nil
	}
	n, err := q.SetVulnScanDefaults(ctx, sqlc.SetVulnScanDefaultsParams{
		Enabled: b2i(d.Enabled), Schedule: d.Schedule, SchedulePreset: d.Preset,
		MemoryBytes: d.Limits.MemoryBytes, NanoCpus: d.Limits.NanoCPUs, MaxImageBytes: d.Limits.MaxImageBytes,
		BudgetSeconds: d.Limits.BudgetSeconds,
		EnvCap:        int64(d.EnvCap), GlobalCap: int64(d.GlobalCap), RematchConcurrency: int64(d.RematchConcurrency),
		NotifyMin: int64(d.Thresholds.NotifyMin), BlockMin: int64(d.Thresholds.BlockMin),
		BlockEnabled: b2i(d.BlockEnabled), OverrideAllowed: b2i(d.OverrideAllowed),
		UpdatedBy: by, UpdatedAt: now.UTC().UnixNano(), Version: version,
	})
	if err != nil {
		return false, fmt.Errorf("save the scan defaults: %w", err)
	}
	if n == 0 {
		return false, ErrVersionChanged
	}
	return true, nil
}

// envRow is Overrides as the columns store them, comparable so that "nothing changed" is one ==.
type envRow struct {
	enabled, share, memory, cpus, image, budget, notify, block, blockOn, override sql.NullInt64
	schedule, preset                                                              sql.NullString
}

func toRow(o Overrides) envRow {
	r := envRow{
		enabled: nullBool(o.Enabled), share: nullBool(o.ShareResults),
		memory: nullInt(o.MemoryBytes), cpus: nullInt(o.NanoCPUs), image: nullInt(o.MaxImageBytes), budget: nullInt(o.BudgetSeconds),
		notify: nullSmall(o.NotifyMin), block: nullSmall(o.BlockMin),
		blockOn: nullBool(o.BlockEnabled), override: nullBool(o.OverrideAllowed),
	}
	if o.Schedule != nil {
		r.schedule = sql.NullString{String: *o.Schedule, Valid: true}
		// The two are set together: a schedule without a preset is custom.
		preset := schedule.PresetCustom
		if o.Preset != nil {
			preset = *o.Preset
		}
		r.preset = sql.NullString{String: preset, Valid: true}
	}
	return r
}

func nullBool(b *bool) sql.NullInt64 {
	if b == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: b2i(*b), Valid: true}
}

func nullSmall(n *int) sql.NullInt64 {
	if n == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*n), Valid: true}
}

func smallPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func nullInt(n *int64) sql.NullInt64 {
	if n == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *n, Valid: true}
}

func boolPtr(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	b := n.Int64 != 0
	return &b
}

func intPtr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func stringPtr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	s := n.String
	return &s
}
