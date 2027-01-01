// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func current(t *testing.T, s *rollout.Store) *rollout.View {
	t.Helper()
	v, err := s.Current(testsupport.Context(t))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCurrent(t *testing.T) {
	t.Parallel()
	s := rollout.NewStore(storetest.New(t))
	if v := current(t, s); v != nil {
		t.Fatalf("with no run: %+v, want nil", v)
	}

	// Inserted out of their order, which is the ordinal's.
	insert(t, s, newRun("first", rollout.RunHalted),
		rollout.Row{ID: "c", Ordinal: 3, EnvID: "e1", Kind: rollout.KindProxy, NodeID: "n2", State: rollout.StateFailed},
		rollout.Row{ID: "a", Ordinal: 1, EnvID: "e1", Kind: rollout.KindProxy, NodeID: "n1", State: rollout.StateFailed},
		rollout.Row{ID: "b", Ordinal: 2, EnvID: "e1", Kind: rollout.KindKeepalived, NodeID: "n1", State: rollout.StateDone},
		rollout.Row{ID: "d", Ordinal: 4, EnvID: "e2", Kind: rollout.KindProxy, NodeID: "n3", State: rollout.StateFailed},
		// A reason and a note of another version are passed on as they are. A state or a kind is held by the table.
		rollout.Row{ID: "e", Ordinal: 5, EnvID: "e2", Kind: rollout.KindAgent, NodeID: "a1", State: rollout.StateSkipped,
			Reason: "later_reason", Note: "later_note"},
	)
	// A newer run that failed at the server stage, after the halted one was closed and opened again.
	later := newRun("later", rollout.RunFailed)
	later.CreatedAt, later.EndedAt = t0.Add(time.Hour), t0.Add(2*time.Hour)
	insert(t, s, later)

	v := current(t, s)
	if v == nil || v.Run.ID != "first" || v.Run.State != rollout.RunHalted {
		t.Fatalf("the run shown is %+v, want the open one", v)
	}
	var ids []string
	for _, r := range v.Rows {
		ids = append(ids, r.ID)
	}
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(ids, want) {
		t.Errorf("the rows are %v, want %v", ids, want)
	}
	if got := v.Rows[4]; got.Reason != "later_reason" || got.Note != "later_note" {
		t.Errorf("the words of another version are %q and %q", got.Reason, got.Note)
	}
	// The two failed proxies of e1 are one part.
	if v.Total != 5 || v.Done != 1 || v.FailedParts != 2 {
		t.Errorf("total %d, done %d, failed parts %d, want 5, 1 and 2", v.Total, v.Done, v.FailedParts)
	}
	if again := current(t, s); !reflect.DeepEqual(v, again) {
		t.Errorf("a second read differs:\n%+v\n%+v", v, again)
	}

	moveRun(t, s, "first", rollout.RunHalted, rollout.RunEnded)
	v = current(t, s)
	if v == nil || v.Run.ID != "later" || v.Total != 0 || len(v.Rows) != 0 {
		t.Fatalf("without an open run: %+v, want the one that stopped last", v)
	}
}
