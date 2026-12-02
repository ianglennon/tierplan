// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfmaint

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

// tokenSecretPrefix starts the name of every join token secret an install creates:
// tierplan-agent-token-g<N> for an install made before the name carried an environment
// tag, tierplan-agent-token-g<N>-<env tag> since. Both start with this prefix, so one
// match covers an agent of either age. Only a secret with this name, in the agent's own
// service, is removed with it.
const tokenSecretPrefix = "tierplan-agent-token-g" //nolint:gosec // G101: a secret name, not a credential

// Uninstall removes the agent from its host (D-30). Like an update it only ever acts
// on what the agent itself is: its own container, the swarm service that container
// carries the ID of, the token secret that service names, and the state volume its own
// container mounts. Nothing is chosen by a name or an ID the server sent.
//
//   - Swarm: with msg.Service the agent, which must be a manager, removes its own
//     service and its token secret. Its helper is started before that, because
//     removing the service ends this process. Without msg.Service, and with
//     msg.RemoveData, the agent only starts the helper.
//   - Standalone: the helper removes the agent's container and then its volume.
//
// The helper never runs inside the agent's container and mounts nothing but the Docker
// socket, because a volume in use cannot be removed and the helper must not be what
// holds it. The answer says the removal was accepted and started, not that it finished.
func (m *Maint) Uninstall(ctx context.Context, msg wire.Uninstall) wire.UpdateResult {
	res := result(msg.ID)
	if !m.cfg.SelfUpdate {
		m.log.Warn("the server asked this agent to uninstall, and TIERPLAN_AGENT_SELF_UPDATE=false refuses it")
		return refuse(res, wire.UpdateErrSelfUpdateDisabled)
	}
	if !m.running.CompareAndSwap(false, true) {
		return refuse(res, wire.UpdateErrBusy)
	}
	defer m.running.Store(false)
	if m.beforeDocker != nil {
		m.beforeDocker()
	}

	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	cli, err := m.newClient()
	if err != nil {
		m.log.Error("uninstall: cannot build the Docker client", "error", err)
		return refuse(res, wire.UpdateErrFailed)
	}
	defer func() { _ = cli.Close() }()

	self, code := m.inspectSelf(ctx, cli)
	if code != "" {
		return refuse(res, code)
	}
	own, err := parseOwnImage(self.Config.Image)
	if err != nil || (m.cfg.OwnRepository != "" && own != m.cfg.OwnRepository) {
		m.log.Error("uninstall: the agent's own image is not in the agent's repository", "image", self.Config.Image)
		return refuse(res, wire.UpdateErrOwnContainerUnknown)
	}

	m.log.Info("uninstall requested", "remove_data", msg.RemoveData, "service", msg.Service)
	// Everything that can refuse the uninstall without changing anything is checked
	// first, so a refused uninstall leaves the scanner as it was (AG-05).
	svc := self.Config.Labels[swarmServiceLabel]
	var secrets []string
	if svc != "" {
		if secrets, code = m.checkSwarm(ctx, cli, self, svc, msg); code != "" {
			return refuse(res, code)
		}
	} else if code := m.checkHelper(self); code != "" {
		return refuse(res, code)
	}

	// The scanner goes before the helper starts: it is labelled, per node, and an
	// agent removes only what is on its own node. A failure here is logged and never
	// stops the uninstall (D-05).
	if m.cfg.Scanner != nil {
		m.cfg.Scanner.Stop(ctx)
	}
	m.removeScanner(ctx, cli)
	if svc != "" {
		code = m.uninstallSwarm(ctx, cli, self, svc, secrets, msg)
	} else {
		code = m.uninstallStandalone(ctx, cli, self, msg)
	}
	if code != "" {
		// The agent stays: let it scan again. The scanner's container and volume
		// were removed and come back with the next scan.
		if m.cfg.Scanner != nil {
			m.cfg.Scanner.Resume()
		}
		return refuse(res, code)
	}
	res.OK = true
	return res
}

// checkHelper says whether a removal helper can be started for the agent: it
// needs the agent's own mount of the Docker socket. It returns an update_result
// error code, or "".
func (m *Maint) checkHelper(self container.InspectResponse) string {
	if _, ok := m.socketMount(self); !ok {
		m.log.Error("uninstall: the agent's own container has no mount for the Docker socket")
		return wire.UpdateErrFailed
	}
	return ""
}

// checkSwarm makes every check of a swarm uninstall that changes nothing: with
// msg.Service the agent must run on a manager and its own service must be readable
// (its spec names the token secrets, returned here); with msg.RemoveData a helper
// must be possible. It returns an update_result error code, or "".
func (m *Maint) checkSwarm(ctx context.Context, cli *client.Client, self container.InspectResponse, serviceID string, msg wire.Uninstall) ([]string, string) {
	if msg.RemoveData {
		if code := m.checkHelper(self); code != "" {
			return nil, code
		}
	}
	if !msg.Service {
		return nil, ""
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		m.log.Error("uninstall: cannot read the engine's swarm state", "error", err)
		return nil, wire.UpdateErrFailed
	}
	if !info.Info.Swarm.ControlAvailable {
		m.log.Warn("uninstall: this agent runs on a worker, which cannot remove the service")
		return nil, wire.UpdateErrNotAManager
	}
	hc := unixHTTPClient(m.cfg.SocketPath)
	defer hc.CloseIdleConnections()
	// Read before anything changes: it is the spec that names the secret, and the
	// secret cannot be found once the service is gone.
	inspected, err := httpDo(ctx, hc, http.MethodGet, "/services/"+url.PathEscape(serviceID), nil)
	if err != nil {
		m.log.Error("uninstall: cannot inspect the agent's own service", "service", serviceID, "error", err)
		return nil, wire.UpdateErrFailed
	}
	return tokenSecrets(inspected), ""
}

// scannerProbeName is a probe container the scan service makes and removes again
// (agent/internal/scan/probe.go): "tierplan-scanner-probe-" and 8 hex characters.
// One a killed agent left would hold the volume, so the uninstall removes it too.
var scannerProbeName = regexp.MustCompile(`^tierplan-scanner-probe-[0-9a-f]{8}$`)

// removeScanner removes the scanner's container (and any probe container left
// behind) and then its volume on this node. Containers go first: a volume in use
// cannot be removed. An object goes only when it carries the label
// tierplan.role=scanner and has a name the agent gives it (the same rule as the
// server's manual cleanup command): a user's object that merely copies the label is
// not touched. A removal that fails is logged with the object's name and the rest
// go on; the manual cleanup commands remove what is left.
func (m *Maint) removeScanner(ctx context.Context, cli *client.Client) {
	filter := client.Filters{}.Add("label", scanwire.RoleLabel+"="+scanwire.RoleScanner)
	var failed []string

	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filter})
	if err != nil {
		m.log.Warn("uninstall: cannot list the scanner's containers", "error", err)
		failed = append(failed, "containers (list failed)")
	}
	for _, c := range containers.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if name != scanwire.ContainerName && !scannerProbeName.MatchString(name) {
			m.log.Info("uninstall: a container carries the scanner's label but not its name; it is left", "container", name, "id", c.ID)
			continue
		}
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			m.log.Warn("uninstall: cannot remove a scanner container", "container", name, "error", err)
			failed = append(failed, "container "+name)
		}
	}

	volumes, err := cli.VolumeList(ctx, client.VolumeListOptions{Filters: filter})
	if err != nil {
		m.log.Warn("uninstall: cannot list the scanner's volumes", "error", err)
		failed = append(failed, "volumes (list failed)")
	}
	for _, v := range volumes.Items {
		if v.Name != scanwire.VolumeName {
			m.log.Info("uninstall: a volume carries the scanner's label but not its name; it is left", "volume", v.Name)
			continue
		}
		if _, err := cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true}); err != nil {
			m.log.Warn("uninstall: cannot remove a scanner volume", "volume", v.Name, "error", err)
			failed = append(failed, "volume "+v.Name)
		}
	}
	if len(failed) > 0 {
		m.log.Warn("uninstall: the scanner was not removed completely; the manual cleanup commands remove the rest", "left", failed)
	}
}

// uninstallSwarm handles a swarm agent once checkSwarm passed; secrets are the token
// secrets it found. It returns an update_result error code, or "".
func (m *Maint) uninstallSwarm(ctx context.Context, cli *client.Client, self container.InspectResponse, serviceID string, secrets []string, msg wire.Uninstall) string {
	hc := unixHTTPClient(m.cfg.SocketPath)
	defer hc.CloseIdleConnections()

	// The helper first: removing the service ends this agent.
	if msg.RemoveData {
		if code := m.startRemovalHelper(ctx, cli, self, false, false); code != "" {
			return code
		}
	}
	if !msg.Service {
		return ""
	}
	if _, err := httpDo(ctx, hc, http.MethodDelete, "/services/"+url.PathEscape(serviceID), nil); err != nil {
		m.log.Error("uninstall: cannot remove the agent's own service", "service", serviceID, "error", err)
		return wire.UpdateErrFailed
	}
	m.log.Info("uninstall: the agent's service was removed", "service", serviceID)
	for _, id := range secrets {
		// The service is gone, so the secret is no longer in use. A failure here leaves
		// one secret for the admin's manual command and is not the uninstall failing.
		if _, err := httpDo(ctx, hc, http.MethodDelete, "/secrets/"+url.PathEscape(id), nil); err != nil {
			m.log.Warn("uninstall: cannot remove the agent's token secret", "secret", id, "error", err)
			continue
		}
		m.log.Info("uninstall: the agent's token secret was removed", "secret", id)
	}
	return ""
}

// uninstallStandalone has a helper remove the agent's container and, unless the server
// asked to keep the data, its volume. It returns an update_result error code, or "".
func (m *Maint) uninstallStandalone(ctx context.Context, cli *client.Client, self container.InspectResponse, msg wire.Uninstall) string {
	return m.startRemovalHelper(ctx, cli, self, true, !msg.RemoveData)
}

// tokenSecrets returns the IDs of the join-token secrets a service's spec names: the
// secrets of GET /services/{id} whose name the install gives its token. A secret with
// any other name is somebody else's and is never returned. The service JSON is read as
// loosely as possible: anything that does not look as expected yields no secret.
func tokenSecrets(inspected []byte) []string {
	var svc struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct {
					Secrets []struct {
						SecretID   string `json:"SecretID"`
						SecretName string `json:"SecretName"`
					} `json:"Secrets"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
	}
	if err := json.Unmarshal(inspected, &svc); err != nil {
		return nil
	}
	var ids []string
	for _, s := range svc.Spec.TaskTemplate.ContainerSpec.Secrets {
		if s.SecretID != "" && strings.HasPrefix(s.SecretName, tokenSecretPrefix) {
			ids = append(ids, s.SecretID)
		}
	}
	return ids
}

// startRemovalHelper starts the short-lived container that waits for this agent's
// container to go and then removes its state volume (RemoveVolumeAfter). The helper
// runs the agent's own image, which is already on the host, with the same hardening as
// an update helper and no mount but the Docker socket. removeContainer makes the helper
// remove the agent's container itself, after a moment for the agent to answer; keepData
// makes it leave the volume. It returns an update_result error code, or "".
func (m *Maint) startRemovalHelper(ctx context.Context, cli *client.Client, self container.InspectResponse, removeContainer, keepData bool) string {
	sock, ok := m.socketMount(self)
	if !ok {
		m.log.Error("uninstall: the agent's own container has no mount for the Docker socket")
		return wire.UpdateErrFailed
	}
	if !removeContainer && keepData {
		return "" // nothing for a helper to do
	}
	args := []string{"helper", "remove-volume", "--wait", self.ID}
	volume := m.stateVolume(self)
	if volume != "" {
		args = append(args, "--volume", volume)
	}
	if removeContainer {
		args = append(args, "--remove-container")
	}
	if keepData || volume == "" {
		args = append(args, "--keep-volume")
	}

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return wire.UpdateErrFailed
	}
	env := []string{"TIERPLAN_AGENT_SOCKET=" + m.cfg.SocketPath}
	for _, e := range self.Config.Env {
		if strings.HasPrefix(e, "TIERPLAN_AGENT_DOCKER_GID=") {
			env = append(env, e)
		}
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: "tierplan-agent-helper-" + hex.EncodeToString(suffix),
		Config: &container.Config{
			Image:  self.Config.Image,
			Cmd:    args,
			Env:    env,
			Labels: map[string]string{AgentLabel: "true", HelperLabel: "true"},
		},
		HostConfig: &container.HostConfig{
			AutoRemove:     true,
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			CapAdd:         []string{"SETUID", "SETGID"},
			SecurityOpt:    []string{"no-new-privileges"},
			NetworkMode:    "none",
			Mounts:         []mount.Mount{sock},
		},
	})
	if err != nil {
		m.log.Error("uninstall: cannot create the helper", "error", err)
		return wire.UpdateErrFailed
	}
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		m.log.Error("uninstall: cannot start the helper", "error", err)
		if _, rerr := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true}); rerr != nil {
			m.log.Error("uninstall: cannot remove the helper that did not start", "id", created.ID, "error", rerr)
		}
		return wire.UpdateErrFailed
	}
	m.log.Info("uninstall: the helper was started", "helper", created.ID[:12], "volume", volume)
	return ""
}

// socketMount is the Docker socket as the agent's own container has it.
func (m *Maint) socketMount(self container.InspectResponse) (mount.Mount, bool) {
	for _, mp := range self.Mounts {
		if mp.Destination != m.cfg.SocketPath {
			continue
		}
		switch mp.Type {
		case mount.TypeBind:
			return mount.Mount{Type: mount.TypeBind, Source: mp.Source, Target: mp.Destination}, true
		case mount.TypeVolume:
			return mount.Mount{Type: mount.TypeVolume, Source: mp.Name, Target: mp.Destination}, true
		}
	}
	return mount.Mount{}, false
}

// stateVolume is the name of the named volume the agent's own container mounts as its
// state directory, or "" when the state directory is a bind mount or not mounted: an
// operator's own directory is not the agent's to remove.
func (m *Maint) stateVolume(self container.InspectResponse) string {
	for _, mp := range self.Mounts {
		if mp.Destination == m.cfg.StateDir && mp.Type == mount.TypeVolume {
			return mp.Name
		}
	}
	return ""
}

// parseOwnImage is the repository of an image reference the agent's own container
// reports.
func parseOwnImage(ref string) (string, error) {
	n, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	return n.Name(), nil
}
