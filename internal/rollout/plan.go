// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// The list of what an update covers is made from fresh facts before anything starts, so that a person sees before the
// click what will follow (D-08), and made again when a stage opens (D-10, D-29): see openStage. Both go by the rules here.
// Making the list only reads.

const (
	// planAtOnce is how many environments are asked at once.
	planAtOnce = 8
	// planReadLimit is how long the hosts of one environment may take to answer, together. One that does not is skipped as
	// unreachable, and the others are not kept waiting.
	planReadLimit = 10 * time.Second
	// planAllLimit is how long the hosts of all environments may take for the list before an update, which a person
	// waits for. What was not read by then is skipped as unreachable. A stage's opening has no such limit.
	planAllLimit = 30 * time.Second
)

// Planner makes the list.
type Planner struct {
	Fleet   FleetPort
	Ingress IngressPort
	Agents  AgentPort
	// Clock times the limit of an environment's hosts; nil is the time as it is.
	Clock Clock
	Log   *slog.Logger
}

// Plan is what an update from one version to another covers beside the server.
type Plan struct {
	From, To string
	// Environments are those in which something will be updated, in the order of the proxies' work: by name, the one that
	// carries TierPlan's own route last. The agents are worked on by name alone, which is the order of their rows.
	Environments []PlanEnvironment
	// Skipped are what will be left out, and Manual what needs a command by hand. Neither is a failure.
	Skipped, Manual []PlanEntry
	// Rows are what Store.Begin writes, in the order of the work.
	Rows []Row
}

// PlanEnvironment is what will be updated in one environment: how many nodes get a new proxy and a new agent, and
// whether the virtual IP is updated.
type PlanEnvironment struct {
	ID, Name       string
	ServesTierPlan bool
	ProxyNodes     int
	VIP            bool
	// VIPSingleNode says that only one node can hold the virtual IP, so the address is away while it is updated (D-19).
	VIPSingleNode bool
	AgentNodes    int
}

// PlanEntry is what will not be updated, and why.
type PlanEntry struct {
	EnvID, Environment string
	// Swarm says that the environment is a swarm, which is what the command for an agent goes by.
	Swarm bool
	// NodeID and Node are empty where the reason is the whole environment's. Kind is that of the first row it stands for.
	NodeID, Node string
	Kind         Kind
	Reason       Reason
}

// hostKey names a row by its environment, kind and node.
type hostKey struct {
	envID  string
	kind   Kind
	nodeID string
}

func keyOf(r Row) hostKey { return hostKey{r.EnvID, r.Kind, r.NodeID} }

// reading is what one read found of an environment.
type reading struct {
	env FleetEnvironment
	// rows are the rows the environment would have, and behind those of them that do not run the target yet.
	rows   []Row
	behind map[hostKey]bool
	// away are the swarm node IDs of the nodes that the swarm has down, drained or paused.
	away             map[string]bool
	swarm, vipSingle bool
}

// Plan makes the list of an update from the version from to the version to. It changes nothing on any host.
//
// A component that runs the target already is not in the list. It gets a row, which is verified like any other, only
// when its environment has another one to update: an environment with nothing to update has no rows at all, and a part
// without rows is held while the rollout runs, so nothing is written to it.
//
// The hosts have planReadLimit for each environment and planAllLimit for all of them together.
func (p *Planner) Plan(ctx context.Context, from, to string) (Plan, error) {
	plan := Plan{From: from, To: to}
	reads, err := p.read(ctx, to, planAllLimit)
	if err != nil {
		return Plan{}, err
	}
	byEnv := map[string]reading{}
	behind := map[hostKey]bool{}
	var rows []Row
	for _, r := range reads {
		if len(r.behind) == 0 {
			continue
		}
		byEnv[r.env.ID] = r
		rows = append(rows, r.rows...)
		for k := range r.behind {
			behind[k] = true
		}
	}
	plan.Rows = inOrder(rows)

	counted := map[string]*PlanEnvironment{}
	type entry struct {
		envID, nodeID string
		reason        Reason
	}
	listed := map[entry]bool{}
	for _, row := range plan.Rows {
		if !behind[keyOf(row)] {
			continue
		}
		r := byEnv[row.EnvID]
		if row.State == StateQueued {
			e := counted[row.EnvID]
			if e == nil {
				e = &PlanEnvironment{ID: r.env.ID, Name: r.env.Name, ServesTierPlan: r.env.ServesTierPlan}
				counted[row.EnvID] = e
			}
			switch row.Kind {
			case KindProxy:
				e.ProxyNodes++
			case KindKeepalived:
				e.VIP, e.VIPSingleNode = true, r.vipSingle
			case KindAgent:
				e.AgentNodes++
			}
			continue
		}
		out := PlanEntry{
			EnvID: row.EnvID, Environment: row.EnvName, Swarm: r.swarm, NodeID: row.NodeID, Node: row.NodeName,
			Kind: row.Kind, Reason: row.Reason,
		}
		if wholeEnvironment(row.Reason) {
			out.NodeID, out.Node = "", ""
		}
		key := entry{out.EnvID, out.NodeID, out.Reason}
		if listed[key] {
			continue
		}
		listed[key] = true
		if row.State == StateManual {
			plan.Manual = append(plan.Manual, out)
		} else {
			plan.Skipped = append(plan.Skipped, out)
		}
	}
	for _, e := range counted {
		plan.Environments = append(plan.Environments, *e)
	}
	own := func(e PlanEnvironment) int {
		if e.ServesTierPlan {
			return 1
		}
		return 0
	}
	slices.SortFunc(plan.Environments, func(a, b PlanEnvironment) int {
		return cmp.Or(cmp.Compare(own(a), own(b)), byName(a.Name, a.ID, b.Name, b.ID))
	})
	return plan, nil
}

// wholeEnvironment says that a reason is one of the environment as a whole, and not of one of its hosts.
func wholeEnvironment(r Reason) bool {
	return r == ReasonAutoOff || r == ReasonUnreachable || r == ReasonNotAllowed
}

func byName(aName, aID, bName, bID string) int {
	return cmp.Or(cmp.Compare(strings.ToLower(aName), strings.ToLower(bName)), cmp.Compare(aID, bID))
}

// inOrder are the rows in the order of the work, which partsOf says.
func inOrder(rows []Row) []Row {
	var out []Row
	for _, p := range partsOf(Run{}, rows, nil) {
		out = append(out, p.Rows...)
	}
	return out
}

// read asks about every environment, planAtOnce at once, for an update to the version to. The readings are in the order
// the environments were listed in. within is how long all hosts together may take, or 0 for no such limit.
func (p *Planner) read(ctx context.Context, to string, within time.Duration) ([]reading, error) {
	envs, err := p.Fleet.Environments(ctx)
	if err != nil {
		return nil, fmt.Errorf("rollout: list the environments: %w", err)
	}
	images := p.Fleet.Images(to)
	out := make([]reading, len(envs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(planAtOnce)
	// all is what the hosts of every environment are asked under; the database is asked with gctx.
	all := gctx
	if within > 0 {
		var done context.CancelFunc
		all, done = p.limited(gctx, within)
		defer done()
	}
	for i, env := range envs {
		g.Go(func() error {
			r, err := p.environment(gctx, all, env, to, images)
			if err != nil {
				return fmt.Errorf("rollout: read environment %s: %w", env.ID, err)
			}
			out[i] = r
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// limited is a context for hosts, which ends after d of the clock.
func (p *Planner) limited(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	clock := p.Clock
	if clock == nil {
		clock = wallClock{}
	}
	hosts, cancel := context.WithCancel(ctx)
	over := clock.After(d)
	go func() {
		select {
		case <-over:
			cancel()
		case <-hosts.Done():
		}
	}()
	return hosts, cancel
}

// serviceRead is what was found of the proxies or of keepalived of an environment.
type serviceRead struct {
	// on says that the service is switched on there, and unread that its facts could not be had.
	on, unread              bool
	unreachable, notAllowed bool
	facts                   ServiceFacts
}

// service reads one service. The database is asked with ctx and the engine with hosts.
func (p *Planner) service(ctx, hosts context.Context, envID string, kind Kind) (serviceRead, error) {
	loop, err := p.Ingress.LoopState(ctx, envID, kind, time.Time{})
	if err != nil || loop == LoopOff {
		return serviceRead{}, err
	}
	s := serviceRead{on: true, notAllowed: loop == LoopNotAllowed}
	s.facts, err = p.Ingress.Facts(hosts, envID, kind)
	switch {
	case err == nil:
	case errors.Is(err, ErrUnreachable) || gaveUp(ctx, hosts):
		s.unread, s.unreachable = true, true
	case errors.Is(err, ErrNotAllowed):
		s.unread, s.notAllowed = true, true
	default:
		return s, err
	}
	return s, nil
}

// gaveUp says that the limit of the hosts has passed, while the caller still waits.
func gaveUp(ctx, hosts context.Context) bool { return hosts.Err() != nil && ctx.Err() == nil }

// gathered is all that was read of one environment before anything is made of it.
type gathered struct {
	proxy, keepalived serviceRead
	agents            AgentFacts
	// agentsUnread says that nothing is known of the agents: their hosts did not answer in time.
	agentsUnread    bool
	alone, readOnly bool
}

// environment reads one environment and makes its rows. Its hosts are asked under all.
func (p *Planner) environment(
	ctx, all context.Context, env FleetEnvironment, to string, images Images,
) (reading, error) {
	hosts, done := p.limited(all, planReadLimit)
	defer done()

	var (
		f        gathered
		asked    sync.WaitGroup
		agentErr error
	)
	// The agents are asked beside the services, so that an engine that hangs for one does not use up the other's time.
	if env.Agents {
		asked.Go(func() { f.agents, agentErr = p.Agents.AgentFacts(hosts, env.ID) })
	}
	proxy, proxyErr := p.service(ctx, hosts, env.ID, KindProxy)
	keepalived, keepErr := p.service(ctx, hosts, env.ID, KindKeepalived)
	asked.Wait()
	if err := errors.Join(proxyErr, keepErr); err != nil {
		return reading{}, err
	}
	f.proxy, f.keepalived = proxy, keepalived
	switch {
	case agentErr == nil:
	case errors.Is(agentErr, ErrRemoved):
		f.agents = AgentFacts{}
	case gaveUp(ctx, hosts):
		f.agents, f.agentsUnread = AgentFacts{}, true
		if p.Log != nil {
			p.Log.Debug("the agents of an environment did not answer in time", "environment_id", env.ID)
		}
	default:
		return reading{}, agentErr
	}

	if f.proxy.on || f.keepalived.on {
		var err error
		if f.alone, err = p.Ingress.Standalone(ctx, env.ID); err != nil {
			return reading{}, err
		}
		if f.readOnly, err = p.Fleet.ReadOnly(ctx, env.ID); err != nil {
			return reading{}, err
		}
	}

	r := reading{
		env: env, behind: map[hostKey]bool{}, away: map[string]bool{},
		swarm: f.agents.Swarm || (!f.alone && (f.proxy.on || f.keepalived.on)),
	}
	r.services(f, to, images)
	r.agentRows(f, p.Agents, to, images)
	if f.keepalived.on && !f.keepalived.unread && r.behindKind(KindKeepalived) {
		// What cannot be read of the address is not told as a single node.
		v, err := p.Ingress.VIPVerdict(hosts, env.ID, time.Time{})
		r.vipSingle = err == nil && v.Possible == 1
	}
	if err := ctx.Err(); err != nil {
		return reading{}, err
	}
	return r, nil
}

func (r *reading) behindKind(kind Kind) bool {
	for k := range r.behind {
		if k.kind == kind {
			return true
		}
	}
	return false
}

// add appends a row of the environment in state.
func (r *reading) add(row Row, behind bool, state RowState, reason Reason) {
	row.EnvID, row.EnvName, row.ServesTierPlan = r.env.ID, r.env.Name, r.env.ServesTierPlan
	row.State, row.Reason = state, reason
	r.rows = append(r.rows, row)
	if behind {
		r.behind[keyOf(row)] = true
	}
}

// services makes the rows of the proxies and of keepalived.
func (r *reading) services(f gathered, to string, images Images) {
	// names are the nodes' names by their swarm node ID, or by the agent's ID on a standalone host, where the proxy's own
	// enrolment has none.
	names := map[string]string{}
	host := Row{} // the one host of a standalone environment, as far as its agent tells
	for _, a := range f.agents.Agents {
		names[cmp.Or(a.SwarmNodeID, a.ID)] = a.Name
		if f.alone {
			host.NodeID, host.NodeName = a.ID, a.Name
		}
	}
	for _, s := range []serviceRead{f.proxy, f.keepalived} {
		for _, n := range s.facts.Nodes {
			if n.Name != "" {
				names[n.SwarmNodeID] = n.Name
			}
			if n.Away {
				r.away[n.SwarmNodeID] = true
			}
		}
	}
	r.serviceRows(KindProxy, f.proxy, f, host, names, to, images.Proxy)
	// keepalived goes with the proxies of its environment: where none of them will be updated, it is left for the same
	// reason.
	var proxies []Row
	queued := false
	for _, row := range r.rows {
		if row.Kind == KindProxy {
			proxies = append(proxies, row)
			queued = queued || row.State == StateQueued
		}
	}
	r.serviceRows(KindKeepalived, f.keepalived, f, host, names, to, images.Keepalived)
	if len(proxies) == 0 || queued {
		return
	}
	for i := range r.rows {
		if row := &r.rows[i]; row.Kind == KindKeepalived && r.behind[keyOf(*row)] {
			row.State, row.Reason = proxies[0].State, proxies[0].Reason
		}
	}
}

// serviceRows makes one row for each node that runs the service of kind.
//
// Where the service cannot be read, one row stands for all of them: of the standalone host, or of no node in particular.
// A service that is not there gets none, since the loop makes a missing one at the server's version anyway (D-04).
func (r *reading) serviceRows(
	kind Kind, s serviceRead, f gathered, host Row, names map[string]string, to, image string,
) {
	if !s.on {
		return
	}
	base := Row{Kind: kind, ToVersion: to, ToImage: image}
	if s.unread {
		row := base
		row.NodeID, row.NodeName = host.NodeID, host.NodeName
		if s.unreachable {
			r.add(row, true, StateSkipped, ReasonUnreachable)
		} else {
			r.add(row, true, StateManual, ReasonNotAllowed)
		}
		return
	}
	facts := s.facts
	if facts.ID == "" {
		return
	}
	behind := !SameImage(facts.Image, image) || slices.ContainsFunc(facts.Tasks, func(t TaskFact) bool {
		return t.WantedRunning && !SameImage(t.Image, image)
	})
	// The nodes that run it, and of the proxies also those with an enrolled proxy that are away, whose tasks are not told.
	ids := map[string]bool{}
	for _, t := range facts.Tasks {
		if t.WantedRunning {
			ids[t.NodeID] = true
		}
	}
	for _, n := range facts.Nodes {
		if kind == KindProxy && n.Away && n.ID != "" {
			ids[n.SwarmNodeID] = true
		}
	}
	var rows []Row
	for id := range ids {
		row := base
		row.NodeID, row.NodeName = id, names[id]
		if !f.alone {
			row.ServiceName = facts.Name
		}
		if n, found := nodeOf(facts, id); found {
			row.ConnectedBefore, row.FromVersion = n.Connected, n.Version
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b Row) int { return byName(a.NodeName, a.NodeID, b.NodeName, b.NodeID) })
	for _, row := range rows {
		switch {
		case r.away[row.NodeID]:
			r.add(row, behind, StateSkipped, ReasonOffline)
		case behind && (s.notAllowed || f.readOnly):
			r.add(row, behind, StateManual, ReasonNotAllowed)
		default:
			r.add(row, behind, StateQueued, "")
		}
	}
}

// agentRows makes one row for each agent, sorted as the agents' driver sorts them (classifyAgent).
func (r *reading) agentRows(f gathered, port AgentPort, to string, images Images) {
	base := Row{Kind: KindAgent, ToVersion: to, ToImage: images.Agent}
	if f.agentsUnread {
		r.add(base, true, StateSkipped, ReasonUnreachable)
		return
	}
	agents := slices.Clone(f.agents.Agents)
	slices.SortFunc(agents, func(a, b AgentFact) int { return byName(a.Name, a.ID, b.Name, b.ID) })
	for _, a := range agents {
		row := base
		row.NodeID, row.NodeName, row.FromVersion, row.ConnectedBefore = a.ID, a.Name, a.Version, a.Connected
		behind := !sameVersion(a.Version, to)
		state, reason := classifyAgent(a, f.agents.AutoUpdateOff, port.Outside(to, a.Version), to)
		// A swarm's agents are written through a manager. Without one there is nothing to write.
		if behind && state == StateQueued && f.agents.Swarm && !f.agents.ServiceKnown {
			state, reason = StateSkipped, ReasonUnreachable
		}
		r.add(row, behind, state, reason)
	}
}
