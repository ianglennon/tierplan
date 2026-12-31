// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"errors"
	"fmt"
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
	// to wait. A sayWait with ReasonBusy is skipped as busy after Limits.Busy; any other wait ends when Before says so.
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

// proxyDriver is the driver of the ingress proxies of a swarm. The ensure loop does the updating (D-02); the driver opens
// its way, wakes it and watches what it did.
type proxyDriver struct{ ingress IngressPort }

func (d proxyDriver) PerHost(context.Context, string) (bool, error) { return false, nil }

func (d proxyDriver) facts(ctx context.Context, p part) (ServiceFacts, error) {
	f, err := d.ingress.Facts(ctx, p.Key.EnvID, KindProxy)
	if err != nil {
		return ServiceFacts{}, fmt.Errorf("rollout: read the proxy of environment %s: %w", p.Key.EnvID, err)
	}
	return f, nil
}

// Before opens every part whose environment answers.
func (d proxyDriver) Before(ctx context.Context, p part) (readiness, error) {
	if _, err := d.facts(ctx, p); err != nil {
		return readiness{}, err
	}
	return readiness{say: sayGo}, nil
}

func (d proxyDriver) Open(_ context.Context, p part) error {
	d.ingress.Wake(p.Key.EnvID)
	return nil
}

// Look takes a row from updating to verifying once the service is rolled out on the node, and to done once TierPlan sees
// the node again. A node without an enrolled proxy stays in verifying.
func (d proxyDriver) Look(ctx context.Context, p part) ([]observation, error) {
	f, err := d.facts(ctx, p)
	if err != nil {
		return nil, err
	}
	var seen []observation
	for _, r := range p.Rows {
		o := observation{rowID: r.ID, state: r.State}
		switch {
		case !rolledOut(f, r.ToImage) || !runsOn(f, r.NodeID):
		case r.State == StateUpdating:
			o.state = StateVerifying
		case r.State == StateVerifying && isBack(f, r.NodeID, p.Run.ToVersion):
			o.state = StateDone
		}
		seen = append(seen, o)
	}
	return seen, nil
}

// PutBack is not reached: this driver reports no failure. Plan 54-15 reads what the swarm did.
func (d proxyDriver) PutBack(context.Context, part, bool) (Rollback, error) {
	return RolledBackUnknown, nil
}

// rolledOut reports whether the service names image, the swarm is done with its update and every task that should run
// does, on that image. The swarm's word alone is not enough: right after a write it can be missing or the one before.
func rolledOut(f ServiceFacts, image string) bool {
	if !SameImage(f.Image, image) || (f.Update != UpdateNone && f.Update != UpdateCompleted) {
		return false
	}
	for _, t := range f.Tasks {
		if t.WantedRunning && (!t.Running || !SameImage(t.Image, image)) {
			return false
		}
	}
	return true
}

// runsOn reports whether the node has a task that should run. After rolledOut it does, on the new image.
func runsOn(f ServiceFacts, swarmNodeID string) bool {
	return slices.ContainsFunc(f.Tasks, func(t TaskFact) bool { return t.NodeID == swarmNodeID && t.WantedRunning })
}

// isBack reports whether TierPlan sees the node again, on version and ready.
func isBack(f ServiceFacts, swarmNodeID, version string) bool {
	return slices.ContainsFunc(f.Nodes, func(n NodeFact) bool {
		return n.SwarmNodeID == swarmNodeID && n.Connected && n.Version == version && n.Ready
	})
}

// failedReason names a failure from what the tasks of the new image show.
func failedReason(Kind, []TaskFact, bool, bool) Reason { return "" }
