// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package jobs is a small in-memory hub for long-running work that a browser watches
// but does not own: an image pull on every node of an environment today, a stack deploy
// in Phase 7. A job is a set of items (one per node, or per step) whose progress a
// Reporter publishes; a subscriber reads a snapshot and then the events that follow,
// and may resume from the last event ID it saw.
//
// The hub is generic on purpose. It imports nothing from Docker, and Kind and Meta are
// free-form, so a later kind of job needs no change here (Phase 5, D-26).
//
// A job runs on a context the hub owns, not on the request that started it: closing
// the browser or the stream never stops it. The hub is the authority for the jobs it
// holds, and it holds them in memory: a finished job is kept for Options.Retention so a
// returning browser can read how it ended, and a server restart ends every running job.
// A Persister (Options.Store), when there is one, keeps the start and the end of each job
// beyond the process: it answers for a job the hub no longer holds, and reads one that a
// restart cut off as interrupted. The audit log is still the durable record of who did what.
//
// The hub stores exactly what a caller puts in Spec and Item. A caller must never put
// a credential, a registry header or a response body in Meta, Message or Result: every
// byte of a job is sent to the browsers that may see it, and a Persister writes its
// items to disk.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// The states of an item.
const (
	ItemWaiting   = "waiting"
	ItemRunning   = "running"
	ItemDone      = "done"
	ItemFailed    = "failed"
	ItemCancelled = "cancelled"
	// ItemSkipped is an item that was never run because an earlier one failed. It counts as
	// neither done nor failed when the job's own state is settled.
	ItemSkipped = "skipped"
)

// The states of a job. It is running until every item has ended, then done when every
// item is done, partial when some are and some are not, failed when none is and one
// failed, and cancelled when none is done and none failed. A job that was cancelled while
// it ran ends cancelled when no item finished, whatever else happened to the rest, and
// partial when some did. It is interrupted when the server stopped before it had ended
// (D-05), whatever the items would otherwise make it: the server was stopping while it
// ran (see Hub.endLocked), or the process died and the job was read back from a Persister.
const (
	JobRunning     = "running"
	JobDone        = "done"
	JobPartial     = "partial"
	JobFailed      = "failed"
	JobCancelled   = "cancelled"
	JobInterrupted = "interrupted"
)

// The types of an Event.
const (
	// EventItem carries the new state of one item.
	EventItem = "item"
	// EventDone carries the finished job, and is the last event of a job.
	EventDone = "done"
	// EventOutput carries one line of the job's output log.
	EventOutput = "output"
)

// The codes the hub gives an item the run left unfinished.
const (
	// CodeInterrupted is the code of an item the run ended without finishing.
	CodeInterrupted = "interrupted"
	// CodeCancelled is the code of an item that ended because the job was cancelled.
	CodeCancelled = "cancelled"
)

// The sentences of the items the hub ends: built here, never from a remote answer.
const (
	messageCancelled = "Cancelled before it finished."
	messageStopped   = "TierPlan stopped before this step finished."
)

// Errors returned by the hub.
var (
	// ErrTooMany means the owner already has the most jobs running at once.
	ErrTooMany = errors.New("jobs: too many running jobs")
	// ErrTooManyForToken means the token that asked already has the most jobs one token may have running. It is an
	// ErrTooMany too.
	ErrTooManyForToken = fmt.Errorf("%w for this token", ErrTooMany)
	// ErrNotRecorded means a request asked for a job whose start could not be written, so it was not started (D-08).
	ErrNotRecorded = errors.New("jobs: the job could not be recorded")
	// ErrNotFound means there is no job of that ID: it never existed, or it finished
	// longer ago than the hub keeps it.
	ErrNotFound = errors.New("jobs: no such job")
	// ErrFinished means the job has ended, so there is nothing to cancel.
	ErrFinished = errors.New("jobs: the job has finished")
	// ErrHubClosed means the hub was closed. It is the cause of the context of every job that Close cancelled, so a run can tell
	// the server stopping (context.Cause(ctx) is ErrHubClosed) from a person's Cancel (context.Canceled); see Closing.
	ErrHubClosed = errors.New("jobs: the hub is closed")
	// ErrHeld means job starts are held (Hub.HoldStarts), so the job was not started. It is no failure of the work asked for:
	// whoever starts jobs by itself leaves no record of one and tries again at its next time (D-10).
	ErrHeld = errors.New("jobs: job starts are held")
)

// Closing reports whether ctx, the context of a job's run, was cancelled because the hub is closing: the server is stopping and the
// job did not end by its own doing or by a person's Cancel. It is false for a context that is still live.
func Closing(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrHubClosed)
}

// ItemSpec names one item of a job.
type ItemSpec struct {
	ID, Label string
	// Parent is the ID of the item this one belongs to, empty for a top-level item. The hub
	// keeps it as it was given and checks nothing: a reader groups by it.
	Parent string
	// Kind says what sort of item this is, free-form and empty for none ("step" and "service"
	// for a stack deploy). The hub never reads it.
	Kind string
}

// Spec is a job to start.
type Spec struct {
	// Kind says what the job is: "pull" today.
	Kind string
	// EnvID is the environment the job works on, empty for none.
	EnvID string
	// Owner is who started the job, as an audit actor ("user:<id>"); only the owner and
	// an instance admin may read it.
	Owner string
	// Meta is free-form. Never put a credential or a header in it.
	Meta  map[string]string
	Items []ItemSpec
}

// Sub is one part of an item, a layer of an image for a pull.
type Sub struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Current int64  `json:"current"`
	Total   int64  `json:"total"`
}

// Item is one unit of a job and how far it has got.
type Item struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	State string `json:"state"`
	// Code is a stable word for how a failed item failed, empty otherwise.
	Code string `json:"code"`
	// Message is a sentence built from Code, never the raw answer of a remote system.
	Message string `json:"message"`
	// Parent and Kind are the item's ItemSpec.Parent and ItemSpec.Kind.
	Parent string `json:"parent"`
	Kind   string `json:"kind"`
	// Detail is a remote system's own words about the item, like Docker's error text for a
	// service it rejected. It is the one place a remote text may enter an item, and only after
	// the caller cleaned it (Clean) and masked it, which Reporter.Detail does.
	Detail string `json:"detail"`
	// Current and Total count Unit ("bytes") across the item; Total is 0 until known.
	Current int64  `json:"current"`
	Total   int64  `json:"total"`
	Unit    string `json:"unit"`
	// Done of Count parts (layers) have finished.
	Done  int   `json:"done"`
	Count int   `json:"count"`
	Subs  []Sub `json:"subs"`
	// Result is what a finished item produced: a digest, for a pull.
	Result map[string]string `json:"result"`
	// StoredResult is what a Persister keeps in place of Result, for a result that holds more than may be stored; nil when
	// Result is stored as it is. No answer of any route shows it. Reporter.StoreResult sets it.
	StoredResult map[string]string `json:"-"`
}

// Job is a job as a reader sees it. A Job returned by the hub is a copy: changing it
// changes nothing in the hub.
type Job struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	EnvID string `json:"envId"`
	Owner string `json:"owner"`
	// TokenID is the ID of the API token that started the job, empty when none did. No answer of any route shows it.
	TokenID    string            `json:"-"`
	Meta       map[string]string `json:"meta"`
	State      string            `json:"state"`
	CreatedAt  time.Time         `json:"createdAt"`
	FinishedAt time.Time         `json:"finishedAt"`
	Items      []Item            `json:"items"`
	// Shortened says that texts of the items were left out of the record this job was read from, because it was too large
	// to store whole. Only a record sets it: a hub never does, and its own copy is whole.
	Shortened bool `json:"shortened,omitempty"`
}

// Finished reports whether the job has ended, in whichever way: every state but running is an end, interrupted included.
func (j Job) Finished() bool { return j.State != JobRunning }

// Output is one line of a job's output log: what the job did, in words, as it did it. Seq is the
// ID of the event that carried it, so a reader that has the lines up to a Seq asks for the events
// after it and never sees a line twice. Text is cleaned (Clean) when it is stored.
type Output struct {
	Seq  uint64    `json:"seq"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// Event is one change to a job. ID strictly increases within a job. An item event
// carries Item; a done event carries Job; an output event carries Output.
type Event struct {
	ID     uint64
	JobID  string
	Type   string
	Item   *Item
	Job    *Job
	Output *Output
}

// The limits a hub takes when its Options leave them at zero. The API reference and the docs quote them, and
// a test compares each page with these names (AM-07).
const (
	// DefaultRetention is how long a finished job is kept.
	DefaultRetention = 10 * time.Minute
	// DefaultMaxRetained is the most jobs kept, running and finished.
	DefaultMaxRetained = 200
	// DefaultMaxRunningPerUser is the most jobs one owner may have running.
	DefaultMaxRunningPerUser = 5
	// DefaultMaxRunningPerToken is the most jobs one API token may have running. It is below the owner's, whose every job
	// counts, a token's included, so that one token never takes all of its owner's slots (D-22).
	DefaultMaxRunningPerToken = 3
)

// Options tune the hub. A zero field takes its default.
type Options struct {
	// Retention is how long a finished job is kept. Default DefaultRetention (10 minutes).
	Retention time.Duration
	// MaxRetained is the most jobs kept, running and finished; the oldest finished is
	// evicted first. Default DefaultMaxRetained (200).
	MaxRetained int
	// MaxRunningPerUser is the most jobs one owner may have running. Default DefaultMaxRunningPerUser (5).
	MaxRunningPerUser int
	// MaxRunningPerToken is the most jobs one API token may have running. Default DefaultMaxRunningPerToken (3).
	MaxRunningPerToken int
	// Coalesce is the shortest gap between two events of one item that Reporter.Update
	// publishes; the latest state is always published once the gap has passed.
	// Default 250 ms.
	Coalesce time.Duration
	// Ring is how many item and done events a job keeps for a subscriber that resumes.
	// Default 1024.
	Ring int
	// OutputRing is how many output lines a job keeps, and how many output events it replays to a
	// subscriber that resumes. It is its own ring so a chatty job never pushes the item events a
	// reader needs out of the first. Default 2,000.
	OutputRing int
	// Now is the clock for creation and retention. Default time.Now.
	Now func() time.Time
	// Store is told when each job starts and ends. Nil, the default, writes nothing.
	Store Persister
	// Stopping reports that the hub's owner is stopping, which it may be before it closes the hub: a job cut off from then on
	// ends interrupted (D-43). It is called with the hub's lock held, so it must be quick and must not call the hub. Nil, the
	// default, means never; BeginStop and Close say the same.
	Stopping func() bool
}

func (o Options) withDefaults() Options {
	if o.Retention <= 0 {
		o.Retention = DefaultRetention
	}
	if o.MaxRetained <= 0 {
		o.MaxRetained = DefaultMaxRetained
	}
	if o.MaxRunningPerUser <= 0 {
		o.MaxRunningPerUser = DefaultMaxRunningPerUser
	}
	if o.MaxRunningPerToken <= 0 {
		o.MaxRunningPerToken = DefaultMaxRunningPerToken
	}
	if o.Coalesce <= 0 {
		o.Coalesce = 250 * time.Millisecond
	}
	if o.Ring <= 0 {
		o.Ring = 1024
	}
	if o.OutputRing <= 0 {
		o.OutputRing = 2000
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Hub holds the jobs.
type Hub struct {
	opt    Options
	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	jobs   map[string]*entry
	closed bool
	// stopBegun is set by BeginStop.
	stopBegun bool
	// held is set by HoldStarts and cleared by ReleaseStarts.
	held bool
	// ends are the ended jobs whose end the writer has still to record, oldest first. written is closed by the writer when it
	// returns, having emptied them or given up, and is nil while no writer is at work.
	ends    []endWrite
	written chan struct{}
	// startTimeout bounds the write of a job's start. It is persistTimeout; a test lowers or raises it.
	startTimeout time.Duration
	// hurry is closed once by Close, to end the writer's wait for its next try. quit ends with giveUp, when Close has waited
	// long enough: it stops the writer and the write it is in.
	hurry     chan struct{}
	hurryOnce sync.Once
	quit      context.Context
	giveUp    context.CancelFunc
	// after is time.After, the timer of the writer's waits and of the drain's limit, and logger is where the writer reports,
	// slog.Default() when nil. Tests replace both.
	after  func(time.Duration) <-chan time.Time
	logger *slog.Logger
}

// New builds a hub.
func New(o Options) *Hub {
	ctx, cancel := context.WithCancelCause(context.Background())
	quit, giveUp := context.WithCancel(context.Background())
	return &Hub{
		opt: o.withDefaults(), ctx: ctx, cancel: cancel, jobs: map[string]*entry{},
		hurry: make(chan struct{}), quit: quit, giveUp: giveUp, after: time.After, startTimeout: persistTimeout,
	}
}

// entry is a job with its event ring and subscribers. Every field is guarded by Hub.mu.
type entry struct {
	job    Job
	cancel context.CancelFunc
	// cancelRequested is set by a Cancel made while the hub was not stopping, a person's or a caller's own, so the job ends
	// cancelled rather than failed when no item finished, and is never turned into an interrupted one.
	cancelRequested bool
	// cut are the items that reached an end other than done while the hub was stopping. They are rewritten only when the job
	// ends, so a run never reads back a state it did not set.
	cut map[string]bool
	// cutShort is set by Reporter.CutShort while the hub was stopping: the run left work undone that no item shows.
	cutShort bool
	nextID   uint64
	ring     []Event
	// outRing holds the output events, apart from ring, so a job that writes many lines never
	// pushes the item events a resuming reader needs out of the ring.
	outRing []Event
	subs    map[*sub]struct{}
	// last is when each item last published an event; pending are the items whose latest
	// state is not published yet, and timers the flush scheduled for them.
	last    map[string]time.Time
	pending map[string]bool
	timers  map[string]*time.Timer
	// unwritten is set from the job's end until the Persister has recorded it. Until then the hub keeps the job, past its
	// retention if it must, so that it answers for as long as the record does not.
	unwritten bool
}

// sub is one subscriber. Its channel is closed when the job ends, when the subscriber
// cancels, or when it falls so far behind that its buffer fills.
type sub struct {
	ch     chan Event
	closed bool
}

// Start is StartFor for work the system starts on its own, which no person or token asked for: it is held by its owner's
// cap alone. Work that a person or a token may ask for goes through StartFor.
func (h *Hub) Start(spec Spec, run func(ctx context.Context, r *Reporter)) (Job, error) {
	return h.StartFor(context.Background(), spec, run)
}

// StartFor registers the job and runs run on a goroutine of its own, with a context the hub cancels on Cancel and Close.
// The job is returned as it stands before run starts. It is ErrTooMany when the owner already has MaxRunningPerUser jobs
// running, and ErrTooManyForToken when the token of the Request has MaxRunningPerToken running. It is ErrHubClosed once the
// hub is closed and ErrHeld while starts are held.
//
// Every start a person or a token may ask for goes through StartFor, with the request's context. ctx is only read for what
// it carries, the Request set with WithRequest: run's context is made from the hub's own, so nothing of a request reaches a
// run through it, and a client that leaves cannot cancel a job.
//
// run reports through r. When it returns, any item still waiting or running is ended
// as cancelled (the context was cancelled) or failed with CodeInterrupted, so a job
// always finishes. A job the stop of the server cut off ends interrupted instead (D-06).
//
// Options.Store is told of the start before run begins, so a slow Persister delays the start and its caller, though no
// other job. The write has 5 seconds and does not end with ctx. Until it has returned the job is in the hub, holding its
// slots, and can be read, watched and cancelled. A start it cannot record is refused when ctx carries a Request: it is
// ErrNotRecorded, run is never called and the job is gone again. Without a Request the failure is logged and the job runs.
func (h *Hub) StartFor(ctx context.Context, spec Spec, run func(ctx context.Context, r *Reporter)) (Job, error) {
	req := RequestFrom(ctx)
	tokenID := ""
	if req != nil {
		tokenID = req.TokenID
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Job{}, fmt.Errorf("new job id: %w", err)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return Job{}, ErrHubClosed
	}
	// Tested under the lock that puts the job in the hub: a start is in List once HoldStarts has returned, or is refused.
	if h.held {
		h.mu.Unlock()
		return Job{}, ErrHeld
	}
	now := h.opt.Now()
	h.sweepLocked(now)
	running, byToken := 0, 0
	for _, e := range h.jobs {
		if e.job.Finished() {
			continue
		}
		if e.job.Owner == spec.Owner {
			running++
		}
		if tokenID != "" && e.job.TokenID == tokenID {
			byToken++
		}
	}
	// The token's cap is tested first, so a caller at both is told about its token's (D-24).
	if tokenID != "" && byToken >= h.opt.MaxRunningPerToken {
		h.mu.Unlock()
		req.noteTokenCapped()
		return Job{}, ErrTooManyForToken
	}
	if running >= h.opt.MaxRunningPerUser {
		h.mu.Unlock()
		return Job{}, ErrTooMany
	}
	for len(h.jobs) >= h.opt.MaxRetained && h.evictOldestFinishedLocked() {
	}
	runCtx, cancel := context.WithCancel(h.ctx)
	e := &entry{
		job: Job{
			ID: id.String(), Kind: spec.Kind, EnvID: spec.EnvID, Owner: spec.Owner, TokenID: tokenID,
			Meta: maps.Clone(spec.Meta), State: JobRunning, CreatedAt: now,
		},
		cancel:  cancel,
		subs:    map[*sub]struct{}{},
		last:    map[string]time.Time{},
		pending: map[string]bool{},
		timers:  map[string]*time.Timer{},
	}
	if e.job.Meta == nil {
		e.job.Meta = map[string]string{}
	}
	for _, it := range spec.Items {
		e.job.Items = append(e.job.Items, newItem(it))
	}
	if len(e.job.Items) == 0 {
		e.job.Items = []Item{}
	}
	h.jobs[e.job.ID] = e
	snap := copyJob(e.job)
	h.wg.Add(1)
	h.mu.Unlock()

	// The start is recorded before the run begins, so a job's end is never written ahead of its start.
	if err := h.recordStart(ctx, copyJob(snap)); err != nil {
		if req != nil {
			h.log().Error("could not record the start of a job, so it was not started", "job", snap.ID, "kind", snap.Kind, "error", err)
			h.withdraw(e)
			req.noteNotRecorded()
			return Job{}, fmt.Errorf("%w: %w", ErrNotRecorded, err)
		}
		h.log().Error("could not record the start of a job", "job", snap.ID, "kind", snap.Kind, "error", err)
	}
	if req != nil {
		req.noteStarted(snap.ID)
	}
	r := &Reporter{h: h, e: e}
	go func() {
		defer h.wg.Done()
		defer cancel()
		// A run that panics must not take the server down with it: the job ends with its
		// unfinished items interrupted, as a job always finishes (WR-A06).
		func() {
			defer func() {
				if v := recover(); v != nil {
					slog.Error("a job panicked", "job", e.job.ID, "kind", e.job.Kind, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				}
			}()
			run(runCtx, r)
		}()
		h.settle(e, runCtx.Err() != nil)
	}()
	return snap, nil
}

// withdraw takes a job whose start was refused out of the hub again; its run has not begun and never will. Its slots are
// free, whoever watches it or waits for it finds it gone, and Close no longer waits for it. It has not ended, so nothing
// is written of its end.
func (h *Hub) withdraw(e *entry) {
	h.mu.Lock()
	delete(h.jobs, e.job.ID)
	for s := range e.subs {
		closeSub(e, s)
	}
	h.mu.Unlock()
	e.cancel()
	h.wg.Done()
}

// Reporter publishes the progress of one job's items. It is safe to use from several
// goroutines.
type Reporter struct {
	h *Hub
	e *entry
	// scope is put before every item ID this reporter is given, and parent is the Parent of the items it adds that name none:
	// a reporter made by Scoped, for code that reports a fixed set of item IDs on a job that holds several of its kind.
	scope, parent string
}

// Scoped returns a reporter of the same job whose item IDs, and the parent IDs of the items it adds, are all prefixed with scope, and
// whose added items belong to the item parent (an ID of the whole job, not prefixed) when they name no parent of their own. Code written for a job of one operation (check, pull, update) then runs unchanged
// as one operation among several in a bigger job, such as a bulk update, each under an item of its own. The output log is the
// job's, shared.
func (r *Reporter) Scoped(scope, parent string) *Reporter {
	return &Reporter{h: r.h, e: r.e, scope: r.scope + scope, parent: parent}
}

// JobID is the ID of the job the reporter reports on, known to the run as soon as it
// starts.
func (r *Reporter) JobID() string { return r.e.job.ID }

// CutShort says that the run was cut off before it got to all of its work, for a run whose items do not show it: one
// whose later stage decides on its items only when the earlier ones have ended. When the hub is stopping, the job then
// ends interrupted, and its items keep how they ended. It says nothing when the hub is not stopping, so a person's
// cancel reads as the items do. It must be called before the last item ends.
func (r *Reporter) CutShort() {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if r.h.stoppingLocked() {
		r.e.cutShort = true
	}
}

func newItem(spec ItemSpec) Item {
	return Item{
		ID: spec.ID, Label: spec.Label, Parent: spec.Parent, Kind: spec.Kind,
		State: ItemWaiting, Subs: []Sub{}, Result: map[string]string{},
	}
}

// Add adds an item to the job while it runs, waiting, and publishes it, so a reader that is
// watching sees it appear and one that comes later finds it in the snapshot. It changes nothing
// for an ID the job already has, or for a job that has ended. An item added when every other
// item has ended does not stop the job from having ended: add the items of a stage before the
// last item that is already running finishes.
func (r *Reporter) Add(spec ItemSpec) {
	h, e := r.h, r.e
	spec.ID = r.scope + spec.ID
	if spec.Parent == "" {
		spec.Parent = r.parent
	} else {
		spec.Parent = r.scope + spec.Parent
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.job.Finished() || e.item(spec.ID) != nil {
		return
	}
	e.job.Items = append(e.job.Items, newItem(spec))
	h.publishItemLocked(e, spec.ID)
}

// Update changes one item under the hub's lock and publishes it, at most once per
// Options.Coalesce: updates in between are folded into the one published when the gap
// has passed. fn must be quick and must not call the hub. An item that is already
// finished is not changed.
func (r *Reporter) Update(itemID string, fn func(*Item)) {
	h, e := r.h, r.e
	itemID = r.scope + itemID
	h.mu.Lock()
	defer h.mu.Unlock()
	it := e.item(itemID)
	if it == nil || terminal(it.State) {
		return
	}
	fn(it)
	if terminal(it.State) {
		// An update that ends the item is a finish; it is never delayed.
		h.noteEndLocked(e, it)
		h.publishItemLocked(e, itemID)
		h.finishIfAllLocked(e)
		return
	}
	now := h.opt.Now()
	if last, ok := e.last[itemID]; !ok || now.Sub(last) >= h.opt.Coalesce {
		h.publishItemLocked(e, itemID)
		return
	}
	if e.pending[itemID] {
		return
	}
	e.pending[itemID] = true
	wait := h.opt.Coalesce - now.Sub(e.last[itemID])
	e.timers[itemID] = time.AfterFunc(wait, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if e.pending[itemID] {
			h.publishItemLocked(e, itemID)
		}
	})
}

// Finish ends an item in a final state (done, failed or cancelled) with a code, a
// message and a result, and publishes it at once. The job finishes when its last item
// does. Finishing an item that already ended changes nothing.
func (r *Reporter) Finish(itemID, state, code, message string, result map[string]string) {
	h, e := r.h, r.e
	itemID = r.scope + itemID
	h.mu.Lock()
	defer h.mu.Unlock()
	it := e.item(itemID)
	if it == nil || terminal(it.State) {
		return
	}
	it.State, it.Code, it.Message = state, code, message
	if result != nil {
		it.Result = maps.Clone(result)
	}
	if terminal(it.State) {
		h.noteEndLocked(e, it)
	}
	h.publishItemLocked(e, itemID)
	h.finishIfAllLocked(e)
}

// StoreResult sets what a Persister keeps in place of the result the item is going to finish with. Call it before Finish:
// an item that has ended is not changed.
func (r *Reporter) StoreResult(itemID string, result map[string]string) {
	h, e := r.h, r.e
	itemID = r.scope + itemID
	h.mu.Lock()
	defer h.mu.Unlock()
	if it := e.item(itemID); it != nil && !terminal(it.State) {
		it.StoredResult = maps.Clone(result)
	}
}

func terminal(state string) bool {
	return state == ItemDone || state == ItemFailed || state == ItemCancelled || state == ItemSkipped
}

// Output adds one line to the job's output log and publishes it. The text is cleaned (Clean, with no
// mask: a caller that can hold a secret masks it before it calls) and stamped with the time. A line
// for a job that has ended is dropped.
func (r *Reporter) Output(text string) {
	h, e := r.h, r.e
	clean := Clean(text, nil)
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.job.Finished() {
		return
	}
	h.emitLocked(e, Event{Type: EventOutput, Output: &Output{At: h.opt.Now(), Text: clean}})
}

// Detail sets the remote system's own words on an item that has not ended, cleaned (Clean), and
// publishes it as an update, so it is sent with the item. The caller masks secrets before it calls.
// An item that has ended is not changed.
func (r *Reporter) Detail(itemID, text string) {
	clean := Clean(text, nil)
	r.Update(itemID, func(it *Item) { it.Detail = clean })
}

// Output returns a copy of the job's output log, oldest first, and false when the hub has no such
// job. It holds at most Options.OutputRing lines.
func (h *Hub) Output(id string) ([]Output, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked(h.opt.Now())
	e, ok := h.jobs[id]
	if !ok {
		return nil, false
	}
	out := make([]Output, 0, len(e.outRing))
	for _, ev := range e.outRing {
		out = append(out, *ev.Output)
	}
	return out, true
}

func (e *entry) item(id string) *Item {
	for i := range e.job.Items {
		if e.job.Items[i].ID == id {
			return &e.job.Items[i]
		}
	}
	return nil
}

// publishItemLocked publishes the current state of one item and clears its pending flush.
func (h *Hub) publishItemLocked(e *entry, itemID string) {
	if t := e.timers[itemID]; t != nil {
		t.Stop()
		delete(e.timers, itemID)
	}
	delete(e.pending, itemID)
	e.last[itemID] = h.opt.Now()
	it := e.item(itemID)
	if it == nil {
		return
	}
	cp := copyItem(*it)
	h.emitLocked(e, Event{Type: EventItem, Item: &cp})
}

// emitLocked numbers an event, keeps it in the ring and sends it to every subscriber. A
// subscriber whose buffer is full is dropped: it reconnects and is sent a snapshot.
func (h *Hub) emitLocked(e *entry, ev Event) {
	e.nextID++
	ev.ID, ev.JobID = e.nextID, e.job.ID
	if ev.Type == EventOutput && ev.Output != nil {
		// A line's sequence is the ID of the event that carries it.
		line := *ev.Output
		line.Seq = ev.ID
		ev.Output = &line
		e.outRing = append(e.outRing, ev)
		if over := len(e.outRing) - h.opt.OutputRing; over > 0 {
			e.outRing = slices.Delete(e.outRing, 0, over)
		}
	} else {
		e.ring = append(e.ring, ev)
		if over := len(e.ring) - h.opt.Ring; over > 0 {
			e.ring = slices.Delete(e.ring, 0, over)
		}
	}
	for s := range e.subs {
		select {
		case s.ch <- ev:
		default:
			closeSub(e, s)
		}
	}
}

func closeSub(e *entry, s *sub) {
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	delete(e.subs, s)
}

// stoppingLocked reports whether the hub is closed, was told it is stopping, or its owner says it is.
func (h *Hub) stoppingLocked() bool {
	return h.closed || h.stopBegun || h.opt.Stopping != nil && h.opt.Stopping()
}

// noteEndLocked is called as an item reaches its final state. Whether the hub was stopping then has to be asked now: the job
// may end much later.
func (h *Hub) noteEndLocked(e *entry, it *Item) {
	if it.State == ItemDone || !h.stoppingLocked() {
		return
	}
	if e.cut == nil {
		e.cut = map[string]bool{}
	}
	e.cut[it.ID] = true
}

// finishIfAllLocked ends the job when every item has ended.
func (h *Hub) finishIfAllLocked(e *entry) {
	if e.job.Finished() {
		return
	}
	var done, failed int
	for _, it := range e.job.Items {
		switch it.State {
		case ItemDone:
			done++
		case ItemFailed:
			failed++
		case ItemCancelled, ItemSkipped:
		default:
			return
		}
	}
	switch {
	case done == len(e.job.Items):
		h.endLocked(e, JobDone)
	case done > 0:
		h.endLocked(e, JobPartial)
	case e.cancelRequested:
		h.endLocked(e, JobCancelled)
	case failed > 0:
		h.endLocked(e, JobFailed)
	default:
		h.endLocked(e, JobCancelled)
	}
}

// endLocked ends a running job in the given state, unless the server stopping cut it off: then it ends interrupted, and the
// items the stop ended read as that, whichever way they were ended, by the run, by a manager's cancel or by Close (D-06,
// D-43). The items that are done, and those that had ended before the stop, keep their state, code and result. A job
// somebody cancelled before the stop began is not cut off by it. A job without items has nothing to say whether it got to its
// end, so it is interrupted when the hub is stopping as it returns.
func (h *Hub) endLocked(e *entry, state string) {
	if !e.cancelRequested && (e.cutShort || len(e.cut) > 0 || len(e.job.Items) == 0 && h.stoppingLocked()) {
		for i := range e.job.Items {
			it := &e.job.Items[i]
			if !e.cut[it.ID] {
				continue
			}
			it.State, it.Code, it.Message = ItemFailed, CodeInterrupted, messageStopped
			h.publishItemLocked(e, it.ID)
		}
		state = JobInterrupted
	}
	e.job.State = state
	e.job.FinishedAt = h.opt.Now()
	for id, t := range e.timers {
		t.Stop()
		delete(e.timers, id)
	}
	clear(e.pending)
	h.queueEndLocked(e)
	cp := copyJob(e.job)
	h.emitLocked(e, Event{Type: EventDone, Job: &cp})
	for s := range e.subs {
		closeSub(e, s)
	}
}

// settle ends the items the run left unfinished and so finishes the job.
func (h *Hub) settle(e *entry, cancelled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range e.job.Items {
		it := &e.job.Items[i]
		if terminal(it.State) {
			continue
		}
		if cancelled {
			it.State, it.Code, it.Message = ItemCancelled, CodeCancelled, messageCancelled
		} else {
			it.State, it.Code, it.Message = ItemFailed, CodeInterrupted, "The job ended before this step finished."
		}
		h.noteEndLocked(e, it)
		h.publishItemLocked(e, it.ID)
	}
	if len(e.job.Items) == 0 && !e.job.Finished() {
		h.endLocked(e, JobDone)
		return
	}
	h.finishIfAllLocked(e)
}

// forgettable reports whether the hub may drop the job: it has ended and its end, if it is to be recorded, has been.
func (e *entry) forgettable() bool { return e.job.Finished() && !e.unwritten }

// sweepLocked forgets every finished job older than the retention.
func (h *Hub) sweepLocked(now time.Time) {
	for id, e := range h.jobs {
		if e.forgettable() && now.Sub(e.job.FinishedAt) >= h.opt.Retention {
			delete(h.jobs, id)
		}
	}
}

// evictOldestFinishedLocked forgets the finished job that finished first. It reports
// false when no job has finished.
func (h *Hub) evictOldestFinishedLocked() bool {
	var oldest *entry
	for _, e := range h.jobs {
		if e.forgettable() && (oldest == nil || e.job.FinishedAt.Before(oldest.job.FinishedAt)) {
			oldest = e
		}
	}
	if oldest == nil {
		return false
	}
	delete(h.jobs, oldest.job.ID)
	return true
}

// BeginStop marks the hub as stopping, without cancelling anything: what the owner stops next, before Close, ends its jobs
// interrupted and not cancelled. The hub goes on starting and running jobs.
func (h *Hub) BeginStop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopBegun = true
}

// DropMeta removes a key from a running job's Meta, for a fact that stopped being true after the job started. It changes
// nothing for a job the hub does not hold or one that has ended.
func (h *Hub) DropMeta(id, key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.jobs[id]; ok && !e.job.Finished() {
		delete(e.job.Meta, key)
	}
}

// HoldStarts makes every start from now on fail with ErrHeld, whoever asks, until ReleaseStarts. The jobs that run go on, and
// can be read, watched and cancelled. Once it has returned nothing begins, so List then holds every job there is to wait for.
// An update of TierPlan holds the starts before it closes the server (SELF-08, D-54), and releases them when nothing comes of
// it. Holds are not counted, and holding held starts changes nothing.
func (h *Hub) HoldStarts() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = true
}

// ReleaseStarts lifts HoldStarts. It changes nothing when starts are not held, and nothing about a closed hub.
func (h *Hub) ReleaseStarts() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = false
}

// Get returns a copy of the job, and false when the hub has none of that ID.
func (h *Hub) Get(id string) (Job, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked(h.opt.Now())
	e, ok := h.jobs[id]
	if !ok {
		return Job{}, false
	}
	return copyJob(e.job), true
}

// List returns the jobs keep accepts, newest first.
func (h *Hub) List(keep func(Job) bool) []Job {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked(h.opt.Now())
	var out []Job
	for _, e := range h.jobs {
		if keep == nil || keep(e.job) {
			out = append(out, copyJob(e.job))
		}
	}
	slices.SortFunc(out, func(a, b Job) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return -cmpString(a.ID, b.ID)
	})
	return out
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Subscribe returns the job as it stands, and a channel of the events that follow it.
// With after 0 the channel carries only events published from now on; with after n it
// first carries every retained event newer than n, so a reader that last saw n and
// takes the snapshot too ends in the same state. The channel is closed after the done
// event, when cancel is called, or when the reader falls too far behind to be kept up
// with; a reader that sees it closed before done reconnects. cancel is safe to call
// twice, and ctx ending cancels the subscription.
func (h *Hub) Subscribe(ctx context.Context, id string, after uint64) (Job, <-chan Event, func(), error) {
	h.mu.Lock()
	h.sweepLocked(h.opt.Now())
	e, ok := h.jobs[id]
	if !ok {
		h.mu.Unlock()
		return Job{}, nil, nil, ErrNotFound
	}
	snap := copyJob(e.job)
	var replay []Event
	if after > 0 {
		for _, ev := range e.ring {
			if ev.ID > after {
				replay = append(replay, ev)
			}
		}
		for _, ev := range e.outRing {
			if ev.ID > after {
				replay = append(replay, ev)
			}
		}
		// The two rings are each in order; the reader needs one order.
		slices.SortFunc(replay, func(a, b Event) int { return cmpUint(a.ID, b.ID) })
	}
	s := &sub{ch: make(chan Event, len(replay)+h.opt.Ring)}
	for _, ev := range replay {
		s.ch <- ev
	}
	if e.job.Finished() {
		s.closed = true
		close(s.ch)
	} else {
		e.subs[s] = struct{}{}
	}
	h.mu.Unlock()

	cancel := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := e.subs[s]; ok {
			closeSub(e, s)
		}
	}
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancel)
		inner := cancel
		cancel = func() { stop(); inner() }
	}
	return snap, s.ch, cancel, nil
}

// Cancel cancels the context of a running job. Its run decides how fast it stops; the
// items it leaves unfinished end as cancelled with CodeCancelled, and the ones that had
// finished keep their result. It is ErrFinished for a job that has ended, which it leaves
// as it is, so cancelling twice changes nothing.
//
// A Cancel made while the hub is stopping is part of the stop, as when a background loop
// ends its own job because the server is going away: the job ends interrupted (D-43).
func (h *Hub) Cancel(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sweepLocked(h.opt.Now())
	e, ok := h.jobs[id]
	if !ok {
		return ErrNotFound
	}
	if e.job.Finished() {
		return ErrFinished
	}
	if !h.stoppingLocked() {
		e.cancelRequested = true
	}
	e.cancel()
	return nil
}

// Wait returns the job once it has ended. If ctx ends first it returns the job as it
// stands with the context's error, and it is ErrNotFound for a job the hub does not have.
func (h *Hub) Wait(ctx context.Context, id string) (Job, error) {
	for {
		snap, ch, cancel, err := h.Subscribe(ctx, id, 0)
		if err != nil {
			return Job{}, err
		}
		if snap.Finished() {
			cancel()
			return snap, nil
		}
		for range ch {
		}
		cancel()
		job, ok := h.Get(id)
		switch {
		case !ok:
			return Job{}, ErrNotFound
		case job.Finished():
			return job, nil
		case ctx.Err() != nil:
			return job, ctx.Err()
		}
		// The reader fell behind and was dropped: look again.
	}
}

// Close cancels every running job, which ends interrupted unless somebody had cancelled it
// (D-06), waits for their runs to return, closes every
// subscription and waits, for at most 5 seconds in all, until the end of each job has been
// recorded. An end that could not be written by then is given up and counted in the log.
// The hub starts nothing afterwards.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.cancel(ErrHubClosed)
	h.wg.Wait()
	h.mu.Lock()
	for _, e := range h.jobs {
		for s := range e.subs {
			closeSub(e, s)
		}
	}
	h.mu.Unlock()
	h.drainEnds()
}

func copyItem(it Item) Item {
	it.Subs = slices.Clone(it.Subs)
	if it.Subs == nil {
		it.Subs = []Sub{}
	}
	it.Result = maps.Clone(it.Result)
	if it.Result == nil {
		it.Result = map[string]string{}
	}
	it.StoredResult = maps.Clone(it.StoredResult)
	return it
}

func copyJob(j Job) Job {
	j.Meta = maps.Clone(j.Meta)
	items := make([]Item, len(j.Items))
	for i, it := range j.Items {
		items[i] = copyItem(it)
	}
	j.Items = items
	return j
}
