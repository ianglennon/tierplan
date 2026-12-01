// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"slices"
	"strings"
	"time"
)

// nodeListMaxAge is how old a node list may be and still decide an enrolment. The cluster
// cache re-reads every 15 seconds, so a list older than this means no manager has answered
// for a while (the quorum is lost, the only manager is the one enrolling, or none is
// connected), and a list that stale is no basis for a refusal.
const nodeListMaxAge = 2 * time.Minute

const (
	// nodeListRefreshAfter is how old a fresh list that lacks an enrolling agent's node must be
	// before the enrolment has it read again, once, before it refuses: a node that just joined
	// the swarm is then found at its first try, and enrolments cannot make the managers read
	// their cluster more than once per this time.
	nodeListRefreshAfter = 5 * time.Second
	// nodeListRefreshTimeout bounds that read inside the handshake, which has
	// wire.HandshakeTimeout (10 seconds) in all, so the refusal or the welcome still has time
	// to reach the caller.
	nodeListRefreshTimeout = 3 * time.Second
)

// NodeVerdict is what the node list says about the swarm node an enrolling caller reports.
type NodeVerdict int

const (
	// NodeNotChecked: no NodeLists provider is set.
	NodeNotChecked NodeVerdict = iota
	// NodeUnverified: no fresh list to check against, or the caller reports no node ID.
	NodeUnverified
	// NodeListed: a fresh list holds the node.
	NodeListed
	// NodeNotListed: a fresh list lacks the node, after at most one read of the list again.
	NodeNotListed
)

// CheckSwarmNode says what the node list makes of the swarm node nodeID in the swarm of envID.
// It is shared by the agent enrolment and the ingress enrolment: the agent accepts
// NodeUnverified, the ingress service refuses it (D-22).
//
// A nil nodes is NodeNotChecked. A caller that reports no node ID, and a swarm with no fresh
// list (none held, the quorum lost, or older than nodeListMaxAge), is NodeUnverified. A fresh
// list that holds the node is NodeListed. A fresh list that lacks it is NodeNotListed. The
// check is on the node ID only. The agent enrolment then compares the host name with the
// node's own (CheckSwarmNodeHostname, D-06); the ingress enrolment does not.
//
// A fresh list that lacks the node and is at least nodeListRefreshAfter old is read again
// once, bounded by nodeListRefreshTimeout, before the verdict, so a node that joined since
// the last read is usually found at the caller's first try.
//
// The residual risk is stated in D-04: a listed node proves the node exists in the swarm, not
// that the caller runs on it.
func CheckSwarmNode(ctx context.Context, nodes NodeIDLists, now func() time.Time, envID, nodeID string) NodeVerdict {
	if nodes == nil {
		return NodeNotChecked
	}
	if nodeID == "" {
		return NodeUnverified
	}
	ids, fetchedAt, ok := nodes.SwarmNodeIDs(envID)
	fresh := func() bool { return ok && now().Sub(fetchedAt) <= nodeListMaxAge }
	if !fresh() {
		return NodeUnverified
	}
	if slices.Contains(ids, nodeID) {
		return NodeListed
	}
	if now().Sub(fetchedAt) >= nodeListRefreshAfter {
		rctx, cancel := context.WithTimeout(ctx, nodeListRefreshTimeout)
		ids, fetchedAt, ok = nodes.RefreshSwarmNodeIDs(rctx, envID, nodeListRefreshAfter)
		cancel()
		if !fresh() {
			return NodeUnverified
		}
		if slices.Contains(ids, nodeID) {
			return NodeListed
		}
	}
	return NodeNotListed
}

// HostnameVerdict is what the node list says about the host name an enrolling agent reports for
// the swarm node it reports.
type HostnameVerdict int

const (
	// HostnameNotChecked: no NodeLists provider is set.
	HostnameNotChecked HostnameVerdict = iota
	// HostnameUnverified: no fresh list to check against, no node ID was reported, or the list
	// gives no host name for the node.
	HostnameUnverified
	// HostnameMatches: a fresh list gives the node this host name.
	HostnameMatches
	// HostnameDiffers: a fresh list gives the node another host name, or does not hold the node,
	// after at most one read of the list again.
	HostnameDiffers
)

// CheckSwarmNodeHostname says whether hostname is the host name the swarm lists for node nodeID
// of envID (D-06). Both names are compared whole, not as cleanName cuts them for storage, with
// the surrounding space and one trailing dot trimmed from each (the dot the format rule
// accepts, so "node1." and "node1" are the same name on either side), and case-insensitively
// with strings.EqualFold: names that differ in letter case only are equal, any other difference
// is not. EqualFold uses Unicode simple folding, not ASCII folding only, so a swarm name with
// the Kelvin sign U+212A equals one with "k"; the reported name has passed the format rule and
// is ASCII, so only the swarm's side can hold such a character. Pass hostname as the agent
// reported it, after the format rule (validHostname) has accepted it.
//
// A nil nodes is HostnameNotChecked. A caller that reports no node ID, a swarm with no fresh
// list (none held, the quorum lost, or older than nodeListMaxAge), and a node the list gives no
// host name, are HostnameUnverified: only the format rule applies. A fresh list that gives the
// node this name is HostnameMatches.
//
// A fresh list that disagrees and is at least nodeListRefreshAfter old is read again once,
// bounded by nodeListRefreshTimeout, before the verdict, so a host renamed since the last read
// passes at the agent's retry; a younger list is not read again, which keeps hostname checks
// from making the managers read their cluster more than once per nodeListRefreshAfter. A list
// still disagreeing after that is HostnameDiffers.
//
// The residual risk is the one D-04 states for the node ID: the name and the node ID are both
// visible to anyone who can list the swarm's nodes, so a match proves the node exists with that
// name, not that the caller runs on it.
func CheckSwarmNodeHostname(ctx context.Context, nodes NodeLists, now func() time.Time, envID, nodeID, hostname string) HostnameVerdict {
	if nodes == nil {
		return HostnameNotChecked
	}
	if nodeID == "" {
		return HostnameUnverified
	}
	// verdict reads the hostnames held now: done is true when it decides.
	verdict := func() (v HostnameVerdict, fetchedAt time.Time, done bool) {
		hosts, at, ok := nodes.SwarmNodeHostnames(envID)
		if !ok || now().Sub(at) > nodeListMaxAge {
			return HostnameUnverified, at, true
		}
		listed, held := hosts[nodeID]
		if held && listed == "" {
			return HostnameUnverified, at, true
		}
		if held && strings.EqualFold(comparableHostname(listed), comparableHostname(hostname)) {
			return HostnameMatches, at, true
		}
		return HostnameDiffers, at, false
	}
	v, at, done := verdict()
	if done {
		return v
	}
	if now().Sub(at) >= nodeListRefreshAfter {
		rctx, cancel := context.WithTimeout(ctx, nodeListRefreshTimeout)
		nodes.RefreshSwarmNodeIDs(rctx, envID, nodeListRefreshAfter)
		cancel()
		v, _, _ = verdict()
	}
	return v
}

// comparableHostname is a host name as CheckSwarmNodeHostname compares it: the surrounding space
// and one trailing dot trimmed.
func comparableHostname(name string) string {
	return strings.TrimSuffix(strings.TrimSpace(name), ".")
}
