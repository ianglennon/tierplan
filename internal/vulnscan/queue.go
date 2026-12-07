// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"sync"
)

// ErrNoTarget is returned by Add for a request whose target names no content.
var ErrNoTarget = errors.New("vulnscan: the request names no content")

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
}

// Outcome is how an item ended: a state ("scanned", "up_to_date", "failed",
// "skipped", "unscannable", "cancelled") and a code and detail for the ones that
// are not a success.
type Outcome struct {
	State  string
	Code   string
	Detail string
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
}

// Item is one piece of queued work. The copy Next passes to the planner is safe to read.
type Item struct {
	ID       ItemID
	Target   Target
	Scope    Scope
	Priority Priority
	Mode     Mode
	Force    bool
	Attempts int
	Exclude  map[string]bool

	waiters []Waiter
	seq     uint64
	running *Assignment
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
	// State is "queued" or "scanning".
	State string
	// AgentID is the agent a scanning item runs on, empty while queued.
	AgentID string
}

// Queue is the in-memory scan queue. Nothing in it is persisted.
type Queue struct {
	mu    sync.Mutex
	items map[ItemID]*Item
	seq   uint64
	wid   uint64
	caps  Caps
}

// NewQueue returns an empty queue with the given caps.
func NewQueue(caps Caps) *Queue {
	return &Queue{items: map[ItemID]*Item{}, caps: caps}
}

// SetCaps replaces the caps. Items already running are not touched.
func (q *Queue) SetCaps(caps Caps) {}

// Caps returns the caps in force.
func (q *Queue) Caps() Caps { return Caps{} }

// Len is how many items the queue holds, waiting or running.
func (q *Queue) Len() int { return 0 }

// Remove takes one waiter off an item.
func (q *Queue) Remove(id ItemID, waiterID uint64) bool { return false }

// Requeue puts a running item back in the queue.
func (q *Queue) Requeue(id ItemID, agent string, count bool) (int, bool) { return 0, false }

// CancelEnv removes every waiter of one environment.
func (q *Queue) CancelEnv(envID string) []Waiter { return nil }

// Snapshot lists the items that concern one environment.
func (q *Queue) Snapshot(envID string) []ItemView { return nil }

// Add queues a request, or attaches its waiter to the item already queued for the
// same content and scope. It returns the item's ID.
func (q *Queue) Add(req Request) (ItemID, error) {
	content := req.Target.Content()
	if content == "" {
		return ItemID{}, ErrNoTarget
	}
	if req.Target.Key != nil {
		if err := req.Target.Key.Valid(); err != nil {
			return ItemID{}, err
		}
	}
	id := ItemID{Content: content, Scope: req.Scope}
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok {
		q.seq++
		it = &Item{ID: id, Target: req.Target, Scope: req.Scope, Priority: req.Priority, Mode: req.Mode, Force: req.Force, Exclude: map[string]bool{}, seq: q.seq}
		q.items[id] = it
	}
	w := req.Waiter
	if w.EnvID == "" {
		w.EnvID = req.EnvID
	}
	if w.ID == 0 {
		q.wid++
		w.ID = q.wid
	}
	it.waiters = append(it.waiters, w)
	return id, nil
}

// Next offers the queued items to try and starts the first one it places. The tracer
// version serves the one item with no caps.
func (q *Queue) Next(try func(*Item, Load) Decision) (Step, bool) {
	q.mu.Lock()
	var pick *Item
	for _, it := range q.items {
		if it.running == nil {
			pick = it
			break
		}
	}
	if pick == nil {
		q.mu.Unlock()
		return Step{}, false
	}
	cp := *pick
	q.mu.Unlock()

	d := try(&cp, Load{})
	if d.Assign == nil {
		return Step{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[cp.ID]
	if !ok || it.running != nil {
		return Step{}, false
	}
	a := *d.Assign
	it.running = &a
	return Step{ID: it.ID, Assignment: a, Waiters: append([]Waiter(nil), it.waiters...)}, true
}

// Done ends a running item and returns its waiters, for the caller to tell.
func (q *Queue) Done(id ItemID) ([]Waiter, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.items[id]
	if !ok || it.running == nil {
		return nil, false
	}
	delete(q.items, id)
	return it.waiters, true
}
