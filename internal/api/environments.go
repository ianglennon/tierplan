// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// Stable problem types of the environment routes. The SPA maps each to copy.
const (
	problemLocalEnvironmentExists = "local_environment_exists"
	problemSocketNotFound         = "socket_not_found"
	problemEngineUnreachable      = "engine_unreachable"
	problemUnsupportedEngine      = "unsupported_engine"
	problemInvalidName            = "invalid_name"
	problemEnvironmentNotFound    = "environment_not_found"
	problemPublicURLRequired      = "public_url_required"
	problemAgentsUnavailable      = "agents_unavailable"
	problemAgentNotFound          = "agent_not_found"
	problemAgentAlreadyRevoked    = "agent_already_revoked"
	problemNotBlocked             = "not_blocked"
	problemNoClusterChange        = "no_cluster_change"
	problemClusterInUse           = "cluster_in_use"
	problemAgentOffline           = "agent_offline"
	problemNoManager              = "no_manager_connected"
	problemSelfUpdateDisabled     = "self_update_disabled"
	problemAgentUpToDate          = "agent_up_to_date"
	problemUpdateInProgress       = "update_in_progress"
	problemAgentUpdateWaits       = "agent_update_waits"
	problemNothingToChange        = "nothing_to_change"
	problemFoldNotOffered         = "fold_not_offered"
	problemFoldNodeNotListed      = "fold_node_not_listed"
	problemLocalIsSwarmNode       = "local_is_swarm_node"
	problemFoldIngressActive      = "fold_ingress_active"
)

// ingressRefusalText is what a fold refused for ingress state tells the Admin: what exists on the
// Local environment, that nothing was changed, and the order to follow (D-12, D-17). Only kinds that
// exist are named, and a version counter alone never is.
func ingressRefusalText(e *envs.IngressActiveError) string {
	var parts []string
	add := func(n int64, one, many string) {
		switch {
		case n == 1:
			parts = append(parts, "1 "+one)
		case n > 1:
			parts = append(parts, strconv.FormatInt(n, 10)+" "+many)
		}
	}
	add(e.Domains, "domain", "domains")
	add(e.Reserved, "reserved name", "reserved names")
	add(e.Hostnames, "hostname", "hostnames")
	add(e.Routes, "route", "routes")
	if e.Enabled {
		parts = append(parts, "ingress turned on")
	}
	off := ""
	if e.Enabled {
		off = ", and turn ingress off"
	}
	return "Ingress is set up on the Local environment (" + strings.Join(parts, ", ") + "), and folding would delete it. " +
		"Nothing was changed. To fold this host, first remove that environment's domains and reserved names" + off +
		". Then fold, and register them on the swarm environment afterwards."
}

// EnvironmentsDeps are the dependencies of the environment routes.
type EnvironmentsDeps struct {
	Envs *envs.Service
	// Agents creates agent environments and their join tokens. Nil means the
	// server cannot add one.
	Agents *agents.Service
	// Instance supplies the address agents dial: the agent URL, else the public
	// URL, with its base path (D-18). Nil, or neither URL set, means no agent
	// environment can be added.
	Instance *instance.Instance
	// TLSPin returns the SPKI pin of the self-signed certificate TierPlan serves, or
	// "" when it serves a supplied certificate or plain HTTP, and then the install
	// carries no pin (D-06). Nil means none.
	TLSPin func() string
	// TLSTrust says how an agent installed now trusts the server: "pin", "public" or "unverified". Nil
	// derives it from TLSPin: a pin means "pin", none means "unverified".
	TLSTrust func() string
	// Checker filters the list to the environments the caller may read.
	Checker *rbac.Checker
	// Updater is asked to look at an environment's agents when automatic updates
	// are switched on for it. Nil means nothing is, until an agent connects.
	Updater *agents.Updater
	// Changed, when set, is called after an environment was added, removed or folded away. The scan policy cache
	// follows the set of environments, and a snapshot taken before the change would count the wrong ones (Phase 32,
	// D-24). It must not fail the request: the change is committed.
	Changed func(ctx context.Context)
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

// environmentsChanged tells Changed that the set of environments moved.
func (d EnvironmentsDeps) environmentsChanged(ctx context.Context) {
	if d.Changed != nil {
		d.Changed(ctx)
	}
}

// EnvironmentIssueBody is one reason an environment is degraded: a node that is
// missing, cannot reach Docker, runs an unsupported engine, or has a certificate or
// clock that needs attention. It carries only a fixed code and a node name.
type EnvironmentIssueBody struct {
	Code    string `json:"code" doc:"A stable code: agent_offline, engine_unreachable, unsupported_engine, cert_expiring, clock_skew, address_space_full or folded_node_gone (the TierPlan host folded into the swarm is no longer one of its nodes; nothing is unfolded)"`
	Node    string `json:"node,omitempty" doc:"The node's host name, at most 64 characters; absent for an agent that has not enrolled yet and for an issue of the whole cluster"`
	Subject string `json:"subject,omitempty" doc:"For address_space_full, the address pool (its CIDR) or the network (its name) that is nearly full; absent for every other code"`
	Percent int    `json:"percent,omitempty" doc:"For address_space_full, how full that pool or network is, in whole percent; absent for every other code"`
	Since   string `json:"since,omitempty" format:"date-time" doc:"When this began"`
}

// EnvironmentStatusBody is the health of an environment: the rollup of its agents
// for an agent environment (D-33), what the health monitor believes for the local
// socket.
type EnvironmentStatusBody struct {
	State       string                 `json:"state" enum:"unknown,online,offline,unsupported,pending,reconnecting,degraded,revoked,cluster_changed" doc:"online: working. degraded: working, but see issues. offline: no agent can be reached, or the host's engine does not answer. unsupported: the engine answers but TierPlan does not manage it. pending: no agent has enrolled yet. reconnecting: the server has just started and is waiting for its agents. revoked: every agent was revoked. cluster_changed: the swarm was re-initialised. unknown: the local socket has not been probed yet"`
	Since       string                 `json:"since,omitempty" format:"date-time" doc:"When the environment entered this state; for offline, when contact was lost"`
	Reason      string                 `json:"reason,omitempty" doc:"Why it is not online, as a stable code. An agent environment uses agent_offline, timeout, engine_unreachable, unsupported_engine, revoked, cluster_changed, not_a_manager, no_quorum, cert_expiring, folded_node_gone (the folded TierPlan host is no longer a node of the swarm) or address_space_full (a swarm whose pool or overlay is 90% full or more); the local socket uses unreachable, api_too_old, podman, rootless or docker_desktop, or address_space_full for a swarm"`
	LastAttempt string                 `json:"lastAttempt,omitempty" format:"date-time" doc:"When the most recent probe of the environment's engine finished"`
	Issues      []EnvironmentIssueBody `json:"issues,omitempty" doc:"What is wrong with a degraded environment, worst first, then by node"`
}

// statusBody builds the status of an environment from its rolled-up health and the
// time of the last probe of its engine.
func statusBody(h envs.Health, lastAttempt time.Time) EnvironmentStatusBody {
	body := EnvironmentStatusBody{
		State: string(h.State), Since: rfc3339(h.Since), Reason: h.Reason, LastAttempt: rfc3339(lastAttempt),
	}
	for _, is := range h.Issues {
		body.Issues = append(body.Issues, EnvironmentIssueBody{Code: is.Code, Node: is.Node, Subject: is.Subject, Percent: is.Percent, Since: rfc3339(is.Since)})
	}
	return body
}

// EnvironmentEngineBody identifies the engine behind an environment.
type EnvironmentEngineBody struct {
	Name          string `json:"name,omitempty" doc:"For example Docker Engine"`
	Version       string `json:"version,omitempty" doc:"The engine version"`
	APIVersion    string `json:"apiVersion,omitempty" doc:"The newest Engine API version the daemon speaks"`
	NegotiatedAPI string `json:"negotiatedApi,omitempty" doc:"The API version TierPlan uses with it"`
}

// EnvironmentNodesBody is how many of an environment's nodes are ready of how many it has.
type EnvironmentNodesBody struct {
	Ready int `json:"ready" doc:"Nodes whose agent is connected or was heard from within the last 30 seconds"`
	Total int `json:"total" doc:"Nodes the environment should have: one per agent that is not revoked"`
}

// EnvironmentFailingBody is how many of an environment's services are failing of how many it has.
type EnvironmentFailingBody struct {
	Failing int `json:"failing" doc:"Services with tasks that keep failing"`
	Total   int `json:"total" doc:"Services in the environment"`
}

// EnvironmentAgentsBody is how many of a swarm's expected agents are connected.
type EnvironmentAgentsBody struct {
	Connected int `json:"connected" doc:"Agents with a live connection"`
	Expected  int `json:"expected" doc:"Agents the swarm should have: one per node whose agent was not revoked"`
}

// EnvironmentAddressSpaceBody is the fullest address pool or network of an environment and how many of
// its networks are orphaned: the numbers behind the overview's Address space column and the dashboard
// card, from the last read of the environment's address space.
type EnvironmentAddressSpaceBody struct {
	WorstName string `json:"worstName" doc:"The pool (its CIDR) or the network (its name) that is fullest"`
	WorstKind string `json:"worstKind" enum:"pool,ingress,overlay" doc:"What the fullest one is: an address pool, the swarm's ingress network or an overlay network"`
	Used      int64  `json:"used" doc:"What is in use of it, in the unit"`
	Capacity  int64  `json:"capacity" doc:"What there is of it, in the unit"`
	Percent   int    `json:"percent" doc:"Used over capacity, in whole percent, rounded down"`
	State     string `json:"state" enum:"normal,getting_full,almost_full,unknown" doc:"normal below 70%, getting_full from 70%, almost_full from 90%"`
	Unit      string `json:"unit" enum:"subnets,addresses" doc:"subnets for a pool, which hands out subnets of its mask; addresses for a network"`
	Estimated bool   `json:"estimated" doc:"True when the number is an estimate: a standalone host's pool, which the daemon fills in its own way. An estimate never makes an environment degraded"`
	Orphaned  int    `json:"orphaned" doc:"How many networks the last orphan check found orphaned"`
}

// EnvironmentBody is one managed environment.
type EnvironmentBody struct {
	ID         string                `json:"id" doc:"The environment ID, used in /api/env/{envId}/..."`
	Name       string                `json:"name" doc:"The display name; defaults to the daemon's hostname"`
	Kind       string                `json:"kind" enum:"local,agent" doc:"local: the Docker socket on the host TierPlan runs on. agent: one or more hosts that dial in through an agent"`
	Type       string                `json:"type,omitempty" enum:"swarm-manager,swarm-worker,standalone" doc:"What the engine is; absent until it has answered"`
	IsSelfHost bool                  `json:"isSelfHost" doc:"True for the Docker host TierPlan itself runs on"`
	Enabled    bool                  `json:"enabled"`
	CreatedAt  string                `json:"createdAt" format:"date-time"`
	Status     EnvironmentStatusBody `json:"status"`
	Engine     EnvironmentEngineBody `json:"engine"`

	EnvType          string                                `json:"envType,omitempty" enum:"swarm,standalone" doc:"What the environment is; absent until it is known. An agent environment gets it from its first agent"`
	IsLocalSocket    bool                                  `json:"isLocalSocket" doc:"True for the Docker socket on the host TierPlan runs on, as opposed to hosts that dial in through an agent"`
	Nodes            Nullable[EnvironmentNodesBody]        `json:"nodes" doc:"Ready and total nodes; null while no agent has enrolled and for a local swarm, whose nodes are read from the cluster"`
	FailingServices  Nullable[EnvironmentFailingBody]      `json:"failingServices" doc:"Failing and total services; null until service data is known"`
	Agents           Nullable[EnvironmentAgentsBody]       `json:"agents" doc:"Connected and expected agents; null except on a swarm"`
	AgentVersion     *string                               `json:"agentVersion" nullable:"true" doc:"The oldest agent version in the environment; null when it has no agent, and for the local socket"`
	UpdateAvailable  bool                                  `json:"updateAvailable" doc:"True when an agent is older than this server by a minor or a patch version"`
	AutoUpdate       *bool                                 `json:"autoUpdate,omitempty" doc:"Whether TierPlan updates this environment's agents itself after the server was upgraded. On by default; absent for the local socket, which has no agent"`
	EngineVersion    *string                               `json:"engineVersion" nullable:"true" doc:"The Docker engine version, as the engine reported it; null until it has answered"`
	LastSeen         *string                               `json:"lastSeen" nullable:"true" format:"date-time" doc:"The last sign of life of any agent, or for the local socket the last probe that found the engine online; null when never seen"`
	PendingClusterID string                                `json:"pendingClusterId,omitempty" doc:"Present only while the environment is cluster_changed: the swarm cluster ID a manager now reports, which POST /api/env/{envId}/adopt-cluster binds the environment to"`
	AddressSpace     Nullable[EnvironmentAddressSpaceBody] `json:"addressSpace" doc:"The fullest pool or network for the overview's Address space column and the dashboard card; null until measured, and while the environment is offline"`
	FoldOffered      bool                                  `json:"foldOffered,omitempty" doc:"True on both the local socket environment and the swarm environment while this TierPlan host is a node of that swarm, a manager or a worker, and could be folded into it with POST /api/environments/{envId}/fold-local, so the host is not listed twice. It is never true for an install with no local socket environment: that offer comes only from GET /api/environments/{envId}/fold-offer, because the list never probes the Docker socket"`
}

// InstallSwarmBody is the swarm install: one command for a manager, or a stack file.
type InstallSwarmBody struct {
	Command       string `json:"command" doc:"One line to run on any swarm manager. It creates a Docker secret from the join token and starts the agent as a global service. Starts with a space so a shell set to ignore space-led commands keeps it out of its history"`
	StackFile     string `json:"stackFile" doc:"The same service as a stack file for docker stack deploy. A stack file cannot create a secret from text, so it names the secret as external and its first comment line holds the one-line command that creates it"`
	RotateCommand string `json:"rotateCommand,omitempty" doc:"One line that swaps a running service over to this token's secret without stopping it. Present only for a token that replaces an earlier one, never for a first install"`
}

// InstallStandaloneBody is the standalone install: one command, or a compose file.
type InstallStandaloneBody struct {
	Command     string `json:"command" doc:"One line that starts the agent on a single Docker host. Starts with a space so a shell set to ignore space-led commands keeps it out of its history"`
	ComposeFile string `json:"composeFile" doc:"The same container as a compose file for docker compose up, with the same environment as the command"`
}

// InstallCleanupBody is how to take the agent off a host by hand.
type InstallCleanupBody struct {
	Swarm      string `json:"swarm" doc:"Commands that remove the service and the secret on a manager, and the agent volume on every node"`
	Standalone string `json:"standalone" doc:"One line that removes the agent container and its volume"`
}

// InstallBody is what an admin needs to connect hosts to a new agent environment.
// It is in the answer to adding one and nowhere else: the join token is stored
// only as a hash and cannot be shown again. Every text is built in one place,
// agents.BuildInstall.
type InstallBody struct {
	JoinToken     string                `json:"joinToken" doc:"The join token the agent presents once to enrol. Shown only in this answer; it is inside the commands and files below"`
	AgentURL      string                `json:"agentUrl" doc:"The address the agent dials, for example wss://tierplan.example.com/agent/connect. It comes from the agent URL setting, else the public URL, never from the request"`
	Image         string                `json:"image" doc:"The agent image. Its tag is this server's exact version, or edge for a development or edge server"`
	Pin           string                `json:"pin,omitempty" doc:"The SPKI pin of the self-signed certificate TierPlan serves, which the agent trusts instead of system roots. Present only when TierPlan serves its own self-signed certificate"`
	Trust         string                `json:"trust" enum:"pin,public,unverified" doc:"Why the pin is present or absent. pin: the self-signed certificate is served and the commands carry its pin. public: the certificate verifies against the public CAs and the agent needs no pin. unverified: the certificate does not verify for the public URL's host, so no pin is carried; an agent installed without a pin keeps the self-signed pin it receives on connecting"`
	SecretName    string                `json:"secretName" doc:"The Docker secret the swarm install creates for this token, tierplan-agent-token-g, the generation, a dash and the last 12 letters and digits of the environment ID"`
	Generation    int                   `json:"generation" doc:"Which token this is for the environment, from 1; each rotation adds one"`
	Swarm         InstallSwarmBody      `json:"swarm" doc:"The install for a swarm"`
	Standalone    InstallStandaloneBody `json:"standalone" doc:"The install for a standalone host"`
	ManualCleanup InstallCleanupBody    `json:"manualCleanup" doc:"Commands that remove the agent by hand, for a host that is offline when its environment is removed"`
}

// AddEnvironmentBody is the answer to adding an environment: the environment, and
// for an agent environment the install details.
type AddEnvironmentBody struct {
	EnvironmentBody
	Install *InstallBody `json:"install,omitempty" doc:"Present for an agent environment only: the join token, the address the agent dials, and the commands and files that install it"`
}

// AddEnvironmentOutput wraps AddEnvironmentBody for huma.
type AddEnvironmentOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AddEnvironmentBody
}

// EnvironmentListBody lists the environments the caller may see.
type EnvironmentListBody struct {
	Items []EnvironmentBody `json:"items"`
}

// EnvironmentListOutput wraps EnvironmentListBody for huma.
type EnvironmentListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         EnvironmentListBody
}

// EnvironmentOutput wraps one EnvironmentBody for huma.
type EnvironmentOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         EnvironmentBody
}

// AddEnvironmentInput opts a Docker host in as an environment.
type AddEnvironmentInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Kind             string `json:"kind" enum:"local,agent" doc:"local: the Docker socket on this server's own host. agent: a new environment whose hosts run the TierPlan agent and dial in; the answer carries the join token"`
		Name             string `json:"name,omitempty" maxLength:"1024" doc:"1 to 64 characters; defaults to the hostname the daemon reports, or for an agent environment the hostname of its first agent"`
		AllowUnsupported bool   `json:"allowUnsupported,omitempty" doc:"Local only: add the host even though its engine is not supported; it is stored and shown as unsupported"`
	}
}

// EnvironmentPathInput carries {envId} for the routes that act on one environment.
type EnvironmentPathInput struct {
	EnvID string `path:"envId" doc:"The environment ID"`
}

// UpdateEnvironmentInput changes an environment's name, its automatic agent
// updates, or both.
type UpdateEnvironmentInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Name       *string `json:"name,omitempty" maxLength:"1024" doc:"The new name, 1 to 64 characters"`
		AutoUpdate *bool   `json:"autoUpdate,omitempty" doc:"Switch automatic agent updates on or off for an agent environment"`
	}
}

// RemoveEnvironmentInput removes an environment.
type RemoveEnvironmentInput struct {
	EnvironmentPathInput
	UninstallAgents bool `query:"uninstallAgents" default:"false" doc:"Also tell every online agent of the environment to remove itself from its host before the environment is removed"`
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// FoldLocalInput folds this host into the swarm environment {envId}.
type FoldLocalInput struct {
	EnvironmentPathInput
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// FoldIngressBody counts the ingress state of the Local environment that blocks a fold (D-17).
type FoldIngressBody struct {
	Domains   int  `json:"domains" doc:"Ingress domains on the Local environment"`
	Reserved  int  `json:"reserved" doc:"Reserved hostnames on those domains"`
	Hostnames int  `json:"hostnames" doc:"Ingress hostnames"`
	Routes    int  `json:"routes" doc:"Ingress routes"`
	Enabled   bool `json:"enabled" doc:"Whether ingress is turned on for the Local environment"`
}

// FoldRemovesBody counts what retiring a Local environment in a fold removes with it (D-16).
type FoldRemovesBody struct {
	Stacks     int `json:"stacks" doc:"Stacks stored under the Local environment"`
	GitRepos   int `json:"gitRepos" doc:"Git repositories stored under the Local environment"`
	Registries int `json:"registries" doc:"Registry logins stored under the Local environment"`
	// The next four are the other stored items the delete cascades to.
	GitCredentials     int  `json:"gitCredentials" doc:"Git credentials stored under the Local environment"`
	ImageUpdateIgnores int  `json:"imageUpdateIgnores" doc:"Image-update ignores stored under the Local environment"`
	JanitorKeeps       int  `json:"janitorKeeps" doc:"Items the janitor is told to keep under the Local environment"`
	Runs               int  `json:"runs" doc:"Janitor runs and image-update runs recorded under the Local environment"`
	Janitor            bool `json:"janitor" doc:"Whether the Local environment has janitor settings of its own"`
}

// FoldOfferBody is what the fold card of a swarm environment shows (D-04, D-16, D-17).
type FoldOfferBody struct {
	Offered            bool             `json:"offered" doc:"True when POST /api/environments/{envId}/fold-local would go ahead now, as far as can be told without trying it"`
	Source             string           `json:"source,omitempty" enum:"local_environment,socket" doc:"Where the fold takes the host from: the Local environment (which the fold retires) or, when there is none, the Docker socket TierPlan detected (attached directly). Absent when there is no source"`
	Role               string           `json:"role,omitempty" enum:"manager,worker" doc:"The host's role in the swarm"`
	LocalEnvironmentID string           `json:"localEnvironmentId,omitempty" doc:"The Local environment a fold would retire; present only when source is local_environment"`
	Refusal            string           `json:"refusal,omitempty" enum:"fold_node_not_listed,fold_ingress_active" doc:"Why the fold is refused, in the same terms as the 409 that POST fold-local answers"`
	Ingress            *FoldIngressBody `json:"ingress,omitempty" doc:"The ingress state that blocks the fold; present only with refusal fold_ingress_active"`
	Removes            *FoldRemovesBody `json:"removes,omitempty" doc:"What the fold removes with the Local environment; present only when source is local_environment"`
}

// FoldOfferOutput wraps FoldOfferBody for huma.
type FoldOfferOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         FoldOfferBody
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func environmentBody(e envs.Environment) EnvironmentBody {
	p := e.Status.Probe
	o := e.Overview
	body := EnvironmentBody{
		ID: e.ID, Name: e.Name, Kind: e.Kind,
		Type:       p.Type,
		IsSelfHost: e.Kind == envs.KindLocal,
		Enabled:    e.Enabled,
		CreatedAt:  rfc3339(e.CreatedAt),
		Status:     statusBody(e.Health, e.Status.LastAttempt),
		Engine: EnvironmentEngineBody{
			Name: p.EngineName, Version: p.EngineVersion, APIVersion: p.APIVersion, NegotiatedAPI: p.NegotiatedAPI,
		},
		EnvType: o.EnvType, IsLocalSocket: o.IsLocalSocket, UpdateAvailable: o.UpdateAvailable,
	}
	if e.Kind == agents.KindAgent {
		auto := e.AutoUpdate
		body.AutoUpdate = &auto
	}
	if o.Nodes != nil {
		body.Nodes = Some(EnvironmentNodesBody{Ready: o.Nodes.Ready, Total: o.Nodes.Total})
	}
	if o.Failing != nil {
		body.FailingServices = Some(EnvironmentFailingBody{Failing: o.Failing.Failing, Total: o.Failing.Total})
	}
	if a := o.AddressSpace; a != nil && a.Worst != nil {
		w := a.Worst
		body.AddressSpace = Some(EnvironmentAddressSpaceBody{
			WorstName: w.Name, WorstKind: w.Kind, Used: addresses(w.Used), Capacity: addresses(w.Capacity),
			Percent: w.Percent, State: string(w.State), Unit: w.Unit, Estimated: w.Estimated, Orphaned: a.Orphaned,
		})
	}
	if o.Agents != nil {
		body.Agents = Some(EnvironmentAgentsBody{Connected: o.Agents.Connected, Expected: o.Agents.Expected})
	}
	body.PendingClusterID = e.PendingClusterID
	body.FoldOffered = e.FoldOffered
	if o.AgentVersion != "" {
		body.AgentVersion = &o.AgentVersion
	}
	if o.EngineVersion != "" {
		body.EngineVersion = &o.EngineVersion
	}
	if !o.LastSeen.IsZero() {
		seen := rfc3339(o.LastSeen)
		body.LastSeen = &seen
	}
	return body
}

// canRead reports whether the grants listed for each environment include
// environments.read for id, directly or through an assignment that covers every
// environment (the "*" key).
func canRead(perEnv map[string][]rbac.Perm, id string) bool {
	return slices.Contains(perEnv[id], rbac.PermEnvironmentsRead) ||
		slices.Contains(perEnv[rbac.AllEnvironments], rbac.PermEnvironmentsRead)
}

// RegisterEnvironments registers the environment routes: list, add, rename,
// remove, and the retry-now action under /api/env/{envId}. Adding the local
// host is the admin's opt-in to managing a root-equivalent socket (D-19), so it
// needs environments.create and nothing is added automatically.
func RegisterEnvironments(r *httpx.Router, d EnvironmentsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	fail := func(what string, err error) error {
		var ingress *envs.IngressActiveError
		switch {
		case errors.As(err, &ingress):
			return httpx.Problem(http.StatusConflict, problemFoldIngressActive, ingressRefusalText(ingress))
		case errors.Is(err, envs.ErrLocalExists):
			return httpx.Problem(http.StatusConflict, problemLocalEnvironmentExists, "The local Docker host is already an environment.")
		case errors.Is(err, envs.ErrSocketNotFound):
			return httpx.Problem(http.StatusConflict, problemSocketNotFound, "No Docker socket was found on this host.")
		case errors.Is(err, envs.ErrEngineUnreachable):
			return httpx.Problem(http.StatusConflict, problemEngineUnreachable, "A Docker socket exists but the engine did not answer. Check that TierPlan may open it.")
		case errors.Is(err, envs.ErrUnsupportedEngine):
			return httpx.Problem(http.StatusConflict, problemUnsupportedEngine, "TierPlan does not support the Docker engine on this host. Add it anyway to see it as unsupported.")
		case errors.Is(err, envs.ErrInvalidName), errors.Is(err, agents.ErrInvalidName):
			return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidName, "The name must be 1 to 64 characters.")
		case errors.Is(err, envs.ErrNotFound), errors.Is(err, agents.ErrEnvironmentNotFound):
			return httpx.Problem(http.StatusNotFound, problemEnvironmentNotFound, "environment not found")
		case errors.Is(err, envs.ErrLocalIsSwarmNode):
			return httpx.Problem(http.StatusConflict, problemLocalIsSwarmNode, "This host is a node of a swarm. Add the swarm through its agents, then fold this host into it, so every stack is listed once. Nothing was added.")
		case errors.Is(err, envs.ErrFoldNotOffered):
			return httpx.Problem(http.StatusConflict, problemFoldNotOffered, "This TierPlan host is not a node of that swarm, or it was folded into it a moment ago.")
		case errors.Is(err, envs.ErrFoldNodeNotListed):
			return httpx.Problem(http.StatusConflict, problemFoldNodeNotListed, "That swarm's managers don't list this host as one of its nodes, or they don't match the managers this host reports. Check that the swarm's agents are connected, then try again. Nothing was changed.")
		}
		d.Log.Error("environment request failed", "step", what, "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	one := func(e envs.Environment) *EnvironmentOutput {
		return &EnvironmentOutput{CacheControl: "no-store", Body: environmentBody(e)}
	}

	httpx.Register(r, huma.Operation{
		OperationID: "listEnvironments",
		Method:      http.MethodGet,
		Path:        "/api/environments",
		Summary:     "List the environments the signed-in user may see",
		Description: "Each environment comes with its health: for an agent environment the rollup of its agents (pending, reconnecting, online, degraded with its issues, offline, unsupported, revoked or cluster_changed, each with a stable reason code and since), for the local socket the health monitor's status. An environment the caller does not hold " +
			"environments.read for is left out, so the list never reveals what the caller cannot open.",
		Tags: []string{"environments"},
	}, rbac.SelfServiceRead, func(ctx context.Context, _ *struct{}) (*EnvironmentListOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		_, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
		if err != nil {
			return nil, fail("effective permissions", err)
		}
		all, err := d.Envs.List(ctx)
		if err != nil {
			return nil, fail("list environments", err)
		}
		items := make([]EnvironmentBody, 0, len(all))
		for _, e := range all {
			if canRead(perEnv, e.ID) {
				items = append(items, environmentBody(e))
			}
		}
		return &EnvironmentListOutput{CacheControl: "no-store", Body: EnvironmentListBody{Items: items}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "addEnvironment",
		Method:        http.MethodPost,
		Path:          "/api/environments",
		Summary:       "Add an environment",
		DefaultStatus: http.StatusCreated,
		Description: "kind local is the admin's explicit opt-in to managing the Docker host TierPlan runs on (D-19): nothing is " +
			"added at startup. Needs a Docker socket that answers. 409 socket_not_found, engine_unreachable, unsupported_engine " +
			"(unless allowUnsupported) or local_environment_exists, or " + problemLocalIsSwarmNode + " when the socket is a node of a swarm " +
			"(active, pending, error or locked) that is not already folded into a swarm environment: add the swarm through its agents " +
			"and fold the host into it instead, so each stack is listed once (D-21). kind agent creates an environment for hosts that run the " +
			"TierPlan agent, with its own certificate authority and a join token, and answers install with the token (shown once) " +
			"and the swarm and standalone install commands and files, built from the address agents dial (the agent URL, else the public URL, " +
			"with its base path); 409 " + problemPublicURLRequired + " when TierPlan has neither, and nothing is created then. 422 invalid_name. " +
			"The name defaults to the hostname the daemon, or the first agent, reports. Needs environments.create. Audited as environment.added.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsCreate, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *AddEnvironmentInput) (*AddEnvironmentOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if in.Body.Kind == agents.KindAgent {
			return addAgentEnvironment(ctx, d, fail, p, in)
		}
		// A swarm node is reached through the swarm's agents, never as a Local environment of its own (D-02, D-21).
		if err := d.Envs.RefuseLocalOnSwarmNode(ctx); err != nil {
			return nil, fail("add environment", err)
		}
		e, err := d.Envs.AddLocal(ctx, p.AuditActor(), in.Body.Name, in.Body.AllowUnsupported, httpx.ClientIP(ctx), in.UserAgent)
		if err != nil {
			return nil, fail("add environment", err)
		}
		d.environmentsChanged(ctx)
		return &AddEnvironmentOutput{CacheControl: "no-store", Body: AddEnvironmentBody{EnvironmentBody: environmentBody(e)}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateEnvironment",
		Method:      http.MethodPatch,
		Path:        "/api/env/{envId}",
		Summary:     "Rename an environment or switch its automatic agent updates",
		Description: "Send name, autoUpdate or both; at least one is required (422 nothing_to_change). Needs environments.configure on the environment " +
			"(env Admin or instance admin); an environment the caller cannot see answers 404 environment_not_found. 422 invalid_name unless the " +
			"name is 1 to 64 characters. Audited as environment.renamed with the old and new name, and environment.auto_update_changed when autoUpdate changed " +
			"the setting. autoUpdate applies to agent environments only (404 environment_not_found for the local socket); switching it on looks at the " +
			"environment's connected agents at once.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsConfigure, Scope: rbac.ScopeEnvironment}, func(ctx context.Context, in *UpdateEnvironmentInput) (*EnvironmentOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if in.Body.Name == nil && in.Body.AutoUpdate == nil {
			return nil, httpx.Problem(http.StatusUnprocessableEntity, problemNothingToChange, "Send a name, autoUpdate or both.")
		}
		ip := httpx.ClientIP(ctx)
		// The whole body is checked before anything is written, so a request that
		// fails does not leave half of it applied and audited.
		if in.Body.Name != nil {
			if err := envs.CheckName(*in.Body.Name); err != nil {
				return nil, fail("rename environment", err)
			}
		}
		if in.Body.AutoUpdate != nil && d.Agents == nil {
			return nil, httpx.Problem(http.StatusConflict, problemAgentsUnavailable, "This server cannot manage agent environments.")
		}
		if in.Body.AutoUpdate != nil {
			// First, so a name sent with it is not applied when the switch cannot be.
			if err := d.Agents.SetAutoUpdate(ctx, p.AuditActor(), in.EnvID, *in.Body.AutoUpdate, ip, in.UserAgent); err != nil {
				return nil, fail("set auto-update", err)
			}
		}
		if in.Body.Name != nil {
			if _, err := d.Envs.Rename(ctx, p.AuditActor(), in.EnvID, *in.Body.Name, ip, in.UserAgent); err != nil {
				return nil, fail("rename environment", err)
			}
		}
		// Only now that the whole request has worked are the agents looked at.
		if in.Body.AutoUpdate != nil && *in.Body.AutoUpdate && d.Updater != nil {
			go d.Updater.Sweep(in.EnvID)
		}
		e, err := d.Envs.Get(ctx, in.EnvID)
		if err != nil {
			return nil, fail("read the environment", err)
		}
		return one(e), nil
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "removeEnvironment",
		Method:        http.MethodDelete,
		Path:          "/api/environments/{envId}",
		Summary:       "Remove an environment",
		DefaultStatus: http.StatusNoContent,
		Description: "Needs environments.delete. Stops managing the host. Revokes every agent, disables the join token and deletes the environment, " +
			"and changes nothing in Docker: its containers, networks and volumes are untouched (D-20, D-30). With uninstallAgents=true each online agent is " +
			"first told to uninstall itself (a swarm's agents through one manager, which removes the agent service and its token secret; every agent " +
			"removes its own container and state volume), and the request waits up to 30 seconds for their answers. Whatever they answer, or do not, the " +
			"revoking and deletion follow, so hosts that were offline or refused keep their agent until the admin runs the manual cleanup command that GET " +
			"/api/env/{envId}/agents gives. Audited as environment.removed, agent.revoked per agent, and agent.uninstalled per agent that confirmed.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsDelete, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *RemoveEnvironmentInput) (*struct{}, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Envs.Remove(ctx, p.AuditActor(), in.EnvID, httpx.ClientIP(ctx), in.UserAgent, in.UninstallAgents); err != nil {
			return nil, fail("remove environment", err)
		}
		d.environmentsChanged(ctx)
		return nil, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "foldLocalHost",
		Method:      http.MethodPost,
		Path:        "/api/environments/{envId}/fold-local",
		Summary:     "Fold this TierPlan host into a swarm environment",
		Description: "Offered when the Docker host TierPlan runs on is a node of a swarm that is enrolled through agents, a manager or a worker. " +
			"The proof is the host's own node ID in that environment's node list, as the swarm's managers report it, plus a manager the host " +
			"and that list share; a manager is also matched by the cluster ID the environment is bound to. The source is the Local " +
			"environment, which is retired with what is stored under it (its stacks, Git repositories, registry logins and janitor settings), or, " +
			"when there is none, the Docker socket TierPlan detected, which the swarm environment then attaches to directly. Either way the node " +
			"counts once however it is reached, in one transaction, and nothing changes on the host or in Docker: an agent already running on " +
			"that node keeps running as a standby, and the node is reached through the socket. GET /api/environments/{envId}/fold-offer says " +
			"what a fold would do first. Answers the swarm environment. 404 environment_not_found; 409 " + problemFoldNotOffered + " when the host " +
			"is not a node of that swarm, or was folded already; 409 " + problemFoldNodeNotListed + " when that swarm's managers do not list " +
			"this host (nothing is changed); 409 " + problemFoldIngressActive + " when the Local environment has ingress set up that the fold " +
			"would delete (remove it first, then fold). Needs environments.manage. Audited as environment.local_folded.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsManage, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *FoldLocalInput) (*EnvironmentOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if err := d.Envs.FoldLocal(ctx, p.AuditActor(), in.EnvID, httpx.ClientIP(ctx), in.UserAgent); err != nil {
			return nil, fail("fold the local host", err)
		}
		d.environmentsChanged(ctx)
		e, err := d.Envs.Get(ctx, in.EnvID)
		if err != nil {
			return nil, fail("read the environment", err)
		}
		return one(e), nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "getFoldOffer",
		Method:      http.MethodGet,
		Path:        "/api/environments/{envId}/fold-offer",
		Summary:     "Read whether this TierPlan host can be folded into a swarm environment",
		Description: "Says whether the Docker host TierPlan runs on could be folded into this swarm environment now, from where, as which role " +
			"and what the fold would remove, or why it is refused. The source is the Local environment when there is one; with none, this " +
			"server's own Docker socket is probed on demand, once per request and never cached (D-15: the environments list, the bell and the " +
			"overview never probe it, so a socket-only install shows its offer through this read alone). Read-only: it changes nothing and " +
			"audits nothing. offered false with no refusal means there is nothing to offer. 404 environment_not_found. Needs environments.manage.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsManage, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *EnvironmentPathInput) (*FoldOfferOutput, error) {
		det, err := d.Envs.FoldOfferDetail(ctx, in.EnvID)
		if err != nil {
			return nil, fail("read the fold offer", err)
		}
		body := FoldOfferBody{Offered: det.Offered, Source: det.Source, Role: det.Role, LocalEnvironmentID: det.LocalEnvID}
		var ingress *envs.IngressActiveError
		switch {
		case errors.As(det.Refusal, &ingress):
			body.Refusal = problemFoldIngressActive
			body.Ingress = &FoldIngressBody{Domains: int(ingress.Domains), Reserved: int(ingress.Reserved), Hostnames: int(ingress.Hostnames),
				Routes: int(ingress.Routes), Enabled: ingress.Enabled}
		case errors.Is(det.Refusal, envs.ErrFoldNodeNotListed):
			body.Refusal = problemFoldNodeNotListed
		}
		if det.Removes != nil {
			body.Removes = &FoldRemovesBody{Stacks: int(det.Removes.Stacks), GitRepos: int(det.Removes.GitRepos),
				Registries: int(det.Removes.Registries), GitCredentials: int(det.Removes.GitCredentials),
				ImageUpdateIgnores: int(det.Removes.ImageUpdateIgnores), JanitorKeeps: int(det.Removes.JanitorKeeps),
				Runs: int(det.Removes.Runs), Janitor: det.Removes.Janitor}
		}
		return &FoldOfferOutput{CacheControl: "no-store", Body: body}, nil
	})

	// Reconnect is deliberately not audited: it changes no TierPlan or Docker
	// state, it only asks the monitor to probe now. The environment is resolved
	// by the policy before this runs, so an unknown or disabled one never gets here.
	httpx.Register(r, huma.Operation{
		OperationID:   "reconnectEnvironment",
		Method:        http.MethodPost,
		Path:          "/api/env/{envId}/reconnect",
		Summary:       "Retry the connection to an environment now",
		DefaultStatus: http.StatusAccepted,
		Description: "Asks the health monitor to probe the engine immediately instead of waiting for its next retry, and " +
			"returns the status as it is now; poll the environment for the result. The probe renegotiates the API version.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment}, func(ctx context.Context, in *EnvironmentPathInput) (*EnvironmentOutput, error) {
		e, err := d.Envs.Reconnect(ctx, in.EnvID)
		if err != nil {
			return nil, fail("reconnect environment", err)
		}
		return one(e), nil
	})
}

// addAgentEnvironment creates an agent environment and answers with its join
// token and the install built from it. The token is in this answer only: the
// server keeps its hash, and it is in no audit row.
func addAgentEnvironment(ctx context.Context, d EnvironmentsDeps, fail func(string, error) error, p *rbac.Principal, in *AddEnvironmentInput) (*AddEnvironmentOutput, error) {
	if d.Agents == nil {
		return nil, httpx.Problem(http.StatusConflict, problemAgentsUnavailable, "This server cannot add agent environments.")
	}
	endpoint := ""
	if d.Instance != nil {
		endpoint = d.Instance.AgentEndpoint()
	}
	if endpoint == "" {
		return nil, httpx.Problem(http.StatusConflict, problemPublicURLRequired,
			"TierPlan has no public URL or agent URL, so it cannot tell an agent where to connect. Set one in Settings, or with TIERPLAN_PUBLIC_URL or TIERPLAN_AGENT_URL.")
	}
	created, err := d.Agents.CreateEnvironment(ctx, p.AuditActor(), in.Body.Name, httpx.ClientIP(ctx), in.UserAgent)
	if err != nil {
		return nil, fail("add agent environment", err)
	}
	d.environmentsChanged(ctx)
	e, err := d.Envs.Get(ctx, created.EnvID)
	if err != nil {
		return nil, fail("read the new environment", err)
	}
	pin := ""
	if d.TLSPin != nil {
		pin = d.TLSPin()
	}
	install, err := agents.BuildInstall(agents.InstallParams{
		Token: created.JoinToken, Endpoint: endpoint, Pin: pin, ServerVersion: buildinfo.Get().Version, Generation: created.Generation, EnvID: created.EnvID,
	})
	trust := installTrust(pin, d.TLSTrust)
	if err != nil {
		// The environment exists and its token cannot be shown again. A value that
		// breaks the quoting is a server bug, so it is logged and not hidden.
		return nil, fail("build the install", err)
	}
	return &AddEnvironmentOutput{CacheControl: "no-store", Body: AddEnvironmentBody{
		EnvironmentBody: environmentBody(e),
		Install:         installBody(install, trust),
	}}, nil
}

// installTrust is how an agent installed now trusts the server. A server that says so is believed;
// otherwise a pin means pin and none means unverified, which claims nothing.
func installTrust(pin string, source func() string) string {
	if source != nil {
		if t := source(); t != "" {
			return t
		}
	}
	if pin != "" {
		return "pin"
	}
	return "unverified"
}

// installBody maps the built install to its API shape.
func installBody(in agents.Install, trust string) *InstallBody {
	return &InstallBody{
		JoinToken: in.JoinToken, AgentURL: in.AgentURL, Image: in.Image, Pin: in.Pin, Trust: trust,
		SecretName: in.SecretName, Generation: in.Generation,
		Swarm:         InstallSwarmBody{Command: in.SwarmCommand, StackFile: in.SwarmStackFile, RotateCommand: in.SwarmRotateCommand},
		Standalone:    InstallStandaloneBody{Command: in.StandaloneCommand, ComposeFile: in.StandaloneComposeFile},
		ManualCleanup: InstallCleanupBody{Swarm: in.SwarmCleanup, Standalone: in.StandaloneCleanup},
	}
}
