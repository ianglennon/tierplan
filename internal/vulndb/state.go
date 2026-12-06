// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/dbwire"
)

// ErrNoState is returned by a write that names a schema with no vuln_db_state row: call Ensure first.
var ErrNoState = errors.New("vulndb: no state row for this schema")

// ErrBadCode is returned when a failure or refusal code is not one the typed API names (D-15).
var ErrBadCode = errors.New("vulndb: unknown error code")

// State is one schema's mirror state (D-17). Instants are the zero time.Time when unset.
type State struct {
	Schema int
	// UpstreamRef is where the last check or promotion read from.
	UpstreamRef string
	// ManifestDigest is the manifest digest last read from UpstreamRef; a HEAD answering it skips the GET (D-13).
	ManifestDigest string
	// Digest is the promoted blob's layer digest; "" means the schema has never been filled.
	Digest string
	// Size is the promoted blob's compressed size in bytes.
	Size int64
	// SHA256 is the hex part of Digest.
	SHA256 string
	// UnpackedSize is what promotion check 3 compares the next build against (D-15).
	UnpackedSize int64
	// BuiltAt is metadata.json UpdatedAt of the promoted blob.
	BuiltAt   time.Time
	FetchedAt time.Time
	// LastCheckAt is when upstream was last asked, whether or not that changed anything.
	LastCheckAt time.Time
	// LastErrorCode is "" or one of dbwire.MirrorCodes; LastErrorDetail is its human line.
	LastErrorCode       string
	LastErrorDetail     string
	ConsecutiveFailures int
	// PrevDigest is the blob promoted before Digest, kept for rollback.
	PrevDigest string
	// LastReportedAt is when a scanner pin or an agent hello last named this schema (D-16).
	LastReportedAt time.Time
	// RefusalCode and RefusalCount are the agent refusals recorded against Digest (D-15).
	RefusalCode  string
	RefusalCount int
	UpdatedAt    time.Time
}

// Promotion is what a blob that passed every D-15 check writes into the row.
type Promotion struct {
	Digest         string
	Size           int64
	SHA256         string
	UnpackedSize   int64
	BuiltAt        time.Time
	FetchedAt      time.Time
	CheckedAt      time.Time
	UpstreamRef    string
	ManifestDigest string
}

// StateStore reads and writes vuln_db_state.
type StateStore struct {
	st  *store.Store
	now func() time.Time
}

// NewStateStore returns a store over st. now stamps updated_at where the caller gives no instant; nil means
// time.Now.
func NewStateStore(st *store.Store, now func() time.Time) *StateStore {
	if now == nil {
		now = time.Now
	}
	return &StateStore{st: st, now: now}
}

func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func instant(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func fromRow(r sqlc.VulnDbState) State {
	return State{
		Schema: int(r.Schema), UpstreamRef: r.UpstreamRef, ManifestDigest: r.ManifestDigest,
		Digest: r.Digest, Size: r.Size, SHA256: r.Sha256, UnpackedSize: r.UnpackedSize,
		BuiltAt: instant(r.BuiltAt), FetchedAt: instant(r.FetchedAt), LastCheckAt: instant(r.LastCheckAt),
		LastErrorCode: r.LastErrorCode, LastErrorDetail: r.LastErrorDetail,
		ConsecutiveFailures: int(r.ConsecutiveFailures), PrevDigest: r.PrevDigest,
		LastReportedAt: instant(r.LastReportedAt), RefusalCode: r.RefusalCode, RefusalCount: int(r.RefusalCount),
		UpdatedAt: instant(r.UpdatedAt),
	}
}

// Get returns the row for schema; the bool is false when there is none.
func (s *StateStore) Get(ctx context.Context, schema int) (State, bool, error) {
	r, err := s.st.RQ.GetVulnDBState(ctx, int64(schema))
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("vulndb: read state: %w", err)
	}
	return fromRow(r), true, nil
}

// List returns every row ordered by schema.
func (s *StateStore) List(ctx context.Context) ([]State, error) {
	rows, err := s.st.RQ.ListVulnDBStates(ctx)
	if err != nil {
		return nil, fmt.Errorf("vulndb: list state: %w", err)
	}
	out := make([]State, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	return out, nil
}

// Ensure creates an unfilled row for a schema in use and leaves an existing row alone.
func (s *StateStore) Ensure(ctx context.Context, schema int) error {
	err := s.st.Q.EnsureVulnDBState(ctx, sqlc.EnsureVulnDBStateParams{Schema: int64(schema), UpdatedAt: nanos(s.now())})
	if err != nil {
		return fmt.Errorf("vulndb: ensure state: %w", err)
	}
	return nil
}

func (s *StateStore) wrote(n int64, err error, what string) error {
	if err != nil {
		return fmt.Errorf("vulndb: %s: %w", what, err)
	}
	if n == 0 {
		return fmt.Errorf("vulndb: %s: %w", what, ErrNoState)
	}
	return nil
}

// RecordCheck notes an upstream check that found nothing new. It is a good check, so it clears the last error
// and the failure count, as a promotion does; it never touches the promoted columns.
func (s *StateStore) RecordCheck(ctx context.Context, schema int, ref, manifestDigest string, at time.Time) error {
	n, err := s.st.Q.RecordVulnDBCheck(ctx, sqlc.RecordVulnDBCheckParams{
		LastCheckAt: nanos(at), UpstreamRef: ref, ManifestDigest: manifestDigest, UpdatedAt: nanos(at), Schema: int64(schema),
	})
	return s.wrote(n, err, "record check")
}

// RecordFailure notes a failed check or promotion. code must be one of dbwire.MirrorCodes. It never touches
// the promoted digest, size or build time, so the DB in use stays what it was.
func (s *StateStore) RecordFailure(ctx context.Context, schema int, ref, code, detail string, at time.Time) error {
	if !slices.Contains(dbwire.MirrorCodes(), code) {
		return fmt.Errorf("vulndb: record failure %q: %w", code, ErrBadCode)
	}
	n, err := s.st.Q.RecordVulnDBFailure(ctx, sqlc.RecordVulnDBFailureParams{
		LastCheckAt: nanos(at), LastErrorCode: code, LastErrorDetail: detail, UpstreamRef: ref,
		UpdatedAt: nanos(at), Schema: int64(schema),
	})
	return s.wrote(n, err, "record failure")
}

// RecordPromotion makes p the blob in use: the digest it replaces becomes prev_digest, the error, the failure
// count and the refusals are cleared.
func (s *StateStore) RecordPromotion(ctx context.Context, schema int, p Promotion) error {
	if p.Digest == "" {
		return errors.New("vulndb: record promotion: empty digest")
	}
	n, err := s.st.Q.RecordVulnDBPromotion(ctx, sqlc.RecordVulnDBPromotionParams{
		Digest: p.Digest, Size: p.Size, Sha256: p.SHA256, UnpackedSize: p.UnpackedSize,
		BuiltAt: nanos(p.BuiltAt), FetchedAt: nanos(p.FetchedAt), LastCheckAt: nanos(p.CheckedAt),
		UpstreamRef: p.UpstreamRef, ManifestDigest: p.ManifestDigest, UpdatedAt: nanos(s.now()), Schema: int64(schema),
	})
	return s.wrote(n, err, "record promotion")
}

// RecordRefusal records that an agent refused the blob with this digest, under one of the codes the DB wire
// names. A refusal of a digest that is no longer the promoted one changes nothing.
func (s *StateStore) RecordRefusal(ctx context.Context, schema int, digest, code string) error {
	if !dbwire.ValidCode(code) {
		return fmt.Errorf("vulndb: record refusal %q: %w", code, ErrBadCode)
	}
	err := s.st.Q.RecordVulnDBRefusal(ctx, sqlc.RecordVulnDBRefusalParams{
		RefusalCode: code, UpdatedAt: nanos(s.now()), Schema: int64(schema), Digest: digest,
	})
	if err != nil {
		return fmt.Errorf("vulndb: record refusal: %w", err)
	}
	return nil
}

// NoteReported records that a scanner pin or an agent hello named this schema at at, creating the row when
// there is none.
func (s *StateStore) NoteReported(ctx context.Context, schema int, at time.Time) error {
	err := s.st.Q.NoteVulnDBSchemaReported(ctx, sqlc.NoteVulnDBSchemaReportedParams{
		Schema: int64(schema), LastReportedAt: nanos(at), UpdatedAt: nanos(at),
	})
	if err != nil {
		return fmt.Errorf("vulndb: note reported: %w", err)
	}
	return nil
}

// Delete removes the row of a schema that is no longer in use (D-16).
func (s *StateStore) Delete(ctx context.Context, schema int) error {
	if err := s.st.Q.DeleteVulnDBState(ctx, int64(schema)); err != nil {
		return fmt.Errorf("vulndb: delete state: %w", err)
	}
	return nil
}
