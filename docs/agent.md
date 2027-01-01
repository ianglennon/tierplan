# Connecting a remote host or swarm: the TierPlan agent

A remote Docker host or swarm is managed through a small agent that you install on it. This page is for the person who runs those hosts: how to install the agent, what each flag does, how to rotate the join token, how to run it behind a proxy with its own certificate, what every connection problem means, and how to remove it again.

- [What the agent is](#what-the-agent-is)
- [What the agent forwards](#what-the-agent-forwards)
- [Before you install](#before-you-install)
- [Install on a swarm](#install-on-a-swarm)
- [Install on a standalone host](#install-on-a-standalone-host)
- [Rotate or disable the join token](#rotate-or-disable-the-join-token)
- [Host routes](#host-routes)
- [Settings on the host: read-only, self-update and privileged services](#settings-on-the-host-read-only-self-update-and-privileged-services)
- [Vulnerability scanning on this host](#vulnerability-scanning-on-this-host)
- [A proxy with its own certificate: TIERPLAN_AGENT_PIN](#a-proxy-with-its-own-certificate-tierplan_agent_pin)
- [Troubleshooting](#troubleshooting)
- [Cloned machines and the engine ID](#cloned-machines-and-the-engine-id)
- [Who can manage an environment's agents](#who-can-manage-an-environments-agents)
- [Revoke, unblock and enrol again](#revoke-unblock-and-enrol-again)
- [Updates](#updates)
- [Uninstall and manual cleanup](#uninstall-and-manual-cleanup)

## What the agent is

The agent is one container, `ghcr.io/ianglennon/tierplan-agent`, that runs next to the Docker socket of a host. **It dials out to TierPlan.** The host opens no inbound port and needs no Docker TCP socket, no TLS client certificates and no SSH key. TierPlan sends its Docker requests back over the connection the agent opened.

- On a swarm the agent is a global service, one task per node, so TierPlan can reach node-local data on every node and cluster data through any manager.
- On a standalone host it is a single container.
- The agent forwards only a short, fixed list of Docker calls and refuses everything else, whatever TierPlan asks (see [What the agent forwards](#what-the-agent-forwards)). Apart from those calls, the only changes it makes are to itself, when TierPlan asks it to update or uninstall (see [Updates](#updates)).
- An agent is identified by its own key. The join token only lets a host enrol the first time; after that the agent proves possession of its key and the token is no longer needed (see [Rotate or disable the join token](#rotate-or-disable-the-join-token)).

TierPlan's own host does not need an agent: it uses the Docker socket directly.

## What the agent forwards

The agent is the security boundary between TierPlan and the host's Docker socket. The socket is root-equivalent, so the agent does not trust TierPlan with it: every request is checked against one fixed table of method, path, query keys and body shape, and a request that is not in the table is answered with `agent_policy_denied` and never reaches Docker. The agent decides this itself, from the bytes it receives. A compromised TierPlan cannot widen the list.

**Reads** (any query):

- `_ping`, `version`, `info`, `events`.
- The lists the dashboard shows: containers, images, volumes and networks.
- The swarm lists: nodes, services and tasks.
- The inspect of one container, one network, one volume, one service (`GET /services/{id}`, only the `insertDefaults` key) and one swarm node (`GET /nodes/{id}`, no query key), and the state of one exec.
- A container's logs (`stdout`, `stderr`, `since`, `until`, `timestamps`, `follow`, `tail`, `details` only).
- A container's stats, one sample at a time (`GET /containers/{id}/stats`, only the `stream` key, which must be `0` or `false`, and the `one-shot` key). The agent never holds a stats stream open, so this takes no interactive slot. A sample holds the container's CPU time, memory, network and block I/O counters and nothing else; TierPlan turns two samples into rates and keeps neither.
- On a swarm manager, the logs of a service (`GET /services/{id}/logs`) and of one task (`GET /tasks/{id}/logs`), with `stdout`, `stderr`, `timestamps`, `follow`, `details`, `since` and `tail` only. There is no `until`: the engine ignores it on these routes. Both are long streams like a container's logs and take one of the agent's interactive slots.
- Disk usage for volumes (`system/df` with `type=volume`).
- Images, by repository, `repository:tag`, `repository@digest` or image ID:
  - `GET /images/{name}/json` (inspect), with only the `manifests` and `platform` keys the Compose SDK sends (`manifests=1`, and `platform` as the JSON of an OCI platform such as `{"architecture":"amd64","os":"linux"}`, or as `os/arch[/variant]`), and `GET /images/{name}/history`, with no query keys.
  - `GET /distribution/{name}/json`, with no query keys. It asks the registry whether this host may pull the image, using the credential in `X-Registry-Auth` if one is sent.

**Changes** (a read-only host refuses every one of these):

| What | Calls |
|------|-------|
| Container lifecycle | start, stop, restart, kill, pause and unpause (only the `t` timeout and `signal` keys), and remove (only `force` and `v`) |
| A shell in a container | create an exec, start it, resize its terminal. Start is the only call that may be upgraded to a raw two-way stream |
| Container create | `POST /containers/create`, only the `name` and `platform` keys. The body is the container spec the Compose SDK sends for a standalone stack (the `Config`, `HostConfig` and `NetworkingConfig` fields it fills), capped at 256 KiB; any other field is refused. A create that gives the container host access is refused unless the host set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true` (see [Container creates and host access](#container-creates-and-host-access)) |
| Container rename | `POST /containers/{id}/rename`, only the `name` key (required, in the shape a container name has, at most 255 characters, no slash after the first character) and no body. The Compose SDK renames a container it has just created when it replaces one |
| Container archive | `PUT /containers/{id}/archive`, only the `path` (required, and only `/`), `noOverwriteDirNonDir` and `copyUIDGID` (only `0` or `false`) keys. The body must be a tar of exactly one regular file of at most 1,000 KB, written into a Compose container that is not running (see [Writing a stack file into a container](#writing-a-stack-file-into-a-container)). The Compose SDK injects a stack file secret or config this way, just before it starts the container |
| Networks | create, connect a container, disconnect a container, delete |
| Volumes | create, delete. A create of a `local` volume that binds a relative host path or one outside `/srv`, `/mnt` and `/media`, or that mounts a filesystem type other than `tmpfs` or a network share, and of any volume with a driver other than `local` (a volume plugin), is refused unless the host set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true` (see [Service specs and host access](#service-specs-and-host-access)) |
| Images | pull (`POST /images/create`, only the `fromImage`, `tag` and `platform` keys, no body) and remove (`DELETE /images/{name}`, only the `noprune` key) |
| Services | create (`POST /services/create`, no query key), update (`POST /services/{id}/update`, only the `version`, `registryAuthFrom` and `rollback` keys) and remove (`DELETE /services/{id}`, no query key). Create and update take a service spec as their body and may carry `X-Registry-Auth`. A spec that gives tasks host access is refused unless the host set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true` (see [Service specs and host access](#service-specs-and-host-access)); so is a create or update that mounts such a volume by name, an inline volume plugin driver or a cluster volume |
| Secrets | list (`GET /secrets`), inspect (`GET /secrets/{id}`), create (`POST /secrets/create`) and remove (`DELETE /secrets/{id}`), none with a query key. The create body is a name, labels and a value of 1 to 511,999 bytes, capped at 1 MiB; a secrets driver, templating or any other field is refused. Docker never returns a secret's value, so neither does the agent. |
| Configs | list (`GET /configs`), inspect (`GET /configs/{id}`), create (`POST /configs/create`) and remove (`DELETE /configs/{id}`), none with a query key. The create body is a name, labels, content of 1 to 1,023,999 bytes and optionally the `golang` templating driver, capped at 2 MiB; any other templating driver, a driver option or any other field is refused. Docker returns every config's content with the list and with the inspect, and the agent forwards both as they are. |
| Swarm nodes | update (`POST /nodes/{id}/update`, only the `version` key) and remove (`DELETE /nodes/{id}`, no query key, so a node can never be force-removed). The update body is a node spec with a name, labels, a role (`manager` or `worker`) and an availability (`active`, `pause` or `drain`) and nothing else; labels are bounded like every other label map |
| The swarm's task history limit | update (`POST /swarm/update`, only the `version` key, which is required). The body is a swarm spec, and the agent forwards it only when it equals the swarm spec of the agent's own engine in every field except `Orchestration.TaskHistoryRetentionLimit`, which must be present and from 0 to 1000. What reaches Docker is the engine's own spec with that one field replaced, never the bytes the server sent. The `rotateWorkerToken`, `rotateManagerToken` and `rotateManagerUnlockKey` keys are refused, so a server cannot rotate a join token or the unlock key through an agent, or change the CA, raft, dispatcher, task default or auto-lock settings. It reaches only a manager's agent. An engine that does not answer is `agent_engine_unreachable` and the update is not forwarded. An agent from before this route answers `agent_policy_denied`, so update the agents before changing the limit |

**The Phase 6 routes at a glance.** All of them are matched on the method and the whole path (with or without the `/vX.Y` prefix), and a key not listed is refused. Writes are refused on a read-only host before the table is consulted.

| Route | Query keys | Body | Cap |
|-------|------------|------|-----|
| `GET /services/{id}` | `insertDefaults` | none | |
| `POST /services/create` | none | service spec; `X-Registry-Auth` allowed | 256 KiB |
| `POST /services/{id}/update` | `version`, `registryAuthFrom` (`spec` or `previous-spec`), `rollback` (`previous` or `none`) | service spec; `X-Registry-Auth` allowed | 256 KiB |
| `DELETE /services/{id}` | none | none | |
| `GET /services/{id}/logs`, `GET /tasks/{id}/logs` | `stdout`, `stderr`, `timestamps`, `follow`, `details`, `since`, `tail` | none | |
| `GET /nodes/{id}` | none | none | |
| `POST /nodes/{id}/update` | `version` | node spec: name, labels, role, availability | 64 KiB |
| `DELETE /nodes/{id}` | none, so `force` can never be sent | none | |
| `POST /swarm/update` | `version` (required) | swarm spec equal to the engine's own except the task history limit | 64 KiB |
| `GET /secrets`, `GET /secrets/{id}` | none | none | |
| `POST /secrets/create` | none | name, labels, value | 1 MiB |
| `DELETE /secrets/{id}` | none | none | |
| `GET /configs`, `GET /configs/{id}` | none | none | |
| `POST /configs/create` | none | name, labels, content, optional `golang` templating | 2 MiB |
| `DELETE /configs/{id}` | none | none | |
| `GET /containers/{id}/stats` | `stream` (only `0` or `false`), `one-shot` | none | |
| `POST /containers/create` | `name`, `platform` | container spec (Config, HostConfig, NetworkingConfig fields the Compose SDK sets) | 256 KiB |
| `POST /containers/{id}/rename` | `name` (required) | none | |
| `PUT /containers/{id}/archive` | `path` (required, `/` only), `noOverwriteDirNonDir`, `copyUIDGID` (`0` or `false` only) | a tar of one regular file, not JSON | 1,000 KB of content, plus 64 KiB for the whole body |
| `GET /images/{name}/json` | `manifests`, `platform` | none | |

There is no route to update a secret or a config (they are replaced by a new one), to read the swarm join tokens, or to attach to, export or read the files of a container. A container can be created and renamed, through the routes and the host policy above, and one file can be written into a stopped compose container.

For every call that carries a JSON body (exec create and start, network create, connect and disconnect, volume create, container create, service create and update, node update, swarm update, secret create, config create) the agent reads the JSON into Docker's own request type, refuses any field it does not know, builds a fresh request from the fields it allows, and forwards that fresh request. Whatever else the sender put in the body does not arrive. The one body that is not JSON, the tar of a container archive write, is checked as described below and forwarded as received.

**A registry credential crosses on four calls only.** `X-Registry-Auth` carries the credential TierPlan holds for a registry. The agent accepts it on an image pull, on the distribution check and on a service create and update, and deletes it from every other request before the request reaches Docker; `X-Registry-Config` is deleted from every request. On those calls the header must be absent or a single value of at most 16 KiB made only of base64url characters, otherwise the request is refused as `agent_policy_denied`. The agent never decodes, logs or keeps the value: a refusal is reported with the method, the path and the reason, without the query or any header.

**Refused, whatever TierPlan asks:**

- A **privileged** exec, an exec with **environment variables** or **detach keys**, an exec without a terminal, and a detached exec start.
- Any HTTP **upgrade** other than starting an exec. `attach` is refused, and so is reading a container's files (`GET` or `HEAD` on `archive`).
- A network that is an **ingress**, **config-only** or **config-from** network, a network driver other than bridge, overlay, macvlan or ipvlan, and IPAM options.
- A **forced** network disconnect.
- A **cluster volume** (a volume with a cluster spec).
- The legacy **`link`** key on a container remove, and **`force`** on a volume delete.
- Importing an image (`fromSrc`, `repo`, `message` and `changes` on a pull), **`force`** on an image remove, and tagging, pushing, saving, loading, building and pruning images.
- Changing a container, and creating one that gives the container host access, unless the host opted in (below); creating or changing a **service whose spec gives tasks host access**, or that mounts a host-access or volume plugin volume by name or inline, and creating a **volume** that mounts the host or names a volume plugin, unless the host opted in (below); writing into a running container, or into one Compose did not create, or anything but one regular file; the export and file contents of a container, and a stats stream that is left open (`stream=true`); the swarm join tokens (`GET /swarm`).
- A body larger than 64 KiB (256 KiB for a service spec or a container create, 1 MiB for a secret, 2 MiB for a config and 1,000 KB of content plus 64 KiB for a container archive), and a query larger than 4 KiB.

## Service specs and host access

A service spec is a whole container specification, so a service write could start a privileged container on every node. Unless the host owner set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true`, a manager's agent refuses a service create or update whose spec holds any of these, answers `403` with `agent_policy_denied: host_policy:`, and TierPlan shows the refusal as `agent_host_policy`:

- A bind mount of the Docker socket or another container runtime socket, of `/`, or of any host path that is not under `/srv`, `/mnt` or `/media` (a path strictly below `/var/log` is allowed, `/var/log` itself is not), or a Windows named pipe. This is the same rule TierPlan applies to the bind mounts of a stack.
- A volume with the `local` driver that binds a relative path or such a path (`o=bind` or `type=none`: the engine passes the device to the kernel as given and resolves a relative one against its own working directory, usually `/`), or that mounts any filesystem type other than `tmpfs` or a network share (`nfs`, `nfs4`, `cifs`, `smb3`, `smbfs`, `ceph`, `glusterfs`): a host block device, an overlay whose options name host directories, or a host pseudo filesystem such as `proc`, `sysfs` or `devtmpfs` cannot be judged by a path (plan 06-50).
- A volume with a driver other than `local`, given inline in the mount (a volume plugin; its options cannot be judged), and a mount of a cluster volume.
- A mount of a named volume that already exists on the manager's engine with one of those backings. The agent asks its own engine once per write for each distinct named volume (`GET /volumes/{name}`) and refuses one whose driver is not `local` or whose options the rule above refuses. An anonymous volume, and a named volume the engine does not have, are judged by the mount's own options, because Docker creates them from those; a lookup the engine does not answer refuses the write, because Docker mounts an existing volume without asking; the agent answers it `agent_engine_unreachable` (502), as when the engine does not answer any request, not `host_policy` (plan 06-50).
- Any added capability (`CapabilityAdd`).
- SELinux disabled or the `spc_t` type, seccomp unconfined or custom, and AppArmor disabled.
- A network attachment to the host network, given by name or by ID. For an ID the agent asks its own engine for the network and refuses one of the `host` driver or named `host`; a network the engine does not answer for is not refused by the agent, because the engine refuses an unknown network itself.

The check runs after the read-only flag and after the body has been decoded strictly, so a read-only host refuses these writes first. Service writes reach only a manager's agent, so on a worker this check never runs; the volume-create rule below runs on every agent-managed host, swarm node or standalone.

**Without the opt-in, TierPlan cannot change a service that already has host access.** Every service update carries the whole spec, so scale, force update and roll back are refused for such a service as well. TierPlan's own agent service mounts the Docker socket; TierPlan does not scale it, and it is updated by the agent's own self-update (see [Updates](#updates)), not through this check.

**Volumes and host access.** A service can mount an existing volume by name, so every agent judges every volume create with the same path rule, and a manager's agent also inspects the named volumes of a service write (the bullets above). Unless the host set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true`, it refuses a `local` volume that binds a relative host path or one outside `/srv`, `/mnt` and `/media`, or that mounts a filesystem type other than `tmpfs` or a network share, and a volume with any driver other than `local` (a volume plugin; its options cannot be judged), with the same `host_policy` answer, which TierPlan shows as `agent_host_policy`. NFS and SMB shares, tmpfs, a plain local volume and a host folder under `/srv`, `/mnt` or `/media` are forwarded. The manager's agent sees only its own engine, so a volume of the same name that exists only on another node is not judged (threat model residual risk 35). TierPlan lets only an environment **Admin** create volumes and writes the options to the audit log, and an allowed host-folder volume is still a bind of that path, so a service, or a container someone else starts, with it sees the folder. The server's own host is reached through the local socket, has no agent and none of these checks.

## Container creates and host access

The Compose SDK that deploys a standalone stack creates containers, so every agent forwards `POST /containers/create` through the same kind of check as a service write. The body is decoded strictly into Docker's own type and rebuilt from the fields the SDK fills; `ContainerIDFile`, `VolumeDriver`, `PublishAllPorts`, `Cgroup`, `Umask`, `OnBuild`, `NetworkDisabled` and the state fields of a network endpoint are refused, and the image must be named. Unless the host owner set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true`, the agent also refuses a create that gives the container host access, answers `403` with `agent_policy_denied: host_policy:`, and TierPlan shows the refusal as `agent_host_policy`:

- `Privileged`, any added capability (`CapAdd`), a device, a device cgroup rule or a device request (a GPU).
- A network mode of `host` or `container:<id>`, or a user-defined network that is the host network by ID (the agent asks its own engine), and the same for each network the create joins.
- A pid, ipc, uts, user or cgroup namespace shared with the host (`host`), and a pid or ipc namespace shared with another container (`container:<id>`).
- A cgroup parent, `VolumesFrom`, any `MaskedPaths` or `ReadonlyPaths` (the empty list the SDK sends for `systempaths=unconfined` included), and a runtime other than `runc`.
- A security option other than `no-new-privileges`, the built-in seccomp profile, an AppArmor profile that is not `unconfined` and an SELinux label that neither disables SELinux nor names `spc_t`.
- A bind (a `Binds` entry or a bind mount) of anything that is not an absolute path under `/srv`, `/mnt` or `/media` (or strictly below `/var/log`), the Docker or another runtime socket included, a Windows named pipe, a mount of a volume plugin or a cluster volume, and a `local` volume (named, or given inline in a mount) whose options give host access, judged as for a volume create.
- A named volume that already exists on the engine with such a backing. The agent asks its own engine once for each distinct name; a volume that does not exist yet is forwarded, because the engine creates it as a plain local volume; a lookup the engine does not answer is `agent_engine_unreachable` (502).

A stack file's `network_mode`, `ipc` or `pid` set to `service:<name>`, and its `volumes_from`, reach the engine as a `container:<id>` mode and `VolumesFrom`, so they are refused in the same way: a standalone stack whose services share a namespace or volumes needs the opt-in on an agent host (the server's own host is reached through the socket and has no such check). The review lists such a stack as fine, because the manager does not count `service:<name>` as host access.

The shared vectors in `proto/hostpath/testdata/container-specs.json` pin these rules, and the agent's fuzz test judges every forwarded body against a second, independent rule. A read-only host refuses the create before the body is read.

## Writing a stack file into a container

A standalone stack can hand a container a secret or config that comes from a stack file. The Compose SDK does it between creating the container and starting it, with `PUT /containers/{id}/archive?path=/&noOverwriteDirNonDir=true`, and a body that is a tar of one file named for the path inside the container (`/run/secrets/db-password`). Every agent forwards that call, and only that call:

- The body is a tar of **exactly one entry, a regular file**. A symlink, hard link, device, FIFO or directory entry, a second entry, and anything but zero padding after the end-of-archive blocks are refused.
- The file's name is a **clean path**: relative, or with one leading slash as the SDK writes it, with no `..` or `.` segment, no `//`, no trailing slash and no NUL byte, and at most 4,096 bytes. The write is made at `/`, so the name is where the file lands in the container.
- The mode may use only the permission bits (`rwxrwxrwx`): **no setuid, setgid or sticky bit**. The entry has no link target, device number or extended (PAX) record, so it cannot carry file capabilities or extended attributes either.
- The content is **at most 1,000 KB** (the larger of the secret and config limits), and the whole body at most 1,000 KB plus 64 KiB.
- `copyUIDGID` may only be `0` or `false`, so the file is owned by root whatever the tar says. A secret or config that asks for another owner (`uid`, `gid`) is therefore refused on a standalone host.
- The container must exist, carry the `com.docker.compose.project` label and **not be running**. The agent asks its own engine (`GET /containers/{id}/json`) once, after the tar has passed; a container that is running, one without the label and one that does not exist are refused as `agent_policy_denied`, and an engine that does not answer is `agent_engine_unreachable` (502), never permission.

A read-only host refuses the call before the body is read. The bind mounts of a container are still judged by the container create rule above, so a file written below a bind lands where that bind was allowed to point. The container is checked once, so one that is started between that check and the write is not caught. The rule keeps the route from being a general way to write into live containers; it is not a boundary against a compromised TierPlan, which can stop a compose container and then write to it. What it cannot do is write a link, a device, a setuid file or a second file, or write into a container Compose did not create.

**The read-only flag comes first.** On a host with `TIERPLAN_AGENT_READ_ONLY=true` the agent refuses every request that is not a `GET` or `HEAD` before it looks at the table, so no table entry can reach a change, no shell can be opened (creating an exec is a `POST`), and no image can be pulled or removed. Image inspect, history and the distribution check are reads and still answer. The distribution check is a read for the agent but not for the network: it has the host's Docker engine connect to a registry host that TierPlan names, using the credential TierPlan sends, and the engine treats loopback and its `insecure-registries` hosts as plain HTTP. A read-only host therefore still lets the TierPlan server make that host's network position issue requests to registries, so "read-only" does not mean "makes no outbound connections". If that matters, firewall the host's egress. See [Settings on the host](#settings-on-the-host-read-only-self-update-and-privileged-services).

**An older agent refuses a standalone stack deploy.** An agent from before plans 07-02 and 07-04 answers `agent_policy_denied` to the container create, the container rename, the image inspect keys `manifests` and `platform`, and the archive write of a standalone stack deploy, so TierPlan cannot deploy a compose stack to a standalone host through it until it updates; TierPlan then says the agent needs an update (the same notice as below), and updates it itself unless the host set `TIERPLAN_AGENT_SELF_UPDATE=false` (see [Updates](#updates)).

**An older agent refuses the newer calls.** The table ships with the agent. An agent from before this list grew refuses container actions, logs, shells, networks, volumes, image pulls, removes, inspects and distribution checks, and service, node, secret and config calls, service and task logs and container stats with `agent_policy_denied` until it updates; TierPlan then says the agent needs an update, and updates it itself unless the host set `TIERPLAN_AGENT_SELF_UPDATE=false` (see [Updates](#updates)).

**An older agent forwards what this release refuses.** An agent from before plan 06-40 forwards every volume create, and one from before plan 06-50 forwards a `local` volume that binds a relative device or mounts a filesystem type other than `tmpfs` or a network share. TierPlan still lets only an environment Admin create volumes, but the agent's own check holds only once the agent updates (see [Updates](#updates)).

## Before you install

1. **TierPlan must be reachable from the host.** The agent dials `<agent URL>/agent/connect` over `wss://`. The agent URL is `TIERPLAN_AGENT_URL`, or the public URL (`TIERPLAN_PUBLIC_URL`) when it is not set. The install command shows the exact address under **Connects to**. If TierPlan is behind a reverse proxy, the proxy has to pass WebSocket upgrades and TierPlan has to trust its `X-Forwarded-Proto` header: see [Running TierPlan behind a reverse proxy](reverse-proxy.md).
2. **The agent must be able to check TierPlan's certificate.** Agents connect only over `wss://` and always verify the certificate; no setting skips the check, and the agent refuses a `ws://` address at start. TierPlan always serves HTTPS. With its own certificate (the default) every install command carries that certificate's pin (`TIERPLAN_AGENT_PIN`), so a direct connection needs nothing more. With certificate files you supply, or a public-CA certificate on a proxy in front, the agent trusts the certificate through the system roots and the command carries no pin. A proxy with a certificate from a private CA needs its own pin added; see [A proxy with its own certificate](#a-proxy-with-its-own-certificate-tierplan_agent_pin). TierPlan itself refuses a plain connection to the agent endpoint (`insecure_transport`), so a proxy must talk HTTPS to TierPlan.
3. **Docker Engine 24 to 29** on every host. Older engines are shown as unsupported.
4. **The host's clock must be right** to within five minutes (use NTP). TierPlan refuses an agent beyond that.

Add the host in TierPlan with **Environments, Add environment**. The dialog shows the install command once, with the join token in it. The command starts with a space, so shells that ignore space-prefixed commands keep the token out of their history.

## Install on a swarm

To run TierPlan itself inside the swarm, see [Running TierPlan inside a swarm](install-in-swarm.md).

Run the command on **any manager** node. It creates the join token as a Docker secret and starts the agent as a global service. It first checks that the swarm has no agent service, found by the `tierplan.agent=true` label every install puts on it (so a stack-deployed `<stack>_tierplan-agent` counts) or by the name `tierplan-agent`: if one exists, it creates nothing, says so, and stops with an error (see [Reinstall an agent on a host that ran one](#reinstall-an-agent-on-a-host-that-ran-one)):

```sh
 if [ -n "$(docker service ls -q --filter label=tierplan.agent=true)" ] || docker service inspect tierplan-agent >/dev/null 2>&1; then \
   echo '…an agent service … exists already on this swarm, so nothing was created…' >&2; false; else \
 printf %s '<join token>' | docker secret create tierplan-agent-token-g1-<env> - && docker service create --name tierplan-agent \
   --mode global --constraint node.platform.os==linux \
   --secret source=tierplan-agent-token-g1-<env>,target=tierplan-agent-token,mode=0400 \
   --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
   --mount type=volume,src=tierplan-agent,dst=/var/lib/tierplan-agent \
   --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID \
   --update-parallelism 1 --update-delay 10s --update-failure-action rollback \
   --label tierplan.agent=true --container-label tierplan.agent=true \
   --env 'TIERPLAN_AGENT_URL=wss://tierplan.example.com/agent/connect' \
   [--env 'TIERPLAN_AGENT_PIN=sha256/...'] \
   --env 'TIERPLAN_AGENT_JOIN_TOKEN_FILE=/run/secrets/tierplan-agent-token' \
   ghcr.io/ianglennon/tierplan-agent:<version>; fi
```

(The dialog gives it as one line. The line breaks above are only for reading.)

| Part | What it does |
|------|--------------|
| `if [ -n "$(docker service ls -q --filter label=tierplan.agent=true)" ] …` | Creates nothing while an agent service exists on the swarm, whatever it is called, so a host is never left half installed and never gets a second agent on the same `tierplan-agent` volume. |
| `docker secret create tierplan-agent-token-g1-<env>` | Keeps the join token in a Docker secret instead of in the service definition. `g1` is the token's generation; every rotation creates the next name. `<env>` is the last 12 letters and digits of the environment's ID, so each environment has its own secret name and a secret left on the swarm by an earlier TierPlan does not stop a new install. The dialog shows the real name. |
| `--mode global`, `--constraint node.platform.os==linux` | One agent on every Linux node. A node you add to the swarm later enrols by itself: the service starts an agent there and the secret is already in place. |
| `--secret source=…,target=tierplan-agent-token,mode=0400` | Mounts the token at `/run/secrets/tierplan-agent-token`, readable by root only. |
| `--mount …docker.sock` | Gives the agent the Docker socket. This is root-equivalent on the host, which is why the agent is small, read-only and drops its privileges. |
| `--mount type=volume,src=tierplan-agent` | The agent's key, certificate, pins and the addresses it dials. It is what lets the agent keep its identity across restarts and updates. |
| `--read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID` | The agent's root file system is read-only and it has no Linux capabilities except the two it needs to drop from root to an unprivileged user at start. |
| `--update-parallelism 1 --update-delay 10s` | A rolling update changes one node at a time with a ten-second pause. |
| `--update-failure-action rollback` | When a new agent fails during an update (it stops, or it has not connected to TierPlan on its new version within about three minutes), swarm puts the service back on the image it ran before. Docker's default is to pause the update and leave it half done. |
| `--label` and `--container-label tierplan.agent=true` | How TierPlan finds the agent's service and containers, whatever the service is called. |
| `TIERPLAN_AGENT_URL` | Where to dial. |
| `TIERPLAN_AGENT_PIN` | Present only when TierPlan serves its own self-signed certificate: the pin that certificate is checked against. |
| `TIERPLAN_AGENT_JOIN_TOKEN_FILE` | The secret file the token is read from. |

**As a stack file.** The dialog's **Compose file** view gives the same service as a stack file. A stack file cannot create a secret from text, so its first line is the one-line command that creates the secret; run it first, then `docker stack deploy -c tierplan-agent.yml <stack>`. The service is then called `<stack>_tierplan-agent`, not `tierplan-agent`. The install command's check and the cleanup command find the agent service by its `tierplan.agent=true` label, so they work for it as they are. The rotate and update commands on this page name `tierplan-agent`, so change the name in them to match.

To see the agents on every node:

```sh
docker service ps tierplan-agent
docker service logs tierplan-agent
```

## Install on a standalone host

Run the command on the host:

```sh
 docker run -d --name tierplan-agent --restart unless-stopped \
   --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID --security-opt no-new-privileges \
   -v /var/run/docker.sock:/var/run/docker.sock -v tierplan-agent:/var/lib/tierplan-agent \
   --label tierplan.agent=true \
   -e 'TIERPLAN_AGENT_URL=wss://tierplan.example.com/agent/connect' \
   [-e 'TIERPLAN_AGENT_PIN=sha256/...'] \
   -e 'TIERPLAN_AGENT_JOIN_TOKEN=<join token>' \
   ghcr.io/ianglennon/tierplan-agent:<version>
```

The flags mean what they do on a swarm, with these differences:

- `--restart unless-stopped` brings the agent back after a reboot or a Docker restart.
- `--security-opt no-new-privileges` stops anything inside the container from gaining privileges.
- The join token is an environment variable here, so it stays visible in `docker inspect tierplan-agent` until you rotate the token (see below). Once the agent has enrolled the token is not needed again, so rotating it afterwards removes the exposure.

The **Compose file** view gives the same container for `docker compose -f tierplan-agent.yml up -d`.

TierPlan 0.4.0 and earlier also put `-v /proc/1/net/route:/host/route:ro` (on a swarm, `--mount type=bind,src=/proc/1/net/route,dst=/host/route,ro`) in these commands and files. Newer Linux kernels refuse that mount: delete it before you run them. See [An agent that will not start because of the mount](#an-agent-that-will-not-start-because-of-the-mount).

```sh
docker logs tierplan-agent
```

shows what the agent is doing.

## Rotate or disable the join token

Settings, Environments, the environment, **Join token**:

- **Show install command** generates a new token and shows its command. **The old command stops working at once.** Agents that are already enrolled keep working: they use their own key, not the token.
- **Disable token** lets no new host enrol until you generate a new token.

For a swarm that already has agents, **Show install command** gives one command that swaps the secret instead of the install command: Docker secrets cannot be edited, so it creates the next secret, points the service at it and removes the old one:

```sh
 A=$(docker service ls -q --filter label=tierplan.agent=true) || A=;
 [ -n "$A" ] || { docker service inspect tierplan-agent >/dev/null 2>&1 && A=tierplan-agent; };
 case "$A" in
   "") echo 'no agent service found (label tierplan.agent=true, or the name tierplan-agent), so nothing was changed' >&2; false;;
   *[!A-Za-z0-9_-]*) echo 'more than one service has the label tierplan.agent=true, so nothing was changed. Remove the extra one first' >&2; false;;
   *) OLD=$(docker service inspect -f '{{(index .Spec.TaskTemplate.ContainerSpec.Secrets 0).SecretName}}' "$A") \
        && printf %s '<new token>' | docker secret create tierplan-agent-token-g2-<env> - \
        && docker service update --secret-rm "$OLD" --secret-add source=tierplan-agent-token-g2-<env>,target=tierplan-agent-token,mode=0400 "$A" \
        && docker secret rm "$OLD";;
 esac
```

TierPlan shows this as one line; it is set out here to be read. It finds the agent service by its `tierplan.agent=true` label, so a service deployed from the stack file as `<stack>_tierplan-agent` is rotated too, and it falls back to the name `tierplan-agent` for a service made by hand without the label. When no service matches, or more than one carries the label, it says so and changes nothing: no secret is created, no service updated, no secret removed.

The old secret's name is read from the service, so this works on a swarm installed before secret names carried `<env>` (`tierplan-agent-token-g1`) too. The swarm agents restart one at a time and reconnect.

A standalone agent keeps the token in its container's environment. To remove it from `docker inspect`, rotate the token in TierPlan and recreate the container with the new command (the `tierplan-agent` volume keeps the agent's identity, so the environment keeps its history).

### Run enrolled agents without the join token

Once the agents have enrolled (the node list shows them connected) the join token can come off the host. An enrolled agent proves who it is with its own key, so it keeps running, restarting and updating as the same agent without it.

On a swarm, on a manager, take the secret and the variable that points to it off the service, then delete the secret. The secret's name is read from the service, so this works for either naming of the secret:

```sh
 S=$(docker service inspect -f '{{(index .Spec.TaskTemplate.ContainerSpec.Secrets 0).SecretName}}' tierplan-agent) \
   && docker service update --secret-rm "$S" --env-rm TIERPLAN_AGENT_JOIN_TOKEN_FILE tierplan-agent \
   && docker secret rm "$S"
```

On a standalone host, recreate the container with the same flags and the same `tierplan-agent` volume, but without the `TIERPLAN_AGENT_JOIN_TOKEN` line. The manual update command the node list shows is exactly that: see [Updating and removing agents by hand](agent-updates.md).

What an agent without the token cannot do:

- A node that joins the swarm later cannot enrol. Its agent stops with "no join token".
- An agent that was revoked and then unblocked, or whose certificate expired, cannot enrol again by itself.

To put the token back on a swarm, take a new token from **Show install command** and add it to the service. Do not use the rotate command for this: it reads the current secret from the service and fails when there is none. Use the secret name in the install command it shows (`tierplan-agent-token-g<N>-<env>`) for `<secret name>`:

```sh
 printf %s '<join token>' | docker secret create <secret name> - \
   && docker service update --secret-add source=<secret name>,target=tierplan-agent-token,mode=0400 --env-add TIERPLAN_AGENT_JOIN_TOKEN_FILE=/run/secrets/tierplan-agent-token tierplan-agent
```

## Host routes

The subnet picker can warn when a subnet you are about to choose overlaps a route on a host, such as your LAN or a VPN. **This check is off unless you turn it on.** No install command mounts anything for it, and without it the picker says it can't read that host's routes and skips that one check. Everything else works.

**What you are giving access to.** To turn it on you mount the host's `/proc/1/net` directory read-only. That directory holds more than the route table: the host's TCP, UDP and Unix sockets (the addresses it is talking to and the paths of local sockets), its ARP table (the machines near it) and its interface counters. TierPlan and its agent read only the `route` file in it, but the whole directory is inside the container. Mounting the file alone would be narrower, and newer Linux kernels refuse it (see [below](#an-agent-that-will-not-start-because-of-the-mount)).

The check needs two things: the mount at `/host/net`, and a variable that names the route file. The agent reads only IPv4 routes, at most 512 of them.

**Check first.** A host that refuses the mount does not start the container at all, so nothing is left to report it. Try it with a throwaway container on each host (on each node of a swarm):

```sh
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges --user 1000:1000 \
  -v /proc/1/net:/host/net:ro busybox head -n 3 /host/net/route
```

A header line and the host's routes mean the host can have the check. An error means it cannot: leave the check off.

**Swarm agents.** Run this on a manager. It changes the service in one update, one node at a time, and also removes the mount at `/host/route` that TierPlan 0.4.0 and earlier made:

```sh
docker service update --mount-rm /host/route \
  --mount-add type=bind,src=/proc/1/net,dst=/host/net,ro \
  --env-add TIERPLAN_AGENT_HOST_ROUTE_FILE=/host/net/route \
  tierplan-agent
```

A service installed from the stack file is called `<stack>_tierplan-agent`. `docker service ls --filter label=tierplan.agent=true` shows its name. Add the mount and the variable to the stack file as well, or the next `docker stack deploy` takes them away:

```yaml
    environment:
      TIERPLAN_AGENT_HOST_ROUTE_FILE: /host/net/route
    volumes:
      - /proc/1/net:/host/net:ro
```

**The way back**, if the agent does not start on a node, or to turn the check off:

```sh
docker service update --mount-rm /host/net --env-rm TIERPLAN_AGENT_HOST_ROUTE_FILE tierplan-agent
```

**Standalone agents.** The container has to be made again. Keep the old one, stopped, until the new one works. The first command saves its settings (**the two files hold secrets**) and lists what you have to give as flags, the second sets the old one aside:

```sh
(umask 077
 docker inspect tierplan-agent > tierplan-agent-inspect.json
 docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' tierplan-agent > tierplan-agent.env)
docker inspect -f 'image    {{.Config.Image}}
restart  {{.HostConfig.RestartPolicy.Name}}
ports    {{json .HostConfig.PortBindings}}
{{range .Mounts}}mount    {{or .Name .Source}} -> {{.Destination}}{{if not .RW}} (read-only){{end}}
{{end}}{{range .HostConfig.GroupAdd}}group    {{.}}
{{end}}{{range $name, $_ := .NetworkSettings.Networks}}network  {{$name}}
{{end}}{{range $key, $value := .Config.Labels}}label    {{$key}}={{$value}}
{{end}}' tierplan-agent
```

```sh
docker stop tierplan-agent && docker update --restart no tierplan-agent && docker rename tierplan-agent tierplan-agent-previous
```

The new one has the two extra flags. `--env-file` passes every variable the old one had, and the image and the state volume (the agent's identity) come from the old one. Add a flag for every other mount, network, group and label in your list ([as in these steps](upgrade.md#the-host-route-mount-remove-it-before-you-reboot)):

```sh
docker run -d --name tierplan-agent --restart unless-stopped \
  --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID --security-opt no-new-privileges \
  --env-file tierplan-agent.env \
  -v /proc/1/net:/host/net:ro -e TIERPLAN_AGENT_HOST_ROUTE_FILE=/host/net/route \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/tierplan-agent"}}{{or .Name .Source}}{{end}}{{end}}' tierplan-agent-previous)":/var/lib/tierplan-agent \
  --label tierplan.agent=true \
  "$(docker inspect -f '{{.Config.Image}}' tierplan-agent-previous)"
```

When `docker logs tierplan-agent` says it is connected:

```sh
docker rm tierplan-agent-previous
rm tierplan-agent-inspect.json tierplan-agent.env
```

**The way back**, if the new one does not start (only one of the two may run, they are one agent):

```sh
docker inspect tierplan-agent-previous > /dev/null && docker rm -f tierplan-agent && docker rename tierplan-agent-previous tierplan-agent \
  && docker update --restart unless-stopped tierplan-agent && docker start tierplan-agent
```

With a compose file, add the same `environment` line and `volumes` entry as above and run `docker compose -f tierplan-agent.yml up -d`; the way back is to remove them and run it again.

The update commands TierPlan shows do not include these two flags: add them again when you recreate a standalone agent by hand. A swarm `docker service update` keeps them, and so does an agent that updates itself.

**TierPlan's own host** has no agent. It reads the file from its own container. Make the container again as in [the server's steps](upgrade.md#the-host-route-mount-remove-it-before-you-reboot), with one more line in the `docker run`:

```sh
  -v /proc/1/net:/host/net:ro -e TIERPLAN_HOST_ROUTE_FILE=/host/net/route \
```

or add to its compose file and run `docker compose up -d`:

```yaml
    environment:
      TIERPLAN_HOST_ROUTE_FILE: /host/net/route
    volumes:
      - /proc/1/net:/host/net:ro
```

The way back is the same as for an agent: the kept container with `docker run`, or the two entries removed with compose.

**To turn it off later** on a standalone host or on TierPlan's own, make the container again the same way without the new line, and delete the `HOST_ROUTE_FILE` line from the saved `.env` file first. With compose, remove the two entries. On a swarm, use the command under **The way back** above.

**Hosts where it may not work.** Rootless Docker, a user-namespace remap (`userns-remap`), some SELinux or AppArmor profiles and Docker Desktop may refuse the mount or show an empty or different table (on Docker Desktop it is the virtual machine's). We have not tested these. The two differ: if Docker **refuses the mount**, the container does not start (use the check above and the way back); if the container starts and **the file cannot be read**, the agent reports that and the picker skips the check.

### An agent that will not start because of the mount

A container that bind-mounts `/proc/1/net/route` does not start on a newer Linux kernel. `docker run` and `docker start` fail with:

```text
error mounting "/proc/1/net/route" to rootfs at "/host/route": ... no such file or directory
```

and on a swarm each agent task on such a node fails with the same error (see `docker service ps --no-trunc tierplan-agent`).

The cause is a kernel change for [CVE-2026-99841](https://www.cve.org/CVERecord?id=CVE-2026-99841): the kernel now refuses a mount of anything below `/proc/<pid>/net`, on purpose ([the patch series](https://lwn.net/Articles/1102654/)). A newer kernel will not fix it, and distributions add the change to older kernel versions, so the version number does not tell you whether a host is affected. We saw it on the Ubuntu kernels 7.0.0-56 and 6.8.0-163, and the same error on a Raspberry Pi kernel, `6.18.65+rpt-rpi-v8`.

The fix is to remove the mount: see [The host route mount](upgrade.md#the-host-route-mount-remove-it-before-you-reboot). Mounting the directory `/proc/1/net`, as above, works on Ubuntu 7.0.0-56.

## Settings on the host: read-only, self-update and privileged services

These are set by whoever owns the host, in the agent's environment (`-e` on a standalone host, `--env` on a swarm service). TierPlan cannot change them.

| Variable | Default | What it does |
|----------|---------|--------------|
| `TIERPLAN_AGENT_READ_ONLY` | `false` | The agent refuses every Docker request that is not a `GET` or `HEAD`, whatever the allowlist says. The node list shows **Read-only (set on host)**. On a read-only host TierPlan can still list and read, but it cannot start, stop or remove anything, create networks or volumes, or open a shell. It can still ask the host's engine to check that a registry image is reachable (the distribution check), which is an outbound connection. |
| `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES` | `false` | On a swarm manager, let the agent forward service specs that give tasks host access (and, on every agent-managed host, container creates that give the container host access, see [Container creates and host access](#container-creates-and-host-access)): a bind of the Docker socket or of a host path outside `/srv`, `/mnt` and `/media`, an added capability, a lowered sandbox, the host network (see [Service specs and host access](#service-specs-and-host-access)), and volumes that mount the host or use a volume plugin. Set it only on a swarm where you accept that a compromised TierPlan could then run a privileged service on every node, which is root on every node. It takes `true` or `false` (the other spellings Go's boolean parser reads, such as `1`, also work); any other value, a typo like `yes` included, stops the agent at start and names the variable, so the restriction is never dropped by mistake. On managers it covers service writes, including the volumes they name; on every agent-managed host it also covers volume creates. The server's own host has no agent; set it on the agent of every host where you need host-folder or plugin volumes outside `/srv`, `/mnt` and `/media`. |
| `TIERPLAN_AGENT_SELF_UPDATE` | `true` | Whether the agent may update or uninstall itself when TierPlan asks. With `false` the node list gives you the update command to run by hand and removing the environment leaves the agent in place (see [Updates](#updates) and [Uninstall and manual cleanup](#uninstall-and-manual-cleanup)). |
| `TIERPLAN_AGENT_SCAN` | `on` | Whether TierPlan may scan images on this host for vulnerabilities. `off` refuses every scan and the agent reports scanning as disabled by the host. A read-only host (`TIERPLAN_AGENT_READ_ONLY=true`) counts as `off` unless you set `on` yourself, because a scan pulls an image and creates a volume and a container. Anything other than `on` or `off` stops the agent at start. See [Vulnerability scanning on this host](#vulnerability-scanning-on-this-host). |
| `TIERPLAN_AGENT_SCAN_MEMORY` | by host size | The most memory one scan may use, for example `1GiB`, from `256MiB` to `64GiB`. TierPlan can ask for less, never for more. |
| `TIERPLAN_AGENT_SCAN_CPUS` | by host size | The most CPU the scanner may use, in cores, from `0.1` to `256`, for example `1.5`. |
| `TIERPLAN_AGENT_SCAN_CONCURRENCY` | `1` | How many scans may run at once on this host, `1` to `4`. |
| `TIERPLAN_AGENT_SCAN_MAX_IMAGE` | `4GiB` (`2GiB` on a host with under 4 GB of RAM) | The largest image the agent will export for a scan, from `64MiB` to `64GiB`. A larger image is refused with `too_large`. |

Smaller settings, rarely needed: `TIERPLAN_AGENT_SOCKET` (default `/var/run/docker.sock`), `TIERPLAN_AGENT_STATE_DIR` (default `/var/lib/tierplan-agent`), `TIERPLAN_AGENT_DOCKER_GID` (the group of the socket, when it cannot be detected), `TIERPLAN_AGENT_BACKOFF_MIN` and `TIERPLAN_AGENT_BACKOFF_MAX` (reconnect delay, 1 s to 60 s by default), `TIERPLAN_AGENT_HOST_ROUTE_FILE` (default `/host/route`, the absolute path of the file the agent reads its host's IPv4 routes from; no install mounts one, see [Host routes](#host-routes)).

## Vulnerability scanning on this host

TierPlan can check the images on a host for known vulnerabilities. The agent does the work on the host, so the image never leaves it: only the report, a list of findings, goes back to TierPlan.

**What the agent creates.** On the first scan the agent starts one container, `tierplan-scanner`, from a scanner image that is pinned by digest. The container has no Docker socket and no network, a read-only root file system, no added capabilities and a memory and CPU limit. The agent exports the image from the host's engine and streams it in; it never unpacks a layer itself. The container is removed after 5 minutes without a scan and made again on the next one. A volume named `tierplan-scanner` holds the vulnerability database copy and the scanner's cache. It stays between scans, so a scan does not download the database again, and it is removed only when scanning is turned off for the environment in TierPlan or when the agent is uninstalled. Both carry the label `tierplan.role=scanner`. When it starts, the agent removes a scanner container (and a probe container, `tierplan-scanner-probe-…`) left by an earlier run; it keeps the volume. It and the uninstall go by the exact name and the label together, so an object of yours that only copies the label is never touched. See [Uninstall and manual cleanup](#uninstall-and-manual-cleanup) for removing them by hand.

**The limits, and who sets them.** The defaults follow the size of the host:

| Limit | Default |
|-------|---------|
| Memory for one scan | 25% of the host's memory, but not under 512 MiB (or half the host's memory, if that is less) and not over 2 GiB. A host with under 1 GiB of memory does not scan and reports `host_too_small`. |
| CPU | 25% of the host's cores, not under 0.5 and not over 2 cores |
| Scans at once | 1 |
| Largest image | 4 GiB, or 2 GiB on a host with under 3.5 GiB of memory (a board sold as 4 GB reports about 3.7 GiB and keeps 4 GiB) |
| Time for one scan | 10 minutes |

The container's memory is the memory for one scan times the number of scans at once. The values you set with `TIERPLAN_AGENT_SCAN_MEMORY`, `TIERPLAN_AGENT_SCAN_CPUS`, `TIERPLAN_AGENT_SCAN_CONCURRENCY` and `TIERPLAN_AGENT_SCAN_MAX_IMAGE` are ceilings, not overrides: the server can ask for a lower limit on one scan but can never raise one, and the agent also cuts a ceiling the host cannot give. The CPU limit is cut to the host's number of cores. The container's memory is cut to three quarters of the host's memory, first by lowering the memory for one scan and, when that would go below the default floor (512 MiB, or half the host's memory if that is less), by running fewer scans at once. Each cut is logged as a warning (`scan limits cut to fit the host`) the first time the agent reads the host's size. A lower limit the server asks for is never taken below 256 MiB of memory, 0.1 cores or a 64 MiB image (or the host's own value, if that is lower). The agent says what it applies in its start log (the line `scan policy on this host`) and in what it reports to TierPlan, so the UI shows it.

**Read-only hosts.** Scanning is off on a read-only host unless you set `TIERPLAN_AGENT_SCAN=on` yourself, because a scan pulls an image and creates a volume and a container. If you set it to `on`, the agent does those things for scans even though the read-only flag refuses them for everything else TierPlan asks. Set `TIERPLAN_AGENT_SCAN=off` on any host that must never create them. A read-only agent never removes Docker objects on its own or because TierPlan asked: it skips the start-up sweep of leftover scanner objects, and when scanning is turned off for the environment it ends the scans but leaves the `tierplan-scanner` container and volume in place and reports that it did not remove them. Remove them by hand with the commands in [Uninstall and manual cleanup](#uninstall-and-manual-cleanup) if you want them gone. (With `TIERPLAN_AGENT_SCAN=on`, the scans themselves still replace the scanner container and remove it after 5 idle minutes, as on any host.)

**The scanner image, and hosts with no internet.** Each agent release names the scanner image by digest, and the agent will use only that image: it pulls it on the first scan, and it refuses a local image that has a different digest (`scanner_digest_mismatch`). A host that cannot reach the registry has to get exactly that image by hand: `docker pull` it on another machine, then `docker save` and `docker load` it here. TierPlan does not send the image through the tunnel. When the pull fails, the scan reports `scanner_unavailable` and the error names the exact reference. A release build ignores `TIERPLAN_AGENT_SCANNER_IMAGE`; it is for development builds only, and the agent warns when it ignores it or when the reference has no digest.

**Raspberry Pi OS: turn on memory limits first.** Raspberry Pi OS starts its kernel with `cgroup_disable=memory`, so Docker cannot limit a container's memory, and `docker info` warns `No memory limit support`. The agent never runs the scanner without its memory limit, so on such a host every scan fails with `sandbox_mismatch` and TierPlan shows scanning on that host as unavailable. To turn memory limits on, add ` cgroup_enable=memory cgroup_memory=1` to the end of the single line in `/boot/firmware/cmdline.txt` (it must stay one line) and reboot. Afterwards `docker info` no longer prints the memory or swap limit warnings.

**Small boards.** These figures were sized on x86_64 hosts and checked on one small board: a Raspberry Pi 4 limited to 2 GB, with memory limits on as above. With the defaults (512 MiB and 1 CPU), a scan of `gcc:14` (2.1 GB) finished with a full report in three to three and a half minutes on two separate installs. The agent stayed connected, and an open shell and a log follow kept working throughout, though the shell once took a few seconds to answer. Other boards and larger images may behave differently, so on one, watch the first scans and set the ceilings yourself if you need to, or set `TIERPLAN_AGENT_SCAN=off`.

### How the vulnerability DB reaches this host

The scanner works offline, so it needs a vulnerability database in the `tierplan-scanner` volume. You do not copy one there. TierPlan keeps a mirror of the Trivy database on the server and sends it to each agent through the tunnel the agent already holds, so a host needs no route to the internet for it. Until a scan has a DB it reports `db_missing`.

**On the server.** TierPlan reads the database (schema 2, the one the pinned scanner reads) from `ghcr.io/aquasecurity/trivy-db`. If that registry cannot be reached it tries `mirror.gcr.io/aquasec/trivy-db`, then `public.ecr.aws/aquasecurity/trivy-db`. It checks every 6 hours by default, plus a random delay of up to 10 minutes so many servers do not ask at the same moment, and it checks only while scanning is on for at least one environment. A check first asks the registry for the manifest with a HEAD request, which does not count against a registry's pull limit, and downloads the database only when the build is new. A registry that lags behind the others by a build is never taken as newer than the build in use. Before a download replaces the copy in use, TierPlan checks the layer's digest against the manifest, its layout (one layer holding `trivy.db` and `metadata.json` and nothing else), its size, its schema, that its build time is newer than the copy in use, and the structure of the database file. The check that fails is named in the status, and the previous copy stays in use. The copy lives under `/data/vulndb`. It is not signed upstream; see the [threat model](threat-model.md) for what that means.

**From the server to a host.** When the mirror gets a new build it offers it to every connected agent whose environment has scanning on, each after a random delay of up to 15 minutes so a large swarm does not all start at once. An agent that holds no database yet, as when scanning has just been turned on, is offered it straight away, because it cannot scan until it has one. The database travels on its own stream inside the existing tunnel: there is no second connection and nothing for you to open. It is paced. The sender measures the round trip of the tunnel while it sends, speeds up while the link is quiet, backs off when it gets slower, and never goes above the ceiling you set (4 MiB a second for each transfer by default). While someone has a shell or a log follow open on that agent, it drops to a trickle of 256 KiB a second, so the shell stays quick. At most 2 agents are sent the database at once by default. A transfer that is cut off resumes from the byte the agent already has, without sending the start again. An agent that already holds the build named in the offer is sent nothing, so restarting an agent costs no transfer.

**On the host.** The agent receives the database into the scanner container, which has no network, and checks it again there: the digest, the layout, the schema, that the build is newer than the copy it holds, and the bolt pages of the file. The size band is a server-side check only; the agent caps the unpacked file at 8 GiB. A database that fails any check is deleted and never replaces the one in use. The agent swaps a new database in only between scans, never under a running one, and it keeps the old copy until the new one is in place, so a crash in the middle of a swap leaves a working database. A sync that is under way is cancelled when scanning is turned off or the agent stops.

**What it costs.** Each promotion sends about 143.5 MiB to each agent and writes about 1.86 GiB on that host. Every new build goes to every agent, with no minimum gap between builds, so if each check at the default interval of 6 hours finds a new build, that is about 574 MiB sent and 7.45 GiB written a day per agent. The check interval is the lever: raise it to send less. The ceiling and the number of agents sent at once limit how fast a promotion reaches the hosts, not how many bytes it costs.

**The settings.** The instance admin sets four values through the API. There is no settings screen for them in this release.

| Setting | Default | Range | What it does |
|---------|---------|-------|--------------|
| Check interval | 6 hours | 1 hour to 7 days | How often the server asks upstream for a new build. |
| Transfer ceiling | 4 MiB/s | 1 to 32 MiB/s | The most the server sends to one agent. Up to the number of agents at once are sent the database together, so the total can be that many times this. |
| Agents at once | 2 | 1 to 8 | How many agents are sent the database at the same time. |
| Upstream | empty | one repository | Replaces the three built-in registries. Give a registry host and a path with no tag and no digest, for example `registry.example.com/mirror/trivy-db`. The tag is the schema number. If the registry asks for a sign-in, add an instance credential for its host under **Registries** first (see [registries.md](registries.md)): the mirror uses it, with its certificate authority if you gave one. |

`GET /api/settings/vulns/db` shows the settings, the repositories tried, and for each schema the digest in use, when it was built upstream, its age, when it was last checked and when the next check is due, and the last error.

`PATCH /api/settings/vulns/db` changes the settings it names and leaves the others alone.

`POST /api/settings/vulns/db/refresh` (refresh now) checks at once, whether or not any environment has scanning on.

`GET /api/env/{envId}/vulns/db` shows, for each agent in an environment, whether it holds a database, its build time and age, and its sync state: current, queued, syncing with the bytes sent, failed with a code, or retrying with the time of the next try. The first three routes need the instance admin; the last needs read access to the environment.

**The bell.** An instance admin sees a warning when the mirror's database is 3 days old and an error at 7 days, measured from the build time and not from the download, and a warning when the mirror has never been filled while scanning is on. People who can read an environment see a warning when an agent in it holds a database 3 days or more behind the mirror's, or none while the mirror has one, and an error at 7 days. These items only inform. They never stop a scan or any other action.

**A server with no route to a registry.** TierPlan has no way to import a database by hand in this release. A server that can reach none of the three registries keeps the last copy it has (or none), shows `fetch_failed` in the status and the stale item in the bell, and agents get nothing new. Give it a route, or point the upstream setting at a registry it can reach that holds the database under the same repository and schema tag.

**When it starts.** The server pushes the database only once scanning is turned on for an environment, and it downloads only while scanning is on somewhere, so an install that never scans downloads and stores nothing. Until then, `make scanner-db-seed` from a checkout still places a database by hand for development: see the Makefile for `SCANNER_DB_DIR` and `SCANNER_IMAGE`. With no `SCANNER_DB_DIR` it copies the small fixture DB the test suite uses, which knows only a handful of vulnerabilities: enough to try the feature, not to judge a real image.

**Sync error codes.** A mirror or sync that fails is shown with one of these codes, in the settings status and in the environment's agent list.

| Code | What it means | What to do |
|------|---------------|------------|
| `fetch_failed` | The server could not read the database from the registry. | Check that the server can reach a registry in the list, the credential for the upstream and its certificate authority. |
| `digest_mismatch` | The bytes received are not the layer the manifest named. They are discarded and sent again once from the start. | Usually a damaged transfer. If it repeats, check for a proxy that rewrites traffic. |
| `truncated` | The layer ended before its stated size. | It is fetched again at the next check. |
| `bad_layout` | The layer is not a Trivy database layer. | Check the upstream setting names a Trivy database repository. |
| `size_out_of_band` | The database is far smaller or larger than a real one. | Check the upstream setting. |
| `wrong_schema` | The database's schema is not the one the scanner reads. | Check the upstream tag is the schema number the scanner reads. |
| `older_build` | The build offered is older than the one already held. Nothing changes. | None. |
| `bad_db_file` | The unpacked database file failed its structural check. | It is fetched again at the next check. |
| `signature_invalid` | Reserved for a future signed database. | None today. |
| `no_space` | The volume of the host has too little free space for the database. | Free space on the host's Docker data directory. |
| `busy` | A sync is already running on this agent. | None. It is tried again. |
| `insecure_session` | The agent has not verified TierPlan's certificate, so it refuses a database. | See [TIERPLAN_AGENT_PIN](#a-proxy-with-its-own-certificate-tierplan_agent_pin). |
| `invalid_offer` | The offer the agent received is malformed. | Update the agent and the server to the same release. |
| `scanner_unavailable` | The agent cannot run its scanner container, for example the pinned image is not on the host. | See "The scanner image, and hosts with no internet" above. |
| `disabled_by_host` | The host's owner has scanning off, or the agent is read-only. | Set `TIERPLAN_AGENT_SCAN=on` if the host should scan. |
| `stopped` | The sync ended because the agent or the server was stopping. | None. It is tried again. |
| `install_failed` | The database could not be put in place for a reason no other code names. | Read the agent's log. It is retried with a growing delay. |
| `protocol` | An unexpected message or a chunk at the wrong place. | Update the agent and the server to the same release. |

A failed sync is retried with a growing delay. One bad host does not stop the others.

## A proxy with its own certificate: TIERPLAN_AGENT_PIN

Agents use `wss://` only. The agent checks TierPlan's certificate in one of these ways and never skips the check:

1. **A certificate from a public CA** (Let's Encrypt, a commercial CA): nothing to configure.
2. **TierPlan's own self-signed certificate** (the default): the install command carries `TIERPLAN_AGENT_PIN`, the pin of TierPlan's key. The key is made once, is kept in the database and in every backup, and is never replaced by a re-signing, so the pin does not change, even across a restore onto a new host.
3. **A proxy with a certificate of its own CA** (a corporate CA, Caddy's internal CA, a self-signed certificate on the proxy): TierPlan cannot know that certificate. The pin in the command, if there is one, is TierPlan's own, which the proxy does not present, so the agent answers `tls_untrusted`. Add the proxy's pin to `TIERPLAN_AGENT_PIN`, separated by a comma from any pin already there.

A pin is `sha256/` and the base64 SHA-256 of a certificate's public key (its SPKI). Compute it from the certificate file:

```sh
openssl x509 -in cert.pem -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64
```

Put `sha256/` in front of the result and give it to the agent:

```sh
# standalone host: add before the image name
-e 'TIERPLAN_AGENT_PIN=sha256/<pin>'
# swarm: add to the service
docker service update --env-add 'TIERPLAN_AGENT_PIN=sha256/<pin>' tierplan-agent
```

Which certificate to pin:

- **The proxy's own certificate**, when it is a self-signed one: the agent accepts the server whose key matches.
- **A certificate authority that signed the proxy's certificate**, so a renewal of the proxy's leaf does not strand the agents. The agent accepts it only if the certificate the proxy presents really chains to the pinned authority for the address it dialled, and only certificates the proxy **sends** can be pinned. A proxy usually sends its leaf and its intermediate, not the root, so pin the **intermediate**. Caddy's internal CA works this way: pin `intermediate.crt` from `/data/caddy/pki/authorities/local/`, not `root.crt`.
- Several pins can be given, separated by commas, for the move from one certificate to the next.

A pin only adds trust. A certificate that a public CA signed is still accepted. A wrong pin and an unknown CA are refused with `tls_untrusted` and the agent's log shows the pin of the certificate it saw, so you can compare it with the one you meant:

```sh
docker logs tierplan-agent        # standalone
docker service logs tierplan-agent   # swarm
```

If the agent connects by an IP address (for example the proxy's address on a Docker network, because a host cannot resolve container names), the certificate must list that IP as a subject alternative name.

There is no switch that turns the check off, and none should be added to get around a certificate problem: fix the certificate or add its pin.

## Change TierPlan's agent address

Agents dial the agent URL (`TIERPLAN_AGENT_URL`, or the public URL when it is not set) with `/agent/connect` added. TierPlan accepts an agent only when the host and port it dialled are the current ones. A change of path only (for example a new base path) keeps them.

When you change the address in Settings, General:

- Every agent that is connected over `wss://` is sent the new address over its tunnel straight away, keeps its current connection, and dials the new address from its next connection. An `http` agent URL is refused, so there is no such move.
- Agents that are offline are not told. The confirmation counts the offline ones.
- From then on TierPlan refuses any agent that dials a different host or port, with `auth_rejected` and the audit reason `audience`. There is no fallback period. The agent keeps the previous address in its list for 30 days, but that helps only if you change the address back.

To get a refused agent back, either change the address back in Settings (the agent reconnects by itself), or start it again with the new address on its existing `tierplan-agent` volume, so it keeps its identity and needs no join token:

```sh
# swarm, on a manager
docker service update --env-add 'TIERPLAN_AGENT_URL=wss://<new address>/agent/connect' tierplan-agent
# standalone: remove the container, then run it again with the same flags and the same tierplan-agent volume,
# the new TIERPLAN_AGENT_URL and no join token (see "Run enrolled agents without the join token")
docker rm -f tierplan-agent
```

Show install command also works, but it makes a new join token and stops the old command, because it is a rotation. See [Run enrolled agents without the join token](#run-enrolled-agents-without-the-join-token) for how an enrolled agent starts without one.

The agent notices that `TIERPLAN_AGENT_URL` differs from the one it last started with and dials the new address first, also when it followed an earlier address change and was offline for a later one. An agent that last ran a version before this one notices from its first start on this version.

## Troubleshooting

Start with the agent's own log. It says what it tried and why it stopped, in one line per event, and it never prints the join token:

```sh
docker logs tierplan-agent               # standalone host
docker service logs tierplan-agent       # swarm, every node (add --tail 50, or look at one node with docker service ps)
```

TierPlan shows the same reason on the environment, in the overview's tooltip, in the environment's Connection card, and in the bell. Each reason has a code:

| Code | What it means | What to do |
|------|---------------|------------|
| `agent_offline` | The agent on a node is not connected. | Check that it is running (`docker ps` on a standalone host, `docker service ps tierplan-agent` on a swarm) and look at its log. It reconnects by itself when it can reach TierPlan. |
| `tls_untrusted` | The agent does not trust TierPlan's certificate. | Use a certificate from a public CA, or give the agent the pin: see [TIERPLAN_AGENT_PIN](#a-proxy-with-its-own-certificate-tierplan_agent_pin). With TierPlan's own certificate, reinstall with the command from Show install command, which carries the pin. |
| `auth_rejected` | TierPlan rejected the agent's credentials: a wrong, replaced or disabled join token, or an unknown agent. Every token problem looks like this to the agent, on purpose. It is also what an agent gets when it dials an address that is no longer TierPlan's agent URL, because it was offline when the address changed. | For a token problem, generate a new join token and reinstall the agent with the new command. The audit log entry's reason tells which it was: `audience` means the address, and [Change TierPlan's agent address](#change-tierplans-agent-address) says how to get the agent back. An enrolled agent that has a join token it has no record of being accepted with (you reinstalled it with the new install command, for example after TierPlan was reinstalled or restored to an empty data directory, or its identity was enrolled by an older agent, which kept no such record) sets its identity aside and enrols with that token. If TierPlan accepts the enrolment the agent is back within about a minute and drops the old identity; if TierPlan refuses it too, as it does for an address or proxy fault, the agent takes its identity back, so this refusal never costs it the identity. A token TierPlan refused that way is not tried again with the same identity, also after a restart (the agent keeps a hash of it, `tried-token.json`, next to its identity); start the agent with another join token, for example a newly generated one, to have it try that. An enrolment that failed for another reason (a blocked host, a busy server) is tried again a minute later. With the token on record it keeps its identity and keeps waiting. |
| `cert_expired` | The agent's certificate expired before it could renew (the host was off or cut off for a month). | Reinstall the agent with a fresh join token. It enrols again with a new certificate. While it can reach TierPlan an agent renews by itself, two thirds of the way through the certificate's life. |
| `revoked` | An admin revoked the node. | Remove the agent from the host. To let it back in, see [Revoke, unblock and enrol again](#revoke-unblock-and-enrol-again). |
| `blocked` | The node is blocked from enrolling. | Unblock it in Settings, Environments, in the nodes list. |
| `version_incompatible` | The agent and TierPlan are too far apart in version. | Update the agent by hand; the node list shows the command. See [Updates](#updates). |
| `clock_skew` | The node's clock is more than five minutes from TierPlan's. | Sync the host's clock (NTP). |
| `timeout` | The node stopped answering. | Check the network between the host and TierPlan. The agent reconnects by itself. |
| `not_a_manager` | Only worker nodes are connected, so TierPlan cannot read cluster data. | Check the agent on a manager node and that the manager is running. |
| `no_quorum` | The swarm has lost quorum. | Bring a manager back online. Node-local data keeps working. |
| `cluster_changed` | The agents now report a different swarm (it was re-initialised, or the host joined another one). TierPlan refused them and changed nothing. | Adopt the new cluster to keep the environment, or remove it. |
| `engine_unreachable` | The agent cannot reach Docker. | Check that `/var/run/docker.sock` is mounted into the agent and that the Docker daemon is running. |
| `unsupported_engine` | Docker on the node is older than Engine 24. | Upgrade Docker on that node. Its data is left out until then. |
| `agent_policy_denied` | The agent refused a request because it is not on its allowlist, or the host is set read-only. | The refusal is recorded in the audit log. If you did not expect it, check the TierPlan server and the agent's settings. |
| `agent_host_policy` | An agent refused a service spec that gives tasks host access (a manager's agent; this includes a mount of a named volume with a host path or a volume plugin) a container create that gives the container host access (any agent) or a volume create that mounts the host or names a volume plugin (any agent), because its owner did not set `TIERPLAN_AGENT_ALLOW_PRIVILEGED_SERVICES=true`. | Remove the host access from the service or the volume, or set the variable on that host's agent if you accept what it allows. |

An agent that is refused when it first connects also gets one of these. They appear in the waiting panel while you install, with the address the attempt came from, and in the audit log as `agent.enrol_refused`:

| Refusal | What it means | What to do |
|---------|---------------|------------|
| `duplicate_environment` | The host already belongs to another environment. | Open that environment, or remove it first, then enrol again. |
| `type_mismatch` | A swarm manager used a standalone environment's command, or the other way round. | Add the host as its own environment. |
| `host_mismatch` | A standalone environment already manages a different host. | Add this host as its own environment. |
| `host_already_connected` | The host already has an agent in this environment that is connected now: a second agent container or service on the host (for example a leftover `docker run` agent next to the global service, or an install command run again with another container name or volume), or a **VM cloned from the host**, which shares its Docker engine ID. TierPlan refuses the new agent rather than replacing the connected one, so two agents on one host never replace each other. | Remove the duplicate agent from the host. For a cloned VM, on the clone first remove the copied agent and its `tierplan-agent` volume (a swarm node leaves the swarm first), then give Docker a new engine ID, then install the agent fresh: see [Cloned machines and the engine ID](#cloned-machines-and-the-engine-id). The refused agent does not stop: it tries again once a minute and enrols by itself once the other agent is gone. An agent that was only stopping (its connection had not ended yet) is gone within about a minute, and no action is needed. |
| `node_not_in_swarm` | The swarm node the agent reports is not in the node list that TierPlan read from a manager in the last two minutes. Before it refuses, TierPlan reads the list again once when it is at least 5 seconds old, so a node that just joined the swarm is usually accepted at its first try; otherwise it is not in the list until the next read (about every 15 seconds while a manager is connected). Or the node was removed from the swarm with `docker node rm`. | Nothing for a node that just joined: the agent backs off, tries again and enrols by itself within about a minute. An agent from TierPlan 0.1.1 on never stops for this refusal, not even at its first enrolment. An older agent does not know this code, so TierPlan tells it `rate_limited` with a wait of 15 seconds instead, which it also retries without stopping; the waiting panel then shows `rate_limited`, and the audit log keeps the reason `node_not_in_swarm`. A node that was removed from the swarm must join it again, or its agent must be removed from the host. |
| `hostname_mismatch` | The host name the agent reports is not a valid DNS name: it must be made of labels of letters, digits and hyphens (RFC 1123), so a name with an underscore, a space or a non-ASCII character is refused. Or, on a swarm with a node list read in the last two minutes, it is not the host name the swarm lists for the agent's node (compared without regard to letter case or to one trailing dot), after TierPlan reads the list again once when it is at least 5 seconds old. | Rename the host to a valid name that is the one `docker node ls` shows for it, and restart Docker and the agent. A host renamed a moment ago enrols at a retry, once TierPlan has read the new name. An agent from TierPlan 0.3.0 on backs off and keeps running. An agent older than 0.3.0 does not know this code, and neither can a non-release (dev) agent build, whose version cannot be compared, so TierPlan tells both `rate_limited` with a wait of 15 seconds instead, which they also retry without stopping; the waiting panel then shows `rate_limited`. The audit log keeps the reason `hostname_invalid` (not a valid name) or `hostname_not_node` (not the node's name) in every case. |
| `insecure_transport` (agent log: HTTP 403 "did not arrive over TLS") | The agent's connection reached TierPlan without TLS. This is almost always a reverse proxy that talks plain HTTP to TierPlan, because TierPlan serves HTTPS only and does not take `X-Forwarded-Proto` as proof of TLS. | Point the proxy at TierPlan's `https://` port (HTTPS upstream) as described in [Running TierPlan behind a reverse proxy](reverse-proxy.md). |
| `rate_limited` | Too many connection attempts from one address, too many handshakes at once, or more than 16 handshakes at once from one address (an IPv6 /64 counts as one address). | The agent waits as long as TierPlan asks and tries again. |
| `internal_error` | TierPlan failed while handling a valid request. | The agent retries. Look at TierPlan's log. |

A few things that are not codes:

- **The environment stays "Waiting for the first agent" and no refusal is listed.** The agent never reached TierPlan's handshake. Look at the agent's log: a DNS problem (see the next item) or a routing problem, a proxy that does not pass the upgrade (TierPlan warns in the bell: "WebSocket connections are failing"), or an `insecure_transport` refusal that has no environment to show it under.
- **The agent cannot resolve TierPlan's host name, but the host can.** The agent runs on Docker's default bridge (the install commands set no network). Containers there get the host's `resolv.conf` without its loopback servers. When the host lists only loopback resolvers (Pi-hole, dnsmasq or unbound on `127.0.0.1`, or a Docker that itself runs in a container), nothing is left and Docker silently uses `8.8.8.8` and `8.8.4.4`, which cannot resolve LAN names. (systemd-resolved's `127.0.0.53` is handled: Docker reads `/run/systemd/resolve/resolv.conf` instead.) To tell: the agent's log shows a lookup failing "on 8.8.8.8:53", and the Docker daemon's log says "No non-localhost DNS nameservers are left in resolv.conf. Using default external servers". The agent image has no shell, so read the file on the host that `docker inspect -f '{{.ResolvConfPath}}' tierplan-agent` names. Fixes: on a standalone host, run the agent again with `--dns <your DNS server>`; on a swarm, `docker service update --dns-add <your DNS server> tierplan-agent`; or set `"dns": ["<your DNS server>"]` in `/etc/docker/daemon.json` and restart Docker; or give the agent an IP address as TierPlan's URL (with a certificate that lists that IP).
- **The agent stops at start and its log says `TIERPLAN_AGENT_URL` must start with `wss://`.** The address starts with `ws://` and not `wss://`, and the agent never dials it. Reinstall with the command from **Show install command**, which uses `wss://` and carries TierPlan's pin.
- **The agent exits and Docker restarts it again and again.** It exits on a refusal and Docker's restart policy brings it back after a longer pause each time, up to about a minute. Fix the cause in the table; the loop stops by itself.
- **An update or an uninstall answers `insecure_session`.** Both are accepted only on a session that checked TierPlan's certificate. An agent whose certificate check could not complete does not connect at all, so this is rare now: look for `tls_untrusted` in the agent's log first.
- **The agent cannot reach Docker** (the socket is not mounted, Docker is stopped, or the socket file is left over from a Docker that is no longer running). The agent cannot say anything to TierPlan before it has read its engine, so the environment stays pending with no reason of its own, and after two minutes the waiting panel adds the line that points you to the agent's log. The log says "the Docker engine did not answer on its socket"; start Docker, or mount `/var/run/docker.sock` into the agent, and it connects by itself.

## Cloned machines and the engine ID

TierPlan recognises a host by its Docker **engine ID**, which Docker keeps in the file `engine-id` in its data root (by default `/var/lib/docker/engine-id`; Engine 24 to 29 all store it there, and its content is the ID `docker info` prints). A virtual machine cloned from another one **shares that ID**, so TierPlan sees the clone as the same host. It refuses the clone as `duplicate_environment` (the host already belongs to an environment), as `host_mismatch` (a standalone environment manages one host), or as `host_already_connected` while the original's agent is connected. In a swarm the clone also shares the node ID.

TierPlan cannot tell a clone from a second agent container on the same host, because both report the same engine ID, so the refusal names both causes.

Work on the clone in this order: first take away the agent it copied from the original, then give its Docker engine a new ID, then install the agent fresh. The order matters. The copied `tierplan-agent` volume holds the original's key and certificate, so the copied agent connects as the original, from the wrong host, whenever it runs; a standalone agent starts with Docker (`--restart unless-stopped`), so it would be back the moment Docker starts again. If you can, keep the clone off the network until the copied agent is gone.

The engine ID is changed by deleting only the `engine-id` file, with Docker stopped; Docker makes a new one when it starts, and nothing else in the data root is touched. The data root is where `docker info --format '{{.DockerRootDir}}'` points.

**A standalone host:**

```sh
# 1. With Docker running: remove the copied agent and its volume
docker rm -f tierplan-agent && docker volume rm tierplan-agent
# 2. Give the engine a new ID
ROOT=$(docker info --format '{{.DockerRootDir}}')   # by default /var/lib/docker
sudo systemctl stop docker.socket docker
sudo rm "$ROOT/engine-id"
sudo systemctl start docker
docker info --format '{{.ID}}'                       # a new ID, not the original's
```

3. **Add the clone as its own environment** and install the agent with that environment's command. One standalone environment manages one host, so the clone cannot enrol into the original's environment (`host_mismatch`).

**A swarm node.** The clone also shares the original's swarm node ID and swarm state, and its agent is a task of the global agent service, which the swarm would start again on the clone. Do not remove the agent service: it runs the agent of every node. Take the clone out of the swarm first:

```sh
# 1. With Docker running: leave the swarm, then remove any agent container left and the copied volume
docker swarm leave --force
for c in $(docker ps -aq --filter label=tierplan.agent=true); do docker rm -f "$c"; done
docker volume rm tierplan-agent
# 2. Give the engine a new ID, as for a standalone host
ROOT=$(docker info --format '{{.DockerRootDir}}')
sudo systemctl stop docker.socket docker
sudo rm "$ROOT/engine-id"
sudo systemctl start docker
docker info --format '{{.ID}}'
# 3. Join the swarm again, with the command `docker swarm join-token worker` (or manager) prints on a manager
docker swarm join --token <token> <manager address>:2377
```

The global agent service then starts a fresh agent on the clone, with a new volume, and it enrols with the join token secret of the service as a node of the swarm's environment. A swarm whose agents run without the join token (see [Run enrolled agents without the join token](#run-enrolled-agents-without-the-join-token)) needs the token put back first. The agent containers are found by the `tierplan.agent=true` label, because a swarm task's container is not called `tierplan-agent`.

## Who can manage an environment's agents

An **Admin** of an environment, and an instance admin, can rename it, switch its automatic agent updates, update agents, revoke, block and unblock its nodes and adopt a changed cluster. Those actions live under `/api/env/{envId}/...`, so an Admin of environment A is told nothing about environment B: it answers `404`, as if B did not exist. An Admin sees Settings with only the Environments tab, listing the environments they administer, and on each page the General, Connection, Nodes and agents and Agent updates cards.

Adding an environment, removing one, showing or rotating its join token and folding the local host into a swarm stay with instance admins. An Admin does not see the Join token, Local host or Remove environment cards. The full list is in [Permissions](permissions.md).

## Revoke, unblock and enrol again

Settings, Environments, the environment, the nodes list, **Actions, Revoke node**:

- The node is disconnected at once and its certificate is rejected for good. An admin revoke also **blocks** the node: it cannot enrol again until you unblock it. It is a good time to rotate the join token if the host may be compromised.
- **Unblock node** lets the host enrol again. The agent that was revoked is not revived. If it still has its join token (a standalone agent keeps it in its environment, a swarm agent in its secret), it discards its old identity and enrols again by itself, within about a minute, as a **new** entry. If it does not have the token, install the agent on the host again.
- A node that leaves a swarm (`docker node rm`) is revoked automatically after two checks, without a block, so it can enrol again if it comes back.
- An agent whose identity turns up on another swarm node than the one it enrolled on is revoked automatically with the reason `node_changed`, without a block. This is checked on every hello of a swarm agent: the node ID the agent reports must be the one it enrolled on, and a hello that is in an active swarm with a different node ID revokes the agent at once. A hello that says the node is in no swarm, or is in an active swarm with an empty node ID, is first refused with a short wait that the agent retries on, and the agent stays enrolled with nothing in the audit log; only a second such hello in a row, within 5 minutes of the first, revokes it; a first that is older than that is forgotten, and the next such hello is a new first. It happens when an agent's state volume is copied to another host (a restored backup, a cloned machine), and it revokes the identity on the original host as well. A restart of Docker does not cause it: a hello sent while the engine is down or the swarm is still coming back is not checked, and the next one is. The agent is answered `revoked`, the same answer as for an admin revoke, so it needs no update to handle it: it drops that identity and enrols again with its join token (a swarm agent keeps it in its secret), as a **new** entry, through the node and host name checks of enrolment. The nodes list shows the old entry as revoked with the reason `node_changed`, and the audit log has an `agent.auto_revoked` entry for it, tagged `security` in its details, with the node ID it enrolled on (`stored_node`) and the one the hello reported (`reported_node`). A swarm agent enrolled before TierPlan stored node IDs is bound to its node on its first hello that a recent node list confirms. Adopting a changed cluster clears the node IDs of the environment's active swarm agents, because a re-initialised swarm gives every node a new ID, so their first hello after the adopt is not revoked. Each is bound to its new node the same way, at a hello a recent node list confirms, and from then on the check applies again. The `environment.cluster_adopted` audit entry counts the agents cleared as `agents_unbound`.
- Every retire of an agent row (an admin revoke, an enrolment that replaces an older row, the reaper's duplicate and left-swarm retires, a removed node, a node change seen on a hello, and an environment's removal) writes an audit entry tagged security in its details (the tag detail is `security`). In the audit log, the **Category** filter set to **Security** lists them.
- After TierPlan is reinstalled, or restored to an empty data directory, it no longer knows the agents' identities and refuses them `auth_rejected`. Remove the old agent from each host, keeping its volume, as in [Reinstall an agent on a host that ran one](#reinstall-an-agent-on-a-host-that-ran-one), then run the new install command. Each agent then starts with the new join token on its old `tierplan-agent` volume, sets aside the identity TierPlan no longer accepts and enrols with the new token by itself within about a minute; once TierPlan accepts the enrolment the old identity is deleted. If the enrolment is refused the agent takes its old identity back; it tries the same token again a minute later only when the refusal was not `auth_rejected`, and a token refused `auth_rejected` is not tried again with that identity until the agent is started with another one. An agent started with the join token it has on record keeps its identity and keeps waiting, because that token cannot fix it. When an agent enrols again into the same environment from the same host, TierPlan retires the host's earlier agent entry (revoked with the reason `replaced`, without a block), so the node list does not show the host twice. It does that only while the earlier agent is not connected; while it is, the new enrolment is refused `host_already_connected` and the earlier agent is left alone.
- The host name the agent reports is checked next, in every environment and after the identity checks: it must be a valid DNS name of RFC 1123 labels (letters, digits and hyphens, each label 1 to 63 characters and not starting or ending with a hyphen, at most 253 characters in all). The whole name the agent reports is checked, before it is cut to the 64 characters TierPlan stores, so a longer valid name is accepted and shown cut. A name with an underscore, a space or a control character is refused `hostname_mismatch` (audit reason `hostname_invalid`) and nothing is written. Several agents that share one host name are allowed; the node ID and the engine ID tell them apart.
- On a swarm, TierPlan also checks the node the enrolling agent reports against the node list of a manager (the one it already reads every 15 seconds), because the node ID is only the agent's own claim:
  - A list read in the last two minutes that holds the node: the agent enrols and the node's earlier offline entry is retired as above.
  - A list read in the last two minutes that does not hold the node: TierPlan reads the list again once if it is at least 5 seconds old, and when the node is still missing the enrolment is refused `node_not_in_swarm`, and nothing is written. That refusal passes by itself, so the agent backs off and tries again, and never stops for it; a node that just joined the swarm enrols at a retry after the next read of the list. An agent older than 0.1.1 is refused `rate_limited` instead (see the table above), because it would stop at its first enrolment on a code it does not know.
  - No list that fresh (the first agent of a swarm, or no manager has answered for two minutes), or a list that does not name the manager that answered it (TierPlan believes such a list for nothing, as the reaper does not): the agent is accepted and the audit row says `node_check=unverified`, but no earlier entry is retired at that moment. TierPlan retires the node's older offline entry (reason `replaced`, audit detail `source=node_list`) at the first node list that shows the node while the new agent is connected. If the new agent is gone by then (for example a stray duplicate that enrolled and was removed), nothing is retired, so the agent that is really on the node keeps its entry. A connected agent is never retired.
  - A node the list holds is then also checked by host name, after the node ID: the name the agent reports must equal the host name the list gives that node, without regard to letter case. TierPlan reads the list again once first when it is at least 5 seconds old, so a host renamed since the last read passes at a retry. A name that still differs is refused `hostname_mismatch` (audit reason `hostname_not_node`), and nothing is written. With no list that fresh only the format rule above applies. An agent older than 0.3.0, and a non-release (dev) agent build, whose version cannot be compared, are refused `rate_limited` with a wait of 15 seconds instead (see the table above).
  - A standalone host is checked by its engine ID only.

### Reinstall an agent on a host that ran one

An install command creates the agent under fixed service and container names, so it cannot run on a host that still runs an agent. On a swarm the install command checks for an existing agent service first (by its `tierplan.agent=true` label, so a stack-deployed one counts, or by the name `tierplan-agent`), creates nothing when there is one, and prints that the old agent has to go first. On a standalone host `docker run --name tierplan-agent` refuses an existing container. Nothing is half installed, but nothing runs. The join token secret no longer gets in the way: its name carries a slice of the environment's ID, so a secret left over from an earlier install, or from another environment, has a different name. Before you run a new install command on such a host, after TierPlan was reinstalled, after the environment was removed without **Also uninstall the agent from the hosts**, or to move the host to another environment, remove the old agent first and **keep its `tierplan-agent` volume**:

```sh
# swarm, on a manager: the agent service is found by its label, whatever it is called (tierplan-agent, or
# <stack>_tierplan-agent from the stack file), and its secret names are read from it, so any generation and either naming works;
# only its tierplan-agent-token-g* secrets are removed, and the status is not zero when a removal failed
if L=$(docker service ls -q --filter label=tierplan.agent=true); then rc=0; [ -n "$L" ] || echo 'no agent service (label tierplan.agent=true) on this swarm' >&2; else rc=1; fi
for v in $L; do
  S=$(docker service inspect -f '{{range .Spec.TaskTemplate.ContainerSpec.Secrets}}{{.SecretName}} {{end}}' "$v") && docker service rm "$v" || { rc=1; continue; }
  for s in $S; do case $s in tierplan-agent-token-g*) docker secret rm "$s" || rc=1;; esac; done
done; [ "$rc" = 0 ]

# standalone host
docker rm -f tierplan-agent
```

Then run the new install command. The agent starts on its old volume with the new join token and enrols again by itself, as described above; if TierPlan refuses the token it still has its old identity. Do not run `docker volume rm tierplan-agent` for this: the volume is what lets the agent come back by itself and keep its address list and pins. A join token secret that an earlier install left behind after its service was removed does no harm to the new install, but it still holds that install's join token, and the cleanup command cannot find it, because it reads the names from a service. Rotation does not leave one behind: the rotate command removes the secret it replaces. To remove every join token secret that no service uses any more, run on a manager:

```sh
for s in $(docker secret ls --format '{{.Name}}'); do case $s in tierplan-agent-token-g*) docker secret rm "$s";; esac; done
```

Docker refuses to remove a secret a service still uses and prints an error for it, so the running agent service keeps its secret.

## Updates

TierPlan updates agents itself after a server upgrade, within a compatibility window (the agent's minor version is the server's or the one before), unless you switch it off for the environment or the host sets `TIERPLAN_AGENT_SELF_UPDATE=false`. A swarm updates one node at a time through a manager; a standalone host updates through a short-lived helper container and keeps its identity. After an update of TierPlan started with the button, the agents follow the proxies and virtual IPs, up to two environments at a time ([What else gets updated](upgrade.md#what-else-gets-updated)). The whole story, including what to do when an update does not finish, is in [Updating and removing agents by hand](agent-updates.md).

Good to know about an update:

- A swarm rolls with Docker's own rolling update, and the service says what happens when a new agent fails: it stops, or it has not connected to TierPlan on its new version within about three minutes (the image's health check). A new install sets the failure action to `rollback`, and the agent's own update sets it too: swarm then puts the service back on the image it ran before, and there is nothing to type.
- A service made before 0.5.0 has Docker's default, which is to **pause**, not to roll back. This holds until its first update by a 0.5.0 agent, so the update to 0.5.0 itself can still pause: if that image is broken, the first node's agent stops, the update pauses, and the other nodes keep the old agent. TierPlan shows the node as disconnected, and after fifteen minutes lists "the agent never came back on the new version". [A swarm update that paused](agent-updates.md#a-swarm-update-that-paused) says how to put the service back, and how to give an existing service the failure action of a new install.
- A standalone update that cannot start the new agent leaves the old one running. The node list says "Docker refused the update" and the agent's log says why.

**Changing the swarm's task history limit needs an up-to-date agent on a manager.** The janitor's Janitor page can read and change how many finished tasks per slot the swarm keeps (its task history limit, [janitor.md](janitor.md#the-swarm-task-history-limit)). Reading it works through any agent. Changing it is a `POST /swarm/update`, a call an agent forwards only from the version that introduced it, so an agent from before that answers that its policy does not allow it, and the page says "Update the agent on a manager to change this limit." Update the agents (above) and try again. The agent still never lets the server rotate a join token or the unlock key, or change anything about the swarm except that one number.

Update and uninstall work only over a verified `wss://` session.

### The health check

The agent image has a health check. An agent is healthy once **this version** of it has connected to TierPlan from this host, and it stays healthy while TierPlan is away. Docker runs the check every 5 seconds. A start has 3 minutes before a failure counts, and 3 failures in a row then make the container unhealthy. It is what lets a swarm stop at the first node when a new agent runs but cannot connect, and put the old one back.

It has two prices:

- **A first install that cannot reach TierPlan is restarted by swarm every few minutes.** The agent never becomes healthy, so swarm replaces it, again and again, until it can connect. Its log says why it cannot. On a standalone host Docker restarts nothing for this: the container reads unhealthy and keeps trying.
- **If TierPlan is away for longer than 3 minutes while it updates an environment's agents, swarm rolls that environment back.** The new agents cannot connect, so they do not become healthy. Once TierPlan is back, choose **Try again** on the progress page.

To read the state, on the host or on a node:

```sh
docker ps --filter label=tierplan.agent=true                      # (health: starting), (healthy) or (unhealthy)
docker inspect -f '{{.State.Health.Status}}' tierplan-agent       # a standalone host
```

If you give a swarm's agent service `--no-healthcheck`, or a health check of your own, swarm no longer waits for a new agent to connect. You give up the automatic way back: an agent that runs and cannot connect can then be rolled out to every node. A standalone host does not depend on the check for this: the helper that updates the agent waits itself for the new one to connect, and puts the old one back when it does not.

## Uninstall and manual cleanup

Removing an environment (Settings, Environments, the environment, **Remove environment**) revokes its agents and disables its token. Tick **Also uninstall the agent from the hosts** to have the agents that are online remove themselves: the service, its secret and the `tierplan-agent` volume on a swarm, the container and the volume on a standalone host. A swarm installed from a stack file leaves the stack's network behind (`<stack>_default`); remove it with `docker network rm`. Removal waits up to thirty seconds for the agents to answer, so a proxy in front of TierPlan must allow a response that takes that long.

Uninstalling an agent also removes the scanner on that node: the `tierplan-scanner` container and the `tierplan-scanner` volume, which holds its copy of the vulnerability database. Each node's agent removes its own node's. Only objects with those names that also carry the `tierplan.role=scanner` label are removed (and a `tierplan-scanner-probe-…` container a stopped agent left, which would hold the volume). A removal that fails is logged by the agent with the object's name and does not stop the uninstall; the manual commands below remove what is left. A host that never scanned has no scanner objects, which is not an error.

Containers, images, volumes and networks of your own are never touched.

For an agent that was offline, or when you did not tick the box, run on each host:

Swarm, on a manager (the environment's **Manual cleanup command** shows it; it finds the agent service by its `tierplan.agent=true` label, so it also removes a stack-deployed `<stack>_tierplan-agent`, and it reads the secret names from the service, so it works for any generation and for installs made with either naming of the secret; like the agent's own uninstall it removes only the `tierplan-agent-token-g*` secrets, so another secret you attached to the service is kept; it ends with a non-zero status when any removal failed), then on every node that ran the agent:

```sh
if L=$(docker service ls -q --filter label=tierplan.agent=true); then rc=0; [ -n "$L" ] || echo 'no agent service (label tierplan.agent=true) on this swarm' >&2; else rc=1; fi
for v in $L; do
  S=$(docker service inspect -f '{{range .Spec.TaskTemplate.ContainerSpec.Secrets}}{{.SecretName}} {{end}}' "$v") && docker service rm "$v" || { rc=1; continue; }
  for s in $S; do case $s in tierplan-agent-token-g*) docker secret rm "$s" || rc=1;; esac; done
done; [ "$rc" = 0 ]
rc=0; docker volume rm tierplan-agent || rc=1
C=$(docker ps -aq --filter label=tierplan.role=scanner --filter 'name=^/?tierplan-scanner$') || rc=1
for c in $C; do docker rm -f "$c" || rc=1; done
V=$(docker volume ls -q --filter label=tierplan.role=scanner --filter 'name=^tierplan-scanner$') || rc=1
for v in $V; do docker volume rm "$v" || rc=1; done; [ "$rc" = 0 ]
```

The last lines remove the scanner's container and then its volume (`tierplan-scanner`), by the exact name and the label together, and fail if a removal fails. Standalone host:

```sh
docker rm -f tierplan-agent && docker volume rm tierplan-agent; rc=$?
C=$(docker ps -aq --filter label=tierplan.role=scanner --filter 'name=^/?tierplan-scanner$') || rc=1
for c in $C; do docker rm -f "$c" || rc=1; done
V=$(docker volume ls -q --filter label=tierplan.role=scanner --filter 'name=^tierplan-scanner$') || rc=1
for v in $V; do docker volume rm "$v" || rc=1; done; [ "$rc" = 0 ]
```

A stack-file install can also be removed with `docker stack rm <stack>`; then remove the stack's network and the `tierplan-agent` volume if they are left behind.
