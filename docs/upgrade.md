# Upgrading TierPlan

Upgrading TierPlan means replacing the container with one from a newer image and keeping the
same `/data` volume. Your users, environments, agents, settings and audit history all live in
that volume, so they carry over. This page covers `docker run`, compose, a swarm stack and a swarm
service made by hand, what TierPlan does when it starts on an older database, and how to go back.
TierPlan never upgrades itself: you run the steps.

TierPlan is on 0.x versions, so a minor release can change behaviour. Read the release notes of
the version you are moving to before you upgrade, and pin an `X.Y` tag (for example `0.4`)
rather than a floating tag.

## How TierPlan was installed

The steps depend on how TierPlan was installed. **Settings > About** says which of these is yours,
under **How TierPlan was installed**:

| Install | About says TierPlan | Steps |
| --- | --- | --- |
| `docker run` | runs as a single container | [Upgrade with docker run](#upgrade-with-docker-run) |
| compose | runs in a Docker Compose project | [Upgrade with compose](#upgrade-with-compose) |
| a stack | runs as a swarm service from a stack | [Upgrade a swarm stack](#upgrade-a-swarm-stack) |
| a hand-made swarm service | runs as a swarm service that isn't part of a stack | [Upgrade a swarm service made by hand](#upgrade-a-swarm-service-made-by-hand) |
| one TierPlan cannot see | is unmanaged, or couldn't read how it was installed | the section for the way you started it |

While a newer release is on offer, About also shows the steps with your own names and the verified
digest filled in. This page holds the general form, with the names of the documented install
(`tierplan`). Use your own where they differ.

### Which image to name

- **The tag form**, `ghcr.io/ianglennon/tierplan:0.4`, follows the patch releases of one minor line.
  The steps below use it, and you change it only for a new minor version.
- **The digest form**, `ghcr.io/ianglennon/tierplan:X.Y.Z@sha256:DIGEST`, is exactly what TierPlan
  verified, and About shows it with the digest filled in. It never moves, so you have to change it
  at every upgrade.

### If About names only the image

About writes no steps when TierPlan cannot see its own install, and also when it could not read the
data volume. Such a volume can be held in memory, and stopping the container then empties it. So do
not stop or remove the container until a backup is made and checked: it ended without an error and
the file is not empty. A data directory under `/dev/shm` is in memory too, and makes About say that
the Docker engine doesn't know TierPlan's container.

To see what holds `/data`:

```sh
docker inspect --format '{{json .Mounts}} {{json .HostConfig.Tmpfs}}' tierplan
docker volume inspect VOLUME
```

The second command is for a volume the first one names, in place of `VOLUME`. A `local` volume with
the option `type=tmpfs` or `type=ramfs` is in memory. If the data is in memory, or on no volume or
bind mount, follow [When you must not replace the container](#when-you-must-not-replace-the-container).

## Before you upgrade

1. Read the release notes for every version between yours and the one you want.
2. Take a backup with `tierplan backup`, or from Settings, Backup. Both write the same
   encrypted `.tierplan` file, and [backup.md](backup.md) covers the passphrase and how to
   restore it:

   ```sh
   docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan
   ```

   The command waits for a passphrase and shows no prompt. Type at least 16 characters and press
   Enter. What you type shows on screen. If `TIERPLAN_BACKUP_PASSPHRASE_FILE` is set, it reads that
   file instead.

   A backup does not hold the master key. Also copy `/data/tierplan.key` somewhere safe: the key
   encrypts stored secrets and keys the audit log. If you supply `TIERPLAN_ENCRYPTION_KEY`
   yourself, keep that value too. If your version is older than the one that added
   `tierplan backup`, stop the container and copy `/data/tierplan.db` and `/data/tierplan.key`
   instead.
3. Check free space. TierPlan writes a snapshot of the database before it changes it, and
   refuses to start if the volume has less than twice the database's size free.

## Upgrade with docker run

The old container is stopped and renamed, not removed, so it stays as your way back. Run these on the
host where TierPlan runs. `vX.Y.Z` stands for the version you run now, which **Settings > About**
shows. Have the command of step 6 complete before you run step 3: TierPlan is unavailable from the
stop until the new container starts.

1. Back up TierPlan:

   ```sh
   docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan
   ```

   Check that it ended without an error and that the file is not empty. A backup doesn't hold the
   master key, so also keep a copy of `tierplan.key` from the data directory, or the
   `TIERPLAN_ENCRYPTION_KEY` value if you set one.

2. Pull the new image:

   ```sh
   docker pull ghcr.io/ianglennon/tierplan:0.4
   ```

3. Stop the old container. Note its restart policy first, which you need to go back:
   `docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' tierplan`.

   ```sh
   docker stop tierplan
   ```

4. Stop the old container from starting again. Without this, Docker can start it again at its own
   restart, after a reboot for example, on the same data as the new one. Skip the step if the policy
   is `no`.

   ```sh
   docker update --restart=no tierplan
   ```

5. Rename the old container:

   ```sh
   docker rename tierplan tierplan-vX.Y.Z
   ```

6. Start the new container. This is the command of the [documented install](../README.md#install):

   ```sh
   docker run -d --name tierplan --restart unless-stopped \
     -p 7480:7480 \
     -v tierplan-data:/data \
     -v /var/run/docker.sock:/var/run/docker.sock \
     -v /proc/1/net/route:/host/route:ro \
     ghcr.io/ianglennon/tierplan:0.4
   ```

   Before you run it, add what your own install has beyond this one, and change what differs: every
   environment variable you set (each as a `-e` option), the published ports, the volumes and bind
   mounts, the network, added groups (`--group-add`), and any other option you used, such as a memory
   limit, a label, a user or a host name. `/data` has to get the same volume or folder as before, or
   you get an empty TierPlan:
   `docker inspect --format '{{json .Mounts}}' tierplan-vX.Y.Z` shows it. An anonymous volume, whose
   name is a long row of letters and digits, carries over when you name it: `-v NAME:/data`.

   Where About could not fill in the value of a variable, its command holds
   `"${SET_NAME?type the value of NAME}"` for it, and the shell stops there. Replace that part, its
   double quotes included, with the value in single quotes: `-e NAME='value'`. Left in the double
   quotes, a `$` or a backquote of the value would be expanded by the shell, with no message. A `'`
   inside the value is written `'\''`, and an empty value `''`.

   About writes this command from what it can read of your container, and lists what it could not
   write. It cannot tell that a MAC address was chosen by hand (`--mac-address`), so it does not name
   one. With `--network host` it lists `--hostname` although you may not have set it. It does not
   name `--log-driver json-file` on a daemon whose default is another driver: add it yourself.

   What it lists is yours to add before you run the command. Three of the names need a word:

   - `--mount volume-subpath`: a mount of one folder of a volume gets no line in the command, because
     `-v` would mount the whole volume. Add it, as
     `--mount type=volume,source=VOLUME,target=/data,volume-subpath=FOLDER` with your own names and
     path. Without it the new container does not get what was there.
   - `--env`: an `-e NAME` without `=`, which takes away a variable that the image sets.
   - `--network`: the old container was taken off the default network, and the command attaches it
     again. Undo that afterwards with `docker network disconnect bridge tierplan`.

   A container that `docker compose run` made reads as a single container too, so About shows these
   steps for it and not the compose ones.

7. If the old container was on more than one network, connect each of the others, with its name in
   place of `NETWORK`:

   ```sh
   docker network connect NETWORK tierplan
   ```

8. Check that it started, and look for errors:

   ```sh
   docker logs --tail 100 tierplan
   ```

When the new version works, you can remove the old container, `tierplan-vX.Y.Z`, with `docker rm`.
Don't add `-v`.

### Going back

An older TierPlan won't start on a database that a newer one has changed. First stop the new
container, keep it from starting again and move it out of the way:

```sh
docker stop tierplan
docker update --restart=no tierplan
docker rename tierplan tierplan-new
```

About says to remove the new container instead. Either frees the name; a renamed one keeps its logs.
Then restore the database snapshot, as in [Rolling back](#rolling-back). Then give the old container
its name and its restart policy back, the one you noted in step 3 (leave that line out if it was
`no`), and start it:

```sh
docker rename tierplan-vX.Y.Z tierplan
docker update --restart=unless-stopped tierplan
docker start tierplan
```

## Upgrade with compose

Run these on the host where TierPlan runs, in the folder that holds your compose file. If you started
the project with `-p`, `-f` or `--env-file`, give the same options to every `docker compose` command:
without your environment file compose puts empty values in place of its variables. About writes the
options it can read.

1. Back up TierPlan, with your container's name (`docker compose ps` shows it):

   ```sh
   docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan
   ```

   Check that it ended without an error and that the file is not empty. A backup doesn't hold the
   master key, so also keep a copy of `tierplan.key` from the data directory, or the
   `TIERPLAN_ENCRYPTION_KEY` value if you set one.

2. In your compose file, change only the image line of the `tierplan` service:

   ```yaml
   image: ghcr.io/ianglennon/tierplan:0.4
   ```

3. Pull the new image:

   ```sh
   docker compose pull tierplan
   ```

4. Start the new version. Compose recreates the container on the same volume, and TierPlan is
   unavailable for a short time:

   ```sh
   docker compose up -d --no-deps tierplan
   ```

   `--no-deps` touches TierPlan's service only: without it compose could also recreate a service that
   TierPlan depends on.

5. Check that it started, and look for errors:

   ```sh
   docker compose logs --tail 100 tierplan
   ```

If the data is on an anonymous volume, don't run `docker compose down` and don't use
`--renew-anon-volumes`, or the new container won't get the data.

### Going back

An older TierPlan won't start on a database that a newer one has changed. Stop TierPlan with
`docker compose stop tierplan`, restore the database snapshot, as in [Rolling back](#rolling-back),
then put the old image back in the compose file, by its exact version (`X.Y.Z`) or digest, and run
steps 3 and 4 again.

## Upgrade a swarm stack

The names are those of the stack file in [install-in-swarm.md](install-in-swarm.md): the stack is
`tierplan` and the service `tierplan_tierplan`.

1. Back up TierPlan, on the node where it runs. The command finds the running task:

   ```sh
   docker exec -i "$(docker ps -q --filter label=com.docker.swarm.service.name=tierplan_tierplan --filter status=running)" tierplan backup --out - > tierplan-backup.tierplan
   ```

   Check that it ended without an error and that the file is not empty. A backup doesn't hold the
   master key, so also keep a copy of `tierplan.key` from the data directory, or the
   `TIERPLAN_ENCRYPTION_KEY` value if you set one.

2. In your stack file, change only the image line of the `tierplan` service:

   ```yaml
   image: ghcr.io/ianglennon/tierplan:0.4
   ```

3. Deploy the stack, on a manager, with the path of your stack file in place of `STACK_FILE`.
   Before you run step 3, check that a placement constraint keeps the service on TierPlan's node,
   unless its volume is one that every node can reach. Without one, swarm can start the new TierPlan
   on another node, with an empty volume.

   ```sh
   docker stack deploy -c STACK_FILE tierplan
   ```

   Keep the update order in the file at `stop-first`, so that two TierPlans never share the
   database. Add `--with-registry-auth` if you deploy with it. The whole file is deployed, so set
   the environment variables it reads as you did before. TierPlan is unavailable for a short time.

4. Check that it started, on a manager:

   ```sh
   docker service logs --tail 100 tierplan_tierplan
   ```

### Going back

An older TierPlan won't start on a database that a newer one has changed. Stop TierPlan with
`docker service scale tierplan_tierplan=0` on a manager (swarm replaces a task that you stop by
hand), restore the database snapshot on TierPlan's node, as in [Rolling back](#rolling-back), then put
the old image back in the stack file, by its exact version (`X.Y.Z`) or digest, and deploy again.

## Upgrade a swarm service made by hand

For a service made with `docker service create`, here called `tierplan`. Use your service's name.

1. Back up TierPlan, on the node where it runs. The command finds the running task:

   ```sh
   docker exec -i "$(docker ps -q --filter label=com.docker.swarm.service.name=tierplan --filter status=running)" tierplan backup --out - > tierplan-backup.tierplan
   ```

   Check that it ended without an error and that the file is not empty. A backup doesn't hold the
   master key, so also keep a copy of `tierplan.key` from the data directory, or the
   `TIERPLAN_ENCRYPTION_KEY` value if you set one.

2. Update the service, on a manager. TierPlan is unavailable for a short time.
   Before you run step 2, check that a placement constraint keeps the service on TierPlan's node,
   unless its volume is one that every node can reach. Without one, swarm can start the new TierPlan
   on another node, with an empty volume.

   ```sh
   docker service update --update-order stop-first --image ghcr.io/ianglennon/tierplan:0.4 tierplan
   ```

   `--update-order stop-first` stops the old task before the new one starts, whatever the service is
   set to. Without it two TierPlans could share the database. Add `--with-registry-auth` if the node
   needs your login to pull.

3. Check that it started, on a manager:

   ```sh
   docker service logs --tail 100 tierplan
   ```

### Going back

An older TierPlan won't start on a database that a newer one has changed. Stop TierPlan with
`docker service scale tierplan=0` on a manager, restore the database snapshot on TierPlan's node, as
in [Rolling back](#rolling-back), then run the update of step 2 with the old image, by its exact
version (`X.Y.Z`) or digest, and start it with `docker service scale tierplan=1`.

## When you must not replace the container

An upgrade replaces the container. About shows no step that stops or updates anything when that would
lose something:

- the data directory, `/data` or `TIERPLAN_DATA_DIR`, is on no volume or bind mount;
- it is in memory: a `--tmpfs` mount, or a `local` volume created with `type=tmpfs` or `type=ramfs`;
- on a swarm, it is on an anonymous volume, which a new task does not get. With `docker run` an
  anonymous volume carries over by its name, as in [Upgrade with docker run](#upgrade-with-docker-run);
- the container was started with `--rm`, so stopping it deletes it and there is no way back.

In the first three cases a new container would not have the data. With `--rm` alone it can have it.
Its data on a named volume or a bind mount stays, but the container itself is gone
once it is stopped.

A folder of the host that is itself on tmpfs reads as supported, because an upgrade keeps the data. A
reboot of the host does not: move such a folder to a disk.

Don't replace such a container. Save the data, start a new install and restore it there.

1. Back up TierPlan while it runs. On a swarm, use the backup command of your section above, which
   finds the running task.

   ```sh
   docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan
   ```

   Check that it ended without an error and that the file is not empty. A backup doesn't hold the
   master key, so also keep a copy of `tierplan.key` from the data directory, or the
   `TIERPLAN_ENCRYPTION_KEY` value if you set one.

   Copy the key file out now too, before the old container is stopped: where a new container would
   not have the data directory, the key is lost with it. On a swarm, use the name of the task's
   container, which `docker ps` shows, and with `TIERPLAN_DATA_DIR` set, that folder in place of
   `/data`:

   ```sh
   docker cp tierplan:/data/tierplan.key ./tierplan.key
   ```

   `docker cp` cannot read a `--tmpfs` mount. For one, run this on the host instead:

   ```sh
   sudo cp "/proc/$(docker inspect --format '{{.State.Pid}}' tierplan)/root/data/tierplan.key" ./tierplan.key
   ```

   The two files are for different things. The backup file opens with its passphrase and is restored
   under the new install's own key: it restores without the old key. The old key is what opens a copy
   of the old database or an older snapshot. Keep it as safe as the backup, or safer.

2. Check both files: the backup ended without an error and is not empty, and the key file is there.
   With `TIERPLAN_ENCRYPTION_KEY` there is no key file, and you keep that value.

3. Start a new install the way you started the first one, with a new, empty named volume on `/data`:
   setup, which offers the restore, is shown only where there is no data yet. To use the
   same name and port, stop the old install first, but only after step 2. A `--rm` container is gone
   once stopped. Any other one you also keep from starting again, with
   `docker update --restart=no tierplan`, and rename, so that the new one can take its name.

   On a swarm, don't stop the task's container, because swarm starts another one. Scale the old
   service to 0 on a manager instead: `docker service scale SERVICE=0`, where `SERVICE` is
   `tierplan_tierplan` for the stack of [Install in a swarm](install-in-swarm.md).

4. Open the new install and choose **Restore from a backup** during setup
   ([Restoring a backup](backup.md#restoring)). Then see
   [After a restore: agents](backup.md#after-a-restore-agents).

## One-click updates and readiness

This version of TierPlan updates nothing by itself: you upgrade with the steps above. **Settings >
About** already says whether your install could be updated in one click, and what would stop an
update right now.

### What a one-click update needs

About lists every reason that applies. On a swarm worker TierPlan cannot read its own service, so
there can be more reasons than it lists, and when something could not be read it says that it can't
tell.

| Reason | What is in the way | What to do |
| --- | --- | --- |
| `unmanaged` | TierPlan can't find its own container: it is not in a container, there is no Docker socket, or the engine does not know it (Kubernetes, Podman, another container's network, a data directory under `/dev/shm`) | Run TierPlan from its image with Docker or a swarm, with the socket of the engine that runs it |
| `swarm_worker` | TierPlan runs on a swarm worker, and only a manager can update a service | Take a backup and restore it into a service pinned to a manager |
| `swarm_replicas` | The service is not a replicated one with exactly 1 replica. The database allows one writer | Run it as a replicated service with 1 replica |
| `swarm_not_pinned` | No placement constraint names TierPlan's node alone. Two constraints that name it only together do not count | Add one that does, such as `node.hostname == NODE-HOSTNAME`, or a label only that node has |
| `auto_remove` | The container was started with `--rm`, so there would be no way back | [Back it up and start it again](#when-you-must-not-replace-the-container) without `--rm` |
| `data_not_mounted` | The data directory is on no volume or bind mount | [Back it up and restore](#when-you-must-not-replace-the-container) into an install with a named volume |
| `data_tmpfs` | The data directory is in memory: a `--tmpfs` mount, or a `local` volume of `type=tmpfs` or `type=ramfs` | [Back it up and restore](#when-you-must-not-replace-the-container) into an install with a named volume |
| `data_anonymous` | The data directory is on an anonymous volume, which is easy to lose | Restore a backup into an install with a named volume |

### The readiness checks

**Update readiness** makes five checks when you open the page and when you choose **Check again**.
Reading them changes nothing on the host
(see [threat-model.md](threat-model.md)). A check that could not be made counts as not ready.

| Check | It passes when | When it does not |
| --- | --- | --- |
| `socket` | TierPlan can write to the Docker socket and the engine answers | Give TierPlan's user the socket's group (`TIERPLAN_DOCKER_GID`), let a socket proxy allow write requests, mount the socket or set `DOCKER_HOST`, or check that Docker runs |
| `space` | The volume of the data directory has enough room free | Free up space there, or make the volume larger |
| `idle` | No job, change to a stack or environment, restore, certificate order or agent update is in progress | Wait for it to finish. Starting or stopping a container is not counted |
| `verified` | The offered release is verified | Choose **Check now** under **TierPlan updates**. With no release on offer it cannot be checked |
| `pulled` | The host TierPlan runs on has the image with exactly the verified digest. A tag alone does not count | Run the `docker pull` command About shows, on that host (on a swarm, on TierPlan's node). TierPlan does not download it |

The space check asks for three times the database, with its write-ahead log, to be free. One is for
the snapshot an update writes itself. Two are for the new version, which needs twice the database's
size free when it [starts on an older database](#what-happens-on-start) and refuses to start without
it, by which time the old one has stopped. `TIERPLAN_SKIP_PRE_MIGRATE_BACKUP` does not change this
check.

## What happens on start

When the new TierPlan finds a database from an older release it:

- Writes a snapshot first, to `/data/backups/tierplan-<old version>-<UTC time>.db`, before it
  changes anything. The newest three snapshots are kept. If the schema changes fail part way and
  TierPlan is started again, it keeps this snapshot and takes no other.
- Refuses to start if it has to write a snapshot and the volume has less than twice the database's
  size free, instead of filling the volume.
- Applies the schema changes, then starts.

Set `TIERPLAN_SKIP_PRE_MIGRATE_BACKUP=true` to skip the snapshot and the free-space check. Only
do that when you already hold a backup.

The first start on a release with always-on TLS also imports the key of an earlier self-signed
certificate, if there is one. It moves from `/data/tls/selfsigned.key` into the database, sealed
like the other secrets, and the old key and certificate files are removed only after the copy has
been read back and checked. Nothing changes for your browser or your agents.

Existing audit entries are never dropped or rewritten by an upgrade. If your database came from
a release where one global Admin role held all authority, that Admin becomes an instance admin,
and everyone else keeps what they had.

## Upgrading from a plain-HTTP install

TierPlan serves HTTPS only. An install that has been running over plain HTTP needs one manual
step, because its stored public URL (and agent URL, if it has one) is an `http://` address.

**What happens.** On start TierPlan reads the public URL and the agent URL. If either is `http://`
it refuses to start and logs a line like `The stored public URL is http://tierplan.example.com:7480.
TierPlan serves HTTPS only and will not start. Set TIERPLAN_PUBLIC_URL to the https address and
keep it set, or see docs/upgrade.md, "Upgrading from a plain-HTTP install".` The same happens when
you restore a backup that holds an `http://` address. A restore that cannot start is rolled back
to the database you had before it.

**The step.**

1. Set `TIERPLAN_PUBLIC_URL` to the `https://` address people will use, for example
   `https://tierplan.example.com:7480`, and keep it set. If you use `TIERPLAN_AGENT_URL`, set that
   to an `https://` address too. A value set in the environment wins over the stored one, and the
   stored `http://` value is ignored with a warning, so leave the variable in place.
2. Start the new container on the same volume. TierPlan makes its own certificate on this first
   start and logs its SHA-256 fingerprint.
3. Open `https://HOST:7480`. Your browser warns that the certificate is not trusted. Compare the
   fingerprint it shows with the one in `docker logs tierplan`, then continue and sign in.
4. A reverse proxy in front of TierPlan must now use `https://` upstream. TierPlan does not
   answer plain HTTP, so a proxy that still dials `http://` gets no answer. See
   [reverse-proxy.md](reverse-proxy.md).
5. Reinstall every agent that was installed with a plain `ws://` command. In **Add environment**
   copy the command it shows now (it uses `wss://` and carries TierPlan's pin) and run it on the
   host, as in [agent.md](agent.md). Remove the old agent first and keep its volume, as in
   [Reinstall an agent on a host that ran one](agent.md#reinstall-an-agent-on-a-host-that-ran-one),
   or the command stops at the existing secret, service or container. Agents installed with a
   `wss://` command keep working.

Everyone is signed out once, because the session cookie is always `Secure` now and so has a
different name.

**An install that already used TierPlan's self-signed certificate** (`TIERPLAN_TLS_SELF_SIGNED=true`)
upgrades in place. It keeps its key, so the pin is the same, and its agents reconnect on their own.
Remove the variable from your configuration: it is deprecated and has no effect. An install that
supplies its own certificate files keeps them. If its public URL is already `https://` there is
nothing else to do.

If you cannot set the variable right away, you can still go back: [Rolling back](#rolling-back)
works as before.

## HSTS for certificate files

Before this version, an install that supplied its own certificate files sent a one-year
`Strict-Transport-Security` header on every HTTPS response. That is no longer the default. HSTS is
now off for every certificate until you turn it on, because a browser that holds a long HSTS
policy for a host cannot be talked out of it if the certificate later goes wrong.

**What you will see.**

- If your certificate is trusted for your public host, TierPlan now sends `max-age=0`. A browser
  that remembered the old one-year header forgets it the next time it visits.
- If your certificate is not trusted, TierPlan sends `max-age=0` too, for the same reason: it
  never leaves a policy in a browser that the certificate can no longer honour.
- TierPlan does not send a positive HSTS lifetime until you ask for one.

**To opt in.** Turn HSTS on in **Settings > HTTPS**, or set `TIERPLAN_HSTS=on` (see the
environment table in the [README](../README.md)). TierPlan then starts at 5 minutes and lengthens
the lifetime in steps over the following weeks while the certificate stays trusted, up to one
year. It starts again at 5 minutes after a restore from a backup.

## Scripts that start jobs

A script, a CI job or a dashboard that starts deploys, pulls, scans or other jobs through the API may notice these after an upgrade:

- **One API token can have at most 3 jobs running at once**, where it was 5 before. This holds for a service account's token too. Its owner can still have 5 running in all. A script that starts more with one token gets `429` with `Retry-After` for the fourth: give it a second token, or let it wait for a job to end.
- **A job can end `interrupted`.** TierPlan stopped while the job ran. A script that checks for `done` needs no change. One that lists the states it expects should add this one.
- **The result of a job is kept for 7 days and survives a restart**, so a script can read it later. A start can also be sent again without starting anything twice: see [Sending a start again](api.md#sending-a-start-again).

## New release notices

From this version a release build [looks for newer TierPlan releases](#version-checks) on GitHub's
registry and tells instance admins about one. This is new, and it is **on by default**: the first
check is made within 10 minutes of the new version's start. To have it off from that first start,
set `TIERPLAN_RELEASE_CHECK=off` in your `docker run` command or compose file before you start the
new version. Earlier versions of TierPlan did not contact anything for this.

## After the upgrade

- Agents reconnect on their own. Give them a short grace period, then look at Settings,
  Environments: each environment should return to online without you touching the nodes.
- Check that the audit log is intact:

  ```sh
  docker exec tierplan tierplan audit verify
  ```

  It prints `audit chain OK` with the number of entries. A broken chain exits non-zero and
  names the first bad entry.
- Sign in and look at Settings to confirm your users and settings are as you left them.

## Rolling back

Downgrades are refused by design. A database written by a newer TierPlan stops an older one at
startup, naming both schema versions and the newest snapshot. There are no down-migrations.

TierPlan writes a snapshot only when a new version changes the database. It is named
`tierplan-vX.Y.Z-<date>T<time>Z.db`, where `vX.Y.Z` is the version you go back to and the time is in
UTC. `/data/backups` holds other files too: your scheduled and manual backups (`*.tierplan`) and the
`prerestore-*` copies a restore makes. Never copy one of those over the database. The older version
that refuses to start names the newest snapshot, which is not always the one to take.

To go back to the older version:

1. Stop TierPlan. With `docker run` or compose, stop the container. On a swarm, scale the service to 0
   instead, or swarm starts a new task.
2. The image has no shell, so work on its files from a second container on the same host. List them,
   where `tierplan` is the name of a stopped TierPlan container that has the volume. `docker ps -a`
   shows it, and after an upgrade with `docker run` it is `tierplan-vX.Y.Z`:

   ```sh
   docker run --rm --volumes-from tierplan alpine ls -l /data/backups
   ```

   If no such container is left, mount the volume by its name, with `-v NAME:/data` in place of
   `--volumes-from tierplan`.

3. Choose the snapshot that names the version you go back to and whose time is that of your upgrade.
   A new version that keeps failing to change the database names that snapshot in its log, and keeps
   only that one of the upgrade. Up to v0.4 a new version took another one at each restart, and only
   the newest three are kept: if there are several from such an upgrade, take the oldest, even when
   a later version names another one.
4. Copy it over the database, with its name in place of `SNAPSHOT`, and delete the write-ahead log,
   so that SQLite does not replay the newer database's log over the restored file:

   ```sh
   docker run --rm --volumes-from tierplan alpine sh -c \
     'cp /data/backups/SNAPSHOT /data/tierplan.db && rm -f /data/tierplan.db-wal /data/tierplan.db-shm'
   ```

5. Start the older image on the same volume.

With `TIERPLAN_SKIP_PRE_MIGRATE_BACKUP=true` no snapshot is written. If your upgrade left none, start
the older version on the database as it is. If the older version refuses to start, with a snapshot
copied back or without one, start it on a new, empty volume and restore the backup you took before
the upgrade. That is the case after an upgrade without a snapshot that changed the database, and
where a version up to v0.4 failed so often that the snapshot from before it is no longer among the
three.

With `TIERPLAN_DATA_DIR` set, use that folder in place of `/data`.

Anything saved after the upgrade started is lost by a rollback, because the snapshot predates
it. Keep `/data/tierplan.key` as it was. If you rotated the master key after the upgrade, the
snapshot is sealed under the old key and opens only while `tierplan.key.old` is kept (see
[backup.md](backup.md)). A backup you took with `tierplan backup` before the upgrade is the other way back: run the
older image and restore it there.

## Version checks

A release build of TierPlan looks for newer TierPlan releases and tells instance admins about one,
in the bell and in **Settings > About**, with its release notes. It installs nothing: upgrading is
always you replacing the container.

The check is on until you turn it off. It is about TierPlan itself, not the image update checks
of your stacks and services, which have their own settings.

### What it contacts

Every request is a `GET` or a `HEAD` over HTTPS to one of these four hosts. The server refuses any
other host, a redirect to one included.

| Host | What it is asked for | When |
| --- | --- | --- |
| `ghcr.io` | The tags of the server image. For a newer version, the digests of its four images and their signatures | Every check |
| `pkg-containers.githubusercontent.com` | The signature files, which `ghcr.io` redirects to it | When a signature has to be verified |
| `api.github.com` | The release notes, one release at a time, by its tag | Every check while a newer release is on offer |
| `tuf-repo-cdn.sigstore.dev` | Sigstore's current trusted root, which signatures are judged against | When a signature has to be verified |

The notes of the offered release are asked for again at every check, so what is added to them after
it came out arrives by itself. Those of the versions between yours and it are read once. When
notes cannot be read, TierPlan keeps the text it has and asks again at the next check.

### What is sent

- The User-Agent `tierplan/<version>`, for example `tierplan/v0.5.0`, on every request, the one that
  asks `ghcr.io` for a token included.
- The names and tags of what is asked for: TierPlan's own repositories and release versions.
- To `ghcr.io` only, the short-lived token it hands to anybody. TierPlan signs in to none of the
  four hosts, and it does not send a registry credential you have saved, a `ghcr.io` one included.

Nothing about your install, its users or its environments is sent: no ID, no counts, no cookies.

GitHub and Sigstore do see this server's IP address (or your proxy's) and the time of each
request, as any site you connect to does. With the User-Agent they can tell which version of
TierPlan runs at that address.

### How often

A release build checks within 10 minutes of its first start, and after that every 6 hours, plus
up to 10 minutes so that servers do not all ask at once. **Check now** in **Settings > About**
checks at once, and so does turning the check back on. At most one check a minute is started for
the whole install, the server's own included, and a check is stopped after 2 minutes. A host that
answers 403 or 429 is left alone for the time it names (an hour when it names none, 24 hours at
most).

Development, snapshot and edge builds never check, and neither does a build of another source
repository, a fork for example. **Settings > About** says why.

### When a version is offered

A newer version is offered only when all of this holds:

- Its tag is a plain `X.Y.Z`. Pre-releases are never offered.
- All four images exist under that tag: `ghcr.io/ianglennon/tierplan`,
  `ghcr.io/ianglennon/tierplan-agent`, `ghcr.io/ianglennon/tierplan-ingress` and
  `ghcr.io/ianglennon/tierplan-keepalived`. They are four different images.
- Each of the four is signed by TierPlan's release workflow (`.github/workflows/release.yml` of
  `ianglennon/tierplan`) at the tag of that version.

There is no way to have a release offered that does not pass. When the newest one does not, the
next lower one that is still newer than yours can be offered, and **Settings > About** says which
version was left out and why. A check tries the three highest versions, and
the one it already offers.

An instance admin can choose **Skip this version**. No lower version is then offered in its place,
the notice returns for a higher one, and the skip is removed once TierPlan runs the skipped
version or a higher one. Only instance admins get the notice or can use these actions, and no API
token can.

### Turning it off

In **Settings > About**, switch off **Check for new TierPlan releases**. A check that is running is
stopped, nothing more is contacted, the notice leaves the bell and no earlier result is shown.

To have it off before TierPlan starts for the first time, or to keep the switch from being changed
in the UI, set the environment variable. With `docker run`, add it to your command, as here to the
one of the documented install:

```sh
docker run -d --name tierplan --restart unless-stopped \
  -e TIERPLAN_RELEASE_CHECK=off \
  -p 7480:7480 \
  -v tierplan-data:/data \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /proc/1/net/route:/host/route:ro \
  ghcr.io/ianglennon/tierplan:0.4
```

With compose, or a swarm stack file:

```yaml
services:
  tierplan:
    environment:
      TIERPLAN_RELEASE_CHECK: "off"
```

`TIERPLAN_RELEASE_CHECK=on` or `off` fixes the switch either way. Your stored choice is kept and
applies again when you remove the variable. Use the variable as well to keep the check off through a
restore: the switch is part of a [backup](backup.md), and restoring one that was made while the check
was on turns it on again.

### Proxies, firewalls and installs without internet access

The check uses the usual proxy variables, `HTTPS_PROXY` and `NO_PROXY`. The proxy sees a
`CONNECT` to each host with the same User-Agent, and `Proxy-Authorization` when the proxy URL
holds a user name and password.

If you filter outbound traffic and want the check, allow HTTPS (TCP port 443) from the TierPlan
server to the four hosts above. `ghcr.io` and `pkg-containers.githubusercontent.com` are both
needed. Without `api.github.com` releases are still offered, without their notes. Without
`tuf-repo-cdn.sigstore.dev` TierPlan uses the trusted root it last read, while that has not
expired, or else the one built into it, which gets older until you upgrade.

An install without internet access works as before. **Settings > About** says that the last check
failed, and nothing is put in the bell for that. Turn the check off and it is quieter: nothing is
attempted, so no failure is shown or logged. Watch the project's
[releases page](https://github.com/ianglennon/tierplan/releases) from a machine that can reach it.

### What this does not cover

The vulnerability scanner's image and its vulnerability database are fetched separately, for
scanning, and this switch changes neither. See
[agent.md](agent.md#vulnerability-scanning-on-this-host) and
[vulnerabilities.md](vulnerabilities.md#the-vulnerability-database-and-its-age).
