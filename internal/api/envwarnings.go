// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/gitsync"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/updates"
)

// EnvWarningsDeps are the dependencies of the environment warnings route.
type EnvWarningsDeps struct {
	Envs *envs.Service
	// Checker says which environments the caller may read.
	Checker *rbac.Checker
	// Clusters is the cluster reader whose last read says which services are in a restart loop
	// (RES-13). Nil lists none.
	Clusters *envs.Clusters
	// Repo holds the git stacks' sync states, which the bell lists the errors of. Nil lists none.
	Repo *stackops.Repo
	// Agents are the node list's own dependencies, so an agent reads here as it does
	// in the list: its certificate, clock, update state and the manual update need.
	Agents AgentsDeps
	// Updates holds the failed image updates the bell lists (IMG-07, D-14). Nil lists none.
	Updates *updates.Service
	// VIP reads the facts of an environment's virtual IP for the bell (Phase 26, A-07). Nil lists none.
	VIP VIPFactsReader
	// VulnDB reads the vulnerability DB facts of the environments for the vuln_db_behind item (Phase 31, D-20). Nil lists
	// none.
	VulnDB *VulnDBBellDeps
	// VulnFindings reads the findings ledger's facts for the vuln_findings_new and vuln_findings_baseline items (Phase 33,
	// D-16). Nil lists none.
	VulnFindings *VulnFindingsBellDeps
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

// VIPFactsReader reads what the bell needs to know of an environment's virtual IP: *ingressdeploy.Service has this method. The
// second result is false when the environment has no virtual IP.
type VIPFactsReader interface {
	VIPFacts(ctx context.Context, envID string) (envs.VIPFacts, bool, error)
}

// VulnDBBellDeps are the reads of the environment's vuln_db_behind item (Phase 31, D-20). A nil function reads as nothing: no
// environment scans, no agent is live and the mirror holds no build.
type VulnDBBellDeps struct {
	// ScanOn says whether the environment's scan setting is on.
	ScanOn func(envID string) bool
	// Agents are the DB views of the environment's live agents.
	Agents func(envID string) []tunnel.AgentDB
	// MirrorBuilt is the build time of the mirror's promoted DB of a schema; false when the schema has none.
	MirrorBuilt func(schema int) (time.Time, bool)
}

// VulnFindingsBellDeps are the reads of the findings items of the bell (Phase 33, D-16). A nil function reads as nothing.
type VulnFindingsBellDeps struct {
	// ScanOn says whether the environment's scan setting is on.
	ScanOn func(envID string) bool
	// Facts reads the findings facts of every environment: the active identities that crossed since the given time, the
	// mutes and the baseline. In production it is the reconciler's read-time view, so the current ignores and the notify
	// threshold apply at each call.
	Facts func(ctx context.Context, since time.Time) (map[string]envs.VulnFindingFacts, error)
}

// VulnFindingsWarningBody is the extra facts of a findings bell item (D-16d). It carries a repository, counts, a score and
// vulnerability IDs and nothing else: never an ignore's reason, a credential or an environment value.
type VulnFindingsWarningBody struct {
	Repository      string   `json:"repository,omitempty" doc:"For vuln_findings_new: the repository, at most 255 characters; absent on an item that stands for more than five repositories and for an image with no name"`
	RepositoryCount int      `json:"repositoryCount,omitempty" doc:"For vuln_findings_new: how many repositories the item stands for; more than five collapse into one item"`
	NewCount        int      `json:"newCount,omitempty" doc:"For vuln_findings_new: how many findings crossed the notify threshold in the last 7 days"`
	NoFixCount      int      `json:"noFixCount,omitempty" doc:"For vuln_findings_new: how many of those have no fix yet"`
	WorstScore      float64  `json:"worstScore,omitempty" doc:"For vuln_findings_new: the highest effective score of the findings"`
	VulnIDs         []string `json:"vulnIds,omitempty" doc:"For vuln_findings_new: at most three vulnerability IDs, highest score first"`
	Critical        int      `json:"critical,omitempty" doc:"For vuln_findings_baseline: findings of the first scan in the critical band"`
	High            int      `json:"high,omitempty" doc:"For vuln_findings_baseline: findings of the first scan in the high band"`
	Medium          int      `json:"medium,omitempty" doc:"For vuln_findings_baseline: findings of the first scan in the medium band"`
	Low             int      `json:"low,omitempty" doc:"For vuln_findings_baseline: findings of the first scan in the low band"`
	Images          int      `json:"images,omitempty" doc:"For vuln_findings_baseline: how many images the first scan covered"`
}

// VIPWarningBody is the extra facts of a virtual IP bell item. None is a key, a token or a secret, and the web draws every one
// as text.
type VIPWarningBody struct {
	Address       string `json:"address,omitempty" doc:"The virtual address with its prefix length, for example 192.168.1.250/24"`
	RouterID      int    `json:"routerId,omitempty" doc:"For vip_foreign_router: the VRRP router ID the other router uses"`
	From          string `json:"from,omitempty" doc:"For vip_moved: the host name of the node that held the address before its latest move, at most 64 characters; absent when no node did"`
	To            string `json:"to,omitempty" doc:"For vip_moved: the host name of the node that holds the address after its latest move, at most 64 characters; absent when no node does"`
	MoveReason    string `json:"moveReason,omitempty" enum:"holder_failed,probe_failing,drain_handoff,unknown" doc:"For vip_moved: why the latest move happened"`
	Sender        string `json:"sender,omitempty" doc:"For vip_foreign_router: the address the other router sends from, only when it is a valid IP address"`
	WindowSeconds int    `json:"windowSeconds,omitempty" doc:"For vip_clock_skew: the time window of the virtual IP's authentication, in seconds"`
}

// EnvWarningBody is one environment problem in the header bell.
type EnvWarningBody struct {
	ID            string `json:"id" enum:"env_offline,cert_not_renewing,manual_update_needed,clock_skew,pending_long,cluster_changed,fold_offered,restart_loop,restart_loop_container,git_sync_error,git_autodeploy_skipped,git_autodeploy_reverted,git_autodeploy_paused,update_rolled_back,update_rollback_failed,vip_no_holder,vip_multiple_holders,vip_holder_unheard,vip_moved,vip_foreign_router,vip_clock_skew,vip_privileged_lost,vuln_db_behind,vuln_findings_new,vuln_findings_baseline" doc:"Which problem this is. The vip_ items are for callers who hold ingress.manage on the environment: vip_no_holder (an error: no node has held the virtual IP for more than 10 seconds, with address and since), vip_multiple_holders (count, address), vip_holder_unheard (TierPlan has not heard from the only node that holds the address for more than two minutes; node, address and since), vip_moved (the address moved in the last hour; one item with count, from, to, moveReason and since for the latest move), vip_foreign_router (another router uses this router ID and fails authentication; routerId and, when valid, sender), vip_clock_skew (one item per node, with node, windowSeconds and, when known, offsetSeconds) and vip_privileged_lost (a manager's agent stopped allowing privileged services; count and, for one manager, node). vuln_db_behind is for callers who can read the environment while its scan setting is on: a scanning agent's vulnerability DB was built 72 hours or more before the mirror's newer build (a warning; an error from 168 hours), or an agent has none while the mirror has one to give. One item per environment, naming the worst agent: node, agentId, dbBuiltAt, dbState, dbError and count (how many agents are behind)"`
	Severity      string `json:"severity" enum:"error,warning" doc:"error: an environment is out of reach or a certificate has expired. warning: something needs attention"`
	EnvID         string `json:"envId,omitempty" doc:"The environment the problem is about. Absent for manual_update_needed when it spans more than one environment"`
	EnvName       string `json:"envName,omitempty" doc:"That environment's name, at most 64 characters. For fold_offered, the swarm environment"`
	Node          string `json:"node,omitempty" doc:"For cert_not_renewing, clock_skew and vip_clock_skew: the node's host name, at most 64 characters. For vuln_db_behind: the worst agent's host name. For vip_holder_unheard: the holder's host name. For vip_privileged_lost: the manager's host name, only when it is one manager"`
	AgentID       string `json:"agentId,omitempty" doc:"For cert_not_renewing, clock_skew and vip_clock_skew when an agent's clock gave the item: the agent. For vuln_db_behind: the worst agent"`
	Reason        string `json:"reason,omitempty" doc:"For env_offline and cluster_changed: the environment's reason code, as in its status. For update_rolled_back and update_rollback_failed: why the update failed (pull_failed means the image could not be pulled and nothing was changed, so nothing was rolled back); absent on an item that stands for several updates"`
	Since         string `json:"since,omitempty" format:"date-time" doc:"When the problem began, where that is known. Items are shown newest first"`
	ExpiresAt     string `json:"expiresAt,omitempty" format:"date-time" doc:"For cert_not_renewing: when the certificate expires"`
	Days          int    `json:"days,omitempty" doc:"For pending_long: whole days since the environment was added"`
	Count         int    `json:"count,omitempty" doc:"For manual_update_needed: how many agents need an update by hand. For restart_loop: how many tasks of the service failed inside the window. For restart_loop_container: how many times the container died inside the window. For update_rolled_back: on an item that stands for more than five updates, how many; absent on an item for one update. For vip_multiple_holders: how many nodes hold the virtual IP. For vip_moved: how many moves of the last hour. For vip_privileged_lost: how many managers refuse. For vuln_db_behind: how many agents are behind"`
	OffsetSeconds int    `json:"offsetSeconds,omitempty" doc:"For clock_skew and vip_clock_skew: how far the agent's clock is ahead of the server's, in seconds; negative is behind. Absent on a vip_clock_skew item that only the keepalived helper reported"`
	Standby       bool   `json:"standby,omitempty" doc:"For cert_not_renewing and clock_skew: the agent is the standby agent on the node of this TierPlan host, which TierPlan reaches through the Docker socket (D-19). For manual_update_needed: the standby agent is among the agents counted (D-22)"`

	Service       string `json:"service,omitempty" doc:"For restart_loop and, when the update was of a service, update_rolled_back and update_rollback_failed: the service's name, at most 64 characters"`
	ServiceID     string `json:"serviceId,omitempty" doc:"For restart_loop and, when the update was of a service, update_rolled_back and update_rollback_failed: the service's ID"`
	WindowMinutes int    `json:"windowMinutes,omitempty" doc:"For restart_loop and restart_loop_container: the window the count is over, in minutes"`
	LatestError   string `json:"latestError,omitempty" doc:"For restart_loop: the error text of the newest failed task, at most 300 characters; absent when Docker gave none"`

	Container    string `json:"container,omitempty" doc:"For restart_loop_container and, when the update was of a container, update_rolled_back and update_rollback_failed: the container's name, at most 64 characters"`
	ContainerID  string `json:"containerId,omitempty" doc:"For restart_loop_container and, when the update was of a container, update_rolled_back and update_rollback_failed: the container's ID as the last read holds it"`
	NodeID       string `json:"nodeId,omitempty" doc:"For restart_loop_container: the node the container is on, as the container routes take it"`
	LastExitCode string `json:"lastExitCode,omitempty" doc:"For restart_loop_container: the exit code of the container's newest death"`

	StackID      string `json:"stackId,omitempty" doc:"For git_sync_error: the stack's ID"`
	StackName    string `json:"stackName,omitempty" doc:"For git_sync_error: the stack's name, at most 64 characters"`
	ReasonCode   string `json:"reasonCode,omitempty" doc:"For git_sync_error: why the sync check failed, one of the reason codes of the stack's git route (fetch_failed, host_key_changed, host_key_untrusted, ref_gone, folder_gone, checks_failed, auto_deploy_blocked, auto_deploy_failed)"`
	ReasonDetail string `json:"reasonDetail,omitempty" doc:"For git_sync_error: a sentence on the reason, at most 300 characters; it carries nothing from the server. For git_autodeploy_skipped: the problem that held the commit back. For git_autodeploy_paused: the sentence the pause left, when it left one"`

	Commit   string `json:"commit,omitempty" doc:"For git_autodeploy_skipped: the short commit that is waiting for a fix or a manual review"`
	Example  string `json:"example,omitempty" doc:"For git_autodeploy_reverted: the first change that was put back, as a line such as 'web replicas 5 → 3', at most 300 characters; count is how many were put back"`
	Revision int64  `json:"revision,omitempty" doc:"For git_autodeploy_reverted: the number of the revision that put the changes back. For git_autodeploy_paused with reasonCode rollback: the revision rolled back to"`
	Owner    string `json:"owner,omitempty" doc:"For git_autodeploy_paused: the name of the user the automation runs for, at most 64 characters; absent when it has no owner any more"`
	Digest   string `json:"digest,omitempty" doc:"For update_rolled_back and update_rollback_failed: the digest the update failed with, without its algorithm and cut to 12 characters; absent on an item that stands for several updates"`

	DBBuiltAt string `json:"dbBuiltAt,omitempty" format:"date-time" doc:"For vuln_db_behind: when the DB of the worst agent was built; absent when that agent has no DB"`
	DBState   string `json:"dbState,omitempty" enum:",absent" doc:"For vuln_db_behind: absent when the worst agent holds no DB; empty when it holds one"`
	DBError   string `json:"dbError,omitempty" enum:",fetch_failed,digest_mismatch,truncated,bad_layout,size_out_of_band,wrong_schema,older_build,bad_db_file,signature_invalid,no_space,busy,insecure_session,invalid_offer,scanner_unavailable,disabled_by_host,stopped,install_failed,protocol" doc:"For vuln_db_behind: the code of the worst agent's last failed DB sync; empty when it has none"`

	VIP  *VIPWarningBody          `json:"vip,omitempty" doc:"For the vip_ items: the facts of the virtual IP the item is about"`
	Vuln *VulnFindingsWarningBody `json:"vuln,omitempty" doc:"For the vuln_findings_ items: the repository, counts, worst score and vulnerability IDs"`
}

// EnvWarningsBody lists the environment warnings that apply now.
type EnvWarningsBody struct {
	Items []EnvWarningBody `json:"items" doc:"Only the warnings that apply, errors first, then newest first; empty when there are none"`
}

// EnvWarningsOutput wraps EnvWarningsBody for huma.
type EnvWarningsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         EnvWarningsBody
}

// envWarningBody turns a derived warning into its API shape.
func envWarningBody(w envs.EnvWarning) EnvWarningBody {
	var vip *VIPWarningBody
	if w.VIP != nil {
		vip = &VIPWarningBody{
			Address: w.VIP.Address, RouterID: w.VIP.RouterID, From: w.VIP.From, To: w.VIP.To, MoveReason: w.VIP.MoveReason,
			Sender: w.VIP.Sender, WindowSeconds: w.VIP.WindowSeconds,
		}
	}
	var vuln *VulnFindingsWarningBody
	if v := w.Vuln; v != nil {
		vuln = &VulnFindingsWarningBody{
			Repository: v.Repository, RepositoryCount: v.Repositories, NewCount: v.New, NoFixCount: v.NoFix,
			WorstScore: float64(v.WorstTenths) / 10, VulnIDs: v.VulnIDs,
			Critical: v.Baseline.Critical, High: v.Baseline.High, Medium: v.Baseline.Medium, Low: v.Baseline.Low, Images: v.Baseline.Images,
		}
	}
	return EnvWarningBody{
		ID: w.ID, Severity: w.Severity, EnvID: w.EnvID, EnvName: w.EnvName, Node: w.Node, AgentID: w.AgentID, Reason: w.Reason,
		Since: rfc3339(w.Since), ExpiresAt: rfc3339(w.ExpiresAt), Days: w.Days, Count: w.Count,
		OffsetSeconds: envs.ClockOffsetSeconds(w.Offset), Standby: w.Standby,
		Service: w.Service, ServiceID: w.ServiceID, WindowMinutes: w.WindowMinutes, LatestError: w.LatestError,
		Container: w.Container, ContainerID: w.ContainerID, NodeID: w.NodeID, LastExitCode: w.LastExitCode,
		StackID: w.StackID, StackName: w.StackName, ReasonCode: w.ReasonCode, ReasonDetail: w.ReasonDetail,
		Commit: w.Commit, Example: w.Example, Revision: w.Revision, Owner: w.Owner, Digest: w.Digest, VIP: vip,
		DBBuiltAt: rfc3339(w.DBBuiltAt), DBState: w.DBState, DBError: w.DBError, Vuln: vuln,
	}
}

// RegisterEnvWarnings registers GET /api/environments/warnings: the environment
// problems the header bell lists (D-37, D-39). It is a route of its own, open to anyone
// signed in and filtered per environment, so a user who can read an environment but not
// the settings still sees that environment's problems; the settings-gated
// /api/warnings keeps its permission.
func RegisterEnvWarnings(r *httpx.Router, d EnvWarningsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	httpx.Register(r, huma.Operation{
		OperationID: "listEnvironmentWarnings",
		Method:      http.MethodGet,
		Path:        "/api/environments/warnings",
		Summary:     "List the environment problems that need attention",
		Description: "Derived from live state, never stored, so an item is there exactly while its cause is and cannot be dismissed: an " +
			"environment that is offline (env_offline, with since and reason), a certificate that is not renewing or has expired " +
			"(cert_not_renewing), agents that need an update by hand (manual_update_needed, one item with a count), a clock that is out " +
			"of step (clock_skew), an environment still waiting for its first agent after 7 days (pending_long), a swarm that was " +
			"re-initialised (cluster_changed) and a local host that can be folded into a swarm environment it manages (fold_offered, " +
			"only for callers who hold environments.manage) and a swarm service whose tasks keep failing (restart_loop, one item per service that is not muted, " +
			"only for callers who hold services.read on that environment; with service, serviceId, count, windowMinutes, latestError and since) and a standalone container that keeps dying (restart_loop_container, one item per container that is not muted, " +
			"only for callers who hold containers.read on that environment; with container, containerId, nodeId, count, windowMinutes, lastExitCode and since) and a git stack whose sync check is in error (git_sync_error, one item per stack, " +
			"only for callers who hold git.manage on that environment; with stackId, stackName, reasonCode, reasonDetail and since; it goes when the stack is in sync again) and the automatic deploys of git stacks: a commit that was held back (git_autodeploy_skipped, with commit and reasonDetail; it goes when a deploy ends the wait, and is not there while automatic deploys are off or paused), a deploy that put changes made outside the stack back " +
			"(git_autodeploy_reverted, with count, example and revision; it goes with the next deploy of the stack) and an automation that is paused (git_autodeploy_paused, with reasonCode owner or rollback, revision and owner; it goes when it is resumed or turned off). " +
			"These three go to the user the automation runs for and to callers who hold git.manage on the environment, and to no one else. " +
			"A commit held back for the swarm stack or Compose project TierPlan itself runs in raises neither git_autodeploy_skipped nor git_sync_error: TierPlan never deploys that stack, and its page says so. " +
			"An image update that failed is told too: one that was put back (update_rolled_back, with service or container, digest, reason and since) and one whose rollback failed as well, so the workload may be partly updated " +
			"(update_rollback_failed, an error). They go while the tag still points at the digest that failed, which a newer digest or a good update ends, and are told only to callers who hold services.read (a service) or containers.read (a container) on the environment. " +
			"More than five put-back updates of one environment are told as one item with count. " +
			"The virtual IP's conditions are told as well, only to callers who hold ingress.manage on the environment and only while the virtual IP is on: nobody has held it for more than 10 seconds (vip_no_holder, an error), more than one node holds it (vip_multiple_holders), its only holder has not been heard from for more than two minutes (vip_holder_unheard), it moved in the last hour (vip_moved), another router uses its router ID (vip_foreign_router), a node's clock is out of step (vip_clock_skew, one item per node) and a manager stopped allowing privileged services (vip_privileged_lost); each carries a vip object with its facts. " +
			"Only environments the caller holds environments.read for are considered, " +
			"so the list never reveals what the caller cannot open, and the counts are over that set. A revoked environment says nothing here. " +
			"Findings of the vulnerability scan are told to callers who hold images.read on an environment whose scan setting is on: " +
			"new findings that crossed the notify threshold in the last 7 days (vuln_findings_new, one item per repository that is not muted, collapsed into one item above five repositories; with count and a vuln object) " +
			"and the findings of an environment's first scan for 7 days after it (vuln_findings_baseline). An ignore's reason is never part of an item. " +
			"Errors come first, then the newest. Names are at most 64 characters.",
		Tags: []string{"environments"},
	}, rbac.SelfServiceRead, func(ctx context.Context, _ *struct{}) (*EnvWarningsOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		global, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
		if err != nil {
			d.Log.Error("environment warnings failed", "step", "effective permissions", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		all, err := d.Envs.List(ctx)
		if err != nil {
			d.Log.Error("environment warnings failed", "step", "list environments", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		canFold := slices.Contains(global, rbac.PermEnvironmentsManage)
		at := now()
		visible := make([]envs.Environment, 0, len(all))
		states := map[string][]envs.AgentState{}
		for _, e := range all {
			if !canRead(perEnv, e.ID) {
				continue
			}
			// Reviewing a fold is the manager's business: for anyone else the item
			// would point at a card they cannot use.
			e.FoldOffered = e.FoldOffered && canFold
			visible = append(visible, e)
			if e.Kind != envs.KindAgent || d.Agents.Agents == nil {
				continue
			}
			nodes, err := d.Agents.Agents.ListNodes(ctx, e.ID)
			if err != nil {
				d.Log.Error("environment warnings failed", "step", "list agents", "error", err)
				return nil, huma.Error500InternalServerError("internal error")
			}
			bodies := agentBodies(nodes, d.Agents.Live, e.ID, "", at, d.Agents.updates())
			// The agent on the folded host's node still stands by (D-10): its items stay and say so.
			var foldedNodeID string
			if fn, ok := d.Envs.FoldedNode(ctx, e.ID); ok {
				foldedNodeID = fn.NodeID
			}
			stateOf := make(map[string]AgentBody, len(bodies))
			for _, b := range bodies {
				stateOf[b.ID] = b
			}
			for _, n := range nodes {
				b := stateOf[n.ID]
				states[e.ID] = append(states[e.ID], envs.AgentState{
					ID: n.ID, Node: n.Name, Revoked: n.Status == "revoked", CertNotAfter: n.CertNotAfter,
					ClockOffset:  time.Duration(b.ClockOffsetSeconds) * time.Second,
					UpdateFailed: b.UpdateState.State == "failed",
					ManualUpdate: b.ManualUpdateCommand != "",
					Standby:      foldedNodeID != "" && n.SwarmNodeID == foldedNodeID,
				})
			}
		}
		warnings := envs.Warnings(visible, states, at)
		warnings = append(warnings, restartLoopWarnings(d, perEnv, visible)...)
		warnings = append(warnings, containerLoopWarnings(d, perEnv, visible)...)
		gitWarnings, err := gitSyncWarnings(ctx, d, perEnv, visible)
		if err != nil {
			d.Log.Error("environment warnings failed", "step", "git sync errors", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		warnings = append(warnings, gitWarnings...)
		autoWarnings, err := gitAutoDeployWarnings(ctx, d, p, perEnv, visible)
		if err != nil {
			d.Log.Error("environment warnings failed", "step", "automatic deploys", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		warnings = append(warnings, autoWarnings...)
		warnings = append(warnings, updateRollbackWarnings(ctx, d, perEnv, visible)...)
		warnings = append(warnings, vipWarnings(ctx, d, perEnv, visible, states, at)...)
		warnings = append(warnings, vulnDBBehindWarnings(d, visible, at)...)
		warnings = append(warnings, vulnFindingsWarnings(ctx, d, perEnv, visible, at)...)
		envs.SortWarnings(warnings)
		items := make([]EnvWarningBody, 0, len(warnings))
		for _, w := range warnings {
			items = append(items, envWarningBody(w))
		}
		return &EnvWarningsOutput{CacheControl: "no-store", Body: EnvWarningsBody{Items: items}}, nil
	})
}

// vipWarnings are the virtual IP items of the environments the caller manages the ingress of, derived from the live facts of
// each (A-07): nothing is stored, so an item goes with its cause. An environment whose facts cannot be read is logged and says
// nothing, as a restart loop that cannot be read does; it does not fail the bell.
func vipWarnings(ctx context.Context, d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment, states map[string][]envs.AgentState, at time.Time) []envs.EnvWarning {
	if d.VIP == nil {
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !canIn(perEnv, e.ID, rbac.PermIngressManage) {
			continue
		}
		facts, ok, err := d.VIP.VIPFacts(ctx, e.ID)
		if err != nil {
			d.Log.Warn("environment warnings: the virtual IP facts were not read", "environment", e.ID, "error", err)
			continue
		}
		if !ok {
			continue
		}
		out = append(out, envs.VIPWarnings(e.ID, e.Name, facts, states[e.ID], at)...)
	}
	return out
}

// vulnDBBehindWarnings are the vuln_db_behind items of the environments the caller may read (D-20), from the live DB view of each
// environment's agents and the mirror's build. The facts are read from memory, so nothing here can fail the bell, and the item
// blocks nothing (VDB-03). The caller's visible list holds only environments it may read.
func vulnDBBehindWarnings(d EnvWarningsDeps, visible []envs.Environment, at time.Time) []envs.EnvWarning {
	v := d.VulnDB
	if v == nil || v.ScanOn == nil || v.Agents == nil || v.MirrorBuilt == nil {
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !v.ScanOn(e.ID) {
			continue
		}
		views := v.Agents(e.ID)
		facts := make([]envs.VulnDBAgentFacts, 0, len(views))
		for _, a := range views {
			node := a.Hostname
			if node == "" {
				node = a.NodeID
			}
			facts = append(facts, envs.VulnDBAgentFacts{
				AgentID: a.AgentID, Node: node, DB: a.DB, Schema: a.Schema, BuiltAt: a.BuiltAt, State: a.State, ErrorCode: a.ErrorCode,
			})
		}
		out = append(out, envs.VulnDBBehindWarnings(e.ID, e.Name, true, facts, v.MirrorBuilt, at)...)
	}
	return out
}

// vulnFindingsWarnings are the vuln_findings_new and vuln_findings_baseline items of the environments the caller may read the
// images of while their scan setting is on (D-16, D-17). The facts are read once and derived per request, so a mute or an ignore
// leaves the bell at the next call. Facts that cannot be read are logged and give no item; they never fail the bell.
func vulnFindingsWarnings(ctx context.Context, d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment, at time.Time) []envs.EnvWarning {
	v := d.VulnFindings
	if v == nil || v.ScanOn == nil || v.Facts == nil {
		return nil
	}
	facts, err := v.Facts(ctx, at.Add(-envs.VulnFindingsWindow))
	if err != nil {
		d.Log.Warn("environment warnings: the findings facts were not read", "error", err)
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !canIn(perEnv, e.ID, rbac.PermImagesRead) || !v.ScanOn(e.ID) {
			continue
		}
		out = append(out, envs.VulnFindingsWarnings(e.ID, e.Name, facts[e.ID], at)...)
	}
	return out
}

// canReadServices reports whether the grants listed for each environment include reading its
// services.
func canReadServices(perEnv map[string][]rbac.Perm, id string) bool {
	return slices.Contains(perEnv[id], rbac.PermServicesRead) ||
		slices.Contains(perEnv[rbac.AllEnvironments], rbac.PermServicesRead)
}

// canReadContainers reports whether the grants listed for each environment include reading its
// containers.
func canReadContainers(perEnv map[string][]rbac.Perm, id string) bool {
	return slices.Contains(perEnv[id], rbac.PermContainersRead) ||
		slices.Contains(perEnv[rbac.AllEnvironments], rbac.PermContainersRead)
}

// updateRollbackWarnings are the items of the image updates that failed in the environments the caller may see, from the failures
// TierPlan remembers (not from the badges, which can read up to date after a rollback the swarm refused). A service's failure
// needs services.read on its environment and a container's containers.read. An environment whose workloads cannot be read now is
// logged and says nothing, as a restart loop that cannot be read does; it does not fail the bell.
func updateRollbackWarnings(ctx context.Context, d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment) []envs.EnvWarning {
	if d.Updates == nil {
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		readSvc, readCtr := canReadServices(perEnv, e.ID), canReadContainers(perEnv, e.ID)
		if !readSvc && !readCtr {
			continue
		}
		failed, err := d.Updates.FailedUpdates(ctx, e.ID)
		if err != nil {
			d.Log.Warn("environment warnings: failed image updates not read", "environment", e.ID, "error", err)
			continue
		}
		items := readableUpdateRollbacks(failed, readSvc, readCtr)
		out = append(out, envs.UpdateRollbackWarnings(e, items)...)
	}
	return out
}

// readableUpdateRollbacks are the failed updates a caller may be told of: those of services when they may read the environment's
// services, those of containers when they may read its containers (T-12-73).
func readableUpdateRollbacks(failed []updates.FailedUpdate, readSvc, readCtr bool) []envs.UpdateRollback {
	var items []envs.UpdateRollback
	for _, f := range failed {
		if (f.Failure.Kind == "container" && !readCtr) || (f.Failure.Kind != "container" && !readSvc) {
			continue
		}
		items = append(items, envs.UpdateRollback{
			Kind: f.Failure.Kind, Workload: f.Failure.Workload, WorkloadID: f.WorkloadID, Digest: f.Failure.Digest,
			Reason: f.Failure.Reason, RollbackFailed: f.Failure.RollbackFailed, Since: f.Failure.FailedAt,
		})
	}
	return items
}

// containerLoopWarnings are the container-loop items of the environments the caller may read
// containers on, from the cluster reader's last read of each: nothing is read from Docker for
// the bell.
func containerLoopWarnings(d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment) []envs.EnvWarning {
	if d.Clusters == nil {
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !canReadContainers(perEnv, e.ID) {
			continue
		}
		if st, ok := d.Clusters.Cached(e.ID); ok && len(st.ContainerLoops) > 0 {
			out = append(out, envs.ContainerLoopWarnings(e, st.ContainerLoops)...)
		}
	}
	return out
}

// restartLoopWarnings are the restart-loop items of the swarms the caller may read services on,
// from the cluster reader's last read of each: nothing is read from Docker for the bell, and a
// loop that stopped is gone with the next read.
func restartLoopWarnings(d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment) []envs.EnvWarning {
	if d.Clusters == nil {
		return nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !canReadServices(perEnv, e.ID) {
			continue
		}
		if st, ok := d.Clusters.Cached(e.ID); ok && len(st.RestartLoops) > 0 {
			out = append(out, envs.RestartLoopWarnings(e, st.RestartLoops)...)
		}
	}
	return out
}

// heldForEver says whether the sync state is a commit held back for the stack TierPlan runs in. No deploy of that stack is run
// from TierPlan (D-55), so no fix or review ends the wait: the stack's page says so, and the bell raises nothing. An
// environment that cannot be read leaves the notice as for any other stack.
func (d EnvWarningsDeps) heldForEver(ctx context.Context, envID, stack string, held bool) bool {
	if !held || d.Updates == nil {
		return false
	}
	own, err := d.Updates.RunsInStack(ctx, envID, stack)
	if err != nil {
		d.Log.Debug("could not ask whether a stack is the one TierPlan runs in", "environment", envID, "error", err)
	}
	return own
}

// gitSyncWarnings are the sync errors of the git stacks of the environments the caller manages git on: nothing is read
// from a repository for the bell, only the states the checks stored. An environment whose stacks cannot be read fails the
// whole answer, as the other reads of the bell do.
func gitSyncWarnings(ctx context.Context, d EnvWarningsDeps, perEnv map[string][]rbac.Perm, visible []envs.Environment) ([]envs.EnvWarning, error) {
	if d.Repo == nil || d.Repo.Store == nil {
		return nil, nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		if !canIn(perEnv, e.ID, rbac.PermGitManage) {
			continue
		}
		states, err := d.Repo.GitStates(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		var failing []envs.GitSyncError
		for id, st := range states {
			if st.Status != stackops.GitStatusError {
				continue
			}
			failing = append(failing, envs.GitSyncError{StackID: id, ReasonCode: st.ReasonCode, ReasonDetail: st.ReasonDetail, Since: errorSince(st)})
		}
		if len(failing) == 0 {
			continue
		}
		stacks, err := d.Repo.Stacks(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(stacks))
		for _, s := range stacks {
			names[s.ID] = s.Name
		}
		for i := range failing {
			failing[i].StackName = names[failing[i].StackID]
		}
		failing = slices.DeleteFunc(failing, func(f envs.GitSyncError) bool {
			return d.heldForEver(ctx, e.ID, f.StackName, f.ReasonCode == string(gitsync.ReasonAutoDeployBlocked))
		})
		out = append(out, envs.GitSyncWarnings(e, failing)...)
	}
	return out, nil
}

// errorSince is when a stack's sync went into error, the time of its last check if the state does not say.
func errorSince(st stackops.GitState) time.Time {
	switch {
	case st.ErrorSince != nil:
		return *st.ErrorSince
	case st.CheckedAt != nil:
		return *st.CheckedAt
	}
	return time.Time{}
}

// gitAutoDeployWarnings are the notices of the automatic deploys of the git stacks of the environments the caller may read:
// a commit held back, a deploy that put changes made outside the stack back and an automation that is paused. Each is derived
// from what the checks and deploys stored, so it is there while its cause is. A notice is for the user the automation runs
// for and for the environment's Admins (git.manage) and for no one else (T-09-100); an automation with no owner (a roll back
// forgets it) is told to the Admins only.
func gitAutoDeployWarnings(ctx context.Context, d EnvWarningsDeps, p *rbac.Principal, perEnv map[string][]rbac.Perm, visible []envs.Environment) ([]envs.EnvWarning, error) {
	if d.Repo == nil || d.Repo.Store == nil {
		return nil, nil
	}
	var out []envs.EnvWarning
	for _, e := range visible {
		admin := canIn(perEnv, e.ID, rbac.PermGitManage)
		sgs, err := d.Repo.StackGitsOfEnv(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		if len(sgs) == 0 {
			continue
		}
		states, err := d.Repo.GitStates(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		var names map[string]string
		var notices []envs.GitAutoDeployNotice
		for _, sg := range sgs {
			st := states[sg.StackID]
			// A held commit waits for the automatic deploys: with them off or paused, nothing does.
			wantSkipped := st.EventKind == stackops.GitEventSkipped && sg.AutoDeploy && sg.AutoDeployPausedReason == ""
			wantReverted := st.EventKind == stackops.GitEventReverted
			wantPaused := sg.AutoDeployPausedReason != ""
			if !wantSkipped && !wantReverted && !wantPaused {
				continue
			}
			ownerID, err := autoDeployOwner(ctx, d.Repo, sg.StackID)
			if err != nil {
				return nil, err
			}
			if !admin && (ownerID == "" || p == nil || p.ID != ownerID) {
				continue
			}
			if names == nil {
				all, err := d.Repo.Stacks(ctx, e.ID)
				if err != nil {
					return nil, err
				}
				names = make(map[string]string, len(all))
				for _, s := range all {
					names[s.ID] = s.Name
				}
			}
			base := envs.GitAutoDeployNotice{StackID: sg.StackID, StackName: names[sg.StackID]}
			if wantSkipped && !d.heldForEver(ctx, e.ID, names[sg.StackID], true) {
				n := base
				n.Kind, n.Since, n.Detail, n.Commit = envs.WarnGitAutoDeploySkipped, eventAt(st), st.EventDetail, shortCommit(st.PendingCommit)
				notices = append(notices, n)
			}
			if wantReverted {
				n, ok, err := revertedNotice(ctx, d.Repo, base, st)
				if err != nil {
					return nil, err
				}
				if ok {
					notices = append(notices, n)
				}
			}
			if wantPaused {
				n := base
				n.Kind, n.Reason, n.Revision = envs.WarnGitAutoDeployPaused, sg.AutoDeployPausedReason, sg.AutoDeployPausedSeq
				n.Since = sg.UpdatedAt
				if st.EventKind == stackops.GitEventPaused {
					n.Since, n.Detail = eventAt(st), st.EventDetail
				}
				if ownerID != "" {
					n.Owner = ownerName(ctx, d.Repo, ownerID)
				}
				notices = append(notices, n)
			}
		}
		out = append(out, envs.GitAutoDeployWarnings(e, notices)...)
	}
	return out, nil
}

// revertedNotice is the notice of the deploy a stack's state names: how many lines it put back and the first, read from the
// revision it made. A revision that is gone, or one that recorded none, has no notice.
func revertedNotice(ctx context.Context, repo *stackops.Repo, base envs.GitAutoDeployNotice, st stackops.GitState) (envs.GitAutoDeployNotice, bool, error) {
	seq, err := strconv.ParseInt(st.EventDetail, 10, 64)
	if err != nil {
		return base, false, nil
	}
	lines, err := repo.RevertedDrift(ctx, base.StackID, seq)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(lines) == 0) {
		return base, false, nil
	}
	if err != nil {
		return base, false, err
	}
	base.Kind, base.Since, base.Revision, base.Count, base.Example = envs.WarnGitAutoDeployReverted, eventAt(st), seq, len(lines), lines[0]
	return base, true, nil
}

// autoDeployOwner is the user a stack's automatic deploys run for, empty when nobody owns them.
func autoDeployOwner(ctx context.Context, repo *stackops.Repo, stackID string) (string, error) {
	row, err := repo.Store.RQ.GetOwnedResource(ctx, sqlc.GetOwnedResourceParams{Kind: gitsync.KindGitAutoDeploy, ResourceID: stackID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return row.OwnerID, nil
}

// ownerName is how a user is called in the bell: the display name, else the username; empty for a user who is gone.
func ownerName(ctx context.Context, repo *stackops.Repo, userID string) string {
	u, err := repo.Store.RQ.GetUserByID(ctx, userID)
	if err != nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// eventAt is when a stack's state noted its event.
func eventAt(st stackops.GitState) time.Time {
	if st.EventAt != nil {
		return *st.EventAt
	}
	return time.Time{}
}

// shortCommit is the first seven characters of a commit, as the stack pages show it.
func shortCommit(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
