// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"time"
)

// part is an environment and a kind with its rows, in their order (D-49). The agent of each standalone host is a part of
// its own.
type part struct {
	Key  PartKey
	Run  Run
	Rows []Row
	// Since is when a queued part was first told to wait, zero else.
	Since time.Time
}

// driver is what a kind has to answer. The coordinator decides and records; a driver reads its hosts and asks the loop or
// the updater that does the work. It holds nothing that a restart may not lose.
type driver interface {
	// PerHost says that the parts of this kind in the environment are one per host.
	PerHost(ctx context.Context, envID string) (bool, error)
	// Before is asked of a queued part that may be opened.
	Before(ctx context.Context, p part) (readiness, error)
	// Open wakes whatever does the work of a part that was just recorded as updating.
	Open(ctx context.Context, p part) error
	// Look gives one observation of each row of a part under way, from fresh facts.
	Look(ctx context.Context, p part) ([]observation, error)
	// PutBack goes back to what the part had.
	PutBack(ctx context.Context, p part, again bool) (Rollback, error)
}

// say is what Before says of a part.
type say int

// The answers of Before.
const (
	sayGo say = iota + 1
	sayWait
	saySkip
	sayManual
	sayFail
)

// readiness is the answer of Before.
type readiness struct {
	say    say
	reason Reason
	note   Note
	// rollback is what a sayFail left behind, empty for unchanged.
	rollback Rollback
	// proxiesAnswer says, for keepalived, that the environment's proxies answer on the version that it needs.
	proxiesAnswer bool
	// facts are rows of the part with what is to be recorded of their hosts.
	facts []Row
}

// observation is what Look saw of one row.
type observation struct {
	rowID  string
	state  RowState
	reason Reason
	note   Note
	// facts is the row with what is to be recorded of its host, or nil.
	facts *Row
}
