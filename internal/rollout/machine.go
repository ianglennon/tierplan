// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import "time"

// Limits are how long the machine waits for what can pass by itself; a zero field takes the default.
type Limits struct {
	Busy, PutBackRetry time.Duration
}

// observations is what one pass read beside the rows.
type observations struct {
	// perHost are the environments whose agents are a part each.
	perHost map[string]bool
	// ready are the answers of Before, for the parts that may be opened.
	ready map[PartKey]readiness
	// looks are what Look saw of the parts under way.
	looks map[PartKey][]observation
	// waiting is since when a part has been told to wait.
	waiting map[PartKey]time.Time
}

// rowChange is one row as a pass leaves it.
type rowChange struct {
	from RowState
	row  Row
	// moved says that the state, the reason, the note or the way back changed, and recorded that something of the host did.
	moved, recorded bool
}

// decision is what one pass changes, and whom it asks once that is written.
type decision struct {
	rows []rowChange
	// run is the state the run goes to, empty when it stays.
	run RunState
	// opened are the parts that were recorded as updating.
	opened []part
}

func partsOf(Run, []Row, map[string]bool) []part { return nil }

func openable(Run, []part) []part { return nil }

func (p part) underWay() bool { return false }

func decide(Run, []Row, observations, time.Time, Limits) decision { return decision{} }
