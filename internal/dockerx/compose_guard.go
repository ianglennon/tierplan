// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/ingress"
)

// ErrComposeForbidden is what the guard answers when the Compose SDK asks the engine for something a
// stack deploy must never do. The request is not sent anywhere (RESEARCH Q6, Pitfalls 8 and 9).
var ErrComposeForbidden = errors.New("dockerx: a stack deploy may not make that engine call")

func forbidden(method string) error {
	return fmt.Errorf("%w: %s", ErrComposeForbidden, method)
}

// guardClient is the engine client the Compose SDK is given. It wraps the engine client that composeService
// makes for one Compose call, with the calls listed below overridden to fail before anything is sent: the
// agent's allowlist and host policy are the second gate on a host that has an agent, and this is the first,
// and the only one on the server's own socket. Everything else passes through to the embedded client, so the
// SDK sees one engine.
//
// The list is closed against the whole of client.APIClient by TestEveryClientMethodIsDecided: a method a
// later client version adds must be put in the refused list or the forwarded one, so a new capability is
// never granted by omission.
type guardClient struct {
	client.APIClient
}

// Close does nothing: composeService's release closes the call's client once the SDK call has returned, and
// the SDK must not close it while the call may still use it.
func (guardClient) Close() error { return nil }

// Building images: the Compose SDK builds an image from a build context. TierPlan strips every `build` key before
// it hands over a project and never builds an image (A5), and a build context would be read from the server's own
// filesystem.
func (guardClient) ImageBuild(_ context.Context, _ io.Reader, _ client.ImageBuildOptions) (client.ImageBuildResult, error) {
	var zero client.ImageBuildResult
	return zero, forbidden("ImageBuild")
}

func (guardClient) BuildCachePrune(_ context.Context, _ client.BuildCachePruneOptions) (client.BuildCachePruneResult, error) {
	var zero client.BuildCachePruneResult
	return zero, forbidden("BuildCachePrune")
}

func (guardClient) BuildCancel(_ context.Context, _ string, _ client.BuildCancelOptions) (client.BuildCancelResult, error) {
	var zero client.BuildCancelResult
	return zero, forbidden("BuildCancel")
}

// Moving image content in or out of the engine: a stack deploy pulls by reference and never saves, loads, pushes
// or imports an image.
func (guardClient) ImageSave(_ context.Context, _ []string, _ ...client.ImageSaveOption) (client.ImageSaveResult, error) {
	var zero client.ImageSaveResult
	return zero, forbidden("ImageSave")
}

func (guardClient) ImageLoad(_ context.Context, _ io.Reader, _ ...client.ImageLoadOption) (client.ImageLoadResult, error) {
	var zero client.ImageLoadResult
	return zero, forbidden("ImageLoad")
}

func (guardClient) ImagePush(_ context.Context, _ string, _ client.ImagePushOptions) (client.ImagePushResponse, error) {
	var zero client.ImagePushResponse
	return zero, forbidden("ImagePush")
}

func (guardClient) ImageImport(_ context.Context, _ client.ImageImportSource, _ string, _ client.ImageImportOptions) (client.ImageImportResult, error) {
	var zero client.ImageImportResult
	return zero, forbidden("ImageImport")
}

func (guardClient) ImageSearch(_ context.Context, _ string, _ client.ImageSearchOptions) (client.ImageSearchResult, error) {
	var zero client.ImageSearchResult
	return zero, forbidden("ImageSearch")
}

func (guardClient) ImageAttestations(_ context.Context, _ string, _ ...client.ImageAttestationsOption) (client.ImageAttestationsResult, error) {
	var zero client.ImageAttestationsResult
	return zero, forbidden("ImageAttestations")
}

// Reading or changing a container's filesystem or state beyond what a deploy needs: exporting, committing, diffing
// and copying out of a container would read a stack's data into the TierPlan server, and an in-place update would
// change a container the deploy did not recreate.
func (guardClient) ContainerExport(_ context.Context, _ string, _ client.ContainerExportOptions) (client.ContainerExportResult, error) {
	var zero client.ContainerExportResult
	return zero, forbidden("ContainerExport")
}

func (guardClient) ContainerCommit(_ context.Context, _ string, _ client.ContainerCommitOptions) (client.ContainerCommitResult, error) {
	var zero client.ContainerCommitResult
	return zero, forbidden("ContainerCommit")
}

func (guardClient) ContainerDiff(_ context.Context, _ string, _ client.ContainerDiffOptions) (client.ContainerDiffResult, error) {
	var zero client.ContainerDiffResult
	return zero, forbidden("ContainerDiff")
}

func (guardClient) CopyFromContainer(_ context.Context, _ string, _ client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	var zero client.CopyFromContainerResult
	return zero, forbidden("CopyFromContainer")
}

func (guardClient) ContainerUpdate(_ context.Context, _ string, _ client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	var zero client.ContainerUpdateResult
	return zero, forbidden("ContainerUpdate")
}

// Exec and attach: a stack deploy never runs a process in a container or attaches to one. The shell and the
// terminal are TierPlan's own routes with their own permission.
func (guardClient) ContainerAttach(_ context.Context, _ string, _ client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	var zero client.ContainerAttachResult
	return zero, forbidden("ContainerAttach")
}

func (guardClient) ExecCreate(_ context.Context, _ string, _ client.ExecCreateOptions) (client.ExecCreateResult, error) {
	var zero client.ExecCreateResult
	return zero, forbidden("ExecCreate")
}

func (guardClient) ExecStart(_ context.Context, _ string, _ client.ExecStartOptions) (client.ExecStartResult, error) {
	var zero client.ExecStartResult
	return zero, forbidden("ExecStart")
}

func (guardClient) ExecAttach(_ context.Context, _ string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	var zero client.ExecAttachResult
	return zero, forbidden("ExecAttach")
}

func (guardClient) ExecInspect(_ context.Context, _ string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	var zero client.ExecInspectResult
	return zero, forbidden("ExecInspect")
}

func (guardClient) ExecResize(_ context.Context, _ string, _ client.ExecResizeOptions) (client.ExecResizeResult, error) {
	var zero client.ExecResizeResult
	return zero, forbidden("ExecResize")
}

// Sweeping prunes: removing what nothing uses is the janitor's job, with its own rules and its own lock, never a
// side effect of a deploy.
func (guardClient) ContainerPrune(_ context.Context, _ client.ContainerPruneOptions) (client.ContainerPruneResult, error) {
	var zero client.ContainerPruneResult
	return zero, forbidden("ContainerPrune")
}

func (guardClient) ImagePrune(_ context.Context, _ client.ImagePruneOptions) (client.ImagePruneResult, error) {
	var zero client.ImagePruneResult
	return zero, forbidden("ImagePrune")
}

func (guardClient) NetworkPrune(_ context.Context, _ client.NetworkPruneOptions) (client.NetworkPruneResult, error) {
	var zero client.NetworkPruneResult
	return zero, forbidden("NetworkPrune")
}

func (guardClient) VolumePrune(_ context.Context, _ client.VolumePruneOptions) (client.VolumePruneResult, error) {
	var zero client.VolumePruneResult
	return zero, forbidden("VolumePrune")
}

// Swarm: a standalone deploy has nothing to do with the swarm, and the swarm membership, nodes, services, tasks,
// secrets and configs are changed only through TierPlan's own typed routes.
func (guardClient) SwarmInit(_ context.Context, _ client.SwarmInitOptions) (client.SwarmInitResult, error) {
	var zero client.SwarmInitResult
	return zero, forbidden("SwarmInit")
}

func (guardClient) SwarmJoin(_ context.Context, _ client.SwarmJoinOptions) (client.SwarmJoinResult, error) {
	var zero client.SwarmJoinResult
	return zero, forbidden("SwarmJoin")
}

func (guardClient) SwarmInspect(_ context.Context, _ client.SwarmInspectOptions) (client.SwarmInspectResult, error) {
	var zero client.SwarmInspectResult
	return zero, forbidden("SwarmInspect")
}

func (guardClient) SwarmUpdate(_ context.Context, _ client.SwarmUpdateOptions) (client.SwarmUpdateResult, error) {
	var zero client.SwarmUpdateResult
	return zero, forbidden("SwarmUpdate")
}

func (guardClient) SwarmLeave(_ context.Context, _ client.SwarmLeaveOptions) (client.SwarmLeaveResult, error) {
	var zero client.SwarmLeaveResult
	return zero, forbidden("SwarmLeave")
}

func (guardClient) SwarmGetUnlockKey(_ context.Context) (client.SwarmGetUnlockKeyResult, error) {
	var zero client.SwarmGetUnlockKeyResult
	return zero, forbidden("SwarmGetUnlockKey")
}

func (guardClient) SwarmUnlock(_ context.Context, _ client.SwarmUnlockOptions) (client.SwarmUnlockResult, error) {
	var zero client.SwarmUnlockResult
	return zero, forbidden("SwarmUnlock")
}

func (guardClient) NodeInspect(_ context.Context, _ string, _ client.NodeInspectOptions) (client.NodeInspectResult, error) {
	var zero client.NodeInspectResult
	return zero, forbidden("NodeInspect")
}

func (guardClient) NodeList(_ context.Context, _ client.NodeListOptions) (client.NodeListResult, error) {
	var zero client.NodeListResult
	return zero, forbidden("NodeList")
}

func (guardClient) NodeUpdate(_ context.Context, _ string, _ client.NodeUpdateOptions) (client.NodeUpdateResult, error) {
	var zero client.NodeUpdateResult
	return zero, forbidden("NodeUpdate")
}

func (guardClient) NodeRemove(_ context.Context, _ string, _ client.NodeRemoveOptions) (client.NodeRemoveResult, error) {
	var zero client.NodeRemoveResult
	return zero, forbidden("NodeRemove")
}

func (guardClient) ServiceCreate(_ context.Context, _ client.ServiceCreateOptions) (client.ServiceCreateResult, error) {
	var zero client.ServiceCreateResult
	return zero, forbidden("ServiceCreate")
}

func (guardClient) ServiceInspect(_ context.Context, _ string, _ client.ServiceInspectOptions) (client.ServiceInspectResult, error) {
	var zero client.ServiceInspectResult
	return zero, forbidden("ServiceInspect")
}

func (guardClient) ServiceList(_ context.Context, _ client.ServiceListOptions) (client.ServiceListResult, error) {
	var zero client.ServiceListResult
	return zero, forbidden("ServiceList")
}

func (guardClient) ServiceUpdate(_ context.Context, _ string, _ client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	var zero client.ServiceUpdateResult
	return zero, forbidden("ServiceUpdate")
}

func (guardClient) ServiceRemove(_ context.Context, _ string, _ client.ServiceRemoveOptions) (client.ServiceRemoveResult, error) {
	var zero client.ServiceRemoveResult
	return zero, forbidden("ServiceRemove")
}

func (guardClient) ServiceLogs(_ context.Context, _ string, _ client.ServiceLogsOptions) (client.ServiceLogsResult, error) {
	var zero client.ServiceLogsResult
	return zero, forbidden("ServiceLogs")
}

func (guardClient) TaskInspect(_ context.Context, _ string, _ client.TaskInspectOptions) (client.TaskInspectResult, error) {
	var zero client.TaskInspectResult
	return zero, forbidden("TaskInspect")
}

func (guardClient) TaskList(_ context.Context, _ client.TaskListOptions) (client.TaskListResult, error) {
	var zero client.TaskListResult
	return zero, forbidden("TaskList")
}

func (guardClient) TaskLogs(_ context.Context, _ string, _ client.TaskLogsOptions) (client.TaskLogsResult, error) {
	var zero client.TaskLogsResult
	return zero, forbidden("TaskLogs")
}

func (guardClient) SecretCreate(_ context.Context, _ client.SecretCreateOptions) (client.SecretCreateResult, error) {
	var zero client.SecretCreateResult
	return zero, forbidden("SecretCreate")
}

func (guardClient) SecretInspect(_ context.Context, _ string, _ client.SecretInspectOptions) (client.SecretInspectResult, error) {
	var zero client.SecretInspectResult
	return zero, forbidden("SecretInspect")
}

func (guardClient) SecretList(_ context.Context, _ client.SecretListOptions) (client.SecretListResult, error) {
	var zero client.SecretListResult
	return zero, forbidden("SecretList")
}

func (guardClient) SecretUpdate(_ context.Context, _ string, _ client.SecretUpdateOptions) (client.SecretUpdateResult, error) {
	var zero client.SecretUpdateResult
	return zero, forbidden("SecretUpdate")
}

func (guardClient) SecretRemove(_ context.Context, _ string, _ client.SecretRemoveOptions) (client.SecretRemoveResult, error) {
	var zero client.SecretRemoveResult
	return zero, forbidden("SecretRemove")
}

func (guardClient) ConfigCreate(_ context.Context, _ client.ConfigCreateOptions) (client.ConfigCreateResult, error) {
	var zero client.ConfigCreateResult
	return zero, forbidden("ConfigCreate")
}

func (guardClient) ConfigInspect(_ context.Context, _ string, _ client.ConfigInspectOptions) (client.ConfigInspectResult, error) {
	var zero client.ConfigInspectResult
	return zero, forbidden("ConfigInspect")
}

func (guardClient) ConfigList(_ context.Context, _ client.ConfigListOptions) (client.ConfigListResult, error) {
	var zero client.ConfigListResult
	return zero, forbidden("ConfigList")
}

func (guardClient) ConfigUpdate(_ context.Context, _ string, _ client.ConfigUpdateOptions) (client.ConfigUpdateResult, error) {
	var zero client.ConfigUpdateResult
	return zero, forbidden("ConfigUpdate")
}

func (guardClient) ConfigRemove(_ context.Context, _ string, _ client.ConfigRemoveOptions) (client.ConfigRemoveResult, error) {
	var zero client.ConfigRemoveResult
	return zero, forbidden("ConfigRemove")
}

// Plugins: installing or changing an engine plugin runs third-party code with host privileges, and no stack deploy
// needs one.
func (guardClient) PluginCreate(_ context.Context, _ io.Reader, _ client.PluginCreateOptions) (client.PluginCreateResult, error) {
	var zero client.PluginCreateResult
	return zero, forbidden("PluginCreate")
}

func (guardClient) PluginInstall(_ context.Context, _ string, _ client.PluginInstallOptions) (client.PluginInstallResult, error) {
	var zero client.PluginInstallResult
	return zero, forbidden("PluginInstall")
}

func (guardClient) PluginInspect(_ context.Context, _ string, _ client.PluginInspectOptions) (client.PluginInspectResult, error) {
	var zero client.PluginInspectResult
	return zero, forbidden("PluginInspect")
}

func (guardClient) PluginList(_ context.Context, _ client.PluginListOptions) (client.PluginListResult, error) {
	var zero client.PluginListResult
	return zero, forbidden("PluginList")
}

func (guardClient) PluginRemove(_ context.Context, _ string, _ client.PluginRemoveOptions) (client.PluginRemoveResult, error) {
	var zero client.PluginRemoveResult
	return zero, forbidden("PluginRemove")
}

func (guardClient) PluginEnable(_ context.Context, _ string, _ client.PluginEnableOptions) (client.PluginEnableResult, error) {
	var zero client.PluginEnableResult
	return zero, forbidden("PluginEnable")
}

func (guardClient) PluginDisable(_ context.Context, _ string, _ client.PluginDisableOptions) (client.PluginDisableResult, error) {
	var zero client.PluginDisableResult
	return zero, forbidden("PluginDisable")
}

func (guardClient) PluginUpgrade(_ context.Context, _ string, _ client.PluginUpgradeOptions) (client.PluginUpgradeResult, error) {
	var zero client.PluginUpgradeResult
	return zero, forbidden("PluginUpgrade")
}

func (guardClient) PluginPush(_ context.Context, _ string, _ client.PluginPushOptions) (client.PluginPushResult, error) {
	var zero client.PluginPushResult
	return zero, forbidden("PluginPush")
}

func (guardClient) PluginSet(_ context.Context, _ string, _ client.PluginSetOptions) (client.PluginSetResult, error) {
	var zero client.PluginSetResult
	return zero, forbidden("PluginSet")
}

// Registry sign-in and checkpoints: the SDK's registry credentials come from TierPlan (Resolver.AuthFor), never
// from a login it makes, and checkpoint and restore is experimental.
func (guardClient) RegistryLogin(_ context.Context, _ client.RegistryLoginOptions) (client.RegistryLoginResult, error) {
	var zero client.RegistryLoginResult
	return zero, forbidden("RegistryLogin")
}

func (guardClient) CheckpointCreate(_ context.Context, _ string, _ client.CheckpointCreateOptions) (client.CheckpointCreateResult, error) {
	var zero client.CheckpointCreateResult
	return zero, forbidden("CheckpointCreate")
}

func (guardClient) CheckpointRemove(_ context.Context, _ string, _ client.CheckpointRemoveOptions) (client.CheckpointRemoveResult, error) {
	var zero client.CheckpointRemoveResult
	return zero, forbidden("CheckpointRemove")
}

func (guardClient) CheckpointList(_ context.Context, _ string, _ client.CheckpointListOptions) (client.CheckpointListResult, error) {
	var zero client.CheckpointListResult
	return zero, forbidden("CheckpointList")
}

// composeServiceLabel is the label the Compose SDK puts on every container it creates, naming the service.
const composeServiceLabel = "com.docker.compose.service"

// The labels the Compose SDK puts on every container it creates naming its project and its replica number.
const (
	composeProjectLabel = "com.docker.compose.project"
	composeNumberLabel  = "com.docker.compose.container-number"
)

// ErrIngressName is a create or connect that would put a name on the shared ingress network other than the ones a
// stack deploy gives a replica. The engine resolves a container's own name, its hostname and its aliases on that bridge,
// and a routed backend's alias is built from public names, so a chosen name could equal another stack's alias and take its
// route (T-25-47). Check refuses the compose keys that ask for one (ingress_container_name, ingress_hostname,
// ingress_network_alias); this is the backstop, judged on the network the engine resolves and not on how the file named it.
var ErrIngressName = errors.New("dockerx: on the ingress network a container keeps the name the stack deploy gives it and has no hostname or alias of its own")

// ingressNameAllowed reports whether name is the SDK's own name for the replica the labels describe, allowing the
// temporary <id12>_ prefix of a recreate.
func ingressNameAllowed(name string, labels map[string]string) bool {
	project, service, number := labels[composeProjectLabel], labels[composeServiceLabel], labels[composeNumberLabel]
	if project == "" || service == "" || number == "" {
		return false
	}
	final := recreateNamePrefix.ReplaceAllString(strings.TrimPrefix(name, "/"), "")
	return final == project+"-"+service+"-"+number
}

// ingressResolver answers, for the references of one create or connect, which of them is the shared ingress network.
// It reads the ingress network's ID once.
type ingressResolver struct {
	g        guardClient
	read     bool
	ingress  string // the ingress network's full ID, empty when the host has none
	readFail error
}

func (g guardClient) ingressResolver() *ingressResolver { return &ingressResolver{g: g} }

// isIngress reports whether ref, a network as a create's endpoint key, its network mode or a connect names it, is or may
// become the shared ingress network. The engine looks a reference up again when the container first starts (a name
// first, then an ID prefix), so what it names at create time is not enough (T-25-47): a reference that is a prefix of the
// ingress network's ID is the ingress network whatever else it names now, the literal name is, and anything else is
// resolved by the engine. A reference the engine does not know, or a failure to read, stops the call: the guard fails
// closed, and the SDK only names networks it has made or checked.
func (r *ingressResolver) isIngress(ctx context.Context, ref string) (bool, error) {
	switch {
	case ref == ingress.NetworkName:
		return true, nil
	case ref == "" || ref == "default" || ref == "bridge" || ref == "host" || ref == "none",
		strings.HasPrefix(ref, "container:"), strings.HasPrefix(ref, "service:"):
		return false, nil
	}
	id, err := r.ingressID(ctx)
	if err != nil {
		return false, err
	}
	if prefixOf(id, ref) {
		return true, nil
	}
	res, err := r.g.NetworkInspect(ctx, ref, client.NetworkInspectOptions{})
	if err != nil {
		if IsNotFound(err) {
			return false, fmt.Errorf("dockerx: network %s does not exist, so nothing joins it", ref)
		}
		return false, fmt.Errorf("dockerx: read network %s before joining it: %w", ref, err)
	}
	// The engine keeps an endpoint under the network's name and looks that name up again at start, so a network whose
	// name is a prefix of the ingress ID is the ingress network once it is gone, however the reference named it (T-25-47,
	// third re-audit).
	return res.Network.Name == ingress.NetworkName || prefixOf(id, res.Network.Name), nil
}

// ingressID is the ingress network's full ID, read once; empty when the host has none. A failure to read other than
// not-found is returned.
func (r *ingressResolver) ingressID(ctx context.Context) (string, error) {
	if !r.read {
		r.read = true
		res, err := r.g.NetworkInspect(ctx, ingress.NetworkName, client.NetworkInspectOptions{})
		switch {
		case err == nil && res.Network.Scope != "swarm":
			r.ingress = res.Network.ID
		case err == nil:
			// A swarm's ingress overlay is not attachable and its task containers are the orchestrator's: no ID prefix
			// reaches it, so the standalone bridge's rules have no ID to hold (T-25-47 is a standalone threat).
		case !IsNotFound(err):
			r.readFail = fmt.Errorf("dockerx: read the ingress network: %w", err)
		}
	}
	return r.ingress, r.readFail
}

// prefixOf reports whether ref, lower-cased, is a non-empty prefix of the network ID id, which the engine would match to
// that network when no network is named ref.
func prefixOf(id, ref string) bool {
	return id != "" && ref != "" && strings.HasPrefix(id, strings.ToLower(ref))
}

// ErrIngressNetworkName is a network a stack deploy would create under a name that is a prefix of the ingress network's
// ID: once such a network is gone, the engine resolves its name to the ingress network, so it could carry a container
// onto the shared bridge past every check (T-25-47).
var ErrIngressNetworkName = errors.New("dockerx: a stack's network may not be named with the start of the ingress network's ID")

// NetworkCreate refuses a network named with a prefix of the ingress network's ID, and forwards every other create.
func (g guardClient) NetworkCreate(ctx context.Context, name string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	id, err := g.ingressResolver().ingressID(ctx)
	if err != nil {
		return client.NetworkCreateResult{}, err
	}
	if prefixOf(id, name) {
		return client.NetworkCreateResult{}, fmt.Errorf("%w: %s", ErrIngressNetworkName, name)
	}
	return g.APIClient.NetworkCreate(ctx, name, o)
}

// ingressNamesAllowed judges what a container would be called on the ingress network: the SDK's name for its replica,
// no hostname of its own (ownID is the engine's default hostname for a container that exists, empty for a create), and,
// after the bare names are dropped, no alias but the stack's own unique one.
func ingressNamesAllowed(name, hostname, ownID string, labels map[string]string, aliases []string) error {
	if !ingressNameAllowed(name, labels) {
		return fmt.Errorf("%w: container name %s", ErrIngressName, strings.TrimPrefix(name, "/"))
	}
	if hostname != "" && hostname != ownID {
		return fmt.Errorf("%w: hostname %s", ErrIngressName, hostname)
	}
	own := ingress.Alias(labels[composeProjectLabel], labels[composeServiceLabel])
	for _, a := range ingressAliases(aliases, labels[composeServiceLabel], name) {
		// An engine before API 1.45 lists the container's short ID among its aliases; it is the container's own.
		if a != own && (ownID == "" || a != ownID) {
			return fmt.Errorf("%w: alias %s", ErrIngressName, a)
		}
	}
	return nil
}

// ingressAliases is the alias list the guard lets reach the engine on the shared ingress network: the aliases
// the SDK built, less the bare compose service name and the container's own name, which the SDK adds to every
// endpoint (create.go getAliases). Every other alias keeps its place; nil when none is left.
//
// The SDK recreates a container under a temporary name, <first 12 characters of the old ID>_<name>, and renames it when the
// old one is gone, so a create that replaces a container is made under that name while the alias it adds is the final
// one. The final name is dropped as well (WR-C2).
func ingressAliases(aliases []string, service, container string) []string {
	container = strings.TrimPrefix(container, "/")
	final := recreateNamePrefix.ReplaceAllString(container, "")
	var kept []string
	for _, a := range aliases {
		bare := strings.TrimPrefix(a, "/")
		if (service != "" && a == service) || (container != "" && (bare == container || bare == final)) {
			continue
		}
		kept = append(kept, a)
	}
	return kept
}

// recreateNamePrefix is what the SDK puts before a container's name while it is replaced: the first 12 characters of the
// old container's ID, which is lowercase hex, and an underscore.
var recreateNamePrefix = regexp.MustCompile(`^[0-9a-f]{12}_`)

// ingressEndpoint returns a copy of ep with the bare names removed from its aliases. The caller's endpoint is
// never edited: the SDK keeps using it after the call.
func ingressEndpoint(ep *network.EndpointSettings, service, container string) *network.EndpointSettings {
	cp := *ep
	cp.Aliases = ingressAliases(ep.Aliases, service, container)
	return &cp
}

// ContainerCreate forwards a create to the engine with one change, on the shared ingress network only: the
// SDK adds the bare compose service name (and the container name) as an alias on every network a container
// joins, and on the one bridge every stack of a host shares, another stack's container could answer a
// sibling's name by embedded DNS (D-27, PROH-25-05). A routed service is reached there only by its unique
// alias, which the deployer puts in the endpoint, so the bare names are dropped. The options and the map the SDK
// built are copied, not edited, so the agent allowlist sees the rewritten body and the SDK's own view is unchanged.
//
// Which endpoint is the ingress network's, and whether the network mode is, is asked of the engine: a file can name the
// network by its ID. A container that joins it by either way must carry only the names a stack deploy gives (T-25-47).
func (g guardClient) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	var labels map[string]string
	var hostname string
	if o.Config != nil {
		labels, hostname = o.Config.Labels, o.Config.Hostname
	}
	r := g.ingressResolver()
	var keys []string
	if o.NetworkingConfig != nil {
		for _, key := range slices.Sorted(maps.Keys(o.NetworkingConfig.EndpointsConfig)) {
			on, err := r.isIngress(ctx, key)
			if err != nil {
				return client.ContainerCreateResult{}, err
			}
			if on {
				keys = append(keys, key)
			}
		}
	}
	mode := false
	if o.HostConfig != nil {
		on, err := r.isIngress(ctx, string(o.HostConfig.NetworkMode))
		if err != nil {
			return client.ContainerCreateResult{}, err
		}
		mode = on
	}
	if len(keys) == 0 && !mode {
		return g.APIClient.ContainerCreate(ctx, o)
	}
	var aliases []string
	for _, key := range keys {
		if ep := o.NetworkingConfig.EndpointsConfig[key]; ep != nil {
			aliases = append(aliases, ep.Aliases...)
		}
	}
	if err := ingressNamesAllowed(o.Name, hostname, "", labels, aliases); err != nil {
		return client.ContainerCreateResult{}, err
	}
	if len(keys) > 0 {
		nc := *o.NetworkingConfig
		nc.EndpointsConfig = maps.Clone(o.NetworkingConfig.EndpointsConfig)
		for _, key := range keys {
			if ep := nc.EndpointsConfig[key]; ep != nil {
				nc.EndpointsConfig[key] = ingressEndpoint(ep, labels[composeServiceLabel], o.Name)
			}
		}
		o.NetworkingConfig = &nc
	}
	return g.APIClient.ContainerCreate(ctx, o)
}

// ContainerStart refuses to start a container whose endpoint or network mode is stored under the ingress network's name
// or the start of its ID and that carries a name there a stack deploy does not give (T-25-47): the engine resolves such
// an endpoint to the ingress network at start. Every other start is forwarded.
func (g guardClient) ContainerStart(ctx context.Context, id string, o client.ContainerStartOptions) (client.ContainerStartResult, error) {
	if err := ingressStartRefusal(ctx, g.APIClient, id); err != nil {
		return client.ContainerStartResult{}, err
	}
	return g.APIClient.ContainerStart(ctx, id, o)
}

// NetworkConnect is the same rewrite for an engine older than API 1.44, where the SDK joins the extra networks
// of a container one by one after the create with the same endpoint settings. The network is resolved by the engine,
// as on a create. The container is read from the engine for its name, hostname and labels: one not named as the SDK
// names a replica, with a hostname of its own or a foreign alias is refused (T-25-47).
func (g guardClient) NetworkConnect(ctx context.Context, networkID string, o client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	on, err := g.ingressResolver().isIngress(ctx, networkID)
	if err != nil {
		return client.NetworkConnectResult{}, err
	}
	if on {
		res, err := g.ContainerInspect(ctx, o.Container, client.ContainerInspectOptions{})
		if err != nil {
			return client.NetworkConnectResult{}, err
		}
		var labels map[string]string
		var hostname string
		if res.Container.Config != nil {
			labels, hostname = res.Container.Config.Labels, res.Container.Config.Hostname
		}
		ownID := res.Container.ID
		if len(ownID) > 12 {
			ownID = ownID[:12]
		}
		var aliases []string
		if o.EndpointConfig != nil {
			aliases = o.EndpointConfig.Aliases
		}
		if err := ingressNamesAllowed(res.Container.Name, hostname, ownID, labels, aliases); err != nil {
			return client.NetworkConnectResult{}, err
		}
		if o.EndpointConfig != nil && len(o.EndpointConfig.Aliases) > 0 {
			o.EndpointConfig = ingressEndpoint(o.EndpointConfig, labels[composeServiceLabel], res.Container.Name)
		}
	}
	return g.APIClient.NetworkConnect(ctx, networkID, o)
}
