// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"errors"
	"slices"
	"time"
)

// ErrRefused is what an answer of a port satisfies beside ErrNotSent when trying again cannot help: the host forbids the
// update, or the image is not one that is sent.
var ErrRefused = errors.New("rollout: refused")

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
// the updater that does the work. It holds nothing that a restart may not lose. An error of PerHost, Before or Look
// changes no row, and the next pass asks again, so a time limit is the driver's to apply, as a failed row.
type driver interface {
	// PerHost says that the parts of this kind in the environment are one per host.
	PerHost(ctx context.Context, envID string) (bool, error)
	// Before is asked of a queued part that may be opened, at every pass until it is. p.Since is since when it has been told
	// to wait. The wait ends when Before says so.
	Before(ctx context.Context, p part) (readiness, error)
	// Open wakes whatever does the work of a part that was just recorded as updating.
	Open(ctx context.Context, p part) error
	// Look gives one observation of each row of a part under way, from fresh facts: updating, verifying or done, failed
	// with its reason, or skipped or manual when nothing could be asked of the host after all.
	Look(ctx context.Context, p part) ([]observation, error)
	// PutBack goes back to what a failed part had, after the failure and the claim are written, and answers one of the
	// four words, or "" while it has no answer yet. again says that a call before this one, of this process (it answered
	// "") or of an earlier one, sent or may have sent: a message is then not sent a second time. An error that is
	// ErrNotSent says that this call sent nothing; it is tried again unless it is ErrRefused too. Any other error says
	// that the way back failed.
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
	// apart are rows that a sayGo does not open: skipped or manual, each with its reason.
	apart []observation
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

// runsOn reports whether the node has a task that should run.
func runsOn(f ServiceFacts, swarmNodeID string) bool {
	return slices.ContainsFunc(f.Tasks, func(t TaskFact) bool { return t.NodeID == swarmNodeID && t.WantedRunning })
}

// nodeOf is the host of a row among the hosts of the facts.
func nodeOf(f ServiceFacts, swarmNodeID string) (NodeFact, bool) {
	i := slices.IndexFunc(f.Nodes, func(n NodeFact) bool { return n.SwarmNodeID == swarmNodeID })
	if i < 0 {
		return NodeFact{}, false
	}
	return f.Nodes[i], true
}

// tasksOn are the tasks of the image: what the others say is about something else than the update.
func tasksOn(f ServiceFacts, image string) []TaskFact {
	var on []TaskFact
	for _, t := range f.Tasks {
		if SameImage(t.Image, image) {
			on = append(on, t)
		}
	}
	return on
}

// imageRuns reports whether a node has a task of the image that should run.
func imageRuns(f ServiceFacts, image string) bool {
	return slices.ContainsFunc(tasksOn(f, image), func(t TaskFact) bool { return t.WantedRunning })
}

// failedReason names a failure from what the tasks of the new image show, for every kind (54-04): the first of its words
// that any task has. gaveUp says that swarm itself stopped, by pausing the update or taking it back, and wrongVersion that
// a host came back on another version than the wanted one.
func failedReason(kind Kind, tasks []TaskFact, gaveUp, wrongVersion bool) Reason {
	has := func(state TaskState) bool {
		return slices.ContainsFunc(tasks, func(t TaskFact) bool { return t.State == state })
	}
	switch {
	case has(TaskPullFailed):
		return ReasonImageUnavailable
	case has(TaskExited):
		return ReasonNotStarted
	case has(TaskNeverHealthy):
		if kind == KindAgent {
			return ReasonNotConnected // an agent is healthy once it is connected (D-41)
		}
		return ReasonNotReady
	case has(TaskStarting):
		return ReasonTimeout
	case gaveUp:
		return ReasonNotFinished
	case wrongVersion:
		return ReasonWrongVersion
	}
	return ReasonNotConnected
}
