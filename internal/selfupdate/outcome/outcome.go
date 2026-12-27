// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package outcome is what the database holds of an update of TierPlan (Phase 52, SELF-09). A rollback replaces the
// database, so the outcome cannot only be written while the update runs: it is written after the fact, from result.json,
// into whichever database is live, once.
//
// Begin writes the job, the audit row of the start and a note of the unfinished update in one transaction, before the
// snapshot, so that a database that is put back holds all three (D-15). Deliver writes the audit row of the outcome and
// the end of the job, empties the note and sets a mark, again in one transaction. The mark is what makes a second telling
// write nothing, and since it lies in the database it describes, a restored snapshot, which does not hold it, is told.
// The note and the marks are rows of app_meta.
//
// result.json is a file on the data volume. Nothing of it that is free text reaches the database: a reason or a step that
// the exchange format does not list is written as unknown (D-40).
//
// The package imports neither internal/server nor internal/api.
package outcome

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The keys in app_meta. The note is a Start as JSON, and empty when no update is unfinished. A mark is set for each
// outcome of each update that the database was told: metaDelivered, the update's ID, a colon and the outcome.
const (
	metaPending   = "selfupdate_pending"
	metaDelivered = "selfupdate_delivered:"
)

// outcomes are the outcomes of the exchange format.
var outcomes = []selfupdatewire.Outcome{
	selfupdatewire.OutcomeUpdated, selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed,
}

// Deps is what the records of an update are written with. Every field but Now and Log is needed.
type Deps struct {
	Store  *store.Store
	Audit  *audit.Writer
	Jobs   *jobstore.Store
	Folder *exchange.Folder
	// Now is nil for time.Now and Log nil for slog.Default().
	Now func() time.Time
	Log *slog.Logger
}

func (d Deps) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

func (d Deps) log() *slog.Logger {
	if d.Log == nil {
		return slog.Default()
	}
	return d.Log
}

// Start is an update that is about to begin.
type Start struct {
	UpdateID  string                 `json:"updateId"`
	JobID     string                 `json:"jobId"`
	Actor     selfupdatewire.Actor   `json:"actor"`
	From      selfupdatewire.Release `json:"from"`
	To        selfupdatewire.Release `json:"to"`
	StartedAt time.Time              `json:"startedAt"`
	// IP and UserAgent are the client's, for the audit row of the start only.
	IP        string `json:"-"`
	UserAgent string `json:"-"`
}

// Begin writes the start of an update: the job, running, the audit row update.started and the note of the unfinished
// update. All three are written or none is. The end of ctx does not cut it off.
func Begin(ctx context.Context, d Deps, s Start) error {
	ctx = context.WithoutCancel(ctx)
	if s.UpdateID == "" || s.JobID == "" {
		return errors.New("record the start of the update: it has no ID or no job")
	}
	note, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("record the start of the update: %w", err)
	}
	err = d.inTx(ctx, func(tx *sql.Tx) error {
		if err := d.Jobs.UpdateStarted(ctx, tx, updateJob(s.JobID, s.Actor, s.StartedAt)); err != nil {
			return err
		}
		e := entry(audit.ActionUpdateStarted, audit.ResultSuccess, s.UpdateID, s.Actor, s.From, s.To)
		e.IP, e.UserAgent = s.IP, s.UserAgent
		if err := d.Audit.RecordTx(ctx, tx, e); err != nil {
			return err
		}
		return d.setMeta(ctx, tx, metaPending, string(note))
	})
	if err != nil {
		return fmt.Errorf("record the start of the update: %w", err)
	}
	return nil
}

// Pending is the update that was started and whose outcome the database does not hold, and false when there is none.
func Pending(ctx context.Context, d Deps) (Start, bool, error) {
	return pending(ctx, d.Store.RQ)
}

func pending(ctx context.Context, q *sqlc.Queries) (Start, bool, error) {
	note, there, err := getMeta(ctx, q, metaPending)
	if err != nil || !there || note == "" {
		return Start{}, false, err
	}
	var s Start
	if err := json.Unmarshal([]byte(note), &s); err != nil {
		return Start{}, false, fmt.Errorf("read the note of the unfinished update: %w", err)
	}
	return s, true, nil
}

// Deliver writes the outcome res into the database: the audit row, the end of the job, the end of the note and the mark,
// all or none. It then puts deliveredAt into result.json, when the file holds this result without one. A second call
// writes nothing twice. The end of ctx does not cut it off.
//
// Nothing is written for a result that has a deliveredAt already, unless this database knows the update: its note names
// it, or it was told another outcome of it. So the restore of an older backup is not told what happened after it, and
// the helper's second word after a rollback is told even when it kept the deliveredAt of the first.
func Deliver(ctx context.Context, d Deps, res selfupdatewire.Result) error {
	ctx = context.WithoutCancel(ctx)
	if res.UpdateID == "" {
		return errors.New("record the outcome of the update: the result names no update")
	}
	told := false
	err := d.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		told, err = d.tell(ctx, tx, res)
		return err
	})
	if err != nil {
		return fmt.Errorf("record the outcome of the update: %w", err)
	}
	if !told {
		return nil
	}
	return d.markDelivered(res)
}

// tell writes res in tx unless the database holds it. It reports whether the database holds it afterwards.
func (d Deps) tell(ctx context.Context, tx *sql.Tx, res selfupdatewire.Result) (bool, error) {
	q := d.Store.Q.WithTx(tx)
	// An outcome that is not the format's says nothing of how the update went, so it is not taken for a good one.
	out := known(res.Outcome)
	mark := func(o selfupdatewire.Outcome) string { return metaDelivered + res.UpdateID + ":" + string(o) }
	if _, there, err := getMeta(ctx, q, mark(out)); err != nil || there {
		return there, err
	}
	note, noted, err := pending(ctx, q)
	if err != nil {
		return false, err
	}
	noted = noted && note.UpdateID == res.UpdateID
	if !res.DeliveredAt.IsZero() && !noted {
		heard := false
		for _, o := range outcomes {
			_, there, err := getMeta(ctx, q, mark(o))
			if err != nil {
				return false, err
			}
			heard = heard || there
		}
		if !heard {
			return false, nil
		}
	}

	action, result := audit.ActionUpdateFailed, audit.ResultFailure
	switch out {
	case selfupdatewire.OutcomeUpdated:
		action, result = audit.ActionUpdateCompleted, audit.ResultSuccess
	case selfupdatewire.OutcomeRolledBack:
		action = audit.ActionUpdateRolledBack
	}
	e := entry(action, result, res.UpdateID, res.Actor, res.From, res.To)
	setDetail(e.Details, "step", string(knownStep(res.Step)))
	setDetail(e.Details, "reason", string(jobstore.UpdateReason(res.Reason)))
	if res.ExitCode != nil {
		setDetail(e.Details, "exit_code", strconv.Itoa(*res.ExitCode))
	}
	if err := d.Audit.RecordTx(ctx, tx, e); err != nil {
		return false, err
	}
	if res.JobID != "" {
		ended := res
		ended.Outcome = out
		if err := d.Jobs.UpdateEnded(ctx, tx, updateJob(res.JobID, res.Actor, res.StartedAt), ended); err != nil {
			return false, err
		}
	}
	if noted {
		if err := d.setMeta(ctx, tx, metaPending, ""); err != nil {
			return false, err
		}
	}
	if err := d.setMeta(ctx, tx, mark(out), d.now().UTC().Format(time.RFC3339)); err != nil {
		return false, err
	}
	return true, nil
}

// markDelivered puts deliveredAt into result.json. The file is read again and only its deliveredAt is set, so that a
// result that has replaced res in the meantime is not written over with it.
func (d Deps) markDelivered(res selfupdatewire.Result) error {
	file, there, err := d.Folder.ReadResult()
	if err != nil {
		return fmt.Errorf("mark the result as recorded: %w", err)
	}
	if !there || file.UpdateID != res.UpdateID || file.Outcome != res.Outcome || !file.DeliveredAt.IsZero() {
		return nil
	}
	file.DeliveredAt = d.now().UTC()
	if err := d.Folder.WriteResult(file); err != nil {
		return fmt.Errorf("mark the result as recorded: %w", err)
	}
	return nil
}

// SettleUnfinished ends an update whose process ended before its plan was written (D-69): failed, server_stopped,
// nothing changed. Its caller has read the folder and found no plan. Without a note of an unfinished update it does
// nothing. A result of that update that is there already stands, and is told. One of an earlier update is told, if it
// never was, and replaced. The end of ctx does not cut it off.
func SettleUnfinished(ctx context.Context, d Deps) error {
	ctx = context.WithoutCancel(ctx)
	s, there, err := Pending(ctx, d)
	if err != nil || !there {
		return err
	}
	res, there, err := d.Folder.ReadResult()
	if err != nil {
		return fmt.Errorf("settle the unfinished update: %w", err)
	}
	if !there || res.UpdateID != s.UpdateID {
		stopped := selfupdatewire.Result{
			V: selfupdatewire.Version, UpdateID: s.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
			Reason: selfupdatewire.ReasonServerStopped, From: s.From, To: s.To, NothingChanged: true,
			JobID: s.JobID, Actor: s.Actor, StartedAt: s.StartedAt, FinishedAt: d.now().UTC(),
		}
		if !there {
			// Of two results for one update the first stands, so what is in the file afterwards is what is told.
			if _, err := d.Folder.WriteFirstResult(stopped); err != nil {
				return fmt.Errorf("settle the unfinished update: %w", err)
			}
		} else {
			if res.UpdateID != "" {
				if err := Deliver(ctx, d, res); err != nil {
					return err
				}
			}
			if err := d.Folder.WriteResult(stopped); err != nil {
				return fmt.Errorf("settle the unfinished update: %w", err)
			}
		}
		if res, _, err = d.Folder.ReadResult(); err != nil {
			return fmt.Errorf("settle the unfinished update: %w", err)
		}
	}
	d.log().Info("an update that was started and never carried out is recorded", "update", s.UpdateID, "outcome", known(res.Outcome))
	return Deliver(ctx, d, res)
}

// inTx runs f in a transaction of the write pool, and commits it when f returns no error.
func (d Deps) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := d.Store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (d Deps) setMeta(ctx context.Context, tx *sql.Tx, key, value string) error {
	if err := d.Store.Q.WithTx(tx).UpsertMeta(ctx, sqlc.UpsertMetaParams{Key: key, Value: value, UpdatedAt: d.now().UnixNano()}); err != nil {
		return fmt.Errorf("write app_meta %s: %w", key, err)
	}
	return nil
}

func getMeta(ctx context.Context, q *sqlc.Queries, key string) (value string, there bool, err error) {
	value, err = q.GetMeta(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read app_meta %s: %w", key, err)
	}
	return value, true, nil
}

// entry is the audit row of an update: by the person who started it, or by system:update when that is not known. Its
// target is the version the update was to.
func entry(action string, result audit.Result, updateID string, actor selfupdatewire.Actor, from, to selfupdatewire.Release) audit.Entry {
	who := audit.SystemUpdate
	if actor.ID != "" {
		who = audit.Actor{Type: audit.ActorUser, ID: actor.ID, Name: actor.Name}
	}
	details := map[string]string{}
	setDetail(details, "update_id", updateID)
	setDetail(details, "from", from.Version)
	setDetail(details, "to", to.Version)
	setDetail(details, "from_digest", from.Digest)
	setDetail(details, "to_digest", to.Digest)
	return audit.Entry{
		Actor: who, Action: action, TargetType: audit.TargetTypeTierPlan, TargetID: to.Version, Result: result, Details: details,
	}
}

func setDetail(details map[string]string, key, value string) {
	if value != "" {
		details[key] = value
	}
}

// updateJob is the job of an update, owned by the person who started it.
func updateJob(id string, actor selfupdatewire.Actor, started time.Time) jobstore.UpdateJob {
	owner := ""
	if actor.ID != "" {
		owner = string(rbac.PrincipalUser) + ":" + actor.ID
	}
	return jobstore.UpdateJob{ID: id, Owner: owner, StartedAt: started}
}

// known is o when it is one of the format's outcomes, and failed otherwise.
func known(o selfupdatewire.Outcome) selfupdatewire.Outcome {
	switch o {
	case selfupdatewire.OutcomeUpdated, selfupdatewire.OutcomeRolledBack:
		return o
	}
	return selfupdatewire.OutcomeFailed
}

// knownStep is s when it is empty or one of the format's steps, and unknown otherwise.
func knownStep(s selfupdatewire.Step) selfupdatewire.Step {
	switch s {
	case "", selfupdatewire.StepClaim, selfupdatewire.StepRestartOff, selfupdatewire.StepStopped, selfupdatewire.StepRenamed,
		selfupdatewire.StepCreated, selfupdatewire.StepConnected, selfupdatewire.StepCompared, selfupdatewire.StepStarted,
		selfupdatewire.StepObserving, selfupdatewire.StepUpdated, selfupdatewire.StepLogsSaved, selfupdatewire.StepNewRemoved,
		selfupdatewire.StepDBRestored, selfupdatewire.StepOldRenamed, selfupdatewire.StepOldPolicy,
		selfupdatewire.StepOldStarted, selfupdatewire.StepOldWatched:
		return s
	}
	return "unknown"
}

// Summary is how an update ended, as the bell says it.
type Summary struct {
	UpdateID       string
	Outcome        selfupdatewire.Outcome
	NothingChanged bool
	DataRestored   bool
	From, To       string
	StartedBy      string
	FinishedAt     time.Time
}

// ErrNotLast is a dismissal of an update whose outcome is not the last one.
var ErrNotLast = errors.New("the update is not the last one")

// Last is not written yet.
func Last(context.Context, Deps) (Summary, bool, error) { return Summary{}, false, nil }

// Dismiss is not written yet.
func Dismiss(context.Context, Deps, string, audit.Entry) error { return nil }
