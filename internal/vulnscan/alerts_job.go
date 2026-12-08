// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The daily job of the findings policy (D-13, D-16a). It records the expiry of each ignore once, tidies what is old and
// nudges the reconciler. What a finding's verdict is never depends on it: that is worked out at read time (D-12).
const (
	// DefaultAlertSweepEvery is how often the job runs.
	DefaultAlertSweepEvery = 24 * time.Hour
	// IgnorePruneAfter is how long an expired ignore stays listed before the job deletes it.
	IgnorePruneAfter = 90 * 24 * time.Hour
	// ScanningOffRetention is how long scanning may stay off for an environment before its ledger and marker are deleted,
	// so that turning scanning on later baselines again.
	ScanningOffRetention = 30 * 24 * time.Hour
)

// ignoreTargetType is the audit target type of an ignore.
const ignoreTargetType = "vuln_ignore"

// AuditTxSink is where a row is recorded on the caller's transaction; *audit.Writer is one.
type AuditTxSink interface {
	RecordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

var _ AuditTxSink = (*audit.Writer)(nil)

// AlertSweepDeps are what the job works with. A zero duration or clock takes its default.
type AlertSweepDeps struct {
	Ignores *IgnoreStore
	Alerts  *AlertStore
	// Reconciler is kicked for every scanning environment after each sweep. Nil kicks nothing.
	Reconciler *Reconciler
	// Policy says which environments scan.
	Policy *PolicyCache
	// Audit records an ignore's expiry. Nil skips that step: the ignores stay unmarked for a later sweep that has a writer.
	Audit AuditTxSink
	// Clock is the time of the sweep and of its timer. Nil is the wall clock.
	Clock stackops.Clock
	// Every is the period of the sweep (24 hours).
	Every time.Duration
	// PruneAfter is how long an expired ignore is kept (90 days).
	PruneAfter time.Duration
	// OffRetention is how long scanning may be off before the ledger is dropped (30 days).
	OffRetention time.Duration
	// Log receives a sweep that failed. Nil means slog.Default().
	Log *slog.Logger
	// Swept, when set, is told what each successful sweep did. A test waits on it instead of on a length of time.
	Swept func(AlertSweepCounts)
}

// AlertSweepCounts is what one sweep did.
type AlertSweepCounts struct {
	// Expired is the ignores whose expiry was audited, Pruned the ignores deleted, OffMarked the environments whose
	// scanning-off time was set and LedgersDropped the environments whose ledger and marker were deleted.
	Expired, Pruned, OffMarked, LedgersDropped int
}

func (d AlertSweepDeps) withDefaults() AlertSweepDeps {
	if d.Clock == nil {
		d.Clock = stackops.RealClock()
	}
	if d.Every <= 0 {
		d.Every = DefaultAlertSweepEvery
	}
	if d.PruneAfter <= 0 {
		d.PruneAfter = IgnorePruneAfter
	}
	if d.OffRetention <= 0 {
		d.OffRetention = ScanningOffRetention
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return d
}

// ignoreScopeName is the scope an ignore's audit rows name.
func ignoreScopeName(envID string) string {
	if envID == "" {
		return "all"
	}
	return "environment"
}

// auditExpiry records the expiry of one ignore and marks it audited, in one transaction: the row and the mark are both
// there or neither is (D-13).
func auditExpiry(ctx context.Context, d AlertSweepDeps, rec IgnoreRecord, now time.Time) (err error) {
	tx, err := d.Ignores.W.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vulnscan: begin an expiry audit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	e := audit.Entry{
		Actor: audit.SystemVulnScan, Action: audit.ActionVulnIgnoreExpired, TargetType: ignoreTargetType, TargetID: rec.ID,
		EnvID: rec.EnvID, Result: audit.ResultSuccess,
		Details: map[string]string{
			"ignore_id": rec.ID, "scope": ignoreScopeName(rec.EnvID), "vuln_id": rec.VulnID, "pkg": rec.Pkg,
			"repository": rec.Repository, "expired_at": rec.ExpiresAt.UTC().Format(time.RFC3339Nano),
		},
	}
	if err := d.Audit.RecordTx(ctx, tx, e); err != nil {
		return fmt.Errorf("vulnscan: audit an ignore's expiry: %w", err)
	}
	if err := d.Ignores.MarkExpiryAudited(ctx, d.Ignores.Q.WithTx(tx), rec.ID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vulnscan: commit an expiry audit: %w", err)
	}
	return nil
}

// SweepAlerts runs one sweep. An ignore whose expiry could not be audited stays unmarked, so the next sweep tries it
// again; the other steps still run, and the errors are returned together.
func SweepAlerts(ctx context.Context, d AlertSweepDeps) (AlertSweepCounts, error) {
	d = d.withDefaults()
	now := d.Clock.Now()
	var counts AlertSweepCounts
	var errs []error

	// Without an audit writer (buildVulnScan allows none) there is nowhere to record an expiry: skip the step and leave the
	// ignores unmarked, so that a sweep with a writer audits them later.
	if d.Audit != nil {
		expired, err := d.Ignores.ExpiredUnaudited(ctx, now)
		if err != nil {
			return counts, err
		}
		for _, rec := range expired {
			if err := auditExpiry(ctx, d, rec, now); err != nil {
				errs = append(errs, err)
				continue
			}
			counts.Expired++
		}
	}

	pruned, err := d.Ignores.PruneExpired(ctx, now.Add(-d.PruneAfter))
	if err != nil {
		errs = append(errs, err)
	}
	counts.Pruned = int(pruned)

	if err := sweepScanningOff(ctx, d, now, &counts); err != nil {
		errs = append(errs, err)
	}

	// An ignore that has expired changes a verdict at read time; the reconcile is what raises it (D-16).
	if d.Reconciler != nil {
		d.Reconciler.KickAll()
	}
	return counts, errors.Join(errs...)
}

// sweepScanningOff keeps the clock of scanning that is off (D-16a). The first sweep that sees an environment's scanning off
// notes the time. Once it has been off for the retention its ledger and marker are deleted, so that turning scanning on
// later baselines again instead of raising everything it finds as new.
func sweepScanningOff(ctx context.Context, d AlertSweepDeps, now time.Time, counts *AlertSweepCounts) error {
	if d.Alerts == nil || d.Policy == nil {
		return nil
	}
	markers, err := d.Alerts.Markers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range markers {
		if d.Policy.Effective(m.EnvID).Enabled {
			continue
		}
		switch {
		case m.ScanningOffSince.IsZero():
			if err := d.Alerts.MarkScanningOff(ctx, m.EnvID, now); err != nil {
				errs = append(errs, err)
				continue
			}
			counts.OffMarked++
		case now.Sub(m.ScanningOffSince) >= d.OffRetention:
			if err := d.Alerts.DeleteEnvAlerts(ctx, m.EnvID); err != nil {
				errs = append(errs, err)
				continue
			}
			counts.LedgersDropped++
		}
	}
	return errors.Join(errs...)
}

// RunAlertSweep sweeps once and then every d.Every until ctx ends. A sweep that fails is logged, and the next one runs at its
// time.
func RunAlertSweep(ctx context.Context, d AlertSweepDeps) {
	d = d.withDefaults()
	for {
		counts, err := SweepAlerts(ctx, d)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				d.Log.Error("the findings alerts could not be swept", "error", err)
			}
		case d.Swept != nil:
			d.Swept(counts)
		}
		select {
		case <-ctx.Done():
			return
		case <-d.Clock.After(d.Every):
		}
	}
}
