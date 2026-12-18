// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/audit"
)

// tokenRevokeAdmin is the reason an instance admin's revoke of somebody's token carries in the audit entry
// (D-09). No column stores it: the reason is a field of the audit details only.
const tokenRevokeAdmin = "admin"

// AdminRevokeToken revokes one unrevoked token by its ID, whoever owns it, a person's or a service account's
// (D-09, AM-02). The caller has checked that the actor is an instance admin. An unknown or already revoked
// token is ErrTokenNotFound and writes nothing. It needs neither a live owner nor the API-token switch, so it
// works for a disabled account and while tokens are off.
func (s *Service) AdminRevokeToken(ctx context.Context, actor audit.Actor, tokenID string, opts ...Option) error {
	o := optionsOf(opts)
	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	row, err := q.GetAPITokenForAdminRevoke(ctx, tokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTokenNotFound
	}
	if err != nil {
		return fmt.Errorf("access: read token: %w", err)
	}
	if row.OwnerKind == KindService {
		// The audit entry keeps owner_kind service for a service account's token.
		ForServiceAccount()(&o)
	}
	if err := s.revokeTokenTx(ctx, tx, q, actor, row.OwnerID, row.ID, row.Name, tokenRevokeAdmin, o); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("access: commit: %w", err)
	}
	return nil
}
