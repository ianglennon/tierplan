# Running TierPlan inside a swarm

TierPlan can run as a service in a Docker Swarm, on a manager node or on a worker node. This page gives a stack file you can deploy as it is, and the steps that come after: adding the swarm to TierPlan, then telling TierPlan that the node it runs on is part of that swarm.

- [Before you start](#before-you-start)
- [The stack file](#the-stack-file)
  - [TierPlan's own ingress route (optional)](#tierplans-own-ingress-route-optional)
- [Deploy](#deploy)
- [Add the swarm](#add-the-swarm)
- [Fold this host into the swarm](#fold-this-host-into-the-swarm)
- [Fold a host that has ingress set up](#fold-a-host-that-has-ingress-set-up)
- [What each node role gives](#what-each-node-role-gives)
- [What not to do](#what-not-to-do)

## Before you start

- **Run one replica, on one node.** TierPlan keeps its data in SQLite, which has one writer, and its data sits in a volume on one node.
- **The socket mount is root-equivalent.** TierPlan, and every admin who signs in to it, gets the control of that node that root has. See [docs/threat-model.md](threat-model.md).
- **TierPlan does not deploy itself.** You deploy the stack by hand, on a manager, with `docker stack deploy -c tierplan.yml tierplan`. Of that stack it updates only its own service, and only when an instance admin clicks for it in **Settings > About**: see [One-click updates and readiness](upgrade.md#one-click-updates-and-readiness).

## The stack file

Save this as `tierplan.yml`, and replace `NODE-HOSTNAME` with the host name of the node TierPlan should live on (`docker node ls` shows it):

```yaml
services:
  tierplan:
    image: ghcr.io/ianglennon/tierplan:0.4
    ports:
      - target: 7480
        published: 7480
        mode: host
    volumes:
      - tierplan-data:/data
      - /var/run/docker.sock:/var/run/docker.sock
    stop_grace_period: 30s
    deploy:
      replicas: 1
      placement:
        constraints:
          - node.hostname == NODE-HOSTNAME
      update_config:
        order: stop-first
        parallelism: 1
      restart_policy:
        condition: any

volumes:
  tierplan-data:
```

What each part is for:

| Line | Why it is there |
|------|-----------------|
| `image: ghcr.io/ianglennon/tierplan:0.4` | An `X.Y` tag, which follows the patch releases of one minor line. There is no `:latest` tag while TierPlan is 0.x. |
| `replicas: 1` | TierPlan keeps its data in SQLite, which has one writer. Two replicas would fight over one database. Never raise this number. |
| `update_config.order: stop-first` | When the service is updated, the old task stops before the new one starts. With `start-first` two TierPlans would run on the same data for a moment. |
| `tierplan-data:/data` | A named volume holds the database and the encryption key. A named volume lives on one node, so it also ties TierPlan to that node. |
| `node.hostname == NODE-HOSTNAME` | Pins the service to the node that holds the volume. To use a node label instead, run `docker node update --label-add tierplan=true NODE-HOSTNAME` and write `node.labels.tierplan == true`. |
| `/var/run/docker.sock` | The socket of the node. It gives TierPlan the same control of that node as root has, so read [docs/threat-model.md](threat-model.md) first. |
| `mode: host` on the port | The port is opened on the node itself instead of on the swarm's routing mesh. TierPlan then sees the real address of each client, which its sign-in limit needs, and agent connections do not pass through the mesh. |
| `stop_grace_period: 30s` | Gives TierPlan time to close its database cleanly when the task stops. |
| `restart_policy.condition: any` | Swarm starts the task again whenever it stops. |

### TierPlan's own ingress route (optional)

Skip this part unless you use TierPlan's managed ingress in this swarm and want it to serve TierPlan itself on a host name, or TierPlan's own Let's Encrypt certificate uses HTTP-01 (see the end of this part). [TierPlan's own route](ingress.md#tierplans-own-route) in the ingress guide says what the route does.

The proxies reach TierPlan over a network of its own, `tierplan-self`, which TierPlan makes when you turn the route on. TierPlan can't put its own service on that network: an update would stop the task that asked for it. You add these lines to `tierplan.yml` instead: the `networks:` entry goes under the `tierplan` service, and the `networks:` block at the top level, beside `volumes:`.

```yaml
services:
  tierplan:
    networks:
      - tierplan-self
networks:
  tierplan-self:
    external: true
```

A service with a `networks:` entry leaves the stack's default network. The service in the stack file above has no `networks:` entry yet, so it is on that default network now. If the service already has a `networks:` entry, or something else in the stack talks to TierPlan over the default network, list those networks as well (`- default` for the default one). TierPlan's own port is published in host mode, so direct access on 7480 does not need any of these networks.

The order matters, because a stack deploy fails when an external network it names does not exist:

1. Turn the route on in TierPlan first. TierPlan makes the `tierplan-self` network, and the route waits in the state "Not attached" (`self_not_attached`). The card shows the same lines.
2. Then add the lines and run `docker stack deploy -c tierplan.yml tierplan` again on a manager. The task restarts, as for an update, and the route starts serving.
3. To stop, turn the route off first. While TierPlan's service is still on `tierplan-self`, the network stays. Then take the lines out and deploy again before any other deploy of the stack, so the stack file never names a network that is gone. A later pass removes the network. If the switch-off review says the network stays because the port-80 carve-out uses it, keep the lines.

If you switch ingress off while TierPlan is still on `tierplan-self`, the network also stays. Take the lines out, deploy, then remove the network on a manager with `docker network rm tierplan-self`.

If TierPlan runs as a service you made with `docker service create`, not from a stack file, run this on a manager instead, with your service's name in place of `tierplan`:

```sh
docker service update --network-add tierplan-self tierplan
```

Do not use the command for a service deployed from a stack file: the next `docker stack deploy` takes the network off again.

**TierPlan's own certificate with HTTP-01, before ingress is on.** The ingress proxies take port 80 on every node, so when TierPlan's own Let's Encrypt certificate uses HTTP-01, the ingress sends only the `/.well-known/acme-challenge/` requests for TierPlan's own host names to TierPlan, over `tierplan-self`. Ingress is refused (`ingress_http01_conflict`) until TierPlan's service is on that network, and TierPlan only makes the network once ingress is on. So make the network yourself first, on a manager, with the labels that tell TierPlan it is its own:

```sh
docker network create --driver overlay --label tierplan.component=ingress --label tierplan.ingress.role=self tierplan-self
```

Then add the lines above, deploy again, and turn ingress on. TierPlan takes the network over as its own when ingress is switched on. Do not add `--attachable`. A network called `tierplan-self` without both labels, or one that is attachable or is not a swarm overlay, is not TierPlan's: it is never used (`self_network_foreign`, with the reason in the log). The other way is to switch TierPlan's own certificate to DNS-01 (see [https.md](https.md)), which does not need port 80 or these lines.

## Deploy

1. Save the stack file above as `tierplan.yml` and set `NODE-HOSTNAME` to the node TierPlan should run on. It can be a manager or a worker.
2. On a manager, run:

   ```sh
   docker stack deploy -c tierplan.yml tierplan
   docker service ps tierplan_tierplan
   ```

3. Open `https://NODE-HOSTNAME:7480` and claim the new instance, as in [First run](../README.md#first-run). The setup token is in the service log: `docker service logs tierplan_tierplan`.

The stack is called `tierplan` here, so the service is `tierplan_tierplan`. To update TierPlan later by hand, change the tag in the file and run the same `docker stack deploy` command again. The old task stops first, then the new one starts, on the same volume. Take a backup first: the steps are in [Upgrade a swarm stack](upgrade.md#upgrade-a-swarm-stack). On a manager you can also use the button, a [one-click update](upgrade.md#one-click-updates-and-readiness), which saves a copy of the database itself and goes back if the new version does not start properly.

While TierPlan restarts it cannot answer, and the swarm holds traffic back from the new task until the task's health check passes. The TierPlan image asks its health check every second while it starts. On Docker Engine 25 and later, TierPlan's own route and the direct address answer again about a second after TierPlan is ready. Engine 24 ignores that setting of the image, so there the swarm can keep holding traffic back until the first health probe, which comes 30 seconds after the task starts. The stack file needs no setting for this.

## Add the swarm

A swarm node is not managed as a separate "Local" host. On a swarm node, setup and **Settings** show **Add this swarm** where a standalone host shows **Manage this host**.

1. Choose **Add this swarm**. It opens the install dialog for a swarm, with the agent's swarm command: a global service, one agent on every node.
2. Run that command on a **manager** of the swarm. A worker cannot create services.
3. The page watches for the agent and opens the environment when it connects. See [Install on a swarm](agent.md#install-on-a-swarm) for what each flag does.

TierPlan refuses to add the socket of a swarm node as an environment of its own, through the API as well as in the screen. That is what keeps every stack from being listed twice, once for the swarm and once for the node. The one exception is a node that is already folded into a swarm environment: adding it again is how you undo a fold by hand.

## Fold this host into the swarm

Once the swarm environment lists the node TierPlan runs on, its settings page shows the **Local host** card. Choose **Fold into** the swarm.

- TierPlan reaches this node through the socket from now on, instead of through an agent.
- The agent the global service runs on this node keeps running as a standby. TierPlan does not use it. It is not revoked and not removed, because the service would only start it again.
- Nothing changes on the host, and the fold is recorded in the audit log.

**An install that lists every stack twice** (a Local environment next to the swarm) is fixed the same way, by hand: open the swarm environment's settings and fold the local host from the Local host card. This works on a worker node as well as on a manager.

**Folding an existing Local environment removes it, and everything stored under it:** its stacks, Git repositories, registry logins, janitor settings and the other records that hang off it. The dialog shows the counts and asks you to confirm. Running containers are not touched: only TierPlan's records go. If the Local environment has ingress set up, read the next section first.

## Fold a host that has ingress set up

A fold is refused while the Local environment holds ingress domains, reserved names, host names or routes, or has ingress turned on. Folding deletes the Local environment, and these would go with it. (An ingress setting that is off and only carries a version counter does not block the fold.) The refusal names what exists.

Do it in this order:

1. List the Local environment's ingress domains and reserved names through the API, and write them down.
2. Delete them, and turn ingress off for the Local environment.
3. Fold the local host into the swarm.
4. Register the same domains and reserved names on the swarm environment, and turn ingress on there.

## What each node role gives

| TierPlan runs on | Node-local calls (containers, logs, exec, janitor on this node) | Cluster calls (services, nodes, secrets, configs, networks) |
|------------------|-----------------------------------------------------------------|-------------------------------------------------------------|
| A manager | Through the socket | Through the socket, and also through the manager agents |
| A worker | Through the socket | Through the manager agents. A worker's socket cannot answer them |

A promotion or a demotion of the node is picked up on the next probe. You do not fold again.

On a manager the button in **Settings > About** updates TierPlan in one click, where its service has 1 replica, a placement constraint that keeps it on its node and its data on that node: see [What a one-click update needs](upgrade.md#what-a-one-click-update-needs). On a worker it does not, since only a manager can update a service: you upgrade it by hand. There TierPlan cannot read its own service either, so **Settings > About** cannot say all of what it would need.

## What not to do

TierPlan refuses some of this by itself, on its pages and in its API:

- **Its own stack.** TierPlan refuses to deploy, roll back, start, stop or remove the stack it runs in, from a page, the API, a webhook or a git repository. It does not update the images of that stack as a whole either, and the stack can't be adopted.
- **Its own service.** TierPlan refuses every change of its own service: edit, scale, force update, roll back, removal and image update, one by one or in bulk. The image updates on its other pages leave this service out by themselves. The button in **Settings > About** is the one way TierPlan changes it.
- **A rotation.** A rotation of a secret or a config leaves TierPlan's own service out. The other services move to the new one, and the old one stays, since TierPlan still uses it: point it at the new one by hand, in your stack file or with `docker service update`.

Reading is never refused: the logs, the details, the stack's draft and its git settings stay open. The other services of your stack can still be scaled, force updated and rolled back. A stop, restart or removal of TierPlan's container is not refused either: it asks you to type the container's name. Where TierPlan does not know its own container, it refuses none of this.

**The `docker` command on a node refuses none of this.** Keep to these there, and in TierPlan where it does not refuse by itself:

- **Never drain, update or remove TierPlan's own node from TierPlan.** TierPlan does not refuse this, and it stops the thing that is asking. Change the node with `docker node`, and the service with `docker stack deploy`, by hand.
- **Do not deploy the stack while an update runs.** A change of the service in the middle ends the update as failed, and TierPlan does not write over what you deployed. See [While the update runs](upgrade.md#while-the-update-runs).
- **After a one-click update, correct the image line before the next deploy.** TierPlan never changes `tierplan.yml`. Where the file names an older version, a later `docker stack deploy` starts that version, which refuses a database that the newer one has migrated. See [When your file names an older version](upgrade.md#when-your-file-names-an-older-version).
- **Do not run `docker service rollback` for TierPlan**, during an update or after one. Swarm knows nothing of the database, and a rollback can start the older version on the new database. See [What it does not do](upgrade.md#what-it-does-not-do).
- **Do not set `update_config.order: start-first`.** A deploy that changes the image then cannot take the data lock while the old task holds it. A `healthcheck:` of your own in the file is worth a look too: it wins over the image's, and a short start period there can end an update that needs longer. See [The health check and your file](upgrade.md#the-health-check-and-your-file).
- **Keep the data on a volume of this node only.** The button is not offered for a network volume such as NFS or CIFS, or for a volume of another driver than `local`. See [What a one-click update needs](upgrade.md#what-a-one-click-update-needs).
- **Never run more than one replica.** SQLite has one writer.
- **Never point agents at an ingress hostname.** An agent connection that goes through the routing mesh or a router in front of TierPlan can be dropped or re-routed. Agents dial the address in `TIERPLAN_AGENT_URL`, which should name the node (or a name that goes straight to it), on the published port.
- If the node leaves the swarm, TierPlan shows it as degraded with the reason. It does not unfold it for you.
