// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Run is one rollout. A zero time means never.
type Run struct {
	ID, UpdateID, JobID    string
	ActorID, ActorName     string
	FromVersion, ToVersion string
	State                  RunState
	// SupersededBy is the run whose start closed this one, or empty.
	SupersededBy                              string
	CreatedAt, StartedAt, HaltedAt, UpdatedAt time.Time
	EndedAt                                   time.Time
	EndedBy                                   string
	DismissedAt                               time.Time
}

// Row is one node of one kind in one environment. It holds codes, names, versions, image references and times, and never a
// spec, a value of the environment, a secret or a text of a log or an engine (D-33).
type Row struct {
	ID, RunID string
	// Ordinal is the place of the row in the run, unique in it.
	Ordinal        int64
	EnvID, EnvName string
	Kind           Kind
	// NodeID is the swarm's node ID for a proxy or keepalived, and the agent's ID for an agent and for the proxy of a
	// standalone host.
	NodeID, NodeName string
	State            RowState
	Reason           Reason
	Note             Note
	Rollback         Rollback
	// Attempt is how often the row was tried again, 0 for the first.
	Attempt int64
	// SentAt is when the write of this attempt was claimed, and RollbackSentAt when its way back was.
	SentAt, RollbackSentAt time.Time
	ServiceName            string
	// ServiceVersion is the swarm's version index the write was made at.
	ServiceVersion                     uint64
	ConnectedBefore, ServesTierPlan    bool
	FromVersion, FromImage, FromDigest string
	ToVersion, ToImage, ToDigest       string
	Scanner                            string
	StartedAt, EndedAt                 time.Time
}

// RunMove is what a change of a run's state writes.
type RunMove struct {
	To RunState
	At time.Time
	// EndedBy is the name of the person who ended the run, and SupersededBy the run that closed it. Both are empty else.
	EndedBy, SupersededBy string
}

// RowMove is what a change of a row writes. An empty Rollback keeps what the row has, and so does an Attempt that is not
// higher.
type RowMove struct {
	To       RowState
	Reason   Reason
	Note     Note
	Rollback Rollback
	Attempt  int64
	At       time.Time
	// ClaimedAt is the row's SentAt as it was read. A row that a writer has claimed since is not moved.
	ClaimedAt time.Time
}

// PartKey names one part of a run. NodeID is only for the agent of a standalone host, and empty else.
type PartKey struct {
	RunID, EnvID string
	Kind         Kind
	NodeID       string
}

// Store reads and writes the two tables of a rollout. A transition is a conditional write in the transaction of its
// caller, and says whether it changed anything. A read takes the caller's transaction, or none.
type Store struct {
	db *store.Store
	// What the changes of a whole run are made with, beside the database: the audit log that each is recorded in, the
	// clock that dates it and whom to wake after an action of an admin. A store that only reads needs none of them.
	audit *audit.Writer
	clock Clock
	wake  func()
	// committed is called after each commit of InTx. Only a test of this package sets it, to stop the process there.
	committed func()
	// jobs is the record that the job of a rollout is written into.
	jobs *jobstore.Store
}

// NewStore returns the store of the rollouts in db.
func NewStore(db *store.Store) *Store {
	return &Store{db: db, clock: wallClock{}, jobs: jobstore.New(db, nil, nil)}
}

// WithAudit sets the audit log that the changes of a run are recorded in, and returns the store. Without one no run
// begins, moves or is acted on.
func (s *Store) WithAudit(w *audit.Writer) *Store {
	s.audit = w
	return s
}

// WithClock sets the clock that dates an action, and returns the store.
func (s *Store) WithClock(c Clock) *Store {
	s.clock = c
	return s
}

// WithWake sets the function that an action of an admin calls after it is written, and returns the store.
func (s *Store) WithWake(wake func()) *Store {
	s.wake = wake
	return s
}

// InTx runs f in a transaction of the write pool, and commits it when f returns no error.
func (s *Store) InTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("rollout: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("rollout: commit: %w", err)
	}
	if s.committed != nil {
		s.committed()
	}
	return nil
}

func (s *Store) queries(tx *sql.Tx) *sqlc.Queries {
	if tx == nil {
		return s.db.RQ
	}
	return s.db.Q.WithTx(tx)
}

// releaseWrite gives back the claim of one attempt's write of a part, within tx.
func (s *Store) releaseWrite(ctx context.Context, tx *sql.Tx, key PartKey, attempt int64) error {
	if _, err := s.queries(tx).ReleaseRolloutWrite(ctx, sqlc.ReleaseRolloutWriteParams{
		RunID: key.RunID, EnvID: key.EnvID, Kind: string(key.Kind), NodeID: key.NodeID, Attempt: attempt,
	}); err != nil {
		return fmt.Errorf("rollout: give the claim back: %w", err)
	}
	return nil
}

// InsertRun writes a new run. A second open one is refused by the database (D-26).
func (s *Store) InsertRun(ctx context.Context, tx *sql.Tx, r Run) error {
	err := s.queries(tx).InsertRolloutRun(ctx, sqlc.InsertRolloutRunParams{
		ID: r.ID, UpdateID: r.UpdateID, JobID: r.JobID, ActorID: r.ActorID, ActorName: r.ActorName,
		FromVersion: r.FromVersion, ToVersion: r.ToVersion, State: string(r.State), Open: flag(r.State.Open()),
		SupersededBy: r.SupersededBy, CreatedAt: nanos(r.CreatedAt), StartedAt: nanos(r.StartedAt),
		HaltedAt: nanos(r.HaltedAt), UpdatedAt: nanos(r.UpdatedAt), EndedAt: nanos(r.EndedAt), EndedBy: r.EndedBy,
		DismissedAt: nanos(r.DismissedAt),
	})
	if err != nil {
		return fmt.Errorf("rollout: write the run: %w", err)
	}
	return nil
}

// InsertRow writes a row of a run.
func (s *Store) InsertRow(ctx context.Context, tx *sql.Tx, r Row) error {
	err := s.queries(tx).InsertRolloutComponent(ctx, sqlc.InsertRolloutComponentParams{
		ID: r.ID, RunID: r.RunID, Ordinal: r.Ordinal, EnvID: r.EnvID, EnvName: r.EnvName, Kind: string(r.Kind),
		NodeID: r.NodeID, NodeName: r.NodeName, State: string(r.State), Reason: string(r.Reason), Note: string(r.Note),
		Rollback: string(r.Rollback), Attempt: r.Attempt, SentAt: nanos(r.SentAt), RollbackSentAt: nanos(r.RollbackSentAt),
		ServiceName: r.ServiceName, ServiceVersion: int64(r.ServiceVersion), //nolint:gosec // G115: swarm's version index
		ConnectedBefore: flag(r.ConnectedBefore), ServesTierplan: flag(r.ServesTierPlan),
		FromVersion: r.FromVersion, FromImage: r.FromImage, FromDigest: r.FromDigest,
		ToVersion: r.ToVersion, ToImage: r.ToImage, ToDigest: r.ToDigest, Scanner: r.Scanner,
		StartedAt: nanos(r.StartedAt), EndedAt: nanos(r.EndedAt),
	})
	if err != nil {
		return fmt.Errorf("rollout: write a row: %w", err)
	}
	return nil
}

// MoveRun moves a run from a state, and reports false when it is not in that state any more.
func (s *Store) MoveRun(ctx context.Context, tx *sql.Tx, id string, from RunState, m RunMove) (bool, error) {
	return changed("move the run")(s.queries(tx).MoveRolloutRun(ctx, sqlc.MoveRolloutRunParams{
		State: string(m.To), Open: flag(m.To.Open()), At: nanos(m.At), EndedBy: m.EndedBy,
		SupersededBy: m.SupersededBy, ID: id, FromState: string(from),
	}))
}

// MoveRow moves a row from a state, and reports false when it is not in that state any more or when its write was claimed
// or given back since it was read. It writes no claim.
func (s *Store) MoveRow(ctx context.Context, tx *sql.Tx, id string, from RowState, m RowMove) (bool, error) {
	var started, ended int64
	switch m.To {
	case StateUpdating:
		started = nanos(m.At)
	case StateDone, StateFailed, StateSkipped, StateManual:
		ended = nanos(m.At)
	}
	return changed("move a row")(s.queries(tx).MoveRolloutComponent(ctx, sqlc.MoveRolloutComponentParams{
		State: string(m.To), Reason: string(m.Reason), Note: string(m.Note), Rollback: string(m.Rollback), Attempt: m.Attempt,
		StartedAt: started, EndedAt: ended, ID: id, FromState: string(from), ClaimedAt: nanos(m.ClaimedAt),
	}))
}

// DismissRun records that a finished or ended run was dismissed, and reports false when it is neither or was already.
func (s *Store) DismissRun(ctx context.Context, tx *sql.Tx, id string, when time.Time) (bool, error) {
	return changed("dismiss the run")(s.queries(tx).DismissRolloutRun(ctx, sqlc.DismissRolloutRunParams{
		DismissedAt: nanos(when), ID: id,
	}))
}

// RecordRow writes what is known of the host of the row r.ID: its names, what it had, what it gets and what reported.
// The state, the claims and, once the write is claimed, the version index are left as they are.
func (s *Store) RecordRow(ctx context.Context, tx *sql.Tx, r Row) (bool, error) {
	return changed("record a row")(s.queries(tx).RecordRolloutComponent(ctx, sqlc.RecordRolloutComponentParams{
		ID: r.ID, NodeName: r.NodeName, ServiceName: r.ServiceName,
		ServiceVersion:  int64(r.ServiceVersion), //nolint:gosec // G115: swarm's version index
		ConnectedBefore: flag(r.ConnectedBefore), ServesTierplan: flag(r.ServesTierPlan),
		FromVersion: r.FromVersion, FromImage: r.FromImage, FromDigest: r.FromDigest,
		ToVersion: r.ToVersion, ToImage: r.ToImage, ToDigest: r.ToDigest, Scanner: r.Scanner,
	}))
}

// PlaceRow names the node of a row that stood for its environment as a whole, and reports false when it names one.
func (s *Store) PlaceRow(ctx context.Context, tx *sql.Tx, id, nodeID string) (bool, error) {
	return changed("name a row's node")(s.queries(tx).PlaceRolloutComponent(ctx, sqlc.PlaceRolloutComponentParams{
		NodeID: nodeID, ID: id,
	}))
}

// RequeuePart queues the failed rows of a part for a new attempt, without claim, reason, way back and end.
func (s *Store) RequeuePart(ctx context.Context, tx *sql.Tx, k PartKey) (bool, error) {
	return changed("try a part again")(s.queries(tx).RequeueRolloutPart(ctx, sqlc.RequeueRolloutPartParams{
		RunID: k.RunID, EnvID: k.EnvID, Kind: string(k.Kind), NodeID: k.NodeID,
	}))
}

// ClaimPutBack takes the one way back of a part's failure, and reports false when it was taken or answered before, when
// no row of the part has failed or when the run does not let a way back be made. It runs in a transaction of its own,
// after the one that records the failure (D-29).
func (s *Store) ClaimPutBack(ctx context.Context, tx *sql.Tx, k PartKey, when time.Time) (bool, error) {
	return changed("claim the way back")(s.queries(tx).ClaimRolloutPutBack(ctx, sqlc.ClaimRolloutPutBackParams{
		RollbackSentAt: nanos(when), RunID: k.RunID, EnvID: k.EnvID, Kind: string(k.Kind), NodeID: k.NodeID,
	}))
}

// ReleasePutBack gives the claim of a way back back. The caller does so only when nothing was sent (ErrNotSent).
func (s *Store) ReleasePutBack(ctx context.Context, tx *sql.Tx, k PartKey) (bool, error) {
	return changed("give the way back's claim back")(s.queries(tx).ReleaseRolloutPutBack(ctx, sqlc.ReleaseRolloutPutBackParams{
		RunID: k.RunID, EnvID: k.EnvID, Kind: string(k.Kind), NodeID: k.NodeID,
	}))
}

// AnswerPutBack records what came of the way back of a part's failed rows. The first answer stands.
func (s *Store) AnswerPutBack(ctx context.Context, tx *sql.Tx, k PartKey, answer Rollback) (bool, error) {
	return changed("record the way back")(s.queries(tx).AnswerRolloutPutBack(ctx, sqlc.AnswerRolloutPutBackParams{
		Rollback: string(answer), RunID: k.RunID, EnvID: k.EnvID, Kind: string(k.Kind), NodeID: k.NodeID,
	}))
}

// Latest is the run the gate answers by: the latest one that did not fail at the server stage (D-48). It reports false
// when there is none.
func (s *Store) Latest(ctx context.Context, tx *sql.Tx) (Run, bool, error) {
	return oneRun(s.queries(tx).RolloutLatest(ctx))
}

// Newest is the run a page shows: the open one, else the one of any state that was closed last.
func (s *Store) Newest(ctx context.Context, tx *sql.Tx) (Run, bool, error) {
	return oneRun(s.queries(tx).RolloutNewest(ctx))
}

// OpenRun is the rollout that is going on.
func (s *Store) OpenRun(ctx context.Context, tx *sql.Tx) (Run, bool, error) {
	return oneRun(s.queries(tx).RolloutOpen(ctx))
}

// RunByID is the run with this ID.
func (s *Store) RunByID(ctx context.Context, tx *sql.Tx, id string) (Run, bool, error) {
	return oneRun(s.queries(tx).RolloutRun(ctx, id))
}

// RunByUpdate is the run of the server's update with this ID.
func (s *Store) RunByUpdate(ctx context.Context, tx *sql.Tx, updateID string) (Run, bool, error) {
	return oneRun(s.queries(tx).RolloutByUpdate(ctx, updateID))
}

// Rows are the rows of a run in their order.
func (s *Store) Rows(ctx context.Context, tx *sql.Tx, runID string) ([]Row, error) {
	rows, err := s.queries(tx).RolloutComponents(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("rollout: read the rows: %w", err)
	}
	return toRows(rows), nil
}

// partRows are the rows of one part of a run. An empty nodeID takes every node.
func (s *Store) partRows(ctx context.Context, tx *sql.Tx, runID, envID string, kind Kind, nodeID string) ([]Row, error) {
	rows, err := s.queries(tx).RolloutPartComponents(ctx, sqlc.RolloutPartComponentsParams{
		RunID: runID, EnvID: envID, Kind: string(kind), NodeID: nodeID,
	})
	if err != nil {
		return nil, fmt.Errorf("rollout: read the rows of a part: %w", err)
	}
	return toRows(rows), nil
}

func oneRun(r sqlc.RolloutRun, err error) (Run, bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, fmt.Errorf("rollout: read the run: %w", err)
	}
	return Run{
		ID: r.ID, UpdateID: r.UpdateID, JobID: r.JobID, ActorID: r.ActorID, ActorName: r.ActorName,
		FromVersion: r.FromVersion, ToVersion: r.ToVersion, State: RunState(r.State), SupersededBy: r.SupersededBy,
		CreatedAt: at(r.CreatedAt), StartedAt: at(r.StartedAt), HaltedAt: at(r.HaltedAt), UpdatedAt: at(r.UpdatedAt),
		EndedAt: at(r.EndedAt), EndedBy: r.EndedBy, DismissedAt: at(r.DismissedAt),
	}, true, nil
}

func toRows(rows []sqlc.RolloutComponent) []Row {
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		out = append(out, Row{
			ID: r.ID, RunID: r.RunID, Ordinal: r.Ordinal, EnvID: r.EnvID, EnvName: r.EnvName, Kind: Kind(r.Kind),
			NodeID: r.NodeID, NodeName: r.NodeName, State: RowState(r.State), Reason: Reason(r.Reason),
			Note: Note(r.Note), Rollback: Rollback(r.Rollback), Attempt: r.Attempt,
			SentAt: at(r.SentAt), RollbackSentAt: at(r.RollbackSentAt), ServiceName: r.ServiceName,
			ServiceVersion:  uint64(r.ServiceVersion), //nolint:gosec // G115: written from a uint64 version index
			ConnectedBefore: r.ConnectedBefore != 0, ServesTierPlan: r.ServesTierplan != 0,
			FromVersion: r.FromVersion, FromImage: r.FromImage, FromDigest: r.FromDigest,
			ToVersion: r.ToVersion, ToImage: r.ToImage, ToDigest: r.ToDigest, Scanner: r.Scanner,
			StartedAt: at(r.StartedAt), EndedAt: at(r.EndedAt),
		})
	}
	return out
}

// changed turns what a conditional write answers into whether it changed anything.
func changed(what string) func(int64, error) (bool, error) {
	return func(n int64, err error) (bool, error) {
		if err != nil {
			return false, fmt.Errorf("rollout: %s: %w", what, err)
		}
		return n > 0, nil
	}
}

// nanos is a time as the tables hold it, 0 for never.
func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// at is the time of a column, zero for never.
func at(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
