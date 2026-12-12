// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"hash/fnv"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/proto/wire"
)

// StoreKindUnknown is the store kind of a holder whose agent has not said how its engine
// keeps images: the agent is not connected, no probe has finished, the engine's info read
// failed, the engine is below the API floor, or the holder is the folded or local socket.
// It is the empty string, and an unknown store kind is never read as classic (D-04, D-04a):
// the holder's inspect ID is not taken as its config digest, so the holder is planned under
// its hint as its own item until an alias for its own inspect ID exists.
const StoreKindUnknown = ""

// Holder is one node's copy of one image (D-06): where a piece of content can be scanned
// from. Holders are computed live from the environments' snapshots and never stored, and
// the one the planner picks is not stored either (D-12, late binding).
type Holder struct {
	EnvID string
	// AgentID is the agent that reaches the node, empty for a node with no agent.
	AgentID string
	NodeID  string
	// Role is "manager" or "worker" (the node's swarm role, "worker" for a standalone host).
	Role string
	// Local is true when the node is reached only through the local socket: the
	// environment is the local host, or the host is folded into a swarm environment.
	Local     bool
	Connected bool
	Revoked   bool
	// StoreKind is the agent's engine's image store kind as its probe reported it
	// (dockerx.StoreKindClassic, dockerx.StoreKindContainerd) or StoreKindUnknown.
	StoreKind string
	// EngineAPI is the engine API version the agent's probe reported ("1.47"), empty when unknown. Ingest holds
	// a report to the requested platform only on an engine that honours one on save (D-05).
	EngineAPI string
	// InspectID is the image ID the node's engine lists.
	InspectID string
	// Platform is os/arch[/variant] of the image, empty when its identity could not be read.
	Platform string
	// Hint is HintOf of Platform and the image's layers, empty when the identity could not
	// be read.
	Hint string
	// Used is true when a container that is not dead on the node uses the image.
	Used bool
	// Stacks are the stack names of those containers, sorted.
	Stacks []string
	// Names are the image's RepoTags and RepoDigests, for the on-demand image scope.
	Names []string
	// Containers are the containers that are not dead on the node and were created from the image, sorted by name
	// and then ID. It is never nil, so a holder used by no live container lists none (D-19).
	Containers []HolderContainer
}

// HolderContainer is one live container that uses a holder's image (D-19): what the badge roll-ups by container and
// by service need, without a second snapshot.
type HolderContainer struct {
	ID   string
	Name string
	// Service is the swarm service name, empty for a standalone container.
	Service string
	// Stack is the stack the container belongs to: its com.docker.stack.namespace label, else its
	// com.docker.compose.project label. Empty for a container in no stack.
	Stack  string
	NodeID string
}

// CompleteHolderLister is a HolderLister that also says whether the holders it lists are a complete view of the
// environment; *HolderSource is one.
type CompleteHolderLister interface {
	HolderLister
	// HoldersComplete returns the holders and whether an image they do not hold is not held anywhere in the
	// environment. The flag gates ledger deactivation only, never the baseline close (D-16a).
	HoldersComplete(ctx context.Context, envID string) ([]Holder, bool, error)
}

// AgentFacts is what the planner needs to know about one agent: its scan facts as it
// reported them, and the build time and schema of the DB it holds, already parsed.
type AgentFacts struct {
	Facts     *wire.ScanFacts
	DBBuiltAt time.Time
	DBSchema  int
}

// PlanInput is everything Plan decides from. Plan reads no clock, no database and no
// map it did not receive, so the same input always gives the same Decision (D-12).
type PlanInput struct {
	// Item is the work to place; Holders are the holders of its content.
	Item    *Item
	Holders []Holder
	// Facts returns an agent's scan facts, false when the agent reported none.
	Facts func(agentID string) (AgentFacts, bool)
	// Load is how much work is in flight, from the queue.
	Load Load
	Caps Caps
	// Mirror returns the build time of the DB of a schema that the server's mirror holds.
	Mirror func(schema int) (time.Time, bool)
	// MirrorPending reports whether the mirror's first DB of a schema is on its way: it holds none, and a fetch is
	// running or the schema was never checked. Nil means never.
	MirrorPending func(schema int) bool
	// ScanOn says whether scanning is turned on for an environment.
	ScanOn func(envID string) bool
	// NoDBWait places a full scan even when no candidate holds a DB yet. The service sets it once the DB it
	// offered for the item has had tunnel.DBInstallWait to arrive.
	NoDBWait bool
}

// Reasons a planner drops an item (D-12, D-10a, SCAN-06). The string values are what the
// API and the audit log carry.
const (
	// ReasonNoCapableHolder: no holder's agent can take the item now and none says why.
	ReasonNoCapableHolder = "no_capable_holder"
	// ReasonAgentNeedsUpdate: a holder's agent reported no scan facts, so it is too old to
	// scan. It is never read as clean or as not scanned yet.
	ReasonAgentNeedsUpdate = "agent_needs_update"
	// ReasonDisabledByHost: the holders' agents' host owners turned scanning off.
	ReasonDisabledByHost = "disabled_by_host"
	// ReasonLocalSocketOnly: every holder is reached only through the local socket, which
	// has no agent to scan from (SCAN-06).
	ReasonLocalSocketOnly = "local_socket_only"
	// ReasonStaleDB: a rematch has holders that can run it, none has a current DB and
	// scanning is off in their environments, so nothing will push one.
	ReasonStaleDB = "stale_db"
	// ReasonRematchUnsupported: no holder's agent speaks the rematch mode.
	ReasonRematchUnsupported = "rematch_unsupported"
)

// candidate is a holder that passed the filter, with its agent's facts.
type candidate struct {
	h Holder
	f AgentFacts
}

// Plan places an item on the best capable holder, or says why it cannot (D-12). It is a
// pure function of its input and gives the same answer for the same input. The decision
// is one of: an Assign; a Drop with exactly one reason; a Wait, when a holder could take
// the item but is busy now (or when a DB push is offered first, OfferDB: for a rematch to
// agents without a current DB, for a full scan when no candidate holds any DB).
//
// The order is: the filter (connected, not revoked, not excluded, facts present, state
// idle or running, never a holder reached only through the local socket), then for a
// rematch the protocol and DB gate (D-10a), then the caps (D-13), then the rank.
func Plan(in PlanInput) Decision {
	item := in.Item
	cands, reason := filterCandidates(in)
	if len(cands) == 0 {
		return Decision{Drop: reason}
	}
	rematch := item.Mode == ModeRematch

	if rematch {
		var capable []candidate
		for _, c := range cands {
			if c.f.Facts.V >= wire.ScanProtoRematch {
				capable = append(capable, c)
			}
		}
		if len(capable) == 0 {
			return Decision{Drop: ReasonRematchUnsupported}
		}
		var current []candidate
		for _, c := range capable {
			if dbAtLeast(in, c.f) {
				current = append(current, c)
			}
		}
		if len(current) == 0 {
			var offer []string
			for _, c := range capable {
				if in.ScanOn != nil && in.ScanOn(c.h.EnvID) && !slices.Contains(offer, c.h.AgentID) {
					offer = append(offer, c.h.AgentID)
				}
			}
			if len(offer) == 0 {
				return Decision{Drop: ReasonStaleDB}
			}
			slices.Sort(offer)
			return Decision{Wait: true, OfferDB: offer}
		}
		cands = current
	} else if offer, fetching := dbWanted(in, cands); len(offer) > 0 {
		// No candidate holds a DB yet, as on the first pass after scanning is turned on: a scan placed now would
		// only fail db_missing and wait for the next pass. The mirror holds one, so wait for the push instead.
		return Decision{Wait: true, OfferDB: offer}
	} else if fetching {
		// The same, on a fresh install whose mirror is still fetching its first DB: wait for it to land. Its
		// promotion offers it at once to an agent that holds none.
		return Decision{Wait: true, AwaitMirror: true}
	}

	caps := in.Caps
	if caps == (Caps{}) {
		caps = DefaultCaps()
	}
	caps = clampCaps(caps)
	if in.Load.Global >= caps.Global || (rematch && in.Load.Rematch >= caps.RematchGlobal) {
		return Decision{Wait: true}
	}
	var free []candidate
	for _, c := range cands {
		agentCap := min(max(c.f.Facts.Limits.Concurrency, 1), MaxCap)
		switch {
		case in.Load.PerAgent[c.h.AgentID] >= agentCap:
		case in.Load.PerEnv[c.h.EnvID] >= caps.Env:
		case rematch && in.Load.RematchPerAgent[c.h.AgentID] >= 1:
		default:
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		return Decision{Wait: true}
	}

	background := item.Priority == PriorityPeriodic || item.Priority == PriorityRematch
	content := item.Target.Content()
	slices.SortStableFunc(free, func(a, b candidate) int { return compareRank(in, background, content, a, b) })

	best := free[0]
	return Decision{Assign: &Assignment{
		AgentID: best.h.AgentID, EnvID: best.h.EnvID, NodeID: best.h.NodeID,
		Image: best.h.InspectID, Platform: best.h.Platform,
		AgentCap: best.f.Facts.Limits.Concurrency, Expected: item.Target.Key,
	}}
}

// dbWanted lists the agents a full scan should wait for a DB push to (no candidate holds any DB, the mirror holds
// one of the schema the agent reads, and scanning is on in its environment), or nil when the scan should be placed
// now: NoDBWait is set, a candidate holds a DB, or no DB is coming. fetching says that, with no agent to offer to,
// the mirror's first DB of a schema an agent reads is on its way (MirrorPending), so the scan should wait for it.
// A gate scan never waits for a fetch: the deploy it holds has a budget of its own (GateBudget), and a fetch that
// fails would spend all of it. A mirror whose fetch failed, or whose upstream does not publish the schema, is not
// pending, so the scan is placed at once and fails db_missing as before.
func dbWanted(in PlanInput, cands []candidate) (offer []string, fetching bool) {
	if in.NoDBWait || in.Mirror == nil || in.ScanOn == nil {
		return nil, false
	}
	for _, c := range cands {
		if !c.f.DBBuiltAt.IsZero() {
			return nil, false
		}
		if c.f.DBSchema <= 0 || !in.ScanOn(c.h.EnvID) || slices.Contains(offer, c.h.AgentID) {
			continue
		}
		if _, ok := in.Mirror(c.f.DBSchema); ok {
			offer = append(offer, c.h.AgentID)
		} else if in.Item.Priority != PriorityGate && in.MirrorPending != nil && in.MirrorPending(c.f.DBSchema) {
			fetching = true
		}
	}
	slices.Sort(offer)
	return offer, fetching && len(offer) == 0
}

// filterCandidates keeps the holders whose agent can take work, and when there are none
// says why with the one reason that fits.
func filterCandidates(in PlanInput) ([]candidate, string) {
	return filterHolders(in.Holders, in.Item.Exclude, in.Facts)
}

// filterHolders is the filter of Plan over a list of holders, an optional set of excluded agents and the
// facts of each agent. UnscannableReason uses it too, so the view and the planner cannot drift.
func filterHolders(holders []Holder, exclude map[string]bool, facts func(agentID string) (AgentFacts, bool)) ([]candidate, string) {
	var cands []candidate
	var needsUpdate bool
	var considered, disabled int
	local := 0
	for _, h := range holders {
		if h.Local {
			local++
			continue
		}
		if h.AgentID == "" || !h.Connected || h.Revoked || exclude[h.AgentID] {
			continue
		}
		var f AgentFacts
		ok := false
		if facts != nil {
			f, ok = facts(h.AgentID)
		}
		if !ok || f.Facts == nil {
			needsUpdate = true
			continue
		}
		considered++
		switch f.Facts.State {
		case wire.ScanStateIdle, wire.ScanStateRunning:
			cands = append(cands, candidate{h: h, f: f})
		case wire.ScanStateDisabledByHost:
			disabled++
		}
	}
	switch {
	case len(cands) > 0:
		return cands, ""
	case len(holders) > 0 && local == len(holders):
		return nil, ReasonLocalSocketOnly
	case needsUpdate:
		return nil, ReasonAgentNeedsUpdate
	case considered > 0 && disabled == considered:
		return nil, ReasonDisabledByHost
	}
	return nil, ReasonNoCapableHolder
}

// UnscannableReason says why no holder can scan an image now, when the reason is one the user can act on
// (D-12): the holders are all reached only through the local socket (ReasonLocalSocketOnly), a holder's agent is
// too old to scan (ReasonAgentNeedsUpdate), or the agents' hosts turned scanning off (ReasonDisabledByHost). It
// answers false when some holder can scan, and when the cause is only that no agent is connected. It is built
// from the predicates Plan filters with.
func UnscannableReason(holders []Holder, facts func(agentID string) (AgentFacts, bool)) (string, bool) {
	cands, reason := filterHolders(holders, nil, facts)
	if len(cands) > 0 || reason == ReasonNoCapableHolder {
		return "", false
	}
	return reason, true
}

// dbAtLeast reports whether the agent's DB is at least as new as the mirror's of its
// schema. With no mirror of that schema there is nothing newer to hold, so it is.
func dbAtLeast(in PlanInput, f AgentFacts) bool {
	if in.Mirror == nil {
		return true
	}
	built, ok := in.Mirror(f.DBSchema)
	return !ok || !f.DBBuiltAt.Before(built)
}

// dbEqual reports whether the agent's DB is the mirror's build; with no mirror, every
// agent is.
func dbEqual(in PlanInput, f AgentFacts) bool {
	if in.Mirror == nil {
		return true
	}
	built, ok := in.Mirror(f.DBSchema)
	return !ok || f.DBBuiltAt.Equal(built)
}

// compareRank orders two candidates (D-12): a DB equal to the mirror's first, then, for a
// background item, workers before managers, then the lower in-flight count, then a stable
// hash of the environment, the agent and the content, then the holder's own names so the
// order is total.
func compareRank(in PlanInput, background bool, content string, a, b candidate) int {
	if x, y := dbEqual(in, a.f), dbEqual(in, b.f); x != y {
		if x {
			return -1
		}
		return 1
	}
	if background {
		if c := cmp.Compare(managerRank(a.h), managerRank(b.h)); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(in.Load.PerAgent[a.h.AgentID], in.Load.PerAgent[b.h.AgentID]); c != 0 {
		return c
	}
	return cmp.Or(
		cmp.Compare(rankHash(a.h, content), rankHash(b.h, content)),
		cmp.Compare(a.h.AgentID, b.h.AgentID),
		cmp.Compare(a.h.NodeID, b.h.NodeID),
		cmp.Compare(a.h.InspectID, b.h.InspectID),
	)
}

func managerRank(h Holder) int {
	if h.Role == roleManager {
		return 1
	}
	return 0
}

// rankHash is the FNV-1a hash of the environment, the agent and the content, with a zero
// byte between them. It spreads equal candidates the same way on every call.
func rankHash(h Holder, content string) uint64 {
	f := fnv.New64a()
	// A hash's Write never returns an error.
	_, _ = f.Write([]byte(h.EnvID))
	_, _ = f.Write([]byte{0})
	_, _ = f.Write([]byte(h.AgentID))
	_, _ = f.Write([]byte{0})
	_, _ = f.Write([]byte(content))
	return f.Sum64()
}
