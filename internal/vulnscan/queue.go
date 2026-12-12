// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"maps"
	"slices"
	"sync"
)

var (
	// ErrNoTarget is returned by Add for a request whose target names no content.
	ErrNoTarget = errors.New("vulnscan: the request names no content")
	// ErrBadRequest is returned by Add for a request with no scope, a priority out
	// of range, a mode the queue does not know or a re-match that names no key.
	ErrBadRequest = errors.New("vulnscan: malformed queue request")
)

// ItemID identifies one queue item: the content and the scope its result will have.
type ItemID struct {
	Content string
	Scope   Scope
}

// EventKind is the kind of an Event.
type EventKind string

const (
	// EventProgress carries a Progress.
	EventProgress EventKind = "progress"
	// EventOutcome carries an Outcome and ends the waiter's interest in the item.
	EventOutcome EventKind = "outcome"
)

// Progress is where an item is, as the agent reports it. QueuePosition is never
// negative.
type Progress struct {
	State         string
	QueuePosition int
	Bytes         int64
	// NodeID is the node the item runs on, as WriteOnNode takes it: the assignment's node. It is empty while the item is
	// queued, and for a progress frame sent before the item was placed.
	NodeID string
}

// Outcome is how an item ended: a state ("scanned", "up_to_date", "failed",
// "skipped", "unscannable", "cancelled") and a code and detail for the ones that
// are not a success. Stored is true when the item stored a result; Key is the last
// key it stored and Keys every key it stored (more than one for an item whose
// content key was not known, when its holders' images share layers and differ in
// config).
type Outcome struct {
	State  string
	Code   string
	Detail string
	Stored bool
	Key    *Key
	Keys   []Key
}

// Event is what the scan service sends to a Waiter. The queue never sends one: it
// returns waiters to its caller, who does.
type Event struct {
	Kind     EventKind
	Progress Progress
	Outcome  Outcome
}

// Waiter is one party that wants the item's result: an on-demand job's item or a
// periodic pass. EnvID is the environment it acts for.
type Waiter struct {
	ID    uint64
	EnvID string
	// Notify receives the item's events. The queue does not call it.
	Notify func(Event)
}

// Request asks the queue for one scan or rematch.
type Request struct {
	Target   Target
	Scope    Scope
	EnvID    string
	Priority Priority
	Mode     Mode
	// Force asks for a full scan even when a current result exists (D-03a).
	Force  bool
	Waiter Waiter
}

// Assignment is the planner's choice of holder for an item.
type Assignment struct {
	AgentID  string
	EnvID    string
	NodeID   string
	Image    string
	Platform string
	// AgentCap is the concurrency the agent reports in Facts.Scan. Zero reads as 1.
	AgentCap int
	// Expected is the key the report must name, when the planner already knew it.
	Expected *Key
}

// Decision is the planner's answer for one item.
type Decision struct {
	// Assign places the item on a holder now.
	Assign *Assignment
	// Drop, when not empty, ends the item for the reason it gives.
	Drop string
	// Wait says the item cannot be placed yet and stays queued.
	Wait bool
	// OfferDB lists agents that need a DB push before a rematch can go to them. The
	// planner acts on it itself; the queue only leaves the item queued.
	OfferDB []string
	// AwaitMirror says a full scan waits for the mirror's first DB, which is on its way (a fetch is running or the
	// schema was never checked). The service bounds that wait with FirstFetchWait.
	AwaitMirror bool
}

// Item is one piece of queued work. Next passes the planner a copy, so reading its
// fields races with nothing; the queue's own item is never exposed.
type Item struct {
	ID       ItemID
	Target   Target
	Scope    Scope
	Priority Priority
	Mode     Mode
	// Force asks for a full scan whatever the stored result says.
	Force bool
	// Attempts counts the tries that ended with the agent gone (D-14).
	Attempts int
	// Exclude holds the agents that lost this item mid-scan: the planner does not
	// pick them again, and the queue refuses an assignment to one.
	Exclude map[string]bool

	waiters []Waiter
	// followUps are the requests that joined a running re-match and want a full scan (D-11, D-03a): a re-match
	// that is already on an agent cannot become one, so these wait for it to end and are then queued as a scan.
	// Each carries its waiter, which is not among waiters.
	followUps []Request
	seq       uint64
	running   *Assignment
	// joined counts the requests that joined the item while it waited. Next compares it before and after the
	// planner ran, to tell that the decision was made without a waiter that came in meanwhile.
	joined uint64
}

// Load is how much work is in flight, for the planner to rank holders by.
type Load struct {
	PerAgent        map[string]int
	PerEnv          map[string]int
	Global          int
	Rematch         int
	RematchPerAgent map[string]int
}

// Step is what Next returns: an item it placed on a holder (Assignment), or an item
// the planner dropped (Dropped, the reason). Waiters are the item's waiters at that
// moment, for the caller to tell.
type Step struct {
	ID         ItemID
	Assignment Assignment
	Dropped    string
	Waiters    []Waiter
	// Item is a copy of the item as it was when it started or was dropped (Attempts,
	// Target, Mode, Exclude and waiters included).
	Item *Item
}

// Caps are the concurrency limits the queue enforces in Next (D-13, D-10). The
// per-agent limit is not here: it is the AgentCap each assignment carries.
type Caps struct {
	// Env is how many items may run in one environment.
	Env int
	// Global is how many items may run at once, rematches included.
	Global int
	// RematchGlobal is how many rematches may run at once.
	RematchGlobal int
}

// Bounds of every cap (D-13).
const (
	MinCap = 1
	MaxCap = 16
)

// DefaultCaps are the caps before a setting says otherwise: 2 per environment,
// 4 overall and 2 rematches (D-13, D-10).
func DefaultCaps() Caps { return Caps{Env: 2, Global: 4, RematchGlobal: 2} }

// ItemView is the read-only view of an item that Snapshot returns.
type ItemView struct {
	Target   Target
	Scope    Scope
	Priority Priority
	Mode     Mode
	// State is ViewQueued or ViewScanning.
	State string
	// AgentID is the agent a scanning item runs on, empty while queued.
	AgentID string
}

// States of an ItemView.
const (
	ViewQueued   = "queued"
	ViewScanning = "scanning"
)

func clampCap(n int) int { return min(max(n, MinCap), MaxCap) }

func clampCaps(c Caps) Caps {
	return Caps{Env: clampCap(c.Env), Global: clampCap(c.Global), RematchGlobal: clampCap(c.RematchGlobal)}
}

// clone is a copy of the item that shares nothing with it.
func (it *Item) clone() *Item {
	cp := *it
	cp.Exclude = maps.Clone(it.Exclude)
	cp.waiters = slices.Clone(it.waiters)
	cp.followUps = slices.Clone(it.followUps)
	if it.running != nil {
		a := *it.running
		cp.running = &a
	}
	return &cp
}

// WaiterCount is how many waiters the item has.
func (it *Item) WaiterCount() int { return len(it.waiters) }

// Envs lists the environments that have a waiter on the item, sorted.
func (it *Item) Envs() []string {
	var envs []string
	for _, w := range it.waiters {
		if !slices.Contains(envs, w.EnvID) {
			envs = append(envs, w.EnvID)
		}
	}
	slices.Sort(envs)
	return envs
}

// Queue is the in-memory scan queue: single flight per (content, scope), served by
// priority and then arrival, under per-agent, per-environment and global caps. It
// holds no database handle and persists nothing, so a restart leaves nothing queued
// or scanning (D-14). All its methods are safe for concurrent use.
type Queue struct {
	mu    sync.Mutex
	items map[ItemID]*Item
	seq   uint64
	wid   uint64
	caps  Caps
}

// NewQueue returns an empty queue with the given caps, each clamped to MinCap..MaxCap.
func NewQueue(caps Caps) *Queue {
	return &Queue{items: map[ItemID]*Item{}, caps: clampCaps(caps)}
}

// SetCaps replaces the caps, each clamped to MinCap..MaxCap. Items already running
// are not touched: a lowered cap only holds back the next assignments.
func (q *Queue) SetCaps(caps Caps) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.caps = clampCaps(caps)
}

// Caps returns the caps in force.
func (q *Queue) Caps() Caps {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.caps
}

// Has reports whether the queue holds the item, waiting or running.
func (q *Queue) Has(id ItemID) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.items[id]
	return ok
}

// Len is how many items the queue holds, waiting or running.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Add queues a request, or attaches its waiter to the item already queued for the
// same content and scope (single flight, D-13). Attaching to a waiting item may
// raise its priority, never lower it, and a full scan or a force turns a rematch
// item into one that scans; the item keeps the place it first got within its
// priority. Attaching to a running item only adds the waiter, except that a full scan or a force joining a
// running rematch cannot be served by it: that request is kept with the item and handed back by Finish (or applied
// by Requeue), so the full scan still happens (D-11, D-03a). A zero Waiter.ID is given the next number; a caller
// that will Remove its waiter sets its own.
func (q *Queue) Add(req Request) (ItemID, error) {
	content := req.Target.Content()
	switch {
	case content == "":
		return ItemID{}, ErrNoTarget
	case req.Scope == "":
		return ItemID{}, ErrBadRequest
	case req.Priority < PriorityRematch || req.Priority > PriorityGate:
		return ItemID{}, ErrBadRequest
	}
	if req.Mode == "" {
		req.Mode = ModeScan
	}
	if req.Mode != ModeScan && req.Mode != ModeRematch {
		return ItemID{}, ErrBadRequest
	}
	if req.Target.Key != nil {
		if err := req.Target.Key.Valid(); err != nil {
			return ItemID{}, err
		}
	}
	if req.Mode == ModeRematch && req.Target.Key == nil {
		// A re-match is of a stored result, which has a key: with none the item would run as a full scan that
		// Ingest then refuses as a bad report from an honest agent.
		return ItemID{}, ErrBadRequest
	}
	id := ItemID{Content: content, Scope: req.Scope}

	q.mu.Lock()
	defer q.mu.Unlock()
	w := req.Waiter
	if w.EnvID == "" {
		w.EnvID = req.EnvID
	}
	if w.ID == 0 {
		q.wid++
		w.ID = q.wid
	}
	it, ok := q.items[id]
	switch {
	case ok && it.running != nil && it.Mode == ModeRematch && (req.Mode == ModeScan || req.Force):
		req.Waiter = w
		it.followUps = append(it.followUps, req)
		return id, nil
	case !ok:
		q.seq++
		it = &Item{ID: id, Target: req.Target, Scope: req.Scope, Priority: req.Priority, Mode: req.Mode, Force: req.Force, Exclude: map[string]bool{}, seq: q.seq}
		q.items[id] = it
	case it.running == nil:
		it.joined++
		it.Priority = max(it.Priority, req.Priority)
		if req.Mode == ModeScan {
			it.Mode = ModeScan
		}
		it.Force = it.Force || req.Force
	}
	it.waiters = append(it.waiters, w)
	return id, nil
}

// Remove takes one waiter off an item. It returns true when that left a waiting item
// with no waiter and so dropped it. A running item stays until Done whatever happens
// to its waiters: the scan finishes and its result is stored (D-20).
func (q *Queue) Remove(id ItemID, waiterID uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok {
		return false
	}
	if j := slices.IndexFunc(it.followUps, func(r Request) bool { return r.Waiter.ID == waiterID }); j >= 0 {
		it.followUps = slices.Delete(it.followUps, j, j+1)
		return false
	}
	_, dropped := q.removeWaiterLocked(it, waiterID)
	return dropped
}

// removeWaiterLocked takes one waiter off the item's waiters. It reports whether the waiter was there, and whether
// that left a waiting item with no waiter and so dropped it. The caller holds q.mu.
func (q *Queue) removeWaiterLocked(it *Item, waiterID uint64) (found, dropped bool) {
	i := slices.IndexFunc(it.waiters, func(w Waiter) bool { return w.ID == waiterID })
	if i < 0 {
		return false, false
	}
	it.waiters = slices.Delete(it.waiters, i, i+1)
	if it.running == nil && len(it.waiters) == 0 {
		delete(q.items, it.ID)
		return true, true
	}
	return true, false
}

// RemoveWaiting takes one waiter off an item, but only while the item is waiting, and reports whether it did. The
// look at the item and the removal are one step under the queue's lock, so the item cannot start in between. It
// takes nothing off an item that is running, whose scan finishes and whose waiters are told how it ended (D-20),
// nor off an item the queue no longer holds, or that does not hold the waiter any more: the item ended, was dropped
// or was cancelled for its environment, and whoever did that told the waiter. So false means the waiter is not on
// a waiting item, and, unless the caller took it off itself, an outcome has been sent to it or will be. An item left
// with no waiter is dropped, as Remove does.
func (q *Queue) RemoveWaiting(id ItemID, waiterID uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok || it.running != nil {
		return false
	}
	found, _ := q.removeWaiterLocked(it, waiterID)
	return found
}

// CancelEnv removes every waiter that acts for the environment, from waiting and
// running items alike, and returns them for the caller to tell. A waiting item left
// with no waiter is dropped; a running one stays until Done.
func (q *Queue) CancelEnv(envID string) []Waiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	var removed []Waiter
	for _, it := range q.orderedLocked(func(*Item) bool { return true }) {
		keptUps := it.followUps[:0:0]
		for _, r := range it.followUps {
			if r.Waiter.EnvID == envID {
				removed = append(removed, r.Waiter)
				continue
			}
			keptUps = append(keptUps, r)
		}
		it.followUps = keptUps
		kept := it.waiters[:0:0]
		for _, w := range it.waiters {
			if w.EnvID == envID {
				removed = append(removed, w)
				continue
			}
			kept = append(kept, w)
		}
		if len(kept) == len(it.waiters) {
			continue
		}
		it.waiters = kept
		if it.running == nil && len(kept) == 0 {
			delete(q.items, it.ID)
		}
	}
	return removed
}

// orderedLocked returns the items the predicate accepts, by priority (highest first)
// and then arrival. The caller holds q.mu.
func (q *Queue) orderedLocked(keep func(*Item) bool) []*Item {
	var out []*Item
	for _, it := range q.items {
		if keep(it) {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b *Item) int {
		if a.Priority != b.Priority {
			return int(b.Priority) - int(a.Priority)
		}
		switch {
		case a.seq < b.seq:
			return -1
		case a.seq > b.seq:
			return 1
		}
		return 0
	})
	return out
}

// loadLocked counts what is running. The caller holds q.mu. It is recomputed from the
// running items each time, so it cannot drift from them.
func (q *Queue) loadLocked() Load {
	l := Load{PerAgent: map[string]int{}, PerEnv: map[string]int{}, RematchPerAgent: map[string]int{}}
	for _, it := range q.items {
		a := it.running
		if a == nil {
			continue
		}
		l.PerAgent[a.AgentID]++
		l.PerEnv[a.EnvID]++
		l.Global++
		if it.Mode == ModeRematch {
			l.Rematch++
			l.RematchPerAgent[a.AgentID]++
		}
	}
	return l
}

// fitsLocked reports whether placing the item on the assignment keeps every cap (D-13,
// D-10): the agent's own concurrency (zero reads as one), the environment, the global
// cap and, for a rematch, the rematch cap and one rematch per agent. An agent in the
// item's Exclude set is refused. The caller holds q.mu.
func (q *Queue) fitsLocked(it *Item, a Assignment, l Load) bool {
	if a.AgentID == "" || it.Exclude[a.AgentID] {
		return false
	}
	agentCap := min(max(a.AgentCap, 1), MaxCap)
	if l.PerAgent[a.AgentID] >= agentCap || l.PerEnv[a.EnvID] >= q.caps.Env || l.Global >= q.caps.Global {
		return false
	}
	if it.Mode == ModeRematch && (l.Rematch >= q.caps.RematchGlobal || l.RematchPerAgent[a.AgentID] >= 1) {
		return false
	}
	return true
}

// Next offers the waiting items to try in order (priority, then arrival) and acts on
// the first decision that takes effect: a Drop ends the item, an Assign starts it. A
// Wait, an OfferDB, an assignment that would break a cap and an item that changed
// while try ran all leave the item queued and move on, so an item that cannot be
// placed now never blocks the ones behind it. An item changed while try ran is one
// that a request joined: the decision was made without that waiter's environment, so
// it is not applied, and the item is planned again on the next run. try runs without the queue's lock, on a
// copy of the item and of the load, and may call back into the queue; what it decided
// is checked again before it is applied. Next returns false when nothing was done.
func (q *Queue) Next(try func(*Item, Load) Decision) (Step, bool) {
	q.mu.Lock()
	var ids []ItemID
	for _, it := range q.orderedLocked(func(it *Item) bool { return it.running == nil }) {
		ids = append(ids, it.ID)
	}
	q.mu.Unlock()

	for _, id := range ids {
		q.mu.Lock()
		it, ok := q.items[id]
		if !ok || it.running != nil {
			q.mu.Unlock()
			continue
		}
		cp, load := it.clone(), q.loadLocked()
		q.mu.Unlock()

		d := try(cp, load)
		if d.Drop == "" && d.Assign == nil {
			continue
		}

		q.mu.Lock()
		it, ok = q.items[id]
		if !ok || it.running != nil || it.joined != cp.joined {
			q.mu.Unlock()
			continue
		}
		if d.Drop != "" {
			delete(q.items, id)
			st := Step{ID: id, Dropped: d.Drop, Waiters: slices.Clone(it.waiters), Item: it.clone()}
			q.mu.Unlock()
			return st, true
		}
		a := *d.Assign
		if !q.fitsLocked(it, a, q.loadLocked()) {
			q.mu.Unlock()
			continue
		}
		it.running = &a
		st := Step{ID: id, Assignment: a, Waiters: slices.Clone(it.waiters), Item: it.clone()}
		q.mu.Unlock()
		return st, true
	}
	return Step{}, false
}

// Done ends a running item, frees its slot and returns its waiters, those that
// joined while it ran included, for the caller to tell. It returns false for an item
// that is not running. A caller that serves the full scans that joined a running
// re-match uses Finish.
func (q *Queue) Done(id ItemID) ([]Waiter, bool) {
	ws, _, ok := q.Finish(id)
	return ws, ok
}

// Finish is Done that also returns the requests that joined the item while it ran as a
// re-match and asked for a full scan (D-11, D-03a). The caller tells the waiters the
// item's outcome and submits each follow-up again, which queues it as a scan. It
// returns false for an item that is not running.
func (q *Queue) Finish(id ItemID) ([]Waiter, []Request, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok || it.running == nil {
		return nil, nil, false
	}
	delete(q.items, id)
	return it.waiters, it.followUps, true
}

// Requeue puts a running item back in the queue and frees its slot, keeping every
// waiter and its place in line. count true adds one to Attempts (the agent went
// away); false leaves it (the agent was busy, the image was gone, or a hint group
// continues). A non-empty agent goes into the item's Exclude set; an empty one
// excludes nobody. It returns the item's Attempts and true. It returns false for an
// item that is not running, and for one whose waiters all left while it ran, which is
// dropped rather than put back: nobody is waiting for it any more.
func (q *Queue) Requeue(id ItemID, agent string, count bool) (int, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok || it.running == nil {
		return 0, false
	}
	it.running = nil
	if count {
		it.Attempts++
	}
	if agent != "" {
		it.Exclude[agent] = true
	}
	// An item waiting again takes the full scans that joined it while it ran as a re-match, as a request joining a
	// waiting item does.
	for _, r := range it.followUps {
		it.joined++
		it.Priority = max(it.Priority, r.Priority)
		it.Mode = ModeScan
		it.Force = it.Force || r.Force
		it.waiters = append(it.waiters, r.Waiter)
	}
	it.followUps = nil
	if len(it.waiters) == 0 {
		delete(q.items, id)
		return it.Attempts, false
	}
	return it.Attempts, true
}

// Snapshot lists the items that concern one environment, in service order: those with
// a waiter that acts for it and those running in it. A running item reads as scanning.
func (q *Queue) Snapshot(envID string) []ItemView {
	q.mu.Lock()
	defer q.mu.Unlock()
	concerns := func(it *Item) bool {
		if it.running != nil && it.running.EnvID == envID {
			return true
		}
		return slices.ContainsFunc(it.waiters, func(w Waiter) bool { return w.EnvID == envID }) ||
			slices.ContainsFunc(it.followUps, func(r Request) bool { return r.Waiter.EnvID == envID })
	}
	var out []ItemView
	for _, it := range q.orderedLocked(concerns) {
		v := ItemView{Target: it.Target, Scope: it.Scope, Priority: it.Priority, Mode: it.Mode, State: ViewQueued}
		if it.running != nil {
			v.State, v.AgentID = ViewScanning, it.running.AgentID
		}
		out = append(out, v)
	}
	return out
}
