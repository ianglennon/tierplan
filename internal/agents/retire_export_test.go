// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"fmt"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// RetireRowsWithExtra runs retireRows on one agent row of the environment with the given extra
// details, in a transaction of its own, for the tests of package agents_test that check no
// extra map can replace the security tag (D-06).
func (s *Service) RetireRowsWithExtra(ctx context.Context, envID, agentID string, extra map[string]string) error {
	tx, err := s.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.st.Q.WithTx(tx)
	row, err := q.GetAgent(ctx, agentID)
	if err != nil {
		return fmt.Errorf("load the agent: %w", err)
	}
	ids, err := s.retireRows(ctx, tx, q, envID, rbac.System(enrolActor).AuditActor(), []sqlc.Agent{row}, "newer-agent", s.now().UTC().UnixNano(), "", "", extra)
	if err != nil {
		return err
	}
	if len(ids) != 1 {
		return fmt.Errorf("retired %d rows, want 1", len(ids))
	}
	return tx.Commit()
}

// RevokeKeepingHostWithExtra is revokeKeepingHost as the reaper's principal with the given extra
// details, for the same check.
func (s *Service) RevokeKeepingHostWithExtra(ctx context.Context, envID, agentID string, extra map[string]string) error {
	return s.revokeKeepingHost(ctx, rbac.System(reaperActor).AuditActor(), envID, agentID, leftSwarmReason, "agent.auto_revoked", "", "", extra)
}
