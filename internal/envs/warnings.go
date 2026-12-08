// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"sort"
	"time"
)

// The IDs of the environment warnings (D-39).
const (
	WarnEnvOffline         = "env_offline"
	WarnCertNotRenewing    = "cert_not_renewing"
	WarnManualUpdateNeeded = "manual_update_needed"
	WarnClockSkew          = "clock_skew"
	WarnPendingLong        = "pending_long"
	WarnClusterChanged     = "cluster_changed"
	WarnFoldOffered        = "fold_offered"
	// WarnRestartLoop is a swarm service whose tasks keep failing and whose alerts nobody
	// muted (plan 06-35, RES-13, D-15).
	WarnRestartLoop = "restart_loop"
	// WarnRestartLoopContainer is a standalone container that keeps dying and whose alerts
	// nobody muted (plan 06-36, RES-13, D-15).
	WarnRestartLoopContainer = "restart_loop_container"
	// The next is a git stack whose sync check is in error: the repository can't be reached, the ref is gone and
	// so on (Phase 9, D-16). It is told to whoever manages the environment's git, and goes when the stack is in sync.
	WarnGitSyncError = "git_sync_error"
	// The next three are told of a git stack's automatic deploys (Phase 9, D-19, D-23): a commit that was held back
	// (skipped), a deploy that put changes made outside the stack back (reverted) and automation that is paused. They
	// go to the automation's owner and to the environment's Admins, and go when their cause does.
	WarnGitAutoDeploySkipped  = "git_autodeploy_skipped"
	WarnGitAutoDeployReverted = "git_autodeploy_reverted"
	WarnGitAutoDeployPaused   = "git_autodeploy_paused"
	// The next two are told of an image update that failed (Phase 12, IMG-07, D-14): one that failed and was put back, and one
	// whose rollback failed too so the workload may be partly updated. They go while the tag still points at the digest that failed.
	WarnUpdateRolledBack     = "update_rolled_back"
	WarnUpdateRollbackFailed = "update_rollback_failed"
)

// maxWarnError is the longest latest-error text a restart-loop warning carries, in characters.
const maxWarnError = 300

// maxExitCode is the longest exit code a container-loop warning carries, in characters. A
// real one is a small integer; the text comes from the engine and is never trusted.
const maxExitCode = 12

// The severities of an environment warning.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// EnvWarning is one environment problem worth a bell item.
type EnvWarning struct {
	ID, Severity, EnvID, EnvName, Node, Reason, AgentID string
	Since                                               time.Time
	Days, Count                                         int
	Offset                                              time.Duration
	ExpiresAt                                           time.Time
	// For a restart loop: the service, how long a window the count is over, and Docker's
	// latest task error. Count is how many tasks failed in that window.
	Service, ServiceID, LatestError string
	WindowMinutes                   int
	// For a container loop: the container's name and ID, the node it is on and its last
	// exit code. Count and WindowMinutes are as for a service.
	Container, ContainerID, NodeID, LastExitCode string
	// For a git sync error: the stack, the reason code of its check and the sentence that goes with it. Since is when
	// the error began.
	StackID, StackName, ReasonCode, ReasonDetail string
	// For an automatic deploy's notice: the short commit that was held back, the first line a deploy put back (Example,
	// of Count), the revision it made or that a roll back went to, and who owns the paused automation.
	Commit, Example, Owner string
	Revision               int64
	// For a failed image update: the short digest that failed. The workload is Service or Container (with its ID); Reason is why
	// the update failed; Count, on a collapsed item, is how many updates it stands for.
	Digest string
	// For a vuln_db_behind item (Phase 31, D-20): the build time of the worst agent's DB, zero when that agent has none, the
	// DB state ("absent" when it has none) and the code of its last sync error, empty when it has none.
	DBBuiltAt        time.Time
	DBState, DBError string
	// Standby is true for a cert_not_renewing or clock_skew item whose agent runs on the folded
	// TierPlan host's node, and for a manual_update_needed item that counts that agent (D-19,
	// D-22): TierPlan reaches the node through the Docker socket, and the agent only stands by.
	Standby bool
	// VIP holds the facts of a virtual IP item (vip_*) that the fields above have no place for. Nil for every other item.
	VIP *VIPWarningFacts
	// Vuln holds the facts of a findings item (vuln_findings_*, Phase 33, D-16): the repository, the counts, the worst score
	// and the top vulnerability IDs. Nil for every other item.
	Vuln *VulnFindingsWarning
}

// AgentState is what the warnings need to know of one agent.
type AgentState struct {
	ID, Node     string
	Revoked      bool
	CertNotAfter time.Time
	ClockOffset  time.Duration
	// UpdateFailed is true when the agent's last update did not finish.
	UpdateFailed bool
	// ManualUpdate is true when the agent is behind and TierPlan cannot update it.
	ManualUpdate bool
	// Standby is true for the agent that runs on the node of the folded TierPlan host. Its
	// items are still raised and say so.
	Standby bool
}

// PendingLongAfter is how long an environment may wait for its first agent before the
// bell says so (D-37).
const PendingLongAfter = 7 * 24 * time.Hour

// Warnings derives the environment warnings of the header bell from live state (D-37,
// D-39). It is pure: the environments, their agents and the clock are the input, and the
// same input always gives the same list. An item exists only while its cause does, so
// there is nothing to dismiss. The caller passes only the environments the reader may
// see, and the counts and the swarm a fold names stay inside that set.
//
// A revoked environment says nothing here, its own page explains it. Names an agent
// supplied are capped, so a hostile node name cannot fill the bell (T-02-99). The list is
// ordered errors first, then newest first, then by environment, node and ID.
func Warnings(envs []Environment, agents map[string][]AgentState, now time.Time) []EnvWarning {
	var out []EnvWarning
	var manual []EnvWarning // one entry per agent that needs a manual update
	manualStandby := false  // the standby agent is one of them
	for _, e := range envs {
		name := cleanText(e.Name, maxNodeLen)
		base := EnvWarning{EnvID: e.ID, EnvName: name}
		switch e.Health.State {
		case StateOffline:
			w := base
			w.ID, w.Severity, w.Reason, w.Since = WarnEnvOffline, SeverityError, e.Health.Reason, e.Health.Since
			out = append(out, w)
		case StateClusterChanged:
			w := base
			w.ID, w.Severity, w.Reason, w.Since = WarnClusterChanged, SeverityError, e.Health.Reason, e.Health.Since
			out = append(out, w)
		case StatePending:
			if age := now.Sub(e.CreatedAt); e.Kind == KindAgent && age >= PendingLongAfter {
				w := base
				w.ID, w.Severity, w.Since = WarnPendingLong, SeverityWarning, e.CreatedAt
				w.Days = int(age / (24 * time.Hour))
				out = append(out, w)
			}
		}
		// The offer is between the local host and a swarm environment and both report it;
		// it is told once, on the swarm, which is the environment the fold happens in.
		if e.FoldOffered && e.Kind == KindAgent {
			w := base
			w.ID, w.Severity = WarnFoldOffered, SeverityWarning
			out = append(out, w)
		}
		for _, a := range agents[e.ID] {
			if a.Revoked {
				continue
			}
			node := cleanText(a.Node, maxNodeLen)
			if !a.CertNotAfter.IsZero() && a.CertNotAfter.Sub(now) < CertWarnBefore {
				w := base
				w.ID, w.Severity, w.Node, w.AgentID, w.Standby = WarnCertNotRenewing, SeverityWarning, node, a.ID, a.Standby
				if !a.CertNotAfter.After(now) {
					w.Severity = SeverityError
				}
				w.ExpiresAt, w.Since = a.CertNotAfter, a.CertNotAfter.Add(-CertWarnBefore)
				out = append(out, w)
			}
			if abs(a.ClockOffset) > ClockWarnAbove {
				w := base
				w.ID, w.Severity, w.Node, w.AgentID, w.Offset, w.Standby = WarnClockSkew, SeverityWarning, node, a.ID, a.ClockOffset, a.Standby
				// The rollup knows since when, under the name it gave the node.
				for _, is := range e.Health.Issues {
					if is.Code == ReasonClockSkew && is.Node == node {
						w.Since = is.Since
						break
					}
				}
				out = append(out, w)
			}
			if a.UpdateFailed || a.ManualUpdate {
				manual = append(manual, base)
				manualStandby = manualStandby || a.Standby
			}
		}
	}
	if len(manual) > 0 {
		// One item for the count. It names an environment only when they are all one.
		w := EnvWarning{ID: WarnManualUpdateNeeded, Severity: SeverityWarning, Count: len(manual), EnvID: manual[0].EnvID, EnvName: manual[0].EnvName, Standby: manualStandby}
		for _, m := range manual {
			if m.EnvID != w.EnvID {
				w.EnvID, w.EnvName = "", ""
				break
			}
		}
		out = append(out, w)
	}
	SortWarnings(out)
	return out
}

// RestartLoopWarnings are the bell items of the restart loops one environment's last cluster
// read found: one error per flagged service whose alerts nobody muted. The loops are by
// service ID. The caller passes only the loops of an environment it may show.
func RestartLoopWarnings(e Environment, loops map[string]RestartLoop) []EnvWarning {
	var out []EnvWarning
	for id, l := range loops {
		if l.Muted {
			continue
		}
		out = append(out, EnvWarning{
			ID: WarnRestartLoop, Severity: SeverityError, EnvID: e.ID, EnvName: cleanText(e.Name, maxNodeLen),
			Service: cleanText(l.Name, maxNodeLen), ServiceID: id, Count: l.Count, WindowMinutes: int(l.Window / time.Minute),
			LatestError: cleanText(l.LatestError, maxWarnError), Since: l.Since,
		})
	}
	SortWarnings(out)
	return out
}

// ContainerLoopWarnings are the bell items of the container loops one environment's last
// read found: one error per flagged standalone container whose alerts nobody muted. The caller
// passes only the loops of an environment it may show.
func ContainerLoopWarnings(e Environment, loops map[string]ContainerLoop) []EnvWarning {
	var out []EnvWarning
	for _, l := range loops {
		if l.Muted {
			continue
		}
		out = append(out, EnvWarning{
			ID: WarnRestartLoopContainer, Severity: SeverityError, EnvID: e.ID, EnvName: cleanText(e.Name, maxNodeLen),
			Container: cleanText(l.Name, maxNodeLen), ContainerID: l.ContainerID, NodeID: l.NodeID,
			Count: l.Count, WindowMinutes: int(l.Window / time.Minute), LastExitCode: cleanText(l.LastExitCode, maxExitCode), Since: l.Since,
		})
	}
	SortWarnings(out)
	return out
}

// SortWarnings orders warnings errors first, then newest first, then by environment, node,
// service, container and ID, so the same warnings always come out in the same order.
func SortWarnings(out []EnvWarning) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := a.Severity == SeverityError, b.Severity == SeverityError; ra != rb {
			return ra
		}
		if !a.Since.Equal(b.Since) {
			return a.Since.After(b.Since)
		}
		if a.EnvID != b.EnvID {
			return a.EnvID < b.EnvID
		}
		if a.Node != b.Node {
			return a.Node < b.Node
		}
		if a.ServiceID != b.ServiceID {
			return a.ServiceID < b.ServiceID
		}
		if a.NodeID != b.NodeID {
			return a.NodeID < b.NodeID
		}
		if a.Container != b.Container {
			return a.Container < b.Container
		}
		if a.ContainerID != b.ContainerID {
			return a.ContainerID < b.ContainerID
		}
		if a.StackID != b.StackID {
			return a.StackID < b.StackID
		}
		if a.Vuln != nil && b.Vuln != nil && a.Vuln.Repository != b.Vuln.Repository {
			return a.Vuln.Repository < b.Vuln.Repository
		}
		return a.ID < b.ID
	})
}
