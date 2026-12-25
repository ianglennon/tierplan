// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"

	"github.com/ianglennon/tierplan/internal/release"
)

// UpdateSpaceFactor is not set yet.
const UpdateSpaceFactor = 0

// probeName is not set yet.
const probeName = ""

// CheckID names one readiness check.
type CheckID string

// The checks (D-17).
const (
	SocketCheck   CheckID = "socket"
	SpaceCheck    CheckID = "space"
	IdleCheck     CheckID = "idle"
	VerifiedCheck CheckID = "verified"
	PulledCheck   CheckID = "pulled"
)

// CheckIDs are all the checks, in the order in which they are made and listed.
var CheckIDs = []CheckID{SocketCheck, SpaceCheck, IdleCheck, VerifiedCheck, PulledCheck}

// State is how a check came out.
type State string

// The states (D-16).
const (
	Passed     State = "passed"
	Failed     State = "failed"
	NotChecked State = "unknown"
)

// CheckReason says why a check did not pass.
type CheckReason string

// The reasons, a closed list.
const (
	CheckSocketDenied      CheckReason = "socket_denied"
	CheckChangesRefused    CheckReason = "changes_refused"
	CheckSocketMissing     CheckReason = "socket_missing"
	CheckNotEnoughSpace    CheckReason = "not_enough_space"
	CheckBusy              CheckReason = "busy"
	CheckNotVerified       CheckReason = "not_verified"
	CheckNoRelease         CheckReason = "no_release"
	CheckReleaseUnreadable CheckReason = "release_unreadable"
	CheckNotPulled         CheckReason = "not_pulled"
	CheckEngineNoAnswer    CheckReason = "engine_no_answer"
	CheckUnreadable        CheckReason = "unreadable"
)

// BusyKind is a kind of work in progress.
type BusyKind string

// The kinds of work in progress (D-19).
const (
	BusyJob           BusyKind = "job"
	BusyOperationLock BusyKind = "operation_lock"
	BusyRestore       BusyKind = "restore"
	BusyACMEOrder     BusyKind = "acme_order"
	BusyAgentUpdate   BusyKind = "agent_update"
)

// Busy is how much of one kind of work is in progress. It has no field for a name (D-20).
type Busy struct {
	Kind  BusyKind
	Count int
}

// Check is the outcome of one check.
type Check struct {
	ID     CheckID
	State  State
	Reason CheckReason
	Free   uint64
	Needed uint64
	Dir    string
	Path   string
	Node   string
	// Command is the docker pull command.
	Command string
	Busy    []Busy
}

// OfferedRelease is the release the checks are about.
type OfferedRelease struct {
	Version string
	Skipped bool
}

// Preflight is what would stop an update.
type Preflight struct {
	Capability Capability
	Target     *OfferedRelease
	NoTarget   release.NoTarget
	Checks     []Check
}

// Ready is not decided yet.
func (p Preflight) Ready() bool { return false }

// Preflight makes no check yet.
func (s *Service) Preflight(context.Context) Preflight { return Preflight{} }
