// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

// nodeChangedDetail is what an agent is told when its hello was refused because it reported
// another swarm node than the one it enrolled on.
const nodeChangedDetail = "this agent's identity was used from another swarm node than the one it enrolled on, " +
	"so it was revoked; the agent enrols again as a new agent"

// checkHelloNode compares the swarm node an authenticated hello reports with the one the agent
// enrolled on (D-08, D-08a). A copied identity (key and certificate) used on another node
// reports that node's facts, and this is where it is caught; no node list is needed for the
// compare. Call it only after authn.Verify and CheckClock have passed, so that nobody without
// the agent's key can cause a revoke.
//
// The rule, in order (D-08a, D-08 to D-11 of phase 47):
//   - a standalone row, or a hello whose engine did not answer, is not checked: a Docker
//     restart must never revoke an agent;
//   - a row with no stored node ID is never refused; an active swarm whose node ID a fresh
//     node list holds is bound to it (backfillNodeID, D-08). Such a row is one enrolled before
//     node IDs were stored, or one whose environment adopted a re-initialised swarm's cluster
//     (AdoptCluster);
//   - a reported swarm that is active with the stored node ID matches: it clears the agent's
//     strike and is accepted;
//   - a reported swarm that is active with another, non-empty node ID is a copied identity: it
//     revokes on this hello, with or without a strike pending, and never gets a grace hello;
//   - a reported swarm that is absent (the node left it, or its engine is between swarms), or
//     active with an empty node ID, is a strike. The first is refused with a quiet,
//     short rate_limited and the row stays active (firstStrike); the second such checked hello
//     in a row, within strikeWindow (5 minutes) of the first, revokes; a strike older than that
//     is treated as absent and the hello is a new first strike. The strike lives in memory on
//     the Service, keyed by agent ID, so a restart can only delay a revoke;
//   - any other state (pending, locked, error, or one not known) is not checked and, like the
//     skips above, neither adds nor clears a strike; the next hello is checked.
//
// A revoke is reason node_changed with one security-tagged audit entry, and is answered with
// wire.ReasonRevoked, which every shipped agent handles (D-09). A row another hello revoked
// first is answered the same way, with one audit entry in all.
func (s *Service) checkHelloNode(ctx context.Context, envID string, row sqlc.Agent, f wire.Facts) error {
	if (row.Role != "manager" && row.Role != "worker") || !f.EngineReachable {
		return nil
	}
	stored := ""
	if row.SwarmNodeID.Valid {
		stored = row.SwarmNodeID.String
	}
	if stored == "" {
		s.backfillNodeID(ctx, envID, row, f)
		return nil
	}
	reported := ""
	// second is true when this hello took a pending strike: the revoke below is the second strike's.
	second := false
	switch {
	case f.Swarm == nil:
		// The node reports no swarm: the first such hello is a strike, the second revokes.
		if refusal := s.firstStrike(row, envID, stored); refusal != nil {
			return refusal
		}
		second = true
	case f.Swarm.State == "active":
		reported = f.Swarm.NodeID
		switch reported {
		case stored:
			// A match clears the count (stored is not empty here).
			s.clearStrike(row.ID)
			return nil
		case "":
			// An active swarm that names no node is judged like an absent one.
			if refusal := s.firstStrike(row, envID, stored); refusal != nil {
				return refusal
			}
			second = true
		}
		// Any other node ID is a copied identity on another node: no grace hello.
	default:
		return nil
	}

	err := s.revokeNodeChanged(ctx, envID, row, stored, reported)
	if err != nil && !errors.Is(err, ErrAlreadyRevoked) {
		// The strike is not spent until the revoke is: a second strike took it, so it goes back, and the
		// agent's next hello tries the revoke again instead of starting the count over.
		if second {
			s.restoreStrike(row.ID)
		}
		return fmt.Errorf("revoke the agent whose node changed: %w", err)
	}
	// A revoke that committed cleared the strike in afterRevoke; a row another hello revoked first did not.
	s.clearStrike(row.ID)
	return &tunnel.Refusal{Code: wire.ReasonRevoked, Detail: nodeChangedDetail, AuditReason: wire.ReasonRevoked}
}

// firstStrike gives the first hello that reports no swarm node a quiet, short refusal and keeps the
// row (D-08, D-09). It returns nil when the agent already had a strike, which the caller then
// revokes for; that call took the strike.
func (s *Service) firstStrike(row sqlc.Agent, envID, stored string) *tunnel.Refusal {
	if s.strikeOrTake(row.ID) {
		return nil
	}
	slog.Warn("an agent reported no swarm node; it is asked to try again before it is revoked",
		"agent", row.ID, "env", envID, "stored_node", stored, "reason", "no swarm reported")
	return &tunnel.Refusal{
		Code: wire.RefuseRateLimited, Detail: nodeUnconfirmedDetail, AuditReason: "node_unconfirmed",
		RetryAfter: nodeUnconfirmedRetryAfter, Quiet: true,
	}
}

// revokeNodeChanged revokes row for reason node_changed as the reaper's principal does an
// automatic revoke, with no block (the host can enrol again), and tags the audit entry
// security with the two node IDs (D-09). The IDs are node IDs the swarm gave, not secrets.
func (s *Service) revokeNodeChanged(ctx context.Context, envID string, row sqlc.Agent, stored, reported string) error {
	return s.revokeKeepingHost(ctx, rbac.System(reaperActor).AuditActor(), envID, row.ID,
		nodeChangedReason, audit.ActionAgentAutoRevoked, "", "", map[string]string{
			audit.DetailTag: audit.TagSecurity,
			"stored_node":   stored,
			"reported_node": reported,
			"source":        "hello",
		})
}

// backfillNodeID binds a swarm row that has no stored node ID to the one its hello reports,
// when the swarm is active and a fresh node list holds that ID (D-08). Nothing else fills it:
// no list, a list that lacks the ID, an unreachable swarm or a transitional state leave the
// row as it is, and it is never refused for having no ID (D-08a). An ID that enrolment
// stored is never overwritten (the query fills an empty column of an active row only).
func (s *Service) backfillNodeID(ctx context.Context, envID string, row sqlc.Agent, f wire.Facts) {
	if f.Swarm == nil || f.Swarm.State != "active" || f.Swarm.NodeID == "" {
		return
	}
	if CheckSwarmNode(ctx, s.nodes, s.now, envID, f.Swarm.NodeID) != NodeListed {
		return
	}
	changed, err := s.st.Q.BackfillAgentSwarmNodeID(ctx, sqlc.BackfillAgentSwarmNodeIDParams{
		SwarmNodeID: sql.NullString{String: f.Swarm.NodeID, Valid: true}, ID: row.ID,
	})
	if err != nil {
		slog.Warn("could not bind an agent to its swarm node", "agent", row.ID, "env", envID, "err", err)
		return
	}
	if changed > 0 {
		slog.Info("bound an agent to its swarm node", "agent", row.ID, "env", envID, "node", f.Swarm.NodeID)
	}
}
