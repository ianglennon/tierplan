// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package rollout is one update of everything TierPlan runs, in order (Phase 54, FLEET-01, FLEET-02): the server, then the
// ingress proxies and keepalived, then the agents. Two tables hold it, and a gate answers from them whether a loop may
// change an image yet.
//
// The package never writes a service, a container or an agent itself (D-02): the loops and the agent updater go on doing
// that. It imports neither dockerx, ingressdeploy, agents nor stackops.
//
// A row is one node of one kind in one environment. A part is an environment and a kind with all its rows (D-49); for the
// agents of standalone hosts each agent is a part of its own. A stage is 2 (proxy and keepalived) or 3 (agent); stage 1
// is the server.
package rollout

import (
	"errors"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobstore"
)

// The words below are a contract between neighbouring versions (D-47): the older server writes them into the rows, the
// newer one reads them and carries the rollout out, and Phases 55 and 56 read them too. They are written here once.

// RunState is the state of a rollout.
type RunState string

// The states of a rollout. The first three are open: at most one rollout is in one of them.
const (
	RunServer     RunState = "server"     // the server's own update is under way
	RunRunning    RunState = "running"    // the parts are updated in their order
	RunHalted     RunState = "halted"     // a part failed, and an admin decides
	RunDone       RunState = "done"       // finished
	RunEnded      RunState = "ended"      // ended by an admin
	RunFailed     RunState = "failed"     // the update failed at the server stage
	RunSuperseded RunState = "superseded" // closed by a later update, or by another version running
)

// Open says whether a rollout in this state is still going on.
func (s RunState) Open() bool {
	return s == RunServer || s == RunRunning || s == RunHalted
}

// Kind is what a row updates.
type Kind string

// The kinds.
const (
	KindProxy      Kind = "proxy"
	KindKeepalived Kind = "keepalived"
	KindAgent      Kind = "agent"
)

// RowState is the state of a row.
type RowState string

// The states of a row.
const (
	StateQueued    RowState = "queued"
	StateUpdating  RowState = "updating"
	StateVerifying RowState = "verifying"
	StateDone      RowState = "done"
	StateFailed    RowState = "failed"
	StateSkipped   RowState = "skipped"
	StateManual    RowState = "manual"
)

// Note says more about a row that is under way.
type Note string

// The notes.
const (
	NoteWaitingStandby   Note = "waiting_standby"
	NoteWaitingReconnect Note = "waiting_reconnect"
	NoteRollingBack      Note = "rolling_back"
)

// Reason says why a row is skipped, manual or failed.
type Reason string

// Why a row is skipped. Neither this nor manual is a failure.
const (
	ReasonOffline      Reason = "offline"
	ReasonUnreachable  Reason = "unreachable"
	ReasonAutoOff      Reason = "auto_off"
	ReasonAfterFailure Reason = "after_failure"
	ReasonBusy         Reason = "busy"
	ReasonRemoved      Reason = "removed"
)

// Why a row needs a command by hand.
const (
	ReasonVersionWindow Reason = "version_window"
	ReasonTooOld        Reason = "too_old"
	ReasonSelfUpdateOff Reason = "self_update_off"
	ReasonNotAllowed    Reason = "not_allowed"
)

// Why a row failed.
const (
	ReasonNotStarted       Reason = "not_started"
	ReasonNotConnected     Reason = "not_connected"
	ReasonWrongVersion     Reason = "wrong_version"
	ReasonNotReady         Reason = "not_ready"
	ReasonNotFinished      Reason = "not_finished"
	ReasonNoStandby        Reason = "no_standby"
	ReasonHolderUnsettled  Reason = "holder_unsettled"
	ReasonScannerDiffers   Reason = "scanner_differs"
	ReasonImageUnavailable Reason = "image_unavailable"
	ReasonWriteFailed      Reason = "write_failed"
	ReasonTimeout          Reason = "timeout"
)

// Rollback is what came of the way back of a failed row. Empty means that there is no answer.
type Rollback string

// The answers about a way back.
const (
	RolledBackDone      Rollback = "done"
	RolledBackUnchanged Rollback = "unchanged" // nothing had been changed
	RolledBackNotDone   Rollback = "not_done"
	RolledBackUnknown   Rollback = "unknown"
)

// JobKind is the kind of the job that shows a rollout.
const JobKind = jobstore.RolloutJobKind

// The audit actions of a rollout (D-34). internal/audit holds their words.
const (
	AuditStarted    = audit.ActionRolloutStarted
	AuditPartFailed = audit.ActionRolloutPartFailed
	AuditRetried    = audit.ActionRolloutRetried
	AuditSkipped    = audit.ActionRolloutSkipped
	AuditEnded      = audit.ActionRolloutEnded
	AuditCompleted  = audit.ActionRolloutCompleted
	AuditSuperseded = audit.ActionRolloutSuperseded
	AuditReopened   = audit.ActionRolloutReopened
)

// ErrNotSent is what every answer of a port satisfies, by errors.Is, when nothing was sent to a host. Only then is the
// claim of a way back given back. Every doubt counts as sent.
var ErrNotSent = errors.New("rollout: nothing was sent")

// Clock is the time a rollout reads and waits on. A test advances it itself.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// wallClock is the time as it is, for what was given no other.
type wallClock struct{}

func (wallClock) Now() time.Time                         { return time.Now() }
func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
