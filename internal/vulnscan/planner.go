// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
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
	// ScanOn says whether scanning is turned on for an environment.
	ScanOn func(envID string) bool
}

// Plan places an item on the best holder (D-12). This is the happy path; the ranking,
// the caps and the drop reasons follow.
func Plan(in PlanInput) Decision {
	for _, h := range in.Holders {
		if h.Local || h.AgentID == "" || !h.Connected || h.Revoked || in.Item.Exclude[h.AgentID] {
			continue
		}
		f, ok := in.Facts(h.AgentID)
		if !ok || f.Facts == nil {
			continue
		}
		if f.Facts.State != wire.ScanStateIdle && f.Facts.State != wire.ScanStateRunning {
			continue
		}
		return Decision{Assign: &Assignment{
			AgentID: h.AgentID, EnvID: h.EnvID, NodeID: h.NodeID, Image: h.InspectID, Platform: h.Platform,
			AgentCap: f.Facts.Limits.Concurrency, Expected: in.Item.Target.Key,
		}}
	}
	return Decision{Drop: ReasonNoCapableHolder}
}

// Reasons a planner drops an item (D-12, SCAN-06).
const (
	ReasonNoCapableHolder = "no_capable_holder"
)
