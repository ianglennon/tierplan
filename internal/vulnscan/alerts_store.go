// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"database/sql"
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
