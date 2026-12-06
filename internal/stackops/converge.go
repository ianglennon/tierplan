// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
)

// The states of a swarm service's UpdateStatus and of a swarm task that convergence reads.
const (
	// UpdateNone is the state of a service with no UpdateStatus: never updated, or only scaled
	// (RESEARCH E9).
	UpdateNone = "none"

	updateUpdating        = "updating"
	updatePaused          = "paused"
	updateRollbackStarted = "rollback_started"
	updateRollbackPaused  = "rollback_paused"
	updateRollbackDone    = "rollback_completed"

	// The states a task is read in.
	TaskRunning   = "running"
	TaskFailed    = "failed"
	TaskRejected  = "rejected"
	taskPreparing = "preparing"
	taskComplete  = "complete"
	taskNew       = "new"

	modeReplicated = "replicated"
)

// PollInterval is how often a deploy reads a service while it waits for it to settle, and how often
// the console's task rows refresh (D-13).
const PollInterval = 2 * time.Second

// exhaustedReads is how many reads in a row must find a service exhausted before the wait gives up on
// it. The swarm adds a task to a dead slot when the service is written again (a redeploy of an
// unchanged spec, a Start), and the first read after the write can come before it does.
const exhaustedReads = 2

// NewTaskHold is how long a task the swarm means to run may stay new before the wait asks whether the
// networks of its service have room. The allocator retries an address every few seconds, so a task new
// this long is held, not slow.
const NewTaskHold = 15 * time.Second

// SettleHold is how long a service's running tasks must keep running before the wait takes it as
// settled, as docker service create's own 5 s monitor does. A task whose command exits at once reads
// running for a moment first, and a read in that moment is no proof it runs. A task the swarm says
// has run this long by its own clock settles at once, so an unchanged redeploy does not wait; any
// other must read running, the same tasks, for this long by the wait's clock.
const SettleHold = 5 * time.Second

// maxPollErrors and ReadFailureSpan are when a wait gives up on reads that fail: once reads have failed
// at least maxPollErrors times in a row and for at least ReadFailureSpan on the wait's clock. A swarm
// whose leader is lost answers no read until it elects another, which takes ten seconds or more with
// swarm's Raft defaults (an election timeout of ten one-second ticks), longer on a loaded host; a wait
// that gave up within a few polls failed deploys that were converging. One whose managers stay
// unreachable still should not make a deploy wait out its whole timeout to say so.
const (
	maxPollErrors   = 3
	ReadFailureSpan = 30 * time.Second
)

// readFailures counts the reads in a row that failed and when the first of them was made.
type readFailures struct {
	n     int
	since time.Time
}

// failed records a failed read made at now and reports whether the wait is to give up.
func (f *readFailures) failed(now time.Time) bool {
	if f.n == 0 {
		f.since = now
	}
	f.n++
	return f.n >= maxPollErrors && now.Sub(f.since) >= ReadFailureSpan
}

// ok records a read that succeeded.
func (f *readFailures) ok() { f.n = 0 }

var (
	// ErrConvergeTimeout means the service had not settled when the timeout passed. Docker may still
	// finish it.
	ErrConvergeTimeout = errors.New("stackops: the service did not settle in time")
	// ErrUpdateStopped means the swarm paused the update of the service or rolled it back.
	ErrUpdateStopped = errors.New("stackops: the swarm stopped the service's update")
	// ErrTasksExhausted means every task of the service on its current template ended and the swarm will
	// not start another by itself: the restart policy is used up, or it says never to restart.
	ErrTasksExhausted = errors.New("stackops: the swarm will not start the service's tasks again")
	// ErrNetworkFull means a task the swarm means to run has been held new and a network of the service
	// has a subnet with no free address.
	ErrNetworkFull = errors.New("stackops: a network of the service has no free addresses")
)

// NetworkFull is a network of a service whose subnet has no free address, by the network's name and the
// subnet's prefix.
type NetworkFull struct{ Network, Subnet string }

// NetworkFullError is how the wait ends when a network of the service is full.
type NetworkFullError struct{ NetworkFull }

func (e *NetworkFullError) Error() string {
	return ErrNetworkFull.Error() + ": " + e.Network + " " + e.Subnet
}

func (e *NetworkFullError) Unwrap() error { return ErrNetworkFull }

// Convergence is how far a service has got toward running the spec it has. It is the counting of the
// service rollout endpoint (Phase 6), moved here so a deploy waits on exactly what the page shows.
type Convergence struct {
	// Running counts the tasks the swarm wants running that run, on the service's current task
	// template: the new version after an update, the earlier one after a rollback. Desired counts the
	// tasks the swarm wants running.
	Running, Desired int
	// Want is how many tasks must run for the service to be settled: its replica count when it is
	// replicated (the tasks of a service just written may not all exist yet), else Desired, plus for a
	// global service, when a placement-only change is being read, the nodes that will get a task and have
	// none yet (nodesWithoutATask).
	Want int
	// Mode is the service's mode: replicated, global, replicated-job or global-job.
	Mode string
	// State is the UpdateStatus state, UpdateNone when the service has none. Message is the swarm's
	// own words about the update. Both are Docker's text: a caller that shows them cleans them.
	State, Message string
	// Err is the error text of the newest failed or rejected task, Docker's free text.
	Err string
	// Live counts the slots (replicated, keyed by TaskRow.Slot) or nodes (any other mode, keyed by NodeID)
	// that hold a task the swarm still means to run: one desired in a state up to running, a restart in its
	// delay (desired ready) included. For a replicated service this includes a slot numbered above Want,
	// because the swarm scales down by node balance and not by slot number, so a settled service may run
	// slot 3 of 2. A slot being scaled away is desired remove and is not live.
	Live int
	// Dead counts the slots or nodes that hold no such task and whose newest task on the current template
	// ended failed, rejected or complete: the swarm will not start another task there by itself. For a
	// replicated service it counts only slots numbered up to Want. When it answers a write, the swarm fills
	// the lowest free slot numbers and deletes the tasks of the dead slots it does not refill, so a dead slot
	// above Want is left from before the write and decides nothing.
	Dead int
	// DeadErr is the swarm's words about the newest of those dead tasks, its Err, else its Message. It is
	// Docker's text: a caller that shows it cleans it.
	DeadErr string
	// Waiting lists the IDs of the tasks on the current template that the swarm means to run and that are
	// still new, in row order: the allocator has not given them their addresses.
	Waiting []string
	// Stopping is true when some task of the service that the swarm does not mean to run is in a state
	// from pending to running. It holds an address that may come free. A task still new holds none.
	Stopping bool
	// Held counts the Waiting tasks that have been new for NewTaskHold or longer, by the clock of the wait
	// that read them. WaitConverged sets it; Progress leaves it 0.
	Held int
	// Pulling is true while a task on the current template is preparing, which is where the swarm
	// pulls the image.
	Pulling bool
	// Runners maps the ID of each task Running counts to when the swarm saw it reach running, by the
	// engine's clock; zero when the engine did not say.
	Runners map[string]time.Time
	// update is the status this was read from, to tell a stale one from a new one.
	update *dockerx.ServiceUpdateStatus
	// current holds the IDs of the tasks RunsTemplate counted as on the current template.
	current map[string]bool
}

// Current reports whether Progress counted the task as running the service's current version, by
// RunsTemplate. A task Progress did not read is not current.
func (c Convergence) Current(r dockerx.TaskRow) bool { return c.current[r.ID] }

// RunsTemplate reports whether a task runs the service's current version, the one rule every reader of
// the question uses. A task whose spec hash equals the template's does. So does a task that differs from
// the template only in its Placement, when the swarm means to run it and its node satisfies the
// template's constraints: swarmkit does not replace such a task (IsTaskDirty returns false when
// IsTaskDirtyPlacementConstraintsOnly holds and nodeMatches does). IsTaskDirtyPlacementConstraintsOnly
// sets the whole Placement aside, constraints, preferences, max replicas and platforms alike, and
// nodeMatches checks the node against the constraints only, not the platforms; a node that is not
// there is no match.
//
// The node check is needed, and the desired state alone is not enough: the controlapi resets the
// UpdateStatus on a write and the updater acts later, so in between a task that is about to be moved
// is still desired running and carries no update status. The check is envs.NodeMatches, which answers as
// swarmkit does, including for constraints that do not parse: the swarm logs the error and matches every
// node, so it keeps the task and so does this.
func RunsTemplate(detail dockerx.ServiceDetail, r dockerx.TaskRow, nodes []dockerx.NodeRow) bool {
	if detail.TemplateHash != "" && r.SpecHash == detail.TemplateHash {
		return true
	}
	if !placementOnly(detail, r) {
		return false
	}
	for _, n := range nodes {
		if n.ID != r.NodeID {
			continue
		}
		return envs.NodeMatches(detail.Constraints, envs.NodeFactsOf(n))
	}
	return false
}

// placementOnly reports whether a task the swarm means to run differs from the template, in its hashes,
// by its Placement alone.
func placementOnly(detail dockerx.ServiceDetail, r dockerx.TaskRow) bool {
	return wantsToRun(r.DesiredState) && detail.PlacementFreeHash != "" &&
		r.PlacementFreeHash == detail.PlacementFreeHash && r.SpecHash != detail.TemplateHash
}

// NeedsNodes reports whether RunsTemplate would need the nodes to answer for some row: a row the swarm
// means to run that differs from the template only in its placement. A caller reads the nodes only then.
func NeedsNodes(detail dockerx.ServiceDetail, rows []dockerx.TaskRow) bool {
	for _, r := range rows {
		if placementOnly(detail, r) {
			return true
		}
	}
	return false
}

// ReadForProgress reads what Progress counts from: the service's inspect, its tasks (newest first) and, only
// when NeedsNodes says some task needs them, the swarm's nodes (nil otherwise, so an ordinary read makes no
// node call). Every reader that feeds Progress goes through it, so none can forget the nodes and bring back a
// wait on a task the swarm will never replace. ctx bounds all the calls; c must be a manager's client, as
// Clusters.ClusterRead gives.
func ReadForProgress(ctx context.Context, c *dockerx.Client, serviceID string) (detail dockerx.ServiceDetail, rows []dockerx.TaskRow, nodes []dockerx.NodeRow, err error) {
	if detail, _, err = c.ServiceInspect(ctx, serviceID); err != nil {
		return detail, nil, nil, err
	}
	if rows, err = c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{detail.ID}}); err != nil {
		return detail, nil, nil, err
	}
	if NeedsNodes(detail, rows) {
		if nodes, err = c.SwarmNodes(ctx); err != nil {
			return detail, rows, nil, err
		}
	}
	return detail, rows, nodes, nil
}

// Progress counts how far a service has got from its inspect, its tasks (newest first) and the nodes
// RunsTemplate needs (see NeedsNodes; nil when it does not).
func Progress(detail dockerx.ServiceDetail, rows []dockerx.TaskRow, nodes []dockerx.NodeRow) Convergence {
	c := Convergence{State: UpdateNone, Mode: detail.Mode}
	onTemplate := make([]bool, len(rows))
	for i, r := range rows {
		if onTemplate[i] = RunsTemplate(detail, r, nodes); onTemplate[i] {
			if c.current == nil {
				c.current = map[string]bool{}
			}
			c.current[r.ID] = true
		}
	}
	if u := detail.UpdateStatus; u != nil && u.State != "" {
		c.State, c.Message, c.update = u.State, u.Message, u
	}
	latestSeen := false
	for i, r := range rows {
		if r.DesiredState == TaskRunning {
			c.Desired++
			current := onTemplate[i]
			if r.State == TaskRunning && current {
				c.Running++
				if c.Runners == nil {
					c.Runners = map[string]time.Time{}
				}
				c.Runners[r.ID] = r.StateSince
			}
			if r.State == taskPreparing && current {
				c.Pulling = true
			}
		}
		if !latestSeen && (r.State == TaskFailed || r.State == TaskRejected) {
			latestSeen = true
			c.Err = r.Err
		}
	}
	c.Want = c.Desired
	if detail.Mode == modeReplicated {
		c.Want = int(min(detail.Replicas, math.MaxInt32))
	} else if nodes != nil && NeedsNodes(detail, rows) {
		c.Want += nodesWithoutATask(detail, rows, nodes)
	}
	c.countSlots(detail, rows, onTemplate)
	c.findWaiting(rows, onTemplate)
	return c
}

// nodesWithoutATask counts the nodes the global orchestrator will add a task on that have none yet. A placement-only
// change that widens the nodes a global service may use (a constraint removed) keeps every task it has, and
// the orchestrator adds the new tasks a moment after the write, so a read before that finds every task it
// has running and nothing more to wait for. The orchestrator adds a task on each node it knows of (not
// drained, not down) that meets the constraints and is not paused; a node that is not ready cannot run one,
// so only active, ready nodes count. A node with any task of the service, whatever its state, is left out:
// the orchestrator leaves a slot whose restart policy is used up alone, and counting such a node would stop
// a service with one failed node from ever settling. The cost is that a node that once ran the service and
// then lost its task to a constraint is not expected back until its task is read.
func nodesWithoutATask(detail dockerx.ServiceDetail, rows []dockerx.TaskRow, nodes []dockerx.NodeRow) int {
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		have[r.NodeID] = true
	}
	n := 0
	for _, node := range nodes {
		if have[node.ID] || node.Availability != "active" || node.State != "ready" {
			continue
		}
		if envs.NodeMatches(detail.Constraints, envs.NodeFactsOf(node)) {
			n++
		}
	}
	return n
}

// findWaiting sets Waiting and Stopping from the rows.
func (c *Convergence) findWaiting(rows []dockerx.TaskRow, onTemplate []bool) {
	for i, r := range rows {
		switch {
		case wantsToRun(r.DesiredState):
			if r.State == taskNew && onTemplate[i] {
				c.Waiting = append(c.Waiting, r.ID)
			}
		case holdsAddress(r.State):
			c.Stopping = true
		}
	}
}

// holdsAddress reports whether a task in this state has been given its addresses and has not let them go:
// any state from pending to running. A task still new has none.
func holdsAddress(state string) bool {
	switch state {
	case "pending", "assigned", "accepted", taskPreparing, "ready", "starting", TaskRunning:
		return true
	}
	return false
}

// slotFacts is what the rows of one slot (replicated) or one node (any other mode) say.
type slotFacts struct {
	live bool
	// beyond is true for a replicated slot numbered above Want, one the spec no longer asks for.
	beyond bool
	// newest is the index in rows of the slot's newest task on the current template, -1 when it has none.
	newest int
}

// countSlots sets Live, Dead and DeadErr from the rows, newest first. Only a task on the current template
// can make a slot dead, so an earlier version's failures and a service with no task yet are never counted.
// For a replicated service a dead slot numbered above Want is not counted either (WR-01): the swarm fills the
// lowest free slot numbers and deletes the dead slots it does not refill, so such a slot is left from before
// the write. Live is deliberately not filtered the same way, because the swarm scales down by node balance
// and a live slot above Want is a real slot toward Want. The accepted trade-off: a slot above Want that a
// scale-down kept and that then dies alone is not counted, so that shape ends at the converge timeout and
// not as exhausted. One snapshot of the slots cannot tell it from the stale slot.
//
// onTemplate says per row whether RunsTemplate counted it. A task the swarm no longer means to run is
// on the template only by its full hash, so a failed task kept through a placement-only update does not
// make its slot dead, as a task of an earlier version never did.
func (c *Convergence) countSlots(detail dockerx.ServiceDetail, rows []dockerx.TaskRow, onTemplate []bool) {
	slots := map[string]*slotFacts{}
	for i, r := range rows {
		key := r.NodeID
		if detail.Mode == modeReplicated {
			key = strconv.Itoa(r.Slot)
		}
		f := slots[key]
		if f == nil {
			f = &slotFacts{newest: -1, beyond: detail.Mode == modeReplicated && r.Slot > c.Want}
			slots[key] = f
		}
		if wantsToRun(r.DesiredState) {
			f.live = true
		}
		if f.newest < 0 && onTemplate[i] {
			f.newest = i
		}
	}
	deadAt := -1
	for _, f := range slots {
		if f.live {
			c.Live++
			continue
		}
		if f.beyond || f.newest < 0 {
			continue
		}
		switch rows[f.newest].State {
		case TaskFailed, TaskRejected, taskComplete:
			c.Dead++
			if deadAt < 0 || f.newest < deadAt {
				deadAt = f.newest
			}
		}
	}
	if deadAt >= 0 {
		c.DeadErr = firstWords(rows[deadAt].Err, rows[deadAt].Message)
	}
}

// wantsToRun reports whether a desired state is one at or before running: the swarm means the task to
// run, or to start. A replacement in its restart delay is desired ready.
func wantsToRun(desired string) bool {
	switch desired {
	case "new", "allocated", "pending", "assigned", "accepted", taskPreparing, "ready", "starting", TaskRunning:
		return true
	}
	return false
}

// IgnoringUpdate returns c as if the service had no update status when the status it has is
// the very one prior was read as before the deploy wrote the service: a paused or rolled-back
// update of an earlier deploy is not this deploy's. A status that differs in its state or its
// times is a new one.
func (c Convergence) IgnoringUpdate(prior *dockerx.ServiceUpdateStatus) Convergence {
	u := c.update
	if prior == nil || u == nil || u.State != prior.State || !u.StartedAt.Equal(prior.StartedAt) || !u.CompletedAt.Equal(prior.CompletedAt) {
		return c
	}
	c.State, c.Message, c.update = UpdateNone, "", nil
	return c
}

// Updating reports whether the swarm is still rolling an update or a rollback out.
func (c Convergence) Updating() bool {
	return c.State == updateUpdating || c.State == updateRollbackStarted
}

// Stopped reports whether the swarm paused the update or rolled it back: the service will not
// settle on this spec by itself.
func (c Convergence) Stopped() bool {
	return c.State == updatePaused || c.State == updateRollbackPaused || c.State == updateRollbackDone
}

// Exhausted reports whether the service can never settle because the swarm will not start its tasks
// again: some slot within the replica count is dead, an update is not still rolling out, and the live slots are fewer than a
// replicated service's replica count, or, for a global service, no node is live. A global service with
// one dead node and the rest running is not stuck: its Want is Desired, so it settles, and it is not
// exhausted. A service with no task yet has no dead slot and is never exhausted.
func (c Convergence) Exhausted() bool {
	if c.Updating() || c.Dead == 0 {
		return false
	}
	if c.Mode == modeReplicated {
		return c.Live < c.Want
	}
	return c.Live == 0
}

// Settled reports whether the service runs what its spec says: every task it wants runs on the
// current template and no update is still rolling out. A global service with no task yet has not
// settled, because its tasks are made after the write; a replicated one scaled to zero has when
// its old tasks are gone.
func (c Convergence) Settled() bool {
	if c.Updating() || c.Stopped() || c.Exhausted() {
		return false
	}
	if c.Mode == modeReplicated {
		if c.Want == 0 {
			return c.Desired == 0
		}
		return c.Running >= c.Want
	}
	return c.Want > 0 && c.Running >= c.Want
}

// WaitConverged polls a service until it has settled for SettleHold (see steadyRunners) and returns nil, until the swarm stops its
// update (ErrUpdateStopped), until the service is exhausted on exhaustedReads reads in a row
// (ErrTasksExhausted), until full names a full network (a NetworkFullError), until timeout has passed
// on clock (ErrConvergeTimeout), until ctx ends (its error), or until reads have kept failing (the last
// error; see ReadFailureSpan). poll reads the service and its tasks; on, when not nil, is called
// with every read that succeeded, so the caller can show it. The first read is made at once and the next
// every PollInterval of clock. It writes nothing.
//
// full, when not nil, is asked on a read where some task the swarm means to run has been new for
// NewTaskHold by clock and no task that holds an address is stopping, because that address may come
// free. It answers the network of the service that has no free address, nil when there is none. An
// update rolling out does not stop the question: a start-first update into a full network stays
// updating for ever. A failed answer is ignored and the next read asks again.
func WaitConverged(ctx context.Context, clock Clock, timeout time.Duration,
	poll func(context.Context) (Convergence, []dockerx.TaskRow, error),
	full func(context.Context) (*NetworkFull, error), on func(Convergence, []dockerx.TaskRow)) error {
	deadline := clock.Now().Add(timeout)
	var failures readFailures
	exhausted := 0
	// firstNew is when this wait first read each task that is still waiting for an address.
	firstNew := map[string]time.Time{}
	// settledAt is when this wait first read the service settled on the runners of settledOn; nil
	// settledOn means the last read did not find it settled.
	var (
		settledAt time.Time
		settledOn map[string]time.Time
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, rows, err := poll(ctx)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if failures.failed(clock.Now()) {
				return err
			}
		default:
			failures.ok()
			c.Held = holdTasks(firstNew, c.Waiting, clock.Now())
			if on != nil {
				on(c, rows)
			}
			if c.Stopped() {
				return ErrUpdateStopped
			}
			if c.Exhausted() {
				exhausted++
			} else {
				exhausted = 0
			}
			if exhausted >= exhaustedReads {
				return ErrTasksExhausted
			}
			if !c.Settled() {
				settledOn = nil
			} else {
				now := clock.Now()
				if settledOn == nil || !sameRunners(settledOn, c.Runners) {
					settledAt, settledOn = now, maps0time(c.Runners)
				}
				if steadyRunners(c.Runners, now) || now.Sub(settledAt) >= SettleHold {
					return nil
				}
			}
			if c.Held > 0 && !c.Stopping && full != nil {
				nf, ferr := full(ctx)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if ferr == nil && nf != nil {
					return &NetworkFullError{NetworkFull: *nf}
				}
			}
		}
		if !clock.Now().Before(deadline) {
			return ErrConvergeTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-clock.After(PollInterval):
		}
	}
}

// steadyRunners reports whether every running task has been running for SettleHold by the time the
// swarm gave for it, measured against now. A task with no time is taken as steady: the engine said
// nothing to doubt it. An engine clock behind the wait's makes a task look older than it is, which only
// returns to taking one read as proof; one ahead makes it look younger, and the wait's own hold covers it.
func steadyRunners(runners map[string]time.Time, now time.Time) bool {
	for _, since := range runners {
		if !since.IsZero() && now.Sub(since) < SettleHold {
			return false
		}
	}
	return true
}

// sameRunners reports whether two reads found the same tasks running.
func sameRunners(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for id := range a {
		if _, ok := b[id]; !ok {
			return false
		}
	}
	return true
}

// maps0time copies runners, never nil, so a settled read with no task (a service scaled to zero) is
// told from no settled read.
func maps0time(runners map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(runners))
	for id, since := range runners {
		out[id] = since
	}
	return out
}

// holdTasks records when each waiting task was first read, forgets the tasks that are no longer waiting
// (a task that left new starts its hold again if it returns), and counts those new for NewTaskHold by now.
func holdTasks(firstNew map[string]time.Time, waiting []string, now time.Time) int {
	seen := make(map[string]struct{}, len(waiting))
	held := 0
	for _, id := range waiting {
		seen[id] = struct{}{}
		at, ok := firstNew[id]
		if !ok {
			at = now
			firstNew[id] = at
		}
		if now.Sub(at) >= NewTaskHold {
			held++
		}
	}
	for id := range firstNew {
		if _, ok := seen[id]; !ok {
			delete(firstNew, id)
		}
	}
	return held
}
