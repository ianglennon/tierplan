// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/updates"
)

// What a bulk remove of containers leaves alone (Phase 48, CLEAN-03). "Select all stopped" points one request at every
// stopped container, and a stopped container is not always rubbish: a person can have kept it, a stopped stack can need
// it to start again, and an image update that has not ended keeps the replaced one as its way back. TierPlan's own containers are
// held back before any of these, by the switch every write to a container goes through (actOnOne). A remove of one
// container on its own is judged by none of this.

const (
	codeKept             = "kept"
	codeStackStopped     = "stack_stopped"
	codeUpdateInProgress = "update_in_progress"
	codeCannotTell       = "cannot_tell"

	keptDetail             = "Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own."
	updateInProgressDetail = "It's part of an image update that is running. Try again when the update finishes."
	cannotTellDetail       = "TierPlan couldn't check whether it can go, so it was kept. Try again."
)

// bulkStack is a standalone TierPlan stack as the rules read it: what is its own, and whether a person stopped it.
type bulkStack struct {
	ownership stackops.Ownership
	stopped   bool
}

// bulkFacts is what the rules judge a container against, read once for a request. What could not be read is marked,
// never taken as empty: an unread source keeps the container (D-05).
type bulkFacts struct {
	keeps       map[janitor.KeepKey]bool
	keepsUnread bool
	// stacks are the environment's standalone TierPlan stacks by name. A swarm stack is left out: swarm makes its task
	// containers again, so no start needs them.
	stacks       map[string]bulkStack
	stacksUnread bool
	// holders are who held the environment's operation lock, and runs the image updates the store had as unfinished,
	// when the request began and when the container was looked at.
	holders    []stackops.Holder
	runs       []updates.Run
	runsUnread bool
}

// readBulkFacts reads the keeps and the stacks of an environment, once for a request. A store that is not wired holds
// nothing that can be read, so both are unread. Each failure is logged once.
func readBulkFacts(ctx context.Context, st *store.Store, envID string, log *slog.Logger) bulkFacts {
	if log == nil {
		log = slog.Default()
	}
	f := bulkFacts{stacks: map[string]bulkStack{}}
	unread := func(source string, err error) {
		log.Warn("a source of the bulk remove rules could not be read",
			"environment", envID, "source", source, "error", err)
	}
	if st == nil {
		f.keepsUnread, f.stacksUnread = true, true
		unread("store", errNotWired)
		return f
	}
	var err error
	if f.keeps, err = (janitor.KeepStore{St: st}).List(ctx, envID); err != nil {
		f.keepsUnread = true
		unread("keeps", err)
	}
	list, err := stackops.Repo{Store: st}.Stacks(ctx, envID)
	if err != nil {
		f.stacksUnread = true
		unread("stacks", err)
	}
	for _, s := range list {
		if s.Target == stacks.TargetStandalone {
			f.stacks[s.Name] = bulkStack{ownership: stackops.OwnershipOf(s), stopped: s.Stopped}
		}
	}
	return f
}

// updating is f with the image updates of the environment as they are now added to it: whoever holds the operation
// lock, and the runs the store has as queued or running. The lock alone is not enough, since it is held in memory only:
// after a restart nothing holds it until recovery takes an interrupted run up, and that run's containers are still its
// way back. The lock is only read, never taken: a remove waits for nothing and holds nothing up (D-19).
func (f bulkFacts) updating(ctx context.Context, d ContainersDeps, envID string) bulkFacts {
	// The slices are clipped before they grow, so that targets judged side by side never write into one another's.
	if d.Locks != nil {
		if h, ok := d.Locks.Held(envID); ok {
			f.holders = append(slices.Clip(f.holders), h)
		}
	}
	// A read that failed is not tried again for the request: the answer is cannot_tell already, and it is logged.
	if f.runsUnread {
		return f
	}
	if d.Store == nil {
		f.runsUnread = true
		return f
	}
	runs, err := (updates.RunStore{Q: d.Store.RQ}).Running(ctx, envID)
	if err != nil {
		d.Log.Warn("a source of the bulk remove rules could not be read",
			"environment", envID, "source", "image updates", "error", err)
		f.runsUnread = true
		return f
	}
	f.runs = append(slices.Clip(f.runs), runs...)
	return f
}

// standaloneStack is the standalone TierPlan stack a container is confirmed as part of, from its compose project and
// the stack's own ID: a label anybody can set is not enough (T-07-146). A swarm task container is part of none here.
func (f bulkFacts) standaloneStack(labels map[string]string) (string, bulkStack, bool) {
	name := labels[labelProject]
	s, ok := f.stacks[name]
	if !ok || labels[swarmServiceIDLabel] != "" || !s.ownership.Claims(name, labels[stacks.LabelStackID]) {
		return "", bulkStack{}, false
	}
	return name, s, true
}

// rowFlags is what the containers list and the detail say of a container, so that the page can word a remove before it
// is sent: it is kept, it belongs to a standalone TierPlan stack that is stopped, or to one that is not, which after
// the remove needs a deploy and not a start (D-21). They only word it: a bulk remove reads everything again and decides
// for itself. All three are false when the keeps or the stacks could not be read.
func (f bulkFacts) rowFlags(nodeID, id string, labels map[string]string) (kept, stackStopped, stackNeedsDeploy bool) {
	if f.keepsUnread || f.stacksUnread {
		return false, false, false
	}
	kept = labels[stacks.LabelKeep] == "true" || janitor.IsKept(f.keeps, janitor.KindContainer, nodeID, id)
	_, s, ok := f.standaloneStack(labels)
	return kept, ok && s.stopped, ok && !s.stopped
}

// bulkSkip says whether a bulk remove leaves the container alone, and why. The rules are read in this order and the
// first that holds names the reason: kept (D-22), stack_stopped (D-21), update_in_progress (D-19). What the keeps, the
// stacks or the update runs would have said, when they could not be read, is cannot_tell at its place in that order.
func bulkSkip(f bulkFacts, nodeID string, own dockerx.ContainerOwnership) (code, detail string, skip bool) {
	switch {
	case own.Labels[stacks.LabelKeep] == "true":
		return codeKept, keptDetail, true
	case f.keepsUnread:
		return codeCannotTell, cannotTellDetail, true
	case janitor.IsKept(f.keeps, janitor.KindContainer, nodeID, own.ID):
		return codeKept, keptDetail, true
	case f.stacksUnread:
		return codeCannotTell, cannotTellDetail, true
	}
	// Start cannot make a removed container again, so a stopped stack keeps its own. So does one whose stop is
	// running: it is marked stopped only when the whole stop has ended.
	if name, s, ok := f.standaloneStack(own.Labels); ok {
		if s.stopped {
			return codeStackStopped, "Stack " + name + " is stopped and Start needs this container.", true
		}
		if slices.ContainsFunc(f.holders, func(h stackops.Holder) bool { return h.Kind == stackops.LifecycleStop && h.StackName == name }) {
			return codeStackStopped, "Stack " + name + " is being stopped and Start needs this container.", true
		}
	}
	if slices.ContainsFunc(f.holders, func(h stackops.Holder) bool { return heldByLock(h, own.Name) }) ||
		slices.ContainsFunc(f.runs, func(r updates.Run) bool { return heldByRun(r, own) }) {
		return codeUpdateInProgress, updateInProgressDetail, true
	}
	if f.runsUnread {
		return codeCannotTell, cannotTellDetail, true
	}
	return "", "", false
}

// ofSwap reports whether a container of this name can be part of an update of the workload: one of the two marked
// names of a swap, the old container that is the way back and the replacement, or the workload's own name, which the
// container still has while the update has stopped it and not yet renamed it.
func ofSwap(name, workload string) bool {
	return strings.Contains(name, updates.OldNameMark) || strings.Contains(name, updates.NewNameMark) ||
		(name != "" && name == workload)
}

// heldByLock reports whether the holder of the lock is an image update the container of this name can be part of. An
// update of several workloads names none, so the lock alone shows only the two marked names while one of them runs.
func heldByLock(h stackops.Holder, name string) bool {
	return h.Kind == stackops.HolderKindImageUpdate && ofSwap(name, h.Workload)
}

// heldByRun reports whether the container can be part of an unfinished image update: by its name, or by its ID, which
// the run records before it stops the container. Only a container update's workload ID is a container's. An update of
// several workloads has a run for each, which names its workload from the moment it is queued.
func heldByRun(r updates.Run, own dockerx.ContainerOwnership) bool {
	return ofSwap(own.Name, r.Workload) || own.ID == r.OldContainer || (r.Kind == containerTargetType && own.ID == r.WorkloadID)
}

// runsNow reads the container once more and reports whether it runs. A read that fails says no, so that the engine's
// refusal is answered as it came.
func runsNow(ctx context.Context, d ContainersDeps, envID, nodeID, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	var own dockerx.ContainerOwnership
	err := d.Aggregator.OnNode(ctx, envID, nodeID, func(c *dockerx.Client) error {
		var e error
		own, e = c.ContainerOwnership(ctx, id)
		return e
	})
	return err == nil && own.Running
}
