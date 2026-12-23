// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file keeps the idempotency keys of starts beside the jobs they started (JOB-03). A key's row is written in the
// transaction that records the first job of its start, so a crash never leaves a started job without its key, nor a key
// without a job (D-19). Keys and requests are kept only as the hashes the caller made of them.

package jobstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// errKeyInUse refuses a start whose key another request has used. The API answers such a request before it starts
// anything; this is what holds should two ever get this far.
var errKeyInUse = errors.New("jobstore: the idempotency key belongs to another request")

// startedWithKey records the job and the key of its start in one transaction. created is the job's own time of creation:
// it dates a new key, and decides whether a key that is there is still alive.
func (s *Store) startedWithKey(ctx context.Context, key jobs.Key, created time.Time, row sqlc.InsertJobParams) error {
	tx, err := s.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.st.Q.WithTx(tx)

	scope, hash := nullText(key.Scope), nullText(key.Hash)
	if err := q.DeleteExpiredIdempotencyKey(ctx, sqlc.DeleteExpiredIdempotencyKeyParams{
		Scope: key.Scope, KeyHash: key.Hash, Cutoff: created.Add(-KeyLifetime).UnixNano(),
	}); err != nil {
		return fmt.Errorf("delete the expired idempotency key: %w", err)
	}
	first, err := q.InsertIdempotencyKey(ctx, sqlc.InsertIdempotencyKeyParams{
		Scope: key.Scope, KeyHash: key.Hash, Fingerprint: key.Fingerprint, CreatedAt: created.UnixNano(),
	})
	if err != nil {
		return fmt.Errorf("insert the idempotency key: %w", err)
	}
	if first == 1 {
		// A new use of the key: the jobs an earlier use left behind are not its jobs.
		if err := q.ForgetKeyOfOldJobs(ctx, sqlc.ForgetKeyOfOldJobsParams{IdemScope: scope, IdemKey: hash}); err != nil {
			return fmt.Errorf("forget the earlier use of the idempotency key: %w", err)
		}
	} else {
		there, err := q.GetIdempotencyKey(ctx, sqlc.GetIdempotencyKeyParams{Scope: key.Scope, KeyHash: key.Hash})
		if err != nil {
			return fmt.Errorf("read the idempotency key: %w", err)
		}
		if there.Fingerprint != key.Fingerprint {
			return errKeyInUse
		}
	}

	row.IdemScope, row.IdemKey = scope, hash
	if err := q.InsertJob(ctx, row); err != nil {
		return fmt.Errorf("insert the job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// FindKey is what was recorded of the key of that scope, with the jobs started for it, oldest first. It is false when
// there is none that is younger than KeyLifetime at now, whether or not the purge has removed an older one (D-45).
func (s *Store) FindKey(ctx context.Context, scope, hash string, now time.Time) (jobs.RecordedKey, bool, error) {
	row, err := s.st.RQ.GetIdempotencyKey(ctx, sqlc.GetIdempotencyKeyParams{Scope: scope, KeyHash: hash})
	if errors.Is(err, sql.ErrNoRows) {
		return jobs.RecordedKey{}, false, nil
	}
	if err != nil {
		return jobs.RecordedKey{}, false, fmt.Errorf("read the idempotency key: %w", err)
	}
	if now.Sub(time.Unix(0, row.CreatedAt)) >= KeyLifetime {
		return jobs.RecordedKey{}, false, nil
	}
	rows, err := s.st.RQ.ListJobsOfKey(ctx, sqlc.ListJobsOfKeyParams{IdemScope: nullText(scope), IdemKey: nullText(hash)})
	if err != nil {
		return jobs.RecordedKey{}, false, fmt.Errorf("list the jobs of an idempotency key: %w", err)
	}
	rec := jobs.RecordedKey{Fingerprint: row.Fingerprint, Jobs: make([]jobs.Job, 0, len(rows))}
	if row.Answer.Valid {
		rec.Answer = []byte(row.Answer.String)
	}
	for _, r := range rows {
		job, err := jobFromRow(sqlc.GetJobRow(r))
		if err != nil {
			return jobs.RecordedKey{}, false, err
		}
		rec.Jobs = append(rec.Jobs, job)
	}
	return rec, true, nil
}

// SaveAnswer records the first answer of the start the key was used for. It does nothing for a key that has started no
// job, which has no row, and it never replaces an answer that is there.
func (s *Store) SaveAnswer(ctx context.Context, scope, hash string, answer []byte) error {
	err := s.st.Q.SaveIdempotencyAnswer(ctx, sqlc.SaveIdempotencyAnswerParams{
		Answer: nullText(string(answer)), Scope: scope, KeyHash: hash,
	})
	if err != nil {
		return fmt.Errorf("save the first answer of an idempotency key: %w", err)
	}
	return nil
}

// nullText is a text as a column that may be null holds it: null for the empty one.
func nullText(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}
