# Updating and removing agents by hand

TierPlan updates the agents of an environment itself when that is switched on for the
environment and the host owner allows it. This page is for the other cases: the header
bell says "{n} agents need a manual update", an update failed, or an update was
interrupted.

Switching automatic updates, updating one agent and updating every agent that is behind
need **Admin** on the environment (`environments.configure`), as do instance admins. The
requests go to `PATCH /api/env/{envId}`, `POST /api/env/{envId}/agents/{agentId}/update` and
`POST /api/env/{envId}/update-agents`.

## When an update is manual

The bell lists an agent here when it is older than the server and TierPlan cannot update it:

- Auto-update is off for the environment, or the host owner set
  `TIERPLAN_AGENT_SELF_UPDATE=false` on the agent.
- The agent is outside the compatibility window of this server, or too old to understand
  the update message.
- The agent's connection is not verified. Update and uninstall are accepted only on a
  session that checked TierPlan's certificate, and an agent on any other session answers
  `insecure_session`. Agents connect over `wss://` only, so this is rare: an agent that
  cannot verify the certificate does not connect at all.
- The last update did not finish (the node list says why: the new agent never connected,
  or it rolled back to the old version).

The node list under Settings, Environments shows the one-line command for each such agent.

**After an update of TierPlan.** The update dialog and the progress page name the agents that TierPlan
cannot update in that update, each with why: "Its agent is too many versions away for TierPlan to
update it", "Its agent is too old to update itself" or "Self-update is turned off on this host". Run
their commands after TierPlan itself has been updated, not before.

While an update of TierPlan runs or is stopped, **Update agent** and **Update all agents** wait for
their turn: they are refused (`409 agent_update_waits`) until the proxies and virtual IPs of every
environment are done and the turn of those agents has come. See
[What else gets updated](upgrade.md#what-else-gets-updated).

## Updating by hand

On a swarm, from a manager:

```sh
A=$(docker service ls -q --filter label=tierplan.agent=true) || A=
[ -n "$A" ] || { docker service inspect tierplan-agent >/dev/null 2>&1 && A=tierplan-agent; }
case "$A" in
  "") echo 'no agent service found (label tierplan.agent=true, or the name tierplan-agent), so nothing was changed' >&2; false;;
  *[!A-Za-z0-9_-]*) echo 'more than one service has the label tierplan.agent=true, so nothing was changed. Remove the extra one first' >&2; false;;
  *) docker service update --image ghcr.io/ianglennon/tierplan-agent:<version> "$A";;
esac
```

The node list shows this as one line. It finds the agent service by its `tierplan.agent=true` label, so a service deployed from the stack file as `<stack>_tierplan-agent` is updated too, and it falls back to the name `tierplan-agent`. When none or several match, it says so and changes nothing.

On a standalone host, the node list gives the full command. It pulls the image, removes the
old container and starts a new one with the same flags. The agent's state volume holds its
identity, so no join token is needed. If you turned on the [host route check](agent.md#host-routes), add its mount and variable to that command. TierPlan 0.4.0 and earlier put `-v /proc/1/net/route:/host/route:ro` in the command: [delete it](upgrade.md#the-host-route-mount-remove-it-before-you-reboot).

A standalone self-update pulls the new image anonymously, so an agent image in a private
registry has to be pulled by hand first.

## A swarm update that paused

A swarm rolls the agent service one node at a time and waits for each new agent to become healthy,
which it does once it has connected to TierPlan on its new version (the
[health check](agent.md#the-health-check)). When the first one does not, the service's failure action
says what happens. Which one you have depends on the install:

- **`rollback`:** swarm puts the service back on the image it ran before, by itself. Every install from
  0.5.0 on has it, and an older one once an agent of 0.5.0 or newer has updated it, or once you have
  set it.
- **`pause`,** Docker's default: swarm stops and leaves the swarm half updated. Services made before
  0.5.0 have it until then. The update to 0.5.0 itself is made by the old agent, which changes only
  the image, so it can still pause.

To see which one you have, and how the last update ended, on a manager (`<stack>_tierplan-agent` for
an install from the stack file, here and below):

```sh
docker service inspect -f '{{.Spec.UpdateConfig.FailureAction}}' tierplan-agent
docker service inspect -f '{{if .UpdateStatus}}{{.UpdateStatus.State}}{{end}}' tierplan-agent
docker service ps tierplan-agent --no-trunc      # a failed task says why
```

In both cases the node list shows the node as disconnected while its new agent fails, and after
fifteen minutes the agent that was asked to start the update shows "the agent never came back on the
new version". During an update of TierPlan, look at the progress page first: TierPlan reports the
failed part there, and puts a paused service back itself
([When an update stops](upgrade.md#when-an-update-stops)).

To give an existing service the failure action of a new install, so that the next update rolls back:

```sh
docker service update --update-failure-action rollback tierplan-agent
docker service update --update-failure-action rollback <stack>_tierplan-agent
```

For an install from the stack file, also add `failure_action: rollback` under `update_config` in your
file, or your next `docker stack deploy` takes it away again.

### A service that rolled back by itself

The state reads `rollback_completed` and every node runs the version it had. There is nothing to put
back. Find the cause with `docker service ps`. While the update of TierPlan is stopped, choose
**Try again** on the progress page: **Update agent** is refused until you have decided about the
part. Otherwise update again with **Update agent** in the node list. Do not run
`docker service rollback` now: after an automatic rollback there is nothing for it to go back to, and
Docker answers that the service "does not have a previous spec".

### A service that paused

The state reads `paused`. Put the service back on the version the agents had, with the line for your
install, on a manager:

```sh
docker service update --image 'ghcr.io/ianglennon/tierplan-agent:<version>' 'tierplan-agent'
docker service update --image 'ghcr.io/ianglennon/tierplan-agent:<version>' '<stack>_tierplan-agent'
```

This works in every state of an update. While the update is paused, and only then, Docker's own
command does the same without the version:

```sh
docker service rollback tierplan-agent
docker service rollback <stack>_tierplan-agent
```

The agent on the failed node returns within a minute.

## Recovering an interrupted standalone update

A standalone update renames the running agent to `tierplan-agent-old`, stops it, creates the
new one under the old name, and removes the old one when the new one has connected. If the
host reboots or the helper container is killed in the middle, the old agent can be left
renamed and stopped. On that host:

```sh
docker rm -f tierplan-agent        # only if a new one exists but never connected
docker rename tierplan-agent-old tierplan-agent
docker start tierplan-agent
```

A leftover `tierplan-agent-old` also stops the next update: its rename would fail. If an
update succeeded but the old container could not be removed, the agent log says so. Remove
it with:

```sh
docker rm -f tierplan-agent-old
```

## Removing an agent by hand

Removing an environment can uninstall its agents when they are online. For a host that was
offline, or when you chose not to, run the commands from the environment's "Manual cleanup
command" section on each host.

On a swarm (the command finds the agent service by its `tierplan.agent=true` label, so it also
removes a stack-deployed `<stack>_tierplan-agent`, and reads the secret names from the service, so
it works for any generation of the join token and for installs made with either naming of the
secret; like the agent's own uninstall it removes only the `tierplan-agent-token-g*` secrets, so
another secret attached to the service is kept; it ends with a non-zero status when any removal
failed):

```sh
if L=$(docker service ls -q --filter label=tierplan.agent=true); then rc=0; [ -n "$L" ] || echo 'no agent service (label tierplan.agent=true) on this swarm' >&2; else rc=1; fi
for v in $L; do
  S=$(docker service inspect -f '{{range .Spec.TaskTemplate.ContainerSpec.Secrets}}{{.SecretName}} {{end}}' "$v") && docker service rm "$v" || { rc=1; continue; }
  for s in $S; do case $s in tierplan-agent-token-g*) docker secret rm "$s" || rc=1;; esac; done
done; [ "$rc" = 0 ]
rc=0; docker volume rm tierplan-agent || rc=1   # on every node that ran the agent
C=$(docker ps -aq --filter label=tierplan.role=scanner --filter 'name=^/?tierplan-scanner$') || rc=1
for c in $C; do docker rm -f "$c" || rc=1; done
V=$(docker volume ls -q --filter label=tierplan.role=scanner --filter 'name=^tierplan-scanner$') || rc=1
for v in $V; do docker volume rm "$v" || rc=1; done; [ "$rc" = 0 ]
```

The last lines also remove the scanner's container and volume on the node, by the exact name and the label together.

On a standalone host:

```sh
docker rm -f tierplan-agent && docker volume rm tierplan-agent; rc=$?
C=$(docker ps -aq --filter label=tierplan.role=scanner --filter 'name=^/?tierplan-scanner$') || rc=1
for c in $C; do docker rm -f "$c" || rc=1; done
V=$(docker volume ls -q --filter label=tierplan.role=scanner --filter 'name=^tierplan-scanner$') || rc=1
for v in $V; do docker volume rm "$v" || rc=1; done; [ "$rc" = 0 ]
```

An agent installed from the stack file runs as `<stack>_tierplan-agent`. The command above
finds it by its label; `docker stack rm <stack>` also removes it. Remove the stack's network
and the `tierplan-agent` volume if they are left behind.
