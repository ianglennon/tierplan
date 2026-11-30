// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
)

// Timing of the cluster reader (RESEARCH A12). They are tuning, kept in one place.
const (
	// DefaultClusterInterval is how often the cluster of each environment is read
	// in the background.
	DefaultClusterInterval = 15 * time.Second
	// DefaultClusterTimeout bounds one background read.
	DefaultClusterTimeout = 5 * time.Second
	// DefaultClusterTTL is how long State serves what the last read said.
	DefaultClusterTTL = 5 * time.Second

	// failureWindow is how long a manager's tunnel failure counts against it when
	// a manager is chosen.
	failureWindow = 5 * time.Minute
	// refreshParallel bounds the environments read at once.
	refreshParallel = 8
	// minEngineMajor is the oldest Docker Engine TierPlan manages (D-47).
	minEngineMajor = 24
	// auditTimeout bounds the write of a failover's audit row.
	auditTimeout = 5 * time.Second

	// agentHubActor is the principal under which what the hub notices is audited
	// (D-13); the cluster reader is part of how the hub keeps an environment going.
	agentHubActor = "system:agent-hub"

	// eventTypeTierPlan is the type of a feed row that is TierPlan's own.
	eventTypeTierPlan = "tierplan"
)

// ErrNoManager is the error of a cluster read of an environment that has no
// manager agent connected, or none whose engine is ready to be asked. It maps to
// the reason not_a_manager (D-44).
var ErrNoManager = errors.New("envs: no manager agent is connected")

// NodeObserver is told each node list a manager answered with, and which node
// answered: the agents service's reaper is one (D-10).
type NodeObserver interface {
	Observe(ctx context.Context, envID string, list dockerx.ClusterRead, answeringNodeID string)
}

// HealthPublisher is where a failover is announced and who is told that an
// environment's health may have changed: the health broker.
type HealthPublisher interface {
	Publish(ev HealthEvent) HealthEvent
	Notify(envID string)
}

// ClusterOptions configure Clusters. A zero field takes its default.
type ClusterOptions struct {
	// Now is the clock; it defaults to time.Now.
	Now func() time.Time
	// Publisher announces failover and asks for a recompute; nil announces nothing.
	Publisher HealthPublisher
	// Events is where a failover is also written as a row of the environment's
	// feed; nil writes none.
	Events *Hub
	// Reaper is shown every successful node list of a swarm; nil shows it none.
	Reaper NodeObserver
	// Grace is how long after an update a service is not counted as failing; it
	// defaults to DefaultFailingServiceGrace.
	Grace time.Duration
	// Interval, Timeout and TTL default to the Default* constants above.
	Interval, Timeout, TTL time.Duration
	// Log receives what cannot be returned; it defaults to the service's.
	Log *slog.Logger
}

// ClusterState is what Clusters last learned about one environment. It is a copy:
// changing it changes nothing.
type ClusterState struct {
	// Read is the last successful read of the cluster, zero before the first.
	Read dockerx.ClusterRead
	// ServiceRefs are the networks and volumes each service's spec mentioned in Read.
	// They are what the networks list counts services from; a delete reads them live
	// instead of trusting these.
	ServiceRefs []dockerx.ServiceRef
	// FetchedAt is when Read was taken; AttemptedAt is when a read was last tried,
	// whatever came of it.
	FetchedAt, AttemptedAt time.Time
	// LeaderNodeID is the swarm node ID of the leader in Read, and LeaderAgentID is
	// the agent on that node, empty when the leader has no agent enrolled.
	LeaderNodeID, LeaderAgentID string
	// InUse is the agent of the manager the last read was sent to.
	InUse string
	// AnsweredBy is the swarm node ID of the manager whose agent answered Read, as that agent
	// reported it; empty for a read of the server's own socket. A node list that does not name
	// its answerer is not believed (dockerx.ClusterRead.ListsAnswerer).
	AnsweredBy string
	// NoQuorum is true while the managers answer that the swarm has no leader;
	// NoQuorumSince is when that began.
	NoQuorum      bool
	NoQuorumSince time.Time
	// Failing counts failing services of a swarm or failing containers of a
	// standalone host, nil until worked out or while the quorum is lost.
	Failing *FailingCounts
	// RestartLoops are the services flagged as in a restart loop by service ID, nil while
	// the quorum is lost or before the first read (RES-13).
	RestartLoops map[string]RestartLoop
	// MutedServices are the IDs of the listed services whose restart-loop alerts are muted,
	// whether or not they are looping now.
	MutedServices map[string]bool
	// ContainerLoops are the standalone containers that keep dying, by ContainerLoopKey
	// (node and name). They are kept for every kind of environment, whatever the swarm's
	// quorum (RES-13, D-15).
	ContainerLoops map[string]ContainerLoop
	// MutedContainers are the ContainerLoopKeys whose restart-loop alerts are muted, whether
	// or not the container is looping now.
	MutedContainers map[string]bool
	// HistoryLimit is how many tasks per slot Docker keeps in Read's cluster, 0 before the
	// first read.
	HistoryLimit int
}

// Known is true when a node list is held and the quorum is not lost.
func (s ClusterState) Known() bool { return !s.FetchedAt.IsZero() && !s.NoQuorum }

// awayManager is a manager that stopped answering and was replaced.
type awayManager struct {
	node  string
	since time.Time
}

// clusterEntry is everything held for one environment.
type clusterEntry struct {
	// refresh makes one read of the environment at a time, so a burst of callers
	// shares one.
	refresh sync.Mutex

	mu    sync.Mutex
	state ClusterState
	// failures are the times a manager's tunnel failed under a read, by agent.
	failures map[string][]time.Time
	// away are the managers a read failed over from that are not back yet.
	away     map[string]awayManager
	policies *PolicyCache
	// loops remembers the failed tasks seen across reads (RES-13).
	loops *RestartLoopTracker
	// containerLoops remembers the container deaths seen across reads (RES-13, D-15).
	containerLoops *ContainerLoopTracker
}

// Clusters reads the cluster of swarm environments: from which manager, with what
// retry, and what it all means for the environment's health. Everything it does to
// Docker is a read, and its exported methods have no mutating variant: a read that
// loses its tunnel may be repeated once on another manager, which is safe only
// because it changes nothing (D-42). It is safe for concurrent use.
type Clusters struct {
	svc    *Service
	snaps  *Snapshots
	pub    HealthPublisher
	reaper NodeObserver
	events *Hub
	now    func() time.Time
	log    *slog.Logger
	// addrs is where the summary of each environment's address space comes from; nil until
	// WithAddressSpaces.
	addrs *AddressSpaces

	grace, interval, timeout, ttl time.Duration

	mu      sync.Mutex
	entries map[string]*clusterEntry
}

// NewClusters returns the cluster reader of svc. snaps is read for the containers
// of a standalone host.
func NewClusters(svc *Service, snaps *Snapshots, o ClusterOptions) *Clusters {
	c := &Clusters{
		svc: svc, snaps: snaps, pub: o.Publisher, reaper: o.Reaper, events: o.Events, now: o.Now, log: o.Log,
		grace: o.Grace, interval: o.Interval, timeout: o.Timeout, ttl: o.TTL,
		entries: map[string]*clusterEntry{},
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.log == nil {
		c.log = svc.log
	}
	if c.grace <= 0 {
		c.grace = DefaultFailingServiceGrace
	}
	if c.interval <= 0 {
		c.interval = DefaultClusterInterval
	}
	if c.timeout <= 0 {
		c.timeout = DefaultClusterTimeout
	}
	if c.ttl <= 0 {
		c.ttl = DefaultClusterTTL
	}
	return c
}

func (c *Clusters) entry(envID string) *clusterEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[envID]
	if e == nil {
		e = &clusterEntry{failures: map[string][]time.Time{}, away: map[string]awayManager{}, policies: NewPolicyCache(), loops: NewRestartLoopTracker(), containerLoops: NewContainerLoopTracker()}
		c.entries[envID] = e
	}
	return e
}

func (c *Clusters) lookup(envID string) (*clusterEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[envID]
	return e, ok
}

// Policies is the restart policies remembered for the containers of an environment, as the last
// read of a standalone host left them. It is empty before a read. A caller that wants the
// failing containers reads State first, which fills it.
func (c *Clusters) Policies(envID string) *PolicyCache {
	e, ok := c.lookup(envID)
	if !ok {
		return NewPolicyCache()
	}
	return e.policies
}

// Forget drops what is known of a removed environment.
func (c *Clusters) Forget(envID string) {
	c.mu.Lock()
	delete(c.entries, envID)
	c.mu.Unlock()
	if f, ok := c.reaper.(interface{ Forget(envID string) }); ok {
		f.Forget(envID)
	}
}

// notify asks for a recompute of an environment's health, when a publisher is set.
func (c *Clusters) notify(envID string) {
	if c.pub != nil {
		c.pub.Notify(envID)
	}
}

// Cached is the state as last read, with no I/O. It reports false for an
// environment nothing was ever read for.
func (c *Clusters) Cached(envID string) (ClusterState, bool) {
	e, ok := c.lookup(envID)
	if !ok {
		return ClusterState{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state, true
}

// SwarmNodeIDs is the IDs of the swarm nodes in the node list last read for envID, and when
// that list was read. ok is false when no list is held (nothing was read yet, or the
// environment is not a swarm) or the quorum is lost, and for a list that does not name the
// manager that answered it, which includes a list without nodes and a read of the local
// socket: the D-10 reaper ignores such a list (T-02-68, the same
// dockerx.ClusterRead.ListsAnswerer), so it is no basis to say a node is or is not in the
// swarm either. It does no I/O and takes no refresh lock, so the agents service can ask on
// every enrolment. The agents service is its consumer: it believes a node an agent claims at
// enrolment only when this list holds it, and it checks how old the list is itself.
func (c *Clusters) SwarmNodeIDs(envID string) (ids []string, fetchedAt time.Time, ok bool) {
	st, found := c.Cached(envID)
	if !found || !st.Known() || !st.Read.ListsAnswerer(st.AnsweredBy) {
		return nil, time.Time{}, false
	}
	ids = make([]string, 0, len(st.Read.Nodes))
	for _, n := range st.Read.Nodes {
		ids = append(ids, n.ID)
	}
	return ids, st.FetchedAt, true
}

// SwarmNodeHostnames is the host name (Description.Hostname) of each swarm node in the node
// list last read for envID, by node ID, and when that list was read. ok follows SwarmNodeIDs,
// the same believability rule on the same cached state: false when no list is held, the quorum
// is lost, or the list does not name the manager that answered it. It does no I/O and takes no
// refresh lock. The map is the caller's own. The agents service compares an enrolling agent's
// host name with it.
func (c *Clusters) SwarmNodeHostnames(envID string) (hosts map[string]string, fetchedAt time.Time, ok bool) {
	st, found := c.Cached(envID)
	if !found || !st.Known() || !st.Read.ListsAnswerer(st.AnsweredBy) {
		return nil, time.Time{}, false
	}
	hosts = make(map[string]string, len(st.Read.Nodes))
	for _, n := range st.Read.Nodes {
		hosts[n.ID] = n.Hostname
	}
	return hosts, st.FetchedAt, true
}

// NodeList is the swarm's node list as last read for envID, with each node's role, and when it
// was read. It is believed under the one rule SwarmNodeIDs applies: ok is false when nothing was
// read yet, the quorum is lost, or the list does not name the manager that answered it (which
// includes a read of the server's own socket), so a node's absence from it is only ever judged on
// a list a manager of the swarm stood behind. The returned slice is a copy; the caller applies
// its own age limit. It does no I/O and takes no refresh lock.
func (c *Clusters) NodeList(envID string) (nodes []dockerx.NodeRow, fetchedAt time.Time, ok bool) {
	st, found := c.Cached(envID)
	if !found || !st.Known() || !st.Read.ListsAnswerer(st.AnsweredBy) {
		return nil, time.Time{}, false
	}
	return slices.Clone(st.Read.Nodes), st.FetchedAt, true
}

// RefreshNodeList is NodeList after a read of the environment's cluster when the held list is
// missing or older than minAge. A read that is running already is waited for and its list is
// the answer, so concurrent callers share one read; ctx and the cluster read timeout bound it.
// A failed read leaves the state as the read records it, and NodeList then judges what is held.
//
// Unlike RefreshSwarmNodeIDs it reads an environment that was never read: it serves an Admin's
// explicit fold, one request at a time, not a burst of enrolments that must not drive the
// managers.
func (c *Clusters) RefreshNodeList(ctx context.Context, envID string, minAge time.Duration) (nodes []dockerx.NodeRow, fetchedAt time.Time, ok bool) {
	if st, found := c.Cached(envID); found && !st.FetchedAt.IsZero() && c.now().Sub(st.FetchedAt) < minAge {
		return c.NodeList(envID)
	}
	e := c.entry(envID)
	if e.refresh.TryLock() {
		_ = c.refresh(ctx, envID, e) // a failed read leaves the state as it records it
		e.refresh.Unlock()
		return c.NodeList(envID)
	}
	// A read is running: wait for it, then take the list it left. The wait ends with ctx, so
	// a cancelled request does not sit out the read; the waiter that is left behind lets go of
	// the lock as soon as the read does, and the read is bounded by the cluster read timeout.
	done := make(chan struct{})
	go func() {
		e.refresh.Lock()
		defer e.refresh.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return c.NodeList(envID)
}

// RefreshSwarmNodeIDs is SwarmNodeIDs after one more read of the environment's cluster, for an
// enrolment whose node the held list lacks: a node that joined the swarm since the last read
// (the cache reads every 15 seconds) is then usually found at the agent's first try instead of
// a refusal. It is bounded so that enrolments cannot drive the managers: the read is made only
// when the last attempt is at least minAge old, and only when no read of the environment is
// running already (it never waits for one; that read's list answers). An environment never
// read is not read here. ctx bounds the read.
func (c *Clusters) RefreshSwarmNodeIDs(ctx context.Context, envID string, minAge time.Duration) (ids []string, fetchedAt time.Time, ok bool) {
	if e, found := c.lookup(envID); found && e.refresh.TryLock() {
		e.mu.Lock()
		attempted := e.state.AttemptedAt
		e.mu.Unlock()
		if !attempted.IsZero() && c.now().Sub(attempted) >= minAge {
			_ = c.refresh(ctx, envID, e) // a failed read leaves the state as it records it
		}
		e.refresh.Unlock()
	}
	return c.SwarmNodeIDs(envID)
}

// SetRestartLoopMute puts a mute or an unmute of a service into the cached state at once, so
// the page that asked sees it without waiting for the next read (the mute itself is in the
// store already). The maps of a state are shared with whoever holds a copy, so they are
// replaced, never changed.
func (c *Clusters) SetRestartLoopMute(envID, serviceID string, muted bool) {
	e, ok := c.lookup(envID)
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	set := make(map[string]bool, len(e.state.MutedServices)+1)
	for id := range e.state.MutedServices {
		set[id] = true
	}
	if muted {
		set[serviceID] = true
	} else {
		delete(set, serviceID)
	}
	e.state.MutedServices = set
	if l, flagged := e.state.RestartLoops[serviceID]; flagged && l.Muted != muted {
		loops := make(map[string]RestartLoop, len(e.state.RestartLoops))
		for id, v := range e.state.RestartLoops {
			loops[id] = v
		}
		l.Muted = muted
		loops[serviceID] = l
		e.state.RestartLoops = loops
	}
}

// SetContainerRestartLoopMute puts a mute or an unmute of a container (by ContainerLoopKey)
// into the cached state at once, as SetRestartLoopMute does for a service: the maps are
// replaced, never changed, because copies of the state share them.
func (c *Clusters) SetContainerRestartLoopMute(envID, key string, muted bool) {
	e, ok := c.lookup(envID)
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	set := make(map[string]bool, len(e.state.MutedContainers)+1)
	for k := range e.state.MutedContainers {
		set[k] = true
	}
	if muted {
		set[key] = true
	} else {
		delete(set, key)
	}
	e.state.MutedContainers = set
	if l, flagged := e.state.ContainerLoops[key]; flagged && l.Muted != muted {
		loops := make(map[string]ContainerLoop, len(e.state.ContainerLoops))
		for k, v := range e.state.ContainerLoops {
			loops[k] = v
		}
		l.Muted = muted
		loops[key] = l
		e.state.ContainerLoops = loops
	}
}

// muteKindContainer is the kind of a mute of a standalone container. Its target is the
// container's ContainerLoopKey.
const muteKindContainer = "container"

// mutedContainerKeys reads the containers whose alerts are muted in one environment. When the
// store cannot be read the mutes the last read held are kept.
func (c *Clusters) mutedContainerKeys(ctx context.Context, envID string, previous map[string]bool) []string {
	rows, err := c.svc.st.RQ.ListRestartLoopMutes(ctx, envID)
	if err != nil {
		c.log.Error("could not read the restart-loop mutes", "environment", envID, "error", err)
		keys := make([]string, 0, len(previous))
		for k := range previous {
			keys = append(keys, k)
		}
		return keys
	}
	var keys []string
	for _, r := range rows {
		if r.Kind == muteKindContainer {
			keys = append(keys, r.TargetID)
		}
	}
	return keys
}

// muteKindService is the kind of a mute of a swarm service.
const muteKindService = "service"

// mutedServiceIDs reads the services whose alerts are muted in one environment. When the
// store cannot be read the mutes the last read held are kept, so a database hiccup does not
// unmute anything.
func (c *Clusters) mutedServiceIDs(ctx context.Context, envID string, previous map[string]bool) []string {
	rows, err := c.svc.st.RQ.ListRestartLoopMutes(ctx, envID)
	if err != nil {
		c.log.Error("could not read the restart-loop mutes", "environment", envID, "error", err)
		ids := make([]string, 0, len(previous))
		for id := range previous {
			ids = append(ids, id)
		}
		return ids
	}
	var ids []string
	for _, r := range rows {
		if r.Kind == muteKindService {
			ids = append(ids, r.TargetID)
		}
	}
	return ids
}

// pruneMutes deletes the mutes of services a successful read no longer lists.
func (c *Clusters) pruneMutes(ctx context.Context, envID string, stale []string) {
	for _, id := range stale {
		if _, err := c.svc.st.Q.DeleteRestartLoopMute(ctx, sqlc.DeleteRestartLoopMuteParams{EnvID: envID, Kind: muteKindService, TargetID: id}); err != nil {
			c.log.Error("could not delete the restart-loop mute of a removed service", "environment", envID, "service", id, "error", err)
		}
	}
}

// LeaderAgent is the ID of the agent on the leading manager as of the last read,
// or empty. It does no I/O.
func (c *Clusters) LeaderAgent(envID string) string {
	st, _ := c.Cached(envID)
	return st.LeaderAgentID
}

// candidates are the connected managers a read may go to, best first: the leader
// first, then those
// the node list does not call unreachable, then the one with the fewest recent
// tunnel failures, then the lowest agent ID so that the choice is stable.
func (c *Clusters) candidates(in RollupInput, e *clusterEntry, needClient bool) []AgentView {
	var st ClusterState
	var failures map[string]int
	if e != nil {
		e.mu.Lock()
		st = e.state
		failures = e.recentFailures(c.now())
		e.mu.Unlock()
	}
	reach := map[string]string{}
	for _, n := range st.Read.Nodes {
		reach[n.ID] = n.Reachability
	}
	var out []AgentView
	for _, a := range connectedAgents(in) {
		if a.Role != roleManager {
			continue
		}
		if needClient {
			if _, _, err := c.svc.mon.Client(a.TargetKey()); err != nil {
				continue
			}
		}
		out = append(out, a)
	}
	leader := func(a AgentView) bool { return a.SwarmNodeID != "" && a.SwarmNodeID == st.LeaderNodeID }
	unreachable := func(a AgentView) bool { return reach[a.SwarmNodeID] == "unreachable" }
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if la, lb := leader(a), leader(b); la != lb {
			return la
		}
		if ua, ub := unreachable(a), unreachable(b); ua != ub {
			return !ua
		}
		if fa, fb := failures[a.ID], failures[b.ID]; fa != fb {
			return fa < fb
		}
		return a.ID < b.ID
	})
	return out
}

// recentFailures counts each agent's tunnel failures inside failureWindow and
// forgets the older ones. The caller holds e.mu.
func (e *clusterEntry) recentFailures(now time.Time) map[string]int {
	out := make(map[string]int, len(e.failures))
	for id, ts := range e.failures {
		kept := ts[:0]
		for _, t := range ts {
			if now.Sub(t) < failureWindow {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(e.failures, id)
			continue
		}
		e.failures[id] = kept
		out[id] = len(kept)
	}
	return out
}

// ClusterRead runs a read of the cluster on one manager of the environment and
// returns its error. The manager is the leader when it is connected, else one the
// node list does not call unreachable, else the one with the fewest recent tunnel
// failures. When the read fails because the tunnel to that manager is gone, and for
// no other reason, it is run once more on another manager, and the caller sees
// only the second answer: that the first manager stopped answering is said once in
// the environment's feed, on the health stream and in the audit log (D-43).
//
// There is no variant that changes anything, and fn must not either: the retry is
// safe only for a read (D-42). ErrNoManager means no manager agent is connected.
func (c *Clusters) ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return err
	}
	_, err = c.read(ctx, in, fn)
	return err
}

// StreamOnManager runs fn on one manager of the environment, once, for a stream the
// caller keeps open for as long as it reads it (a followed service log). The manager is the
// one a cluster read would choose: the leader when it is connected, else the best of the
// others, and the server's own socket for a local swarm manager. fn is never run again
// on another manager, whatever it returns: a stream that dropped has already shown part
// of its answer, so the caller resumes from what it showed, and a tunnel error is noted
// against the manager so that the next choice leaves it. It is a read: nothing may be
// changed through it. ErrNoManager means no manager agent is connected.
func (c *Clusters) StreamOnManager(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return err
	}
	_, err = c.readWith(ctx, in, fn, false)
	return err
}

// IsSwarm reports whether the environment is a swarm: an agent environment whose agents
// run on swarm nodes, or the local socket of a swarm node. A local socket that has not
// been probed yet is ErrOffline, because what it is is not known.
func (c *Clusters) IsSwarm(ctx context.Context, envID string) (bool, error) {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return false, err
	}
	if in.Kind == KindLocal {
		switch in.Local.Probe.Type {
		case dockerx.TypeSwarmManager, dockerx.TypeSwarmWorker:
			return true, nil
		case "":
			return false, fmt.Errorf("%w: the local engine has not been probed yet", ErrOffline)
		}
		return false, nil
	}
	return in.EnvType == envTypeSwarm, nil
}

// read is ClusterRead over an input already taken, and also says which manager
// answered.
func (c *Clusters) read(ctx context.Context, in RollupInput, fn func(*dockerx.Client) error) (AgentView, error) {
	return c.readWith(ctx, in, fn, true)
}

// readWith is read, and when retry is false it never runs fn on a second manager: a tunnel
// error is noted against the manager and returned.
func (c *Clusters) readWith(ctx context.Context, in RollupInput, fn func(*dockerx.Client) error, retry bool) (AgentView, error) {
	if in.Kind == KindLocal && in.Local.Probe.Type == dockerx.TypeSwarmManager {
		// The server's own socket is a swarm manager: it is the one engine there is, so
		// there is no choice to make and no other manager to fail over to.
		cli, _, err := c.svc.mon.Client(in.EnvID)
		if err != nil {
			return AgentView{}, err
		}
		return AgentView{}, fn(cli)
	}
	if in.Kind != KindAgent || in.EnvType != envTypeSwarm {
		return AgentView{}, fmt.Errorf("envs: %s is not a swarm environment reached through agents", in.EnvID)
	}
	e := c.entry(in.EnvID)
	cands := c.candidates(in, e, true)
	if len(cands) == 0 {
		for _, a := range connectedAgents(in) {
			if a.Role == roleManager {
				return AgentView{}, fmt.Errorf("%w: no manager's engine has answered yet", ErrOffline)
			}
		}
		return AgentView{}, ErrNoManager
	}
	first := cands[0]
	c.noteChoice(ctx, in, e, first)

	err := c.run(first, fn)
	if err == nil {
		return first, nil
	}
	gone := errors.Is(err, tunnel.ErrAgentGone)
	demoted := first.Socket && ReasonFor(err) == ReasonNotAManager
	switch {
	case demoted:
		// The folded host's engine refused as a worker: it was demoted since it was last
		// probed. The probe interval bounds how long its role would stay wrong, and this
		// refusal is the earlier signal, so probe it now. The engine did not run the call,
		// so the read is repeated on the next manager like one whose tunnel is gone.
		c.svc.mon.Kick(SocketTarget(in.EnvID))
	case gone:
		// The tunnel to that manager is gone: a read is safe to repeat, once.
		c.noteFailure(e, first.ID)
	default:
		return first, err
	}
	if !retry || len(cands) < 2 {
		return first, err
	}
	next := cands[1]
	if err := c.run(next, fn); err != nil {
		if errors.Is(err, tunnel.ErrAgentGone) {
			c.noteFailure(e, next.ID)
		}
		return next, err
	}
	if gone {
		c.failover(ctx, in, e, first, next)
	} else {
		// A demotion is not an outage: no "unreachable" event, the next read chooses
		// again from the role the kicked probe finds.
		e.mu.Lock()
		e.state.InUse = next.ID
		e.mu.Unlock()
	}
	return next, nil
}

// run calls fn with the Docker client of one manager's tunnel.
func (c *Clusters) run(a AgentView, fn func(*dockerx.Client) error) error {
	cli, _, err := c.svc.mon.Client(a.TargetKey())
	if err != nil {
		return fmt.Errorf("manager %s: %w", nodeName(a), err)
	}
	return fn(cli)
}

func (c *Clusters) noteFailure(e *clusterEntry, agentID string) {
	e.mu.Lock()
	e.failures[agentID] = append(e.failures[agentID], c.now())
	e.mu.Unlock()
}

// noteChoice records the manager a read is about to go to. When the manager in use
// before it is gone, because its agent disconnected between reads, that is a
// failover as much as one found under a read.
func (c *Clusters) noteChoice(ctx context.Context, in RollupInput, e *clusterEntry, chosen AgentView) {
	e.mu.Lock()
	prev := e.state.InUse
	e.mu.Unlock()
	if prev == "" || prev == chosen.ID {
		e.mu.Lock()
		e.state.InUse = chosen.ID
		e.mu.Unlock()
		return
	}
	for _, a := range in.Agents {
		if a.ID == prev && !a.Revoked && !a.Connected {
			c.failover(ctx, in, e, a, chosen)
			return
		}
	}
	// The one in use is fine, or gone for good: the leader moved, nothing to say.
	e.mu.Lock()
	e.state.InUse = chosen.ID
	e.mu.Unlock()
}

// failover says that from stopped answering and to took over, once however many
// reads noticed: the first to find the manager in use still pointing at from does
// it under the entry's lock, and the others find it already moved.
func (c *Clusters) failover(ctx context.Context, in RollupInput, e *clusterEntry, from, to AgentView) {
	now := c.now()
	e.mu.Lock()
	if e.state.InUse != "" && e.state.InUse != from.ID {
		e.mu.Unlock()
		return
	}
	e.state.InUse = to.ID
	e.away[from.ID] = awayManager{node: nodeName(from), since: now}
	e.mu.Unlock()

	fromNode, toNode := nodeName(from), nodeName(to)
	msg := fmt.Sprintf("Manager %s unreachable, using %s", fromNode, toNode)
	c.log.Warn("a manager stopped answering; using another", "environment", in.EnvID, "from", from.ID, "to", to.ID)

	if c.pub != nil {
		c.pub.Publish(HealthEvent{Type: EventFailover, EnvID: in.EnvID, At: now, Data: FailoverData{
			FromAgentID: from.ID, FromNode: fromNode, ToAgentID: to.ID, ToNode: toNode,
		}})
		c.pub.Notify(in.EnvID)
	}
	if c.events != nil {
		c.events.Inject(to.TargetKey(), dockerx.EventRow{
			ID:   fmt.Sprintf("tierplan-%d-%s-%s", now.UnixNano(), from.ID, to.ID),
			Time: now.UTC(), TimeNano: now.UnixNano(),
			Type: eventTypeTierPlan, Action: "failover", ActorID: in.EnvID, Name: msg,
			Attributes: map[string]string{"from": fromNode, "to": toNode},
		})
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	if err := c.svc.aud.Record(actx, audit.Entry{
		Actor:  audit.Actor{Type: audit.ActorSystem, ID: agentHubActor, Name: agentHubActor},
		Action: audit.ActionEnvironmentFailover, TargetType: targetEnvironment, TargetID: in.EnvID, EnvID: in.EnvID,
		Result:  audit.ResultSuccess,
		Details: map[string]string{"from": fromNode, "to": toNode},
	}); err != nil {
		c.log.Error("audit a manager failover", "environment", in.EnvID, "error", err)
	}
}

// State is the cluster state of an environment, read again when what it holds is
// older than the TTL. Reads of one environment share a single call.
func (c *Clusters) State(ctx context.Context, envID string) (ClusterState, error) {
	e, ok := c.lookup(envID)
	if !ok {
		if !c.svc.Known(ctx, envID) {
			return ClusterState{}, ErrNotFound
		}
		e = c.entry(envID)
	}
	fresh := func() (ClusterState, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		st := e.state
		return st, !st.AttemptedAt.IsZero() && c.now().Sub(st.AttemptedAt) < c.ttl
	}
	if st, ok := fresh(); ok {
		return st, nil
	}
	e.refresh.Lock()
	defer e.refresh.Unlock()
	if st, ok := fresh(); ok {
		return st, nil
	}
	err := c.refresh(ctx, envID, e)
	st, _ := c.Cached(envID)
	return st, err
}

// Refresh reads the environment's cluster now. It returns what the read returned:
// an error that maps to no_quorum or not_a_manager still records that in the state.
func (c *Clusters) Refresh(ctx context.Context, envID string) error {
	e := c.entry(envID)
	e.refresh.Lock()
	defer e.refresh.Unlock()
	return c.refresh(ctx, envID, e)
}

// refresh is the read of one environment, by what it is. The caller holds
// e.refresh.
func (c *Clusters) refresh(ctx context.Context, envID string, e *clusterEntry) error {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var rerr error
	standalone := false
	switch {
	case in.Kind == KindLocal:
		standalone = in.Local.Probe.Type == dockerx.TypeStandalone
		rerr = c.refreshLocal(rctx, in, e)
	case in.EnvType == envTypeSwarm:
		rerr = c.refreshSwarm(rctx, in, e)
	default:
		standalone = true
		rerr = c.refreshContainers(rctx, in, e)
	}
	// Containers that keep dying are told from the events of every node, so whatever kind of
	// environment this is, and whatever came of the cluster read.
	c.observeContainerLoops(ctx, in, e, standalone)
	return rerr
}

func (c *Clusters) refreshSwarm(ctx context.Context, in RollupInput, e *clusterEntry) error {
	var read dockerx.ClusterRead
	used, err := c.read(ctx, in, func(cli *dockerx.Client) error {
		r, err := cli.Cluster(ctx)
		read = r
		return err
	})
	c.apply(ctx, in, e, read, used.SwarmNodeID, err)
	if err == nil && c.reaper != nil {
		// Each successful node list is what an agent's node is missing from or not
		// (D-10). The read's own deadline is nearly spent, and the writes that may
		// follow are not part of it.
		octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
		defer cancel()
		c.reaper.Observe(octx, in.EnvID, read, used.SwarmNodeID)
	}
	return err
}

// refreshLocal reads the Docker socket of the server's own host: a swarm manager's
// cluster, or a standalone engine's containers. A worker has nothing cluster-wide.
func (c *Clusters) refreshLocal(ctx context.Context, in RollupInput, e *clusterEntry) error {
	switch in.Local.Probe.Type {
	case dockerx.TypeSwarmManager:
		cli, _, err := c.svc.mon.Client(in.EnvID)
		if err != nil {
			return err
		}
		read, err := cli.Cluster(ctx)
		// The server's own socket has no agent to name as the answerer.
		c.apply(ctx, in, e, read, "", err)
		return err
	case dockerx.TypeStandalone:
		return c.refreshContainers(ctx, in, e)
	}
	return nil
}

// apply records the outcome of a read of the cluster. answeredBy is the swarm node ID of the
// manager whose agent answered, empty for the local socket.
func (c *Clusters) apply(ctx context.Context, in RollupInput, e *clusterEntry, read dockerx.ClusterRead, answeredBy string, err error) {
	now := c.now()
	// The mutes are read once per successful read, before the state is locked. The read's own
	// deadline is nearly spent by now, so the store gets one of its own.
	var mutedIDs []string
	if err == nil {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
		defer cancel()
		e.mu.Lock()
		previous := e.state.MutedServices
		e.mu.Unlock()
		mutedIDs = c.mutedServiceIDs(sctx, in.EnvID, previous)
		_, _, stale := ApplyMutes(nil, mutedIDs, read.Services)
		c.pruneMutes(sctx, in.EnvID, stale)
	}
	changed := false
	e.mu.Lock()
	e.state.AttemptedAt = now
	switch {
	case err == nil:
		changed = e.state.NoQuorum
		e.state.Read, e.state.FetchedAt, e.state.AnsweredBy = read, now, answeredBy
		e.state.ServiceRefs = read.ServiceRefs
		e.state.NoQuorum, e.state.NoQuorumSince = false, time.Time{}
		e.state.LeaderNodeID, e.state.LeaderAgentID = "", ""
		for _, n := range read.Nodes {
			if n.Leader {
				e.state.LeaderNodeID = n.ID
			}
		}
		for _, a := range in.Agents {
			if !a.Revoked && a.SwarmNodeID != "" && a.SwarmNodeID == e.state.LeaderNodeID {
				e.state.LeaderAgentID = a.ID
			}
		}
		failing, total := FailingServices(read.Services, now, c.grace)
		e.state.Failing = &FailingCounts{Failing: failing, Total: total}
		found := e.loops.Observe(now, read.FailedTasks, read.Services, in.RestartLoopFailures, in.RestartLoopWindow)
		e.state.RestartLoops, e.state.MutedServices, _ = ApplyMutes(found, mutedIDs, read.Services)
		e.state.HistoryLimit = read.HistoryLimit
	case ReasonFor(err) == ReasonNoQuorum:
		if !e.state.NoQuorum {
			e.state.NoQuorum, e.state.NoQuorumSince = true, now
			changed = true
		}
		e.state.Failing = nil
		// What was seen stays in the tracker, so the loops are back with the quorum.
		e.state.RestartLoops = nil
		e.state.MutedServices = nil
	}
	e.mu.Unlock()
	if changed && c.pub != nil {
		c.pub.Notify(in.EnvID)
	}
}

// refreshContainers counts the failing containers of a standalone engine: the
// local socket's, or the one agent of a standalone host.
func (c *Clusters) refreshContainers(ctx context.Context, in RollupInput, e *clusterEntry) error {
	key, ok := c.svc.primary(in)
	if !ok {
		return nil
	}
	snap, _, err := c.snaps.Get(ctx, key)
	if err != nil {
		return err
	}
	cli, _, err := c.svc.mon.Client(key)
	if err != nil {
		return err
	}
	failing, total := FailingContainers(ctx, snap.Containers, e.policies, func(ctx context.Context, ids []string) (map[string]dockerx.RestartPolicy, error) {
		return cli.RestartPolicies(ctx, ids)
	})
	e.mu.Lock()
	e.state.AttemptedAt = c.now()
	e.state.Failing = &FailingCounts{Failing: failing, Total: total}
	e.mu.Unlock()
	return nil
}

// RefreshAll reads every enabled environment, a few at a time, each bounded by the
// timeout. One that cannot be read is skipped; what it cost is in its own state.
func (c *Clusters) RefreshAll(ctx context.Context) {
	rows, err := c.svc.st.RQ.ListEnvironments(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.log.Warn("list environments to read their clusters", "error", err)
		}
		return
	}
	keep := make(map[string]struct{}, len(rows))
	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshParallel)
	for _, row := range rows {
		keep[row.ID] = struct{}{}
		if row.Enabled == 0 {
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := c.Refresh(ctx, row.ID); err != nil && ctx.Err() == nil {
				c.log.Debug("read an environment's cluster", "environment", row.ID, "error", err)
			}
		}()
	}
	wg.Wait()
	c.mu.Lock()
	for id := range c.entries {
		if _, ok := keep[id]; !ok {
			delete(c.entries, id)
		}
	}
	c.mu.Unlock()
}

// Run reads every environment now and then every Interval until ctx ends.
func (c *Clusters) Run(ctx context.Context) {
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		c.RefreshAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Manager is the monitor key a one-engine read of the environment goes to: for a
// swarm, the manager a cluster read would choose, so the dashboard follows the
// leader too; for anything else, Primary.
func (c *Clusters) Manager(in RollupInput) (string, bool) {
	if in.Kind != KindAgent || in.EnvType != envTypeSwarm {
		return Primary(in)
	}
	e, _ := c.lookup(in.EnvID)
	if cands := c.candidates(in, e, false); len(cands) > 0 {
		return cands[0].TargetKey(), true
	}
	return Primary(in)
}

// WithAddressSpaces sets the reader whose summaries View adds to every cluster view, so the
// rollup and the overview can tell a swarm that is out of address space. It returns c.
func (c *Clusters) WithAddressSpaces(a *AddressSpaces) *Clusters {
	c.addrs = a
	return c
}

// notifyHealth tells whoever shows health that an environment's may have changed. Safe on a nil
// Clusters or one with no publisher.
func (c *Clusters) notifyHealth(envID string) {
	if c != nil && c.pub != nil {
		c.pub.Notify(envID)
	}
}

// View is the cluster view of an environment's rollup input, worked out from the
// last read with no I/O; it is nil for an environment nothing is known of. It also
// forgets a manager that has come back. The address space summary is added to every
// view, and makes one of an environment whose cluster nothing else is known of.
func (c *Clusters) View(in RollupInput) *ClusterView {
	v := c.view(in)
	if c.addrs == nil {
		return v
	}
	if sum, ok := c.addrs.Summary(in.EnvID); ok {
		if v == nil {
			v = &ClusterView{}
		}
		v.AddressSpace = &sum
	}
	return v
}

func (c *Clusters) view(in RollupInput) *ClusterView {
	e, ok := c.lookup(in.EnvID)
	var st ClusterState
	var away []NodeSince
	if ok {
		e.mu.Lock()
		st = e.state
		for id, m := range e.away {
			back := false
			listed := false
			for _, a := range in.Agents {
				if a.ID == id {
					listed = true
					back = a.Connected
				}
			}
			if back || !listed {
				delete(e.away, id)
				continue
			}
			away = append(away, NodeSince{Node: m.node, Since: m.since})
		}
		e.mu.Unlock()
	}

	v := &ClusterView{Failing: st.Failing}
	switch {
	case in.Kind == KindLocal:
		// The server's own socket: a swarm manager's nodes, or a standalone engine's
		// failing containers. Nothing is known before the first read.
		if !ok {
			return nil
		}
		if v.Known = st.Known(); v.Known {
			fillFromNodes(v, st)
		}
		return v
	case in.EnvType != envTypeSwarm:
		// A standalone host has only its failing containers to add.
		if !ok {
			return nil
		}
		return v
	}
	v.Known = st.Known()
	v.NoQuorum, v.NoQuorumSince = st.NoQuorum, st.NoQuorumSince
	if v.Known {
		fillFromNodes(v, st)
		v.FoldedNodeGone = foldedNodeGone(in, st)
	}
	v.NotAManager = notAManager(in)
	sort.Slice(away, func(i, j int) bool { return away[i].Node < away[j].Node })
	v.ManagersUnreachable = append(away, v.ManagersUnreachable...)
	return v
}

// foldedNodeGone is the folded host as a node the swarm no longer lists (D-09), or nil. It
// needs a node list with nodes in it and a socket whose engine is answering, so that an
// unreachable engine is reported as that and not as a node that left. A read is only ever
// answered by a manager, so the list is the swarm's.
func foldedNodeGone(in RollupInput, st ClusterState) *NodeSince {
	if len(st.Read.Nodes) == 0 {
		return nil
	}
	for _, a := range in.Agents {
		if !a.Socket || a.SwarmNodeID == "" || a.Target.State != StateOnline {
			continue
		}
		for _, n := range st.Read.Nodes {
			if n.ID == a.SwarmNodeID {
				return nil
			}
		}
		return &NodeSince{Node: nodeName(a), Since: st.FetchedAt}
	}
	return nil
}

// fillFromNodes fills the counts and per-node problems from the node list.
func fillFromNodes(v *ClusterView, st ClusterState) {
	v.NodesTotal = len(st.Read.Nodes)
	for _, n := range st.Read.Nodes {
		if n.State == "ready" {
			v.NodesReady++
		}
		if n.Availability == "active" && (n.State == "ready" || n.State == "down") {
			v.ExpectedAgents++
		}
		if n.Leader {
			v.LeaderPresent = true
		}
		name := cleanText(n.Hostname, maxNodeLen)
		if name == "" {
			name = cleanText(n.ID, maxNodeLen)
		}
		if n.Role == roleManager && n.Reachability == "unreachable" {
			v.ManagersUnreachable = append(v.ManagersUnreachable, NodeSince{Node: name, Since: st.FetchedAt})
		}
		if major, ok := engineMajor(n.EngineVersion); ok && major < minEngineMajor {
			v.UnsupportedNodes = append(v.UnsupportedNodes, NodeSince{Node: name, Since: st.FetchedAt})
		}
	}
}

// notAManager is whether agents are present but none of them is a manager, so no
// cluster question can be asked (D-44).
func notAManager(in RollupInput) bool {
	any := false
	for _, a := range in.Agents {
		if a.Revoked || !a.presentAt(in.Now, in.OfflineAfter) {
			continue
		}
		if a.Role == roleManager {
			return false
		}
		any = true
	}
	return any
}

// engineMajor is the major version of an engine version such as "29.1.0" or
// "25.0.0-beta.1"; ok is false for one that does not start with a number.
func engineMajor(v string) (int, bool) {
	head, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	n, err := strconv.Atoi(head)
	return n, err == nil
}

// ManagerPolicy is what the agent of the manager a cluster write goes to will forward, as its
// owner set it. Known is false when no agent is in the way: the server's own socket, or no
// manager connected.
type ManagerPolicy struct {
	Known              bool
	ReadOnly           bool
	PrivilegedServices bool
}

// ManagerPolicyOf reads the policy of the manager a cluster read would choose from a rollup input,
// with no I/O.
func (c *Clusters) ManagerPolicyOf(in RollupInput) ManagerPolicy {
	if in.Kind != KindAgent {
		return ManagerPolicy{}
	}
	key, ok := c.Manager(in)
	if !ok {
		return ManagerPolicy{}
	}
	for _, a := range connectedAgents(in) {
		if a.TargetKey() == key {
			return ManagerPolicy{Known: true, ReadOnly: a.ReadOnly, PrivilegedServices: a.PrivilegedServices}
		}
	}
	return ManagerPolicy{}
}

// ManagerPolicy is ManagerPolicyOf over the environment's current rollup input.
func (c *Clusters) ManagerPolicy(ctx context.Context, envID string) (ManagerPolicy, error) {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return ManagerPolicy{}, err
	}
	return c.ManagerPolicyOf(in), nil
}

// The states of one manager's privileged-services opt-in (TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES).
const (
	// ManagerAllows is a manager whose connected agent reports the opt-in, or one reached through
	// TierPlan's own Docker socket.
	ManagerAllows = "allows"
	// ManagerRefuses is a manager whose connected agent does not report the opt-in.
	ManagerRefuses = "refuses"
	// ManagerUnknown is a manager no connected agent speaks for. It never counts as allowing.
	ManagerUnknown = "unknown"
)

// ErrNoManagerList is returned by ManagerPolicies when the swarm's managers cannot be listed: the
// node list was never read, the quorum is lost, or the list does not name the manager that gave it.
var ErrNoManagerList = errors.New("the swarm's manager list cannot be read")

// ManagerPolicyRow is one manager of a swarm and where its privileged-services opt-in stands.
type ManagerPolicyRow struct {
	// NodeID is the manager's swarm node ID and Hostname the host name the swarm lists for it.
	NodeID, Hostname string
	// State is ManagerAllows, ManagerRefuses or ManagerUnknown.
	State string
	// LocalSocket is true for a manager reached only through TierPlan's own Docker socket, which
	// counts as allowing.
	LocalSocket bool
}

// ManagerPolicies is the privileged-services opt-in of every manager of the swarm of envID, one row
// per manager, ordered by host name and then node ID so that the same swarm reads the same on
// every call. Workers are never listed.
//
// Why every manager: a service the virtual IP runs has to survive a leader change, and the next
// write may go to any manager, not to the one ManagerPolicyOf names for this one. The rows are read
// from the swarm's own node list (refreshed when stale), never from the agents that happen to be
// enrolled, so a manager with no agent shows as unknown instead of being missed.
//
// A manager is allows when its agent reports the opt-in, refuses when its agent does not, and
// unknown when no connected, non-revoked agent runs on it. The one exception is a manager reached
// through TierPlan's own Docker socket (the folded host, or the host of a Local environment):
// whoever mounted that socket already gave TierPlan root there, so it is allows with LocalSocket
// set. The agent stays the enforcement point: it refuses a spec its owner did not allow whatever
// this table says, so a wrong row here cannot turn a refusal into an allowance.
//
// An unreadable manager list is an error (ErrNoManagerList), never an empty table.
func (c *Clusters) ManagerPolicies(ctx context.Context, envID string) ([]ManagerPolicyRow, error) {
	in, err := c.svc.Input(ctx, envID, c.now())
	if err != nil {
		return nil, err
	}
	nodes, _, ok := c.RefreshNodeList(ctx, envID, c.ttl)
	if !ok && in.Kind == KindLocal {
		// A read of the server's own socket names no agent as its answerer, so NodeList does not
		// believe it. For the gate it is a manager's own list, believed when it holds this host.
		if st, found := c.Cached(envID); found && st.Known() && st.Read.ListsAnswerer(in.Local.Probe.SwarmNodeID) {
			nodes, ok = slices.Clone(st.Read.Nodes), true
		}
	}
	if !ok {
		return nil, ErrNoManagerList
	}
	return managerPolicyRows(in, nodes), nil
}

// managerPolicyRows is the join ManagerPolicies makes, with no I/O: the managers of nodes, each
// matched by swarm node ID to the connected, non-revoked agents of in.
func managerPolicyRows(in RollupInput, nodes []dockerx.NodeRow) []ManagerPolicyRow {
	agents := connectedAgents(in)
	var rows []ManagerPolicyRow
	for _, n := range nodes {
		if n.Role != roleManager {
			continue
		}
		row := ManagerPolicyRow{NodeID: n.ID, Hostname: n.Hostname, State: ManagerUnknown}
		if in.Kind == KindLocal && in.Local.Probe.Type == dockerx.TypeSwarmManager &&
			in.Local.Probe.SwarmNodeID != "" && in.Local.Probe.SwarmNodeID == n.ID {
			row.State, row.LocalSocket = ManagerAllows, true
			rows = append(rows, row)
			continue
		}
		for _, a := range agents {
			if a.SwarmNodeID == "" || a.SwarmNodeID != n.ID {
				continue
			}
			switch {
			case a.Socket:
				row.State, row.LocalSocket = ManagerAllows, true
			case row.LocalSocket:
				// The socket already settled this manager.
			case !a.PrivilegedServices:
				row.State = ManagerRefuses
			case row.State == ManagerUnknown:
				row.State = ManagerAllows
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Hostname != rows[j].Hostname {
			return rows[i].Hostname < rows[j].Hostname
		}
		return rows[i].NodeID < rows[j].NodeID
	})
	return rows
}
