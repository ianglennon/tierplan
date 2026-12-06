// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	// The digest algorithm sha256 must be registered for a reference that carries a digest to parse; the
	// upstream check below refuses such a reference, but it has to be recognised to be refused for the right reason.
	"context"
	_ "crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// The keys of the four DB settings in the settings table. That table is included in backups (D-17), so these are
// backed up while the mirror state (vuln_db_state) is not.
const (
	// SettingInterval is how often the server checks upstream, in minutes (D-13).
	SettingInterval = "vulndb_interval_minutes"
	// SettingRateCeiling is the ceiling on each transfer to an agent, in MiB per second (D-04). It is per transfer, not a total:
	// up to Concurrency transfers run at once.
	SettingRateCeiling = "vulndb_rate_ceiling_mib"
	// SettingConcurrency is how many agents may be fed the DB at once (D-05).
	SettingConcurrency = "vulndb_concurrency"
	// SettingUpstream is the admin's own upstream repository; empty means the built-in list (D-14).
	SettingUpstream = "vulndb_upstream"
)

// The ranges and defaults of the settings.
const (
	// MinInterval and MaxInterval bound the check interval: 1 hour to 7 days (D-13).
	MinInterval = 60 * time.Minute
	MaxInterval = 10080 * time.Minute
	// DefaultInterval is 6 hours (D-13).
	DefaultInterval = 360 * time.Minute

	// MinCeilingMiB and MaxCeilingMiB bound the rate ceiling in MiB per second (D-04).
	MinCeilingMiB = 1
	MaxCeilingMiB = 32
	// DefaultCeilingMiB is 4 MiB per second (D-04).
	DefaultCeilingMiB = 4

	// MinConcurrency and MaxConcurrency bound the number of agents fed at once (D-05).
	MinConcurrency = 1
	MaxConcurrency = 8
	// DefaultConcurrency is 2 (D-05).
	DefaultConcurrency = 2

	// MaxUpstreamLen caps the upstream repository reference.
	MaxUpstreamLen = 255
)

const mib = 1 << 20

// Settings are the four DB settings (D-04, D-05, D-13, D-14).
type Settings struct {
	// Interval is the time between upstream checks.
	Interval time.Duration
	// RateCeiling is the ceiling on each transfer to an agent, in bytes per second. It is per transfer, not a total: up to
	// Concurrency transfers run at once, so the server's total can be Concurrency times this.
	RateCeiling int64
	// Concurrency is how many agents may be fed the DB at once.
	Concurrency int
	// Upstream is one repository with an explicit registry host and no tag or digest, or "" for the built-in
	// list. The mirror appends ":<schema>": the upstream tags are the schema numbers.
	Upstream string
}

// DefaultSettings returns the settings a fresh install runs with.
func DefaultSettings() Settings {
	return Settings{
		Interval:    DefaultInterval,
		RateCeiling: DefaultCeilingMiB * mib,
		Concurrency: DefaultConcurrency,
	}
}

// FieldError names the setting a value was refused for. Field is one of "interval", "rate_ceiling", "concurrency"
// and "upstream", the names the API reports it under.
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string { return "vulndb settings: " + e.Field + ": " + e.Msg }

// Validate refuses a value outside its range and an upstream that is not a host-qualified repository without a tag
// or digest. Nothing is stored before it passes (T-31-09).
func Validate(s Settings) error {
	if s.Interval < MinInterval || s.Interval > MaxInterval || s.Interval%time.Minute != 0 {
		return &FieldError{Field: "interval", Msg: fmt.Sprintf("the interval is a whole number of minutes from %d to %d",
			int(MinInterval/time.Minute), int(MaxInterval/time.Minute))}
	}
	if s.RateCeiling < MinCeilingMiB*mib || s.RateCeiling > MaxCeilingMiB*mib || s.RateCeiling%mib != 0 {
		return &FieldError{Field: "rate_ceiling", Msg: fmt.Sprintf("the rate ceiling is a whole number of MiB per second from %d to %d",
			MinCeilingMiB, MaxCeilingMiB)}
	}
	if s.Concurrency < MinConcurrency || s.Concurrency > MaxConcurrency {
		return &FieldError{Field: "concurrency", Msg: fmt.Sprintf("the concurrency is from %d to %d", MinConcurrency, MaxConcurrency)}
	}
	if err := validateUpstream(s.Upstream); err != nil {
		return &FieldError{Field: "upstream", Msg: err.Error()}
	}
	return nil
}

// validateUpstream accepts "" and one repository reference with an explicit registry host (a dot, a colon or
// "localhost" in the first path element) and neither tag nor digest.
func validateUpstream(u string) error {
	if u == "" {
		return nil
	}
	if len(u) > MaxUpstreamLen {
		return fmt.Errorf("the upstream is at most %d characters", MaxUpstreamLen)
	}
	host, _, found := strings.Cut(u, "/")
	if !found || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		return errors.New("the upstream names a registry host, as in registry.example.com/mirror/trivy-db")
	}
	if strings.Contains(u, "@") {
		return errors.New("the upstream has no digest and no credential")
	}
	named, err := reference.ParseNormalizedNamed(u)
	if err != nil {
		return errors.New("the upstream is not a repository reference")
	}
	if _, ok := named.(reference.Tagged); ok {
		return errors.New("the upstream has no tag: the mirror adds the schema number")
	}
	if _, ok := named.(reference.Digested); ok {
		return errors.New("the upstream has no digest")
	}
	return nil
}

// LoadSettings reads the four settings. A missing key reads as its default; a stored value that does not parse or
// fails Validate reads as the default too, and is logged. Pass the read pool's queries.
func LoadSettings(ctx context.Context, q *sqlc.Queries) (Settings, error) {
	s := DefaultSettings()
	interval, ok, err := readInt(ctx, q, SettingInterval)
	if err != nil {
		return Settings{}, err
	}
	if ok {
		s = pick(s, SettingInterval, func(c *Settings) { c.Interval = time.Duration(interval) * time.Minute })
	}
	ceiling, ok, err := readInt(ctx, q, SettingRateCeiling)
	if err != nil {
		return Settings{}, err
	}
	if ok {
		s = pick(s, SettingRateCeiling, func(c *Settings) { c.RateCeiling = ceiling * mib })
	}
	conc, ok, err := readInt(ctx, q, SettingConcurrency)
	if err != nil {
		return Settings{}, err
	}
	if ok {
		s = pick(s, SettingConcurrency, func(c *Settings) { c.Concurrency = int(conc) })
	}
	up, err := q.GetSetting(ctx, SettingUpstream)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Settings{}, fmt.Errorf("vulndb: read setting %s: %w", SettingUpstream, err)
	default:
		s = pick(s, SettingUpstream, func(c *Settings) { c.Upstream = up })
	}
	return s, nil
}

// pick applies set to a copy of s and keeps the copy only when it validates; otherwise the stored value for key is
// ignored and logged.
func pick(s Settings, key string, set func(*Settings)) Settings {
	c := s
	set(&c)
	if err := Validate(c); err != nil {
		slog.Warn("vulndb: a stored setting is not valid, using its default", "key", key, "err", err)
		return s
	}
	return c
}

// readInt reads key as an integer. ok is false when the key is missing or does not parse (the latter is logged).
func readInt(ctx context.Context, q *sqlc.Queries, key string) (n int64, ok bool, err error) {
	v, err := q.GetSetting(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("vulndb: read setting %s: %w", key, err)
	}
	n, perr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if perr != nil || n < 0 || n > 1<<31 {
		slog.Warn("vulndb: a stored setting is not a number, using its default", "key", key)
		return 0, false, nil
	}
	return n, true, nil
}

// SaveSettings validates s and then upserts all four settings through q. Pass queries bound to the caller's write
// transaction (q.WithTx) so the four land together with the audit entry; nothing is written when validation fails.
func SaveSettings(ctx context.Context, q *sqlc.Queries, s Settings) error {
	if err := Validate(s); err != nil {
		return err
	}
	now := time.Now().UTC().UnixNano()
	for _, kv := range []struct{ key, value string }{
		{SettingInterval, strconv.FormatInt(int64(s.Interval/time.Minute), 10)},
		{SettingRateCeiling, strconv.FormatInt(s.RateCeiling/mib, 10)},
		{SettingConcurrency, strconv.Itoa(s.Concurrency)},
		{SettingUpstream, s.Upstream},
	} {
		if err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: kv.key, Value: kv.value, UpdatedAt: now}); err != nil {
			return fmt.Errorf("vulndb: store setting %s: %w", kv.key, err)
		}
	}
	return nil
}
