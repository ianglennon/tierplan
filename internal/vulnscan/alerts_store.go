// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// AlertStore reads and writes the raise-once ledger, the per-environment baseline marker and the mutes of the findings bell
// (vuln_notified, vuln_alert_env, vuln_alert_mutes). Times are UTC unix nanoseconds, 0 meaning "not set". Writes run on the
// single writer W; reads on Q.
type AlertStore struct {
	Q *sqlc.Queries
	W *sql.DB
}

// notifiedColumns is the number of values one ledger row binds.
const notifiedColumns = 10

// notifiedBatch is how many ledger rows one INSERT statement carries: 2,000 bound values, far under SQLite's limit.
const notifiedBatch = 200

// notifiedInsert returns the statement that inserts n ledger rows. It holds placeholders only: no value reaches the SQL text
// (T-33-18).
func notifiedInsert(n int) string {
	const head = "INSERT INTO vuln_notified (env_id, repository, vuln_id, pkg, first_crossed_at, last_crossed_at, baseline, active, score_tenths, fixable) VALUES "
	row := "(" + strings.TrimSuffix(strings.Repeat("?,", notifiedColumns), ",") + ")"
	var b strings.Builder
	b.Grow(len(head) + n*(len(row)+1))
	b.WriteString(head)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(row)
	}
	return b.String()
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func ledgerRowOf(r sqlc.VulnNotified) LedgerRow {
	return LedgerRow{
		Identity:       Identity{Repository: r.Repository, VulnID: r.VulnID, Pkg: r.Pkg},
		FirstCrossedAt: instant(r.FirstCrossedAt), LastCrossedAt: instant(r.LastCrossedAt),
		Baseline: r.Baseline != 0, Active: r.Active != 0, Tenths: int(r.ScoreTenths), Fixable: r.Fixable != 0,
	}
}

// Ledger is every row of the environment's ledger, active and inactive, sorted by repository, vulnerability ID and package.
func (s AlertStore) Ledger(ctx context.Context, envID string) ([]LedgerRow, error) {
	rows, err := s.Q.ListVulnNotified(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the findings ledger: %w", err)
	}
	out := make([]LedgerRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, ledgerRowOf(r))
	}
	return out, nil
}

// Apply writes a whole plan for one environment in one transaction: either all of it is stored or none. The inserts go in
// multi-row batches, so a first pass of thousands of identities is one short write on the single writer (Pitfall 7).
func (s AlertStore) Apply(ctx context.Context, envID string, p LedgerPlan) (err error) {
	if p.Empty() {
		return nil
	}
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vulnscan: begin a ledger write: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = insertNotified(ctx, tx, envID, p.Insert); err != nil {
		return err
	}
	q := s.Q.WithTx(tx)
	for _, r := range p.Reactivate {
		err = q.ReactivateVulnNotified(ctx, sqlc.ReactivateVulnNotifiedParams{
			LastCrossedAt: nanos(r.LastCrossedAt), Baseline: flag(r.Baseline), ScoreTenths: int64(r.Tenths), Fixable: flag(r.Fixable),
			EnvID: envID, Repository: r.Repository, VulnID: r.VulnID, Pkg: r.Pkg,
		})
		if err != nil {
			return fmt.Errorf("vulnscan: reactivate a ledger row: %w", err)
		}
	}
	for _, r := range p.Refresh {
		err = q.RefreshVulnNotified(ctx, sqlc.RefreshVulnNotifiedParams{
			ScoreTenths: int64(r.Tenths), Fixable: flag(r.Fixable),
			EnvID: envID, Repository: r.Repository, VulnID: r.VulnID, Pkg: r.Pkg,
		})
		if err != nil {
			return fmt.Errorf("vulnscan: refresh a ledger row: %w", err)
		}
	}
	for _, id := range p.Deactivate {
		err = q.DeactivateVulnNotified(ctx, sqlc.DeactivateVulnNotifiedParams{
			EnvID: envID, Repository: id.Repository, VulnID: id.VulnID, Pkg: id.Pkg,
		})
		if err != nil {
			return fmt.Errorf("vulnscan: deactivate a ledger row: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("vulnscan: commit a ledger write: %w", err)
	}
	return nil
}

// insertNotified stores ledger rows in batches of notifiedBatch.
func insertNotified(ctx context.Context, tx *sql.Tx, envID string, rows []LedgerRow) error {
	full := notifiedInsert(notifiedBatch)
	args := make([]any, 0, notifiedBatch*notifiedColumns)
	for start := 0; start < len(rows); start += notifiedBatch {
		end := min(start+notifiedBatch, len(rows))
		args = args[:0]
		for _, r := range rows[start:end] {
			args = append(args, envID, r.Repository, r.VulnID, r.Pkg, nanos(r.FirstCrossedAt), nanos(r.LastCrossedAt),
				flag(r.Baseline), flag(r.Active), int64(r.Tenths), flag(r.Fixable))
		}
		stmt := full
		if end-start != notifiedBatch {
			stmt = notifiedInsert(end - start)
		}
		if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
			return fmt.Errorf("vulnscan: store ledger rows: %w", err)
		}
	}
	return nil
}

// BellFacts is what the bell needs of the findings, per environment: the active, non-baseline identities that last crossed
// at or after since, the muted repositories, and the baseline's time and counts when it closed at or after since. The mutes
// are read at each call, so a mute leaves the bell at the next read without a reconcile (D-16b). An environment with none of
// these has no entry.
func (s AlertStore) BellFacts(ctx context.Context, since time.Time) (map[string]envs.VulnFindingFacts, error) {
	out := map[string]envs.VulnFindingFacts{}
	rows, err := s.Q.ListRecentVulnNotified(ctx, nanos(since))
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the recent findings: %w", err)
	}
	for _, r := range rows {
		f := out[r.EnvID]
		f.New = append(f.New, envs.VulnFindingIdentity{
			Repository: r.Repository, VulnID: r.VulnID, Pkg: r.Pkg, Tenths: int(r.ScoreTenths), Fixable: r.Fixable != 0,
			LastCrossedAt: instant(r.LastCrossedAt),
		})
		out[r.EnvID] = f
	}
	mutes, err := s.Q.ListVulnAlertMutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the findings mutes: %w", err)
	}
	for _, m := range mutes {
		f := out[m.EnvID]
		if f.Muted == nil {
			f.Muted = map[string]bool{}
		}
		f.Muted[m.Repository] = true
		out[m.EnvID] = f
	}
	markers, err := s.Q.ListVulnAlertMarkers(ctx)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the findings baselines: %w", err)
	}
	for _, m := range markers {
		if m.BaselinedAt == 0 || m.BaselinedAt < nanos(since) {
			continue
		}
		f := out[m.EnvID]
		f.BaselinedAt = instant(m.BaselinedAt)
		f.Baseline = baselineCounts(m)
		out[m.EnvID] = f
	}
	return out, nil
}

func baselineCounts(m sqlc.VulnAlertEnv) envs.VulnBaselineCounts {
	return envs.VulnBaselineCounts{
		Critical: int(m.BaselineCritical), High: int(m.BaselineHigh), Medium: int(m.BaselineMedium),
		Low: int(m.BaselineLow), Images: int(m.BaselineImages),
	}
}

// AlertMarker is the bell's state for one environment (D-16a): when scanning was first seen on, when the quiet baseline
// closed and with what counts, and since when scanning has been off.
type AlertMarker struct {
	EnvID string
	// CreatedAt is zero on an upgrade marker, which migration 00052 wrote with no clock.
	CreatedAt, BaselinedAt, ScanningOffSince time.Time
	// Upgrade is true for a marker the migration wrote for an environment that was already scanning.
	Upgrade  bool
	Baseline envs.VulnBaselineCounts
}

func markerOf(m sqlc.VulnAlertEnv) AlertMarker {
	return AlertMarker{
		EnvID: m.EnvID, CreatedAt: instant(m.CreatedAt), BaselinedAt: instant(m.BaselinedAt),
		ScanningOffSince: instant(m.ScanningOffSince), Upgrade: m.Upgrade != 0, Baseline: baselineCounts(m),
	}
}

// Marker is the environment's marker, and whether it has one.
func (s AlertStore) Marker(ctx context.Context, envID string) (AlertMarker, bool, error) {
	m, err := s.Q.GetVulnAlertMarker(ctx, envID)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertMarker{}, false, nil
	}
	if err != nil {
		return AlertMarker{}, false, fmt.Errorf("vulnscan: read an alert marker: %w", err)
	}
	return markerOf(m), true, nil
}

// EnsureMarker creates the environment's marker when scanning is first seen on, keeps an existing one (and its Upgrade) as
// it is, and clears the time scanning was seen off.
func (s AlertStore) EnsureMarker(ctx context.Context, envID string, now time.Time) (AlertMarker, error) {
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return AlertMarker{}, fmt.Errorf("vulnscan: begin an alert marker write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.Q.WithTx(tx)
	if err := q.InsertVulnAlertMarker(ctx, sqlc.InsertVulnAlertMarkerParams{EnvID: envID, CreatedAt: nanos(now)}); err != nil {
		return AlertMarker{}, fmt.Errorf("vulnscan: create an alert marker: %w", err)
	}
	if err := q.ClearVulnAlertScanningOff(ctx, envID); err != nil {
		return AlertMarker{}, fmt.Errorf("vulnscan: clear the scanning-off time: %w", err)
	}
	m, err := q.GetVulnAlertMarker(ctx, envID)
	if err != nil {
		return AlertMarker{}, fmt.Errorf("vulnscan: read an alert marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return AlertMarker{}, fmt.Errorf("vulnscan: commit an alert marker write: %w", err)
	}
	return markerOf(m), nil
}

// MarkScanningOff records when scanning was first seen off for the environment, and does nothing when it is recorded already
// or the environment has no marker.
func (s AlertStore) MarkScanningOff(ctx context.Context, envID string, now time.Time) error {
	err := sqlc.New(s.W).SetVulnAlertScanningOff(ctx, sqlc.SetVulnAlertScanningOffParams{ScanningOffSince: nanos(now), EnvID: envID})
	if err != nil {
		return fmt.Errorf("vulnscan: mark scanning off: %w", err)
	}
	return nil
}

// CloseBaseline closes the environment's baseline with its counts, once. It reports whether this call closed it.
func (s AlertStore) CloseBaseline(ctx context.Context, envID string, at time.Time, counts envs.VulnBaselineCounts) (bool, error) {
	n, err := sqlc.New(s.W).CloseVulnAlertBaseline(ctx, sqlc.CloseVulnAlertBaselineParams{
		BaselinedAt: nanos(at), BaselineCritical: int64(counts.Critical), BaselineHigh: int64(counts.High),
		BaselineMedium: int64(counts.Medium), BaselineLow: int64(counts.Low), BaselineImages: int64(counts.Images), EnvID: envID,
	})
	if err != nil {
		return false, fmt.Errorf("vulnscan: close a baseline: %w", err)
	}
	return n > 0, nil
}

// Markers lists every environment's marker, by environment.
func (s AlertStore) Markers(ctx context.Context) ([]AlertMarker, error) {
	rows, err := s.Q.ListVulnAlertMarkers(ctx)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: list the alert markers: %w", err)
	}
	out := make([]AlertMarker, 0, len(rows))
	for _, m := range rows {
		out = append(out, markerOf(m))
	}
	return out, nil
}

// DeleteEnvAlerts removes the environment's ledger rows and marker, in one transaction. Its mutes stay: they are a person's
// choice, not derived state.
func (s AlertStore) DeleteEnvAlerts(ctx context.Context, envID string) error {
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vulnscan: begin an alert clean-up: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.Q.WithTx(tx)
	if err := q.DeleteVulnNotifiedForEnv(ctx, envID); err != nil {
		return fmt.Errorf("vulnscan: delete the ledger of an environment: %w", err)
	}
	if err := q.DeleteVulnAlertMarker(ctx, envID); err != nil {
		return fmt.Errorf("vulnscan: delete the alert marker of an environment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vulnscan: commit an alert clean-up: %w", err)
	}
	return nil
}

// Mutes is the repositories muted in one environment.
func (s AlertStore) Mutes(ctx context.Context, envID string) (map[string]bool, error) {
	rows, err := s.Q.ListVulnAlertMutesForEnv(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the mutes of an environment: %w", err)
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		out[r.Repository] = true
	}
	return out, nil
}

// AlertMute is one muted repository: who muted it (a user ID) and when.
type AlertMute struct {
	Repository string
	MutedBy    string
	MutedAt    time.Time
}

// MuteRecords is the mutes of one environment with who set each and when, by repository.
func (s AlertStore) MuteRecords(ctx context.Context, envID string) ([]AlertMute, error) {
	rows, err := s.Q.ListVulnAlertMutesForEnv(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("vulnscan: read the mutes of an environment: %w", err)
	}
	out := make([]AlertMute, 0, len(rows))
	for _, r := range rows {
		out = append(out, AlertMute{Repository: r.Repository, MutedBy: r.MutedBy, MutedAt: instant(r.MutedAt)})
	}
	return out, nil
}

// Mute mutes the repository's findings in the environment on the caller's transaction q, and reports whether anything
// changed: a repository already muted keeps its first mute.
func (s AlertStore) Mute(ctx context.Context, q *sqlc.Queries, envID, repository, by string, now time.Time) (bool, error) {
	n, err := q.InsertVulnAlertMute(ctx, sqlc.InsertVulnAlertMuteParams{EnvID: envID, Repository: repository, MutedBy: by, MutedAt: nanos(now)})
	if err != nil {
		return false, fmt.Errorf("vulnscan: mute a repository: %w", err)
	}
	return n > 0, nil
}

// Unmute lifts a mute on the caller's transaction q and reports whether there was one.
func (s AlertStore) Unmute(ctx context.Context, q *sqlc.Queries, envID, repository string) (bool, error) {
	n, err := q.DeleteVulnAlertMute(ctx, sqlc.DeleteVulnAlertMuteParams{EnvID: envID, Repository: repository})
	if err != nil {
		return false, fmt.Errorf("vulnscan: unmute a repository: %w", err)
	}
	return n > 0, nil
}
