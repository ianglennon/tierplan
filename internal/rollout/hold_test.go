// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

const (
	oldVersion = "v0.5.0"
	newVersion = "v0.5.1"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newRun is a run of the update from oldVersion to newVersion.
func newRun(id string, state rollout.RunState) rollout.Run {
	return rollout.Run{
		ID: id, UpdateID: "update-" + id, FromVersion: oldVersion, ToVersion: newVersion, State: state,
		CreatedAt: t0, UpdatedAt: t0,
	}
}

// insert writes a run and its rows. A row without an ID, a run or an ordinal gets them.
func insert(t *testing.T, s *rollout.Store, run rollout.Run, rows ...rollout.Row) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for i, r := range rows {
			r.RunID = run.ID
			if r.Ordinal == 0 {
				r.Ordinal = int64(i + 1)
			}
			if r.ID == "" {
				r.ID = run.ID + "-" + string(rune('a'+i))
			}
			if err := s.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moveRun(t *testing.T, s *rollout.Store, id string, from, to rollout.RunState) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		ok, err := s.MoveRun(ctx, tx, id, from, rollout.RunMove{To: to, At: t0})
		if err == nil && !ok {
			t.Fatalf("run %s was not in %s", id, from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moveRow(t *testing.T, s *rollout.Store, id string, from, to rollout.RowState) {
	t.Helper()
	ctx := context.Background()
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		ok, err := s.MoveRow(ctx, tx, id, from, rollout.RowMove{To: to, At: t0})
		if err == nil && !ok {
			t.Fatalf("row %s was not in %s", id, from)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func held(t *testing.T, h *rollout.Holds, envID string, kind rollout.Kind, nodeID string) rollout.Verdict {
	t.Helper()
	v, err := h.Held(context.Background(), envID, kind, nodeID)
	if err != nil {
		t.Fatalf("Held: %v", err)
	}
	return v
}

// answer is what a verdict says, without what it needs to claim.
type answer struct{ Held, Once, UntilCurrent, GoingBack bool }

func said(v rollout.Verdict) answer {
	return answer{Held: v.Held, Once: v.Once, UntilCurrent: v.UntilCurrent, GoingBack: v.GoingBack}
}

var (
	open = answer{}
	shut = answer{Held: true}
	once = answer{Once: true}
)

// TestHoldTracer goes from a stored run through the store to the gate's answer, on a real database.
func TestHoldTracer(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	s := rollout.NewStore(db)
	h := rollout.NewHolds(db, newVersion, quiet())
	check := func(when string, want answer) rollout.Verdict {
		t.Helper()
		v := held(t, h, "env1", rollout.KindProxy, "node1")
		if got := said(v); got != want {
			t.Fatalf("%s: got %+v, want %+v", when, got, want)
		}
		return v
	}

	check("without a run", open)

	insert(t, s, newRun("run1", rollout.RunServer), rollout.Row{
		ID: "row1", EnvID: "env1", Kind: rollout.KindProxy, NodeID: "node1", State: rollout.StateQueued,
	})
	check("while the server is updated", shut)

	moveRun(t, s, "run1", rollout.RunServer, rollout.RunRunning)
	moveRow(t, s, "row1", rollout.StateQueued, rollout.StateUpdating)
	v := check("the part's turn", once)

	given, err := h.Claim(ctx, v, 7)
	if err != nil || !given {
		t.Fatalf("first claim: %v, %v", given, err)
	}
	given, err = h.Claim(ctx, v, 8)
	if err != nil || given {
		t.Fatalf("second claim: %v, %v", given, err)
	}
	rows, err := s.Rows(ctx, nil, "run1")
	if err != nil || len(rows) != 1 || rows[0].ServiceVersion != 7 || rows[0].SentAt.IsZero() {
		t.Fatalf("rows after the claim: %+v, %v", rows, err)
	}

	moveRow(t, s, "row1", rollout.StateUpdating, rollout.StateDone)
	moveRun(t, s, "run1", rollout.RunRunning, rollout.RunDone)
	check("the run is done", open)

	// The answers are the database's: another store on the same file gives the same.
	other, err := store.Open(ctx, filepath.Dir(db.Path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	again := rollout.NewHolds(other, newVersion, quiet())
	if got := said(held(t, again, "env1", rollout.KindProxy, "node1")); got != open {
		t.Fatalf("another store: %+v", got)
	}
	insert(t, s, newRun("run2", rollout.RunServer))
	if got := said(held(t, again, "env1", rollout.KindProxy, "node1")); got != shut {
		t.Fatalf("another store, after a new run: %+v", got)
	}
}
