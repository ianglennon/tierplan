// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// A server whose restart policy brings it up again and again stands beside the helper while the data goes back. It
// refuses from the first file the helper touches, so it never takes the data lock or makes a database, and it refuses
// no longer by the time the helper has anything start: whatever point the helper is at, is asked here as that server
// asks it (exchange.RefuseHalfRestored, which only reads).
func TestServerBesideTheWayBack(t *testing.T) {
	const moving, moved = "files marker rolling_back", "files move the snapshot"
	// asked is the answer of the old and of the new version at every point, in order.
	type answer struct {
		point    string
		old, new bool
	}
	check := func(t *testing.T, got []answer) {
		t.Helper()
		points := make([]string, len(got))
		for i, a := range got {
			points[i] = a.point
		}
		from, whole := slices.Index(points, moving), slices.Index(points, moved)
		recorded := slices.Index(points, "files marker rolled_back")
		if from < 1 || whole <= from || recorded <= whole {
			t.Fatalf("the points of the way back: %q", points)
		}
		// Each mark is in the journal from the point before it on, where the journal is written.
		from, recorded = from-1, recorded-1
		for i, a := range got {
			if want := i >= from && i < whole; a.old != want {
				t.Errorf("at %q the old version is refused: %v, want %v", a.point, a.old, want)
			}
			if want := i >= from && i < recorded; a.new != want {
				t.Errorf("at %q the new version is refused: %v, want %v", a.point, a.new, want)
			}
		}
	}
	ask := func(t *testing.T, dir string, plan selfupdatewire.Plan, got *[]answer) func(string) {
		refused := func(version string) bool {
			err := exchange.RefuseHalfRestored(dir, version)
			if err != nil && !errors.Is(err, exchange.ErrHalfRestored) {
				t.Error(err)
			}
			return err != nil
		}
		return func(point string) {
			*got = append(*got, answer{point, refused(plan.From.Version), refused(plan.To.Version)})
		}
	}

	t.Run("a container", func(t *testing.T) {
		c := backOutages[3].fresh(t)
		var got []answer
		look := ask(t, c.dataDir(), c.plan, &got)
		err := c.runTo(func(point string) error {
			look(point)
			return nil
		})
		c.ended(err)
		check(t, got)
	})
	t.Run("a service", func(t *testing.T) {
		s := newServiceScene(t, exits)
		var got []answer
		look := ask(t, s.dataDir(), s.plan, &got)
		s.after = func(point string) error {
			look(point)
			return nil
		}
		s.fails(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
		check(t, got)
	})
}
