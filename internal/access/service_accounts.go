// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// The two kinds of account a users row can be (Phase 42, D-01). A service account is a users row of kind
// 'service': it has a name and tokens, never a password, and it cannot sign in.
const (
	KindUser    = "user"
	KindService = "service"
)

// Errors of the service accounts. Like the others they are stable so the API can map each to a status and a
// problem type.
var (
	// ErrServiceAccount is a user operation aimed at a service account that does not apply to one, such as a
	// reset link or a password (D-01; 409 service_account).
	ErrServiceAccount = errors.New("access: that is a service account")
	// ErrServiceAccountNotAdmin is an attempt to make a service account an instance admin (D-08; 409
	// service_account_not_admin).
	ErrServiceAccountNotAdmin = errors.New("access: a service account cannot be an instance admin")
	// ErrServiceAccountDisabled is a token change on a disabled service account (D-12; 409
	// service_account_disabled).
	ErrServiceAccountDisabled = errors.New("access: that service account is disabled")
	// ErrDescriptionTooLong is a service account description over 200 characters (D-22; 422
	// description_too_long).
	ErrDescriptionTooLong = errors.New("access: the description is longer than 200 characters")
)

// maxDescriptionChars is the longest a service account description may be, in characters.
const maxDescriptionChars = 200

// ForServiceAccount says the call is about a service account: liveAccountTx then answers ErrNotFound for a
// human's ID, and a human's call for a service account's ID is refused the same way.
func ForServiceAccount() Option {
	return func(o *options) { o.kind = KindService }
}

// accountKind is the kind of account the call expects: a user unless ForServiceAccount said otherwise.
func (o options) accountKind() string {
	if o.kind == "" {
		return KindUser
	}
	return o.kind
}

// liveAccountTx reads a live account of the given kind inside the caller's transaction. An account that does
// not exist, is a tombstone or is of the other kind is ErrNotFound, so a route for people cannot reach a
// service account and the reverse.
func liveAccountTx(ctx context.Context, q *sqlc.Queries, id, kind string) (sqlc.User, error) {
	u, err := liveUserTx(ctx, q, id)
	if err != nil {
		return sqlc.User{}, err
	}
	if u.Kind != kind {
		return sqlc.User{}, ErrNotFound
	}
	return u, nil
}

// isUsernameConflict says whether err is the UNIQUE index on users.username refusing an insert.
func isUsernameConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: users.username")
}

// CreateServiceAccountInput is what an instance admin types to add a service account.
type CreateServiceAccountInput struct {
	Name, Description string
	// IP and UserAgent are the admin's, recorded in the audit entry.
	IP, UserAgent string
}

// CreateServiceAccount adds a service account in one transaction with its audit entry (D-01, D-10, AM-02).
// actor is the admin; the caller has already checked that they are an instance admin. The account has no
// password and, unlike a new user, no link: nothing can be set up on it but tokens. Its name shares the
// username namespace with people (D-03).
func (s *Service) CreateServiceAccount(ctx context.Context, actor audit.Actor, in CreateServiceAccountInput) (sqlc.User, error) {
	// Both fields are checked, and the errors joined, so a form can show every problem at once.
	var invalid []error
	// NormalizeUsername refuses padding, so surrounding space is trimmed first: " Deploy-Bot " is "deploy-bot".
	name, err := auth.NormalizeUsername(strings.TrimSpace(in.Name))
	if err != nil {
		invalid = append(invalid, ErrInvalidUsername)
	}
	description := strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(description) > maxDescriptionChars {
		invalid = append(invalid, ErrDescriptionTooLong)
	}
	if len(invalid) > 0 {
		return sqlc.User{}, errors.Join(invalid...)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return sqlc.User{}, fmt.Errorf("access: generate service account id: %w", err)
	}

	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return sqlc.User{}, fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	switch existing, err := q.GetUserByUsernameAny(ctx, name); {
	case err == nil && existing.DeletedAt.Valid:
		return sqlc.User{}, ErrUsernameReserved
	case err == nil:
		return sqlc.User{}, ErrUsernameTaken
	case !errors.Is(err, sql.ErrNoRows):
		return sqlc.User{}, fmt.Errorf("access: look up username: %w", err)
	}

	now := s.now().UnixNano()
	if err := q.InsertServiceAccount(ctx, sqlc.InsertServiceAccountParams{
		ID: id.String(), Username: name, Description: description, CreatedBy: actor.ID,
		CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		// The single writer makes the lookup above race-free in practice; the UNIQUE index is the backstop, and
		// a name taken between the two is the same answer as a name found taken.
		if isUsernameConflict(err) {
			return sqlc.User{}, ErrUsernameTaken
		}
		return sqlc.User{}, fmt.Errorf("access: insert service account: %w", err)
	}
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionServiceAccountCreated, TargetType: audit.TargetTypeServiceAccount, TargetID: id.String(),
		Result: audit.ResultSuccess, IP: in.IP, UserAgent: in.UserAgent,
		Details: map[string]string{"username": name},
	}); err != nil {
		return sqlc.User{}, fmt.Errorf("access: audit service account created: %w", err)
	}
	u, err := q.GetUserByID(ctx, id.String())
	if err != nil {
		return sqlc.User{}, fmt.Errorf("access: read service account: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return sqlc.User{}, fmt.Errorf("access: commit: %w", err)
	}
	return u, nil
}

// ServiceAccount is a service account as the admin's list shows it (D-21).
type ServiceAccount struct {
	ID          string
	Name        string
	Description string
	// Status is active or disabled; a deleted account is not listed.
	Status    string
	TeamCount int
	// LiveTokens counts tokens that are unrevoked and unexpired at the read.
	LiveTokens int
	// CreatedBy is the username of the admin who created the account, empty when that row cannot be found.
	CreatedBy string
	// CreatorDeleted is true when that admin has since been deleted.
	CreatorDeleted bool
	CreatedAt      time.Time
}

// ServiceAccountDetail is one service account for its page. UpdatedAt is the version a description edit is
// based on.
type ServiceAccountDetail struct {
	ServiceAccount
	UpdatedAt time.Time
	Teams     []TeamRef
}

// newServiceAccount builds the summary of one row of the list or detail query. Only live accounts are read, so the
// status is active or disabled, worked out by Status so the rule is written once.
func newServiceAccount(id, name, description string, disabled bool, createdAt int64, createdBy sql.NullString, creatorDeleted bool, teams, live int64) ServiceAccount {
	u := sqlc.User{Kind: KindService}
	if disabled {
		u.Disabled = 1
	}
	return ServiceAccount{
		ID: id, Name: name, Description: description, Status: Status(u, time.Time{}, false),
		TeamCount: int(teams), LiveTokens: int(live),
		CreatedBy: createdBy.String, CreatorDeleted: creatorDeleted,
		CreatedAt: time.Unix(0, createdAt).UTC(),
	}
}

// ListServiceAccounts returns every live service account sorted by name, with the live tokens counted at the
// service's clock (D-21). People never appear. The caller has checked that the user is an instance admin.
func (s *Service) ListServiceAccounts(ctx context.Context) ([]ServiceAccount, error) {
	rows, err := s.Store.RQ.ListServiceAccounts(ctx, sql.NullInt64{Int64: s.now().UnixNano(), Valid: true})
	if err != nil {
		return nil, fmt.Errorf("access: list service accounts: %w", err)
	}
	out := make([]ServiceAccount, 0, len(rows))
	for _, r := range rows {
		out = append(out, newServiceAccount(r.ID, r.Username, r.Description, r.Disabled != 0, r.CreatedAt,
			r.CreatorUsername, r.CreatorDeletedAt.Valid, r.TeamCount, r.LiveTokens))
	}
	return out, nil
}

// GetServiceAccount returns one service account with its version, teams and live tokens. A person's ID, an
// unknown ID and a deleted account are ErrNotFound.
func (s *Service) GetServiceAccount(ctx context.Context, id string) (ServiceAccountDetail, error) {
	r, err := s.Store.RQ.GetServiceAccountDetail(ctx, sqlc.GetServiceAccountDetailParams{
		Now: sql.NullInt64{Int64: s.now().UnixNano(), Valid: true}, ID: id,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceAccountDetail{}, ErrNotFound
	}
	if err != nil {
		return ServiceAccountDetail{}, fmt.Errorf("access: read service account: %w", err)
	}
	if r.DeletedAt.Valid {
		return ServiceAccountDetail{}, ErrNotFound
	}
	teams, err := s.Store.RQ.ListUserTeams(ctx, id)
	if err != nil {
		return ServiceAccountDetail{}, fmt.Errorf("access: list service account teams: %w", err)
	}
	d := ServiceAccountDetail{
		ServiceAccount: newServiceAccount(r.ID, r.Username, r.Description, r.Disabled != 0, r.CreatedAt,
			r.CreatorUsername, r.CreatorDeletedAt.Valid, r.TeamCount, r.LiveTokens),
		UpdatedAt: time.Unix(0, r.UpdatedAt).UTC(),
		Teams:     make([]TeamRef, 0, len(teams)),
	}
	for _, t := range teams {
		d.Teams = append(d.Teams, TeamRef{ID: t.ID, Name: t.Name})
	}
	return d, nil
}

// UpdateServiceAccountDescription saves a new description if the account is still at the version the caller
// read (updatedAt), in one transaction with its audit entry (D-22). A stale version is ErrStaleChange and
// changes nothing; a person's ID, an unknown ID and a deleted account are ErrNotFound. Saving the description
// as it already is writes nothing. The caller has checked that the user is an instance admin.
func (s *Service) UpdateServiceAccountDescription(ctx context.Context, actor audit.Actor, id, description string, updatedAt time.Time, opts ...Option) error {
	o := optionsOf(opts)
	description = strings.TrimSpace(description)
	if utf8.RuneCountInString(description) > maxDescriptionChars {
		return ErrDescriptionTooLong
	}

	tx, err := s.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("access: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.Store.Q.WithTx(tx)

	u, err := liveAccountTx(ctx, q, id, KindService)
	if err != nil {
		return err
	}
	if !time.Unix(0, u.UpdatedAt).UTC().Equal(updatedAt) {
		return ErrStaleChange
	}
	if description == u.Description {
		return nil
	}
	n, err := q.UpdateServiceAccountDescription(ctx, sqlc.UpdateServiceAccountDescriptionParams{
		Description: description, UpdatedAt: nextVersion(u.UpdatedAt, s.now()), ID: id, UpdatedAt_2: u.UpdatedAt,
	})
	if err != nil {
		return fmt.Errorf("access: update service account: %w", err)
	}
	if n == 0 {
		// The row was read a moment ago in this same transaction, so only a concurrent writer can explain this.
		if _, err := liveAccountTx(ctx, q, id, KindService); err != nil {
			return err
		}
		return ErrStaleChange
	}
	if err := s.Audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: audit.ActionServiceAccountUpdated, TargetType: audit.TargetTypeServiceAccount, TargetID: id,
		Result: audit.ResultSuccess, IP: o.ip, UserAgent: o.userAgent,
		Details: map[string]string{"username": u.Username, "fields": "description"},
	}); err != nil {
		return fmt.Errorf("access: audit service account updated: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("access: commit: %w", err)
	}
	return nil
}
