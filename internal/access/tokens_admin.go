// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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

// Statuses of a token in the admin list (D-08). As a filter, an unset status means active and expired
// together and "all" means every token.
const (
	AdminTokenActive  = "active"
	AdminTokenExpired = "expired"
	AdminTokenRevoked = "revoked"
)

// ErrTokenCursor is a cursor of the admin token list that the server did not write: not base64url, or not a
// created time and an ID.
var ErrTokenCursor = errors.New("access: not a token list cursor")

// maxTokenCursorID is the longest token ID a cursor can carry; a token ID is a UUID.
const maxTokenCursorID = 64

// AdminTokenFilter narrows and pages the admin token list. Every field is optional.
type AdminTokenFilter struct {
	// Status is active, expired, revoked or all; empty is every token not revoked. Anything else is the
	// empty filter, so a caller checks its input first.
	Status string
	// Kind is user or service; empty is both.
	Kind string
	// Query is found inside a token name or an owner name. Letters match without regard to case for ASCII
	// only. The service trims it; it is a plain substring, with no wildcard.
	Query string
	// Cursor is the next cursor of the previous page; empty starts at the top. One the service did not
	// write is ErrTokenCursor.
	Cursor string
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
	curCreated, curID, hasCursor, err := decodeTokenCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	// One more row than the page tells whether another page follows.
	rows, err := s.Store.RQ.ListAdminAPITokens(ctx, sqlc.ListAdminAPITokensParams{
		Status: f.Status, Now: sql.NullInt64{Int64: now.UnixNano(), Valid: true}, Kind: f.Kind, Q: asciiLower(strings.TrimSpace(f.Query)),
		HasCursor: boolInt(hasCursor), CurCreated: curCreated, CurID: curID, Lim: int64(limit) + 1,
	})
	if err != nil {
		return nil, "", fmt.Errorf("access: list admin tokens: %w", err)
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = encodeTokenCursor(last.CreatedAt, last.ID)
	}
	envs, err := s.adminTokenEnvs(ctx, rows)
	if err != nil {
		return nil, "", err
	}
	out := make([]AdminToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, adminTokenOfRow(r, envs, now))
	}
	return out, next, nil
}

// encodeTokenCursor is the position of a row: its created time in nanoseconds, a colon and its ID, as
// base64url without padding. It carries no right and no filter.
func encodeTokenCursor(createdAt int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(createdAt, 10) + ":" + id))
}

// decodeTokenCursor reads a cursor of encodeTokenCursor. The empty string is no cursor. Anything else that
// is not one is ErrTokenCursor.
func decodeTokenCursor(c string) (createdAt int64, id string, ok bool, err error) {
	if c == "" {
		return 0, "", false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, "", false, ErrTokenCursor
	}
	ts, id, found := strings.Cut(string(raw), ":")
	if !found || id == "" || len(id) > maxTokenCursorID {
		return 0, "", false, ErrTokenCursor
	}
	createdAt, err = strconv.ParseInt(ts, 10, 64)
	if err != nil || createdAt < 0 {
		return 0, "", false, ErrTokenCursor
	}
	return createdAt, id, true, nil
}

// asciiLower lower-cases the ASCII letters only, the way SQLite's lower() does, so a search compares like
// with like.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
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
