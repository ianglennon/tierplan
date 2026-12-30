// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The names an installed agent identifies itself by. The self-update and uninstall
// paths (D-26) find the agent through them, so they are part of what an install
// command promises and do not change once agents are in the field (D-21).
const (
	// ImageRepository is the agent image without a tag (D-16).
	ImageRepository = "ghcr.io/ianglennon/tierplan-agent"
	// ServiceName is the swarm service and the standalone container.
	ServiceName = "tierplan-agent"
	// VolumeName is the named volume that keeps the agent's key, certificate and pins.
	VolumeName = "tierplan-agent"
	// SecretPrefix starts the name of every join token secret, old and new: g<N> for an
	// install made before the name carried an environment tag, g<N>-<tag> since (SecretName).
	// Agents already in the field find their token secret by this prefix when they uninstall
	// themselves (agent/internal/selfmaint), so it never changes.
	SecretPrefix = "tierplan-agent-token-g" //nolint:gosec // G101: a secret name, not a credential

	stateDir      = "/var/lib/tierplan-agent"
	dockerSock    = "/var/run/docker.sock"
	secretTarget  = "tierplan-agent-token" //nolint:gosec // G101: a secret name, not a credential
	tokenFilePath = "/run/secrets/" + secretTarget
	labelPair     = "tierplan.agent=true"

	// The subnet picker's host-route check is opt-in: no install mounts anything of /proc
	// (NET-05). hostNetSrc is the directory the opt-in mounts read-only at hostNetDst, and
	// hostRouteFile is the file in it the agent is told to read. It is the directory because a
	// kernel with the fix for CVE-2026-99841 refuses a bind mount of anything below
	// /proc/<pid>/net, a single file included, with "no such file or directory". The directory
	// shows the host's sockets, ARP table and interface counters too, not only its routes,
	// which is why an install does not carry it.
	hostNetSrc       = "/proc/1/net"
	hostNetDst       = "/host/net"
	hostRouteFile    = hostNetDst + "/route"
	hostRouteFileEnv = "TIERPLAN_AGENT_HOST_ROUTE_FILE"
	// oldHostRouteDst is where installs up to 0.4.0 mounted the route file alone. The opt-in
	// for a swarm takes that mount away in the same service update.
	oldHostRouteDst = "/host/route"
)

// InstallParams are the values an install is built from.
type InstallParams struct {
	// Token is the join token, shown once (D-02).
	Token string
	// Endpoint is the address the agent dials: wss://, the agent or public URL
	// with its path, and /agent/connect (D-18). A plain ws:// endpoint is refused
	// (ErrPlainEndpointRefused).
	Endpoint string
	// Pin is the SPKI pin of TierPlan's own self-signed certificate. Empty when
	// TierPlan serves a supplied certificate or plain HTTP, and then no command
	// carries one.
	Pin string
	// ServerVersion is the running server's version; it picks the image tag (D-17).
	ServerVersion string
	// Generation numbers the token (env_join_tokens.generation, from 1). It is in
	// the name of the swarm secret so every rotation creates a fresh name.
	Generation int
	// EnvID is the environment whose agents the install is for. A slice of it is in the
	// name of the swarm secret, so a secret left behind by an earlier TierPlan's
	// install does not collide with this one's.
	EnvID string
}

// Install is everything an admin copies to connect hosts to an agent environment.
// It is built in one place, BuildInstall, so no other code assembles a command a
// person runs as root.
type Install struct {
	JoinToken  string
	AgentURL   string
	Image      string
	Pin        string
	SecretName string
	Generation int

	// SwarmCommand creates the secret and the global service; run it on any manager.
	SwarmCommand string
	// SwarmStackFile is the same service as a stack file. A stack file cannot create
	// a secret from text, so it names the secret as external and its first comment
	// line holds the one-line command that creates it.
	SwarmStackFile string
	// StandaloneCommand runs the agent on one host.
	StandaloneCommand string
	// StandaloneComposeFile is the same container as a compose file.
	StandaloneComposeFile string
	// SwarmRotateCommand swaps the running service over to this generation's secret.
	// Empty for generation 1, which has nothing to replace.
	SwarmRotateCommand string
	// SwarmCleanup and StandaloneCleanup remove what the install created, for a host
	// that is offline when its environment is removed or when the admin does not let
	// TierPlan uninstall the agents (D-30).
	SwarmCleanup      string
	StandaloneCleanup string
}

// ErrInstallValue is returned by BuildInstall for a value that could not be put
// safely inside a shell command or a compose file.
var ErrInstallValue = errors.New("a value for the install command is not safe to quote")

// releaseVersion matches vMAJOR.MINOR.PATCH with an optional prerelease and build
// part, with or without the v. The tag it yields is made of characters a Docker
// tag allows and a shell leaves alone, so it needs no quoting.
var releaseVersion = regexp.MustCompile(`^v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z][0-9A-Za-z.-]*)?)(?:\+[0-9A-Za-z.-]+)?$`)

// AgentImage is the agent image a server of serverVersion installs: the exact
// X.Y.Z, so the agent is always one the server was built against (D-17). A
// development or edge server has no release tag to match and installs edge
// (RESEARCH Pitfall 23). Build metadata after a + is not part of a Docker tag.
func AgentImage(serverVersion string) string {
	return ImageFor(ImageRepository, serverVersion)
}

// snapshotVersion matches the prerelease goreleaser gives a snapshot build (.goreleaser.yaml
// snapshot.version_template, "X.Y.Z-snapshot-<commit>"): the version of every :edge image main
// CI publishes. No image is ever tagged with it.
var snapshotVersion = regexp.MustCompile(`-snapshot(?:[.-]|$)`)

// ReleaseTag is the image tag of the release serverVersion is, its X.Y.Z or X.Y.Z-prerelease
// without the v, and false for a build that is no release: a development build, or a snapshot,
// which main CI publishes as :edge only. It is the one rule for what a release is, for the images
// TierPlan installs and for whether it looks for newer releases (D-01).
func ReleaseTag(serverVersion string) (string, bool) {
	m := releaseVersion.FindStringSubmatch(strings.TrimSpace(serverVersion))
	if m == nil || snapshotVersion.MatchString(m[1]) {
		return "", false
	}
	return m[1], true
}

// ImageFor is repository with the tag a server of serverVersion installs: the exact X.Y.Z for a
// release, edge otherwise. A snapshot build is not a release: it runs from :edge and installs
// :edge, as main CI publishes no other tag for it. It is the one tag rule of every image TierPlan
// installs (the agent and the ingress proxy), so a second image cannot drift from it.
func ImageFor(repository, serverVersion string) string {
	if tag, ok := ReleaseTag(serverVersion); ok {
		return repository + ":" + tag
	}
	return repository + ":edge"
}

// secretTagLen is how many trailing letters and digits of the environment ID go in a secret name.
const secretTagLen = 12

// secretTag is the last secretTagLen of the lowercase letters and digits of envID. For a UUIDv7
// that is the random tail: the leading bits are a timestamp, which two environments created
// close together share. It is made of [0-9a-z] only, so it needs no quoting in a shell.
func secretTag(envID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(envID) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') {
			b.WriteRune(r)
		}
	}
	// Every kept rune is one ASCII byte, so cutting by bytes cuts by characters.
	tag := b.String()
	return tag[max(0, len(tag)-secretTagLen):]
}

// SecretTag is the part of a secret name that tells environments apart: the last twelve letters and
// digits of envID, in lower case. The ingress deployer names its join token secrets with it too.
func SecretTag(envID string) string { return secretTag(envID) }

// SecretName is the Docker secret that holds generation g of the join token of environment
// envID: tierplan-agent-token-g<N>-<tag>. Every environment has its own name, so the install
// of a TierPlan that was reinstalled does not stop at a secret an earlier install left on the
// swarm. The name is at most 22 + digits + 1 + 12 characters, well under Docker's 64.
func SecretName(envID string, g int) string {
	return SecretPrefix + strconv.Itoa(g) + "-" + secretTag(envID)
}

// BuildInstall builds every install text for one join token. It refuses a token,
// endpoint or pin that holds a quote, a control character or a space: they are
// generated or normalised values and never contain one, so this is only a guard
// against a shell or YAML injection if that ever changes (T-02-36).
func BuildInstall(p InstallParams) (Install, error) {
	if p.Generation < 1 {
		return Install{}, fmt.Errorf("%w: the token generation starts at 1", ErrInstallValue)
	}
	if p.Token == "" || p.Endpoint == "" {
		return Install{}, fmt.Errorf("%w: a join token and an endpoint are required", ErrInstallValue)
	}
	if secretTag(p.EnvID) == "" {
		return Install{}, fmt.Errorf("%w: an environment ID is required", ErrInstallValue)
	}
	for name, v := range map[string]string{"token": p.Token, "endpoint": p.Endpoint, "pin": p.Pin} {
		if !safeValue(v) {
			return Install{}, fmt.Errorf("%w: the %s", ErrInstallValue, name)
		}
	}

	image := AgentImage(p.ServerVersion)
	secret := SecretName(p.EnvID, p.Generation)
	in := Install{
		JoinToken: p.Token, AgentURL: p.Endpoint, Image: image, Pin: p.Pin, SecretName: secret, Generation: p.Generation,
	}

	create := " printf %s " + sq(p.Token) + " | docker secret create " + secret + " -"
	secretFlag := "source=" + secret + ",target=" + secretTarget + ",mode=0400"

	// Nothing is created while an agent service exists on the swarm. It is found by the label
	// every install puts on it (the command and the stack file alike), so a stack-deployed
	// <stack>_tierplan-agent counts as well as one named tierplan-agent: a second global service
	// would run a second agent on every node on the same tierplan-agent volume. The name is
	// checked too, for a service someone made by hand without the label. Without the guard
	// the service create would also fail after the secret was made. The message has no
	// apostrophe, so it sits inside single quotes.
	guard := " if [ -n \"$(" + agentServicesList + ")\" ] || docker service inspect " + ServiceName + " >/dev/null 2>&1; then" +
		" echo 'an agent service (label " + labelPair + ", or the name " + ServiceName + ") exists already on this swarm, so nothing was created." +
		" Remove the old agent first, as in the docs section Reinstall an agent on a host that ran one' >&2; false;" +
		" else "
	in.SwarmCommand = guard + strings.TrimPrefix(create, " ") + " && docker service create --name " + ServiceName +
		" --mode global --constraint node.platform.os==linux" +
		" --secret " + secretFlag +
		" --mount type=bind,src=" + dockerSock + ",dst=" + dockerSock +
		" --mount type=volume,src=" + VolumeName + ",dst=" + stateDir +
		" --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID" +
		" --update-parallelism 1 --update-delay 10s --update-failure-action rollback" +
		" --label " + labelPair + " --container-label " + labelPair +
		envFlag("--env", "TIERPLAN_AGENT_URL", p.Endpoint) +
		optionalEnvFlag("--env", "TIERPLAN_AGENT_PIN", p.Pin) +
		envFlag("--env", "TIERPLAN_AGENT_JOIN_TOKEN_FILE", tokenFilePath) +
		" " + image + "; fi"

	in.StandaloneCommand = " docker run -d --name " + ServiceName + " --restart unless-stopped" +
		hardening() +
		" -v " + dockerSock + ":" + dockerSock + " -v " + VolumeName + ":" + stateDir +
		" --label " + labelPair +
		envFlag("-e", "TIERPLAN_AGENT_URL", p.Endpoint) +
		optionalEnvFlag("-e", "TIERPLAN_AGENT_PIN", p.Pin) +
		envFlag("-e", "TIERPLAN_AGENT_JOIN_TOKEN", p.Token) +
		" " + image

	if p.Generation > 1 {
		in.SwarmRotateCommand = agentServiceScript(
			`OLD=$(docker service inspect -f '{{(index .Spec.TaskTemplate.ContainerSpec.Secrets 0).SecretName}}' "$A")` +
				" && printf %s " + sq(p.Token) + " | docker secret create " + secret + " -" +
				` && docker service update --secret-rm "$OLD" --secret-add ` + secretFlag + ` "$A"` +
				` && docker secret rm "$OLD"`)
	}

	in.SwarmStackFile = swarmStack(p, image, secret)
	in.StandaloneComposeFile = standaloneCompose(p, image)

	in.SwarmCleanup, in.StandaloneCleanup = CleanupCommands()
	return in, nil
}

// agentServicesList lists the IDs of the swarm's agent services, by the label every install
// puts on the service, whatever the service is called.
const agentServicesList = "docker service ls -q --filter label=" + labelPair

// agentServiceScript wraps use, a command that refers to the agent service as "$A", in the
// lookup the rotate, update and host-route commands share (D-10). The service is found by the
// label every install puts on it, so a stack-deployed <stack>_tierplan-agent is reached as well as
// tierplan-agent; the name ServiceName is the fallback only when no service has the label (a
// service someone made by hand). When none is found, or when more than one carries the label,
// it says so on stderr, changes nothing and ends with a non-zero status. A list of several IDs
// holds a newline, which is not in the set a single ID or the name is made of, so it takes the
// refusing branch whatever order docker lists them in. The lookup takes no user value, and the
// messages have no apostrophe, so they sit inside single quotes. It is one line with one leading
// space, in POSIX sh.
func agentServiceScript(use string) string {
	return " A=$(" + agentServicesList + ") || A=;" +
		" [ -n \"$A\" ] || { docker service inspect " + ServiceName + " >/dev/null 2>&1 && A=" + ServiceName + "; };" +
		` case "$A" in` +
		` "") echo 'no agent service found (label ` + labelPair + `, or the name ` + ServiceName + `), so nothing was changed' >&2; false;;` +
		` *[!A-Za-z0-9_-]*) echo 'more than one service has the label ` + labelPair + `, so nothing was changed. Remove the extra one first' >&2; false;;` +
		` *) ` + use + `;;` +
		` esac`
}

// scannerFilters select the scanner's objects by the label every one of them carries AND the
// exact name the agent gives it (scanwire.ContainerName, scanwire.VolumeName). Docker ANDs
// filters of different keys. Anyone can set the label, on a container or in an image's LABEL,
// so the label alone could name a user's container or volume; the name and the label together
// are what the volume API also requires before it treats a volume as the scanner's (T-30-58).
// A container's name filter is matched with and without its leading slash, so the pattern
// allows one; each pattern is anchored at both ends and sits in single quotes, which keep the
// shell from globbing its ? and expanding its $.
const (
	scannerLabelFilter     = "--filter label=" + scanwire.RoleLabel + "=" + scanwire.RoleScanner
	scannerContainerFilter = scannerLabelFilter + " --filter 'name=^/?" + scanwire.ContainerName + "$'"
	scannerVolumeFilter    = scannerLabelFilter + " --filter 'name=^" + scanwire.VolumeName + "$'"
)

// scannerCleanup removes the scanner's container and then its volume, by label and exact name,
// on the node it runs on (D-05). A container or volume that only copies the label is left
// alone. It sets rc to 1 when a list or a removal fails, and leaves it alone when the node has
// no scanner object, which is the case of a host that never scanned. It is POSIX sh and starts
// with a space.
const scannerCleanup = ` C=$(docker ps -aq ` + scannerContainerFilter + `) || rc=1;` +
	` for c in $C; do docker rm -f "$c" || rc=1; done;` +
	` V=$(docker volume ls -q ` + scannerVolumeFilter + `) || rc=1;` +
	` for v in $V; do docker volume rm "$v" || rc=1; done;`

// CleanupCommands are the commands that take the agent off a host by hand, for hosts
// whose agent TierPlan could not uninstall: offline, refusing self-update, or no answer
// (D-30). The swarm command finds the agent service by its label, so it removes a
// stack-deployed <stack>_tierplan-agent as well as tierplan-agent, and says so when there is
// none. It reads each service's secret names before it removes the service, so it works for
// an install with either naming of the secret (g<N> or g<N>-<tag>) and whichever generation
// the swarm holds. Like the agent's own uninstall (agent/internal/selfmaint) it removes only
// the secrets whose names start with SecretPrefix: another secret an operator attached to the
// service, such as a CA bundle, is left alone. Its status is not zero when the list, a service
// removal or a secret removal failed. They also remove the scanner's container and volume on
// the node, by the tierplan.role=scanner label and the exact name tierplan-scanner together,
// so a user's object that only copies the label is kept; a host that never scanned has none,
// which is not an error. The swarm command's second line is the per-node one and holds that
// part, because the scanner runs on every node that ran the agent. It is POSIX sh. They carry
// no join token.
func CleanupCommands() (swarm, standalone string) {
	swarm = " if L=$(" + agentServicesList + "); then rc=0; [ -n \"$L\" ] || echo 'no agent service (label " + labelPair + ") on this swarm' >&2; else rc=1; fi;" +
		` for v in $L; do S=$(docker service inspect -f '{{range .Spec.TaskTemplate.ContainerSpec.Secrets}}{{.SecretName}} {{end}}' "$v") && docker service rm "$v" || { rc=1; continue; };` +
		` for s in $S; do case $s in ` + SecretPrefix + `*) docker secret rm "$s" || rc=1;; esac; done; done; [ "$rc" = 0 ]` +
		"\n rc=0; docker volume rm " + VolumeName + " || rc=1;" + scannerCleanup + " [ \"$rc\" = 0 ]   # on every node that ran the agent"
	standalone = " docker rm -f " + ServiceName + " && docker volume rm " + VolumeName + "; rc=$?;" + scannerCleanup + ` [ "$rc" = 0 ]`
	return swarm, standalone
}

// ManualUpdateCommand is the command an operator runs to bring an agent of the
// given environment type ("swarm" or "standalone") to image. It is what a
// version_incompatible refusal shows (D-25). A swarm updates its service in
// place and keeps its environment. A standalone host
// recreates the container with the same flags; its state volume already holds
// the agent's identity, so no join token goes in. An unknown type, a value that
// could escape its quotes, or a standalone endpoint agents refuse (a plain address,
// see ErrPlainEndpointRefused) answers "".
func ManualUpdateCommand(envType, image string, p InstallParams) string {
	if !safeValue(image) || !safeValue(p.Endpoint) || !safeValue(p.Pin) || strings.ContainsAny(image, "'\"$`\\ ") {
		return ""
	}
	switch envType {
	case "swarm":
		return agentServiceScript("docker service update --image " + image + ` "$A"`)
	case "standalone":
		return standaloneRecreate(image, p, "")
	}
	return ""
}

// PreviousImageCommand is the command that puts a swarm service back on the image it had before an update (D-40, D-41):
// an agent service that no connected manager can write, or a proxy or keepalived whose way back did not finish. image and
// service are what the rollout recorded before the change, and nothing else goes in. A reference that does not parse, a
// name Docker would not have given a service and an empty one answer "".
func PreviousImageCommand(image, service string) string {
	// The ID of a local image parses as a repository called sha256, and nothing could pull it.
	if _, err := reference.ParseNormalizedNamed(image); err != nil || strings.HasPrefix(image, "sha256:") {
		return ""
	}
	if !safeValue(image) || strings.ContainsAny(image, "'\"$`\\ ") || !swarmServiceName.MatchString(service) {
		return ""
	}
	return "docker service update --image " + sq(image) + " " + sq(service)
}

// swarmServiceName is what Docker allows in the name of a service. It holds nothing a shell reads, and does not start
// like a flag.
var swarmServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// standaloneRecreate pulls image, removes the standalone agent's container and runs it again
// with the install's flags and more, which starts with a space when it is not empty. Without
// an address to dial the recreated container would never connect, so it answers "".
func standaloneRecreate(image string, p InstallParams, more string) string {
	if p.Endpoint == "" {
		return ""
	}
	return " docker pull " + image + " && docker rm -f " + ServiceName +
		" && docker run -d --name " + ServiceName + " --restart unless-stopped" +
		hardening() +
		" -v " + dockerSock + ":" + dockerSock + " -v " + VolumeName + ":" + stateDir +
		more +
		" --label " + labelPair +
		envFlag("-e", "TIERPLAN_AGENT_URL", p.Endpoint) +
		optionalEnvFlag("-e", "TIERPLAN_AGENT_PIN", p.Pin) +
		" " + image
}

// HostRouteMountCommand is the command that turns the host-route check on for an agent, for
// the picker to show (NET-05): the directory /proc/1/net read-only at /host/net and the
// variable that names the route file in it. An agent cannot get a mount by self-update
// (RESEARCH F7), so an admin runs this. A swarm changes the service in one update, which
// rolls through the nodes one at a time with the install's update delay, and takes away the
// mount at /host/route that an install up to 0.4.0 made (docker ignores a --mount-rm of a
// mount that is not there). A standalone host recreates the container, which is the manual
// update command with the opt-in added. An unknown type, or a standalone host whose command
// cannot be built, answers "".
func HostRouteMountCommand(envType string, p InstallParams) string {
	switch envType {
	case "swarm":
		return agentServiceScript("docker service update --mount-rm " + oldHostRouteDst +
			" --mount-add type=bind,src=" + hostNetSrc + ",dst=" + hostNetDst + ",ro" +
			" --env-add " + hostRouteFileEnv + "=" + hostRouteFile + ` "$A"`)
	case "standalone":
		image := AgentImage(p.ServerVersion)
		if ManualUpdateCommand(envType, image, p) == "" {
			return "" // the same values are refused: one of them could escape its quotes
		}
		return standaloneRecreate(image, p, " -v "+hostNetSrc+":"+hostNetDst+":ro"+
			envFlag("-e", hostRouteFileEnv, hostRouteFile))
	}
	return ""
}

// UpdateHint is the sentence a version_incompatible refusal appends for an agent
// that is too old: the manual command for the agent's environment type (D-25). An
// agent that is too new needs the server updated, which no agent command fixes,
// and an unknown type has no command, so both answer "", as does a standalone
// agent whose address agents refuse (it follows ManualUpdateCommand). It carries no join
// token: the refused agent either has its identity already or enrols again with
// the token it was installed with.
func UpdateHint(tooOld bool, envType string, p InstallParams) string {
	if !tooOld {
		return ""
	}
	cmd := ManualUpdateCommand(envType, AgentImage(p.ServerVersion), p)
	if cmd == "" {
		return ""
	}
	return "update the agent with: " + strings.TrimSpace(cmd)
}

// hardening is the flag set a standalone container shares with the swarm service
// (D-22): a read-only root filesystem, every capability dropped but the two the
// privilege drop needs, and no new privileges. No flag publishes a port or joins
// the host network (ENV-03, D-21).
func hardening() string {
	return " --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID --security-opt no-new-privileges"
}

// safeValue reports whether v can sit inside single quotes and a double-quoted
// YAML string without help: no quote, backslash, control character or space.
func safeValue(v string) bool {
	for _, r := range v {
		if r == '\'' || r == '"' || r == '\\' || r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// sq single-quotes a value. safeValue has already refused any value holding a
// quote, so there is nothing to escape.
func sq(v string) string { return "'" + v + "'" }

func envFlag(flag, name, value string) string { return " " + flag + " " + sq(name+"="+value) }

func optionalEnvFlag(flag, name, value string) string {
	if value == "" {
		return ""
	}
	return envFlag(flag, name, value)
}

// yamlString is v as a double-quoted YAML scalar. Compose and stack files
// interpolate $, so it is doubled.
func yamlString(v string) string {
	b, err := json.Marshal(strings.ReplaceAll(v, "$", "$$"))
	if err != nil { // a string always marshals
		return `""`
	}
	return string(b)
}

func swarmStack(p InstallParams, image, secret string) string {
	var b strings.Builder
	b.WriteString("# Create the secret first:  printf %s " + sq(p.Token) + " | docker secret create " + secret + " -\n")
	b.WriteString("# Then deploy this file:  docker stack deploy -c tierplan-agent.yml tierplan\n")
	b.WriteString("services:\n")
	b.WriteString("  " + ServiceName + ":\n")
	b.WriteString("    image: " + image + "\n")
	b.WriteString("    read_only: true\n")
	b.WriteString("    cap_drop:\n      - ALL\n")
	b.WriteString("    cap_add:\n      - SETUID\n      - SETGID\n")
	b.WriteString("    labels:\n      tierplan.agent: \"true\"\n")
	b.WriteString("    environment:\n")
	b.WriteString("      TIERPLAN_AGENT_URL: " + yamlString(p.Endpoint) + "\n")
	if p.Pin != "" {
		b.WriteString("      TIERPLAN_AGENT_PIN: " + yamlString(p.Pin) + "\n")
	}
	b.WriteString("      TIERPLAN_AGENT_JOIN_TOKEN_FILE: " + tokenFilePath + "\n")
	b.WriteString("    volumes:\n")
	b.WriteString("      - " + dockerSock + ":" + dockerSock + "\n")
	b.WriteString("      - " + VolumeName + ":" + stateDir + "\n")
	b.WriteString("    secrets:\n")
	b.WriteString("      - source: " + secret + "\n        target: " + secretTarget + "\n        mode: 0400\n")
	b.WriteString("    deploy:\n")
	b.WriteString("      mode: global\n")
	b.WriteString("      placement:\n        constraints:\n          - node.platform.os == linux\n")
	b.WriteString("      update_config:\n        parallelism: 1\n        delay: 10s\n        failure_action: rollback\n")
	b.WriteString("      labels:\n        tierplan.agent: \"true\"\n")
	b.WriteString("volumes:\n  " + VolumeName + ":\n    name: " + VolumeName + "\n")
	b.WriteString("secrets:\n  " + secret + ":\n    external: true\n")
	return b.String()
}

func standaloneCompose(p InstallParams, image string) string {
	var b strings.Builder
	b.WriteString("# Start it with:  docker compose -f tierplan-agent.yml up -d\n")
	b.WriteString("services:\n")
	b.WriteString("  " + ServiceName + ":\n")
	b.WriteString("    image: " + image + "\n")
	b.WriteString("    container_name: " + ServiceName + "\n")
	b.WriteString("    restart: unless-stopped\n")
	b.WriteString("    read_only: true\n")
	b.WriteString("    cap_drop:\n      - ALL\n")
	b.WriteString("    cap_add:\n      - SETUID\n      - SETGID\n")
	b.WriteString("    security_opt:\n      - no-new-privileges:true\n")
	b.WriteString("    labels:\n      tierplan.agent: \"true\"\n")
	b.WriteString("    environment:\n")
	b.WriteString("      TIERPLAN_AGENT_URL: " + yamlString(p.Endpoint) + "\n")
	if p.Pin != "" {
		b.WriteString("      TIERPLAN_AGENT_PIN: " + yamlString(p.Pin) + "\n")
	}
	b.WriteString("      TIERPLAN_AGENT_JOIN_TOKEN: " + yamlString(p.Token) + "\n")
	b.WriteString("    volumes:\n")
	b.WriteString("      - " + dockerSock + ":" + dockerSock + "\n")
	b.WriteString("      - " + VolumeName + ":" + stateDir + "\n")
	b.WriteString("volumes:\n  " + VolumeName + ":\n    name: " + VolumeName + "\n")
	return b.String()
}
