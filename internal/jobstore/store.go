// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package jobstore keeps the jobs of the shared job hub in TierPlan's database, so that how a job went can still be read
// after a restart (JOB-01).
//
// There is one row for a job, written when it starts and updated once, when it ends (D-01). The row holds what
// GET /api/jobs/{jobId} may show, plus the owner of the job and the token that started it, which decide who may read it.
// A job's Meta, its output lines and the sub-parts of its items hold request data and are never written (D-02).
package jobstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// MaxItemsBytes is the size of a job's items, as the JSON a row holds, above which their texts are left out of the record:
// every detail first and then, if that is not enough, every result. It is not a maximum: no item, state, code or message is
// ever left out, so a job of very many items stays above it (D-37). docs/api.md quotes it.
const MaxItemsBytes = 256 << 10

// Store is the record of jobs. It is the hub's jobs.Persister.
type Store struct {
	st  *store.Store
	now func() time.Time
	log *slog.Logger
	// ticks replaces the hourly ticker of RunPurge in a test; nil is the ticker.
	ticks <-chan time.Time
}

var _ jobs.Persister = (*Store)(nil)

// New is the record of jobs kept in st. A nil now is time.Now and a nil log is slog.Default().
func New(st *store.Store, now func() time.Time, log *slog.Logger) *Store {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Store{st: st, now: now, log: log}
}

// item is one item as a row holds it. It lists what is stored field by field, the fields the unified route shows, so a
// field added to jobs.Item is not written to disk until somebody adds it here (D-02).
type item struct {
	ID      string            `json:"id"`
	Label   string            `json:"label"`
	Parent  string            `json:"parent"`
	Kind    string            `json:"kind"`
	State   string            `json:"state"`
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Detail  string            `json:"detail"`
	Current int64             `json:"current"`
	Total   int64             `json:"total"`
	Unit    string            `json:"unit"`
	Done    int               `json:"done"`
	Count   int               `json:"count"`
	Result  map[string]string `json:"result"`
}

// encodeItems is the items column of a job: a JSON list, empty and never null for a job without items. Above MaxItemsBytes
// the details are left out, and then the results; shortened says that something was. An item's StoredResult, when it has one,
// is kept in place of its Result. The items given are not changed.
func encodeItems(items []jobs.Item) (column string, shortened bool, err error) {
	out := make([]item, 0, len(items))
	for _, it := range items {
		if it.StoredResult != nil {
			it.Result = it.StoredResult
		}
		out = append(out, item{
			ID: it.ID, Label: it.Label, Parent: it.Parent, Kind: it.Kind, State: it.State, Code: it.Code, Message: it.Message,
			Detail: it.Detail, Current: it.Current, Total: it.Total, Unit: it.Unit, Done: it.Done, Count: it.Count, Result: it.Result,
		})
	}
	column, err = marshalItems(out)
	if err != nil || len(column) <= MaxItemsBytes {
		return column, false, err
	}
	for i := range out {
		shortened = shortened || out[i].Detail != ""
		out[i].Detail = ""
	}
	column, err = marshalItems(out)
	if err != nil || len(column) <= MaxItemsBytes {
		return column, shortened, err
	}
	for i := range out {
		shortened = shortened || len(out[i].Result) > 0
		out[i].Result = map[string]string{}
	}
	column, err = marshalItems(out)
	return column, shortened, err
}

func marshalItems(items []item) (string, error) {
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("encode the items of a job: %w", err)
	}
	return string(b), nil
}

func decodeItems(column string) ([]item, error) {
	items := []item{}
	if err := json.Unmarshal([]byte(column), &items); err != nil {
		return nil, fmt.Errorf("decode the items of a job: %w", err)
	}
	return items, nil
}

// Started implements jobs.Persister. A start whose jobs.Request has a Key writes the key with the job, both or neither.
// Every start is written in a transaction, so an error means that no row was written.
func (s *Store) Started(ctx context.Context, job jobs.Job) error {
	items, shortened, err := encodeItems(job.Items)
	if err != nil {
		return err
	}
	row := sqlc.InsertJobParams{
		ID: job.ID, Kind: job.Kind, EnvID: sql.NullString{String: job.EnvID, Valid: job.EnvID != ""}, Owner: job.Owner,
		TokenID: job.TokenID, State: job.State, CreatedAt: job.CreatedAt.UnixNano(), FinishedAt: nullTime(job.FinishedAt), Items: items,
		Shortened: flag(shortened),
	}
	if q := jobs.RequestFrom(ctx); q != nil && q.Key != nil {
		return s.startedWithKey(ctx, *q.Key, job.CreatedAt, row)
	}
	// Not an autocommit insert: the driver answers with the context's error when ctx ended during the statement, one that
	// had already committed included. A transaction that is not committed leaves nothing.
	tx, err := s.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	if err := s.st.Q.WithTx(tx).InsertJob(ctx, row); err != nil {
		return fmt.Errorf("insert the job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// Ended implements jobs.Persister. A job without a row, because its start was not recorded or its environment has been
// removed since, has nothing to write and is no error.
func (s *Store) Ended(ctx context.Context, job jobs.Job) error {
	items, shortened, err := encodeItems(job.Items)
	if err != nil {
		return err
	}
	n, err := s.st.Q.FinishJob(ctx, sqlc.FinishJobParams{
		State: job.State, FinishedAt: nullTime(job.FinishedAt), Items: items, Shortened: flag(shortened), ID: job.ID,
	})
	if err != nil {
		return fmt.Errorf("update the job: %w", err)
	}
	if n == 0 {
		s.log.Debug("a job ended with no row to write its end to", "job", job.ID, "kind", job.Kind)
	}
	return nil
}

// Get is the stored job of that ID, and false when there is none. Its Meta is nil: none is stored. Shortened says that
// texts were left out of the record.
func (s *Store) Get(ctx context.Context, id string) (jobs.Job, bool, error) {
	row, err := s.st.RQ.GetJob(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.Job{}, false, nil
	}
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("read the job: %w", err)
	}
	job, err := jobFromRow(row)
	if err != nil {
		return jobs.Job{}, false, err
	}
	return job, true, nil
}

// Latest is the stored job of that kind that started last, and false when there is none. Its Meta is nil, as Get's is.
func (s *Store) Latest(ctx context.Context, kind string) (jobs.Job, bool, error) {
	row, err := s.st.RQ.LatestJobOfKind(ctx, kind)
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.Job{}, false, nil
	}
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("read the last job of a kind: %w", err)
	}
	job, err := jobFromRow(sqlc.GetJobRow(row))
	if err != nil {
		return jobs.Job{}, false, err
	}
	return job, true, nil
}

// jobFromRow is a row as the job it records.
func jobFromRow(row sqlc.GetJobRow) (jobs.Job, error) {
	items, err := decodeItems(row.Items)
	if err != nil {
		return jobs.Job{}, err
	}
	job := jobs.Job{
		ID: row.ID, Kind: row.Kind, EnvID: row.EnvID.String, Owner: row.Owner, TokenID: row.TokenID, State: row.State,
		CreatedAt: time.Unix(0, row.CreatedAt).UTC(), Items: make([]jobs.Item, 0, len(items)), Shortened: row.Shortened != 0,
	}
	if row.FinishedAt.Valid {
		job.FinishedAt = time.Unix(0, row.FinishedAt.Int64).UTC()
	}
	for _, it := range items {
		if it.Result == nil {
			it.Result = map[string]string{}
		}
		job.Items = append(job.Items, jobs.Item{
			ID: it.ID, Label: it.Label, Parent: it.Parent, Kind: it.Kind, State: it.State, Code: it.Code, Message: it.Message,
			Detail: it.Detail, Current: it.Current, Total: it.Total, Unit: it.Unit, Done: it.Done, Count: it.Count, Result: it.Result,
			Subs: []jobs.Sub{},
		})
	}
	return job, nil
}

// flag is a truth as a column holds it.
func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// nullTime is a time as the column holds it: UTC unix nanoseconds, null for the zero time.
func nullTime(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixNano(), Valid: true}
}
