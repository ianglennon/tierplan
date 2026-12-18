// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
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

// Statuses of a token in the admin list (D-08). An unset filter means active and expired together.
const (
	AdminTokenActive  = "active"
	AdminTokenExpired = "expired"
	AdminTokenRevoked = "revoked"
)

// AdminTokenFilter narrows and pages the admin token list. Every field is optional.
type AdminTokenFilter struct {
	// Limit is the page size; below 1 it is 1.
	Limit int
}

// AdminTokenOwner is the owner of a token as an instance admin sees it.
type AdminTokenOwner struct {
	ID, Name, Kind string
	// Disabled and Deleted describe the account now. A deleted owner keeps its name here.
	Disabled, Deleted bool
}

// AdminToken is one token of the server as an instance admin sees it. The secret, its hash and the
// previous secret's hash and hint are not part of it (D-07).
type AdminToken struct {
	ID, Name, Hint, Mode, EnvScope string
	CreatedAt                      time.Time
	ExpiresAt, LastUsedAt          *time.Time
	LastUsedIP                     string
	// Status is active, expired or revoked, worked out from one reading of the clock: revoked wins over
	// expired.
	Status string
	// RevokedAt and RevokedByName are set on a revoked token, whoever revoked it. RevokedByName is empty
	// when no user matches the stored revoker.
	RevokedAt     *time.Time
	RevokedByName string
	// Envs are the environments of a listed token, ordered by name: nil for an all-environments token and
	// non-nil, possibly empty, for a listed one.
	Envs  []TokenEnv
	Owner AdminTokenOwner
}

// ListAdminTokens lists the tokens of every owner, a person's or a service account's, newest first and by ID
// descending among tokens made at the same instant (D-06, D-08). It returns the page and the cursor of the
// next one, empty on the last page. It needs neither a live owner nor the API-token switch.
func (s *Service) ListAdminTokens(ctx context.Context, f AdminTokenFilter) ([]AdminToken, string, error) {
	limit := max(f.Limit, 1)
	rows, err := s.Store.RQ.ListAdminAPITokens(ctx, int64(limit))
	if err != nil {
		return nil, "", fmt.Errorf("access: list admin tokens: %w", err)
	}
	envs, err := s.adminTokenEnvs(ctx, rows)
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	out := make([]AdminToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, adminTokenOfRow(r, envs, now))
	}
	return out, "", nil
}

// adminTokenEnvs reads the environments of the listed tokens among rows in one query, grouped by token.
func (s *Service) adminTokenEnvs(ctx context.Context, rows []sqlc.ListAdminAPITokensRow) (map[string][]TokenEnv, error) {
	var ids []string
	for _, r := range rows {
		if r.EnvScope == tokenEnvScopeListed {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	arg, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("access: token ids: %w", err)
	}
	envRows, err := s.Store.RQ.ListAPITokenEnvsOf(ctx, string(arg))
	if err != nil {
		return nil, fmt.Errorf("access: list token environments: %w", err)
	}
	out := make(map[string][]TokenEnv, len(ids))
	for _, e := range envRows {
		// The admin list does not say whether the owner reaches the environment: Reachable stays false.
		out[e.TokenID] = append(out[e.TokenID], TokenEnv{ID: e.EnvID, Name: e.Name})
	}
	for _, list := range out {
		sortTokenEnvs(list)
	}
	return out, nil
}

// adminTokenOfRow describes one row of the admin list. Status comes from the one reading of the clock
// the page shares: revoked when revoked_at is set, else expired when the expiry is at or before now.
func adminTokenOfRow(r sqlc.ListAdminAPITokensRow, envs map[string][]TokenEnv, now time.Time) AdminToken {
	t := AdminToken{
		ID: r.ID, Name: r.Name, Hint: r.Hint, Mode: r.Mode, EnvScope: r.EnvScope,
		CreatedAt: time.Unix(0, r.CreatedAt).UTC(), LastUsedIP: r.LastUsedIp, Status: AdminTokenActive,
		Owner: AdminTokenOwner{
			ID: r.OwnerID, Name: r.OwnerName, Kind: r.OwnerKind,
			Disabled: r.OwnerDisabled != 0, Deleted: r.OwnerDeleted != 0,
		},
	}
	if r.EnvScope == tokenEnvScopeListed {
		t.Envs = envs[r.ID]
		if t.Envs == nil {
			t.Envs = []TokenEnv{}
		}
	}
	if r.ExpiresAt.Valid {
		e := time.Unix(0, r.ExpiresAt.Int64).UTC()
		t.ExpiresAt = &e
		if !e.After(now) {
			t.Status = AdminTokenExpired
		}
	}
	if r.LastUsedAt.Valid {
		u := time.Unix(0, r.LastUsedAt.Int64).UTC()
		t.LastUsedAt = &u
	}
	if r.RevokedAt.Valid {
		at := time.Unix(0, r.RevokedAt.Int64).UTC()
		t.RevokedAt, t.RevokedByName, t.Status = &at, r.RevokedByName, AdminTokenRevoked
	}
	return t
}
