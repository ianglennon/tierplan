# Upgrading TierPlan

Upgrading TierPlan means replacing the container with one from a newer image and keeping the
same `/data` volume. Your users, environments, agents, settings and audit history all live in
that volume, so they carry over. This page covers `docker run`, compose, a swarm stack and a swarm
service made by hand, what TierPlan does when it starts on an older database, and how to go back.
TierPlan never upgrades on its own: you run the steps, or you start a
[one-click update](#one-click-updates-and-readiness).

TierPlan is on 0.x versions, so a minor release can change behaviour. Read the release notes of
the version you are moving to before you upgrade, and pin an `X.Y` tag (for example `0.4`)
rather than a floating tag.

## The host route mount: remove it before you reboot

**Who is affected.** TierPlan 0.4.0 and earlier mounted the host's `/proc/1/net/route` in every agent install command and file, and the README's `docker run` and compose file mounted it in the server. (The server's [swarm stack file](install-in-swarm.md) never had it.) Newer Linux kernels refuse that mount ([CVE-2026-99841](https://www.cve.org/CVERecord?id=CVE-2026-99841), [the patch series](https://lwn.net/Articles/1102654/)), so after a reboot into such a kernel a container that has it does not start:

```text
error mounting "/proc/1/net/route" to rootfs at "/host/route": ... no such file or directory
```

A host that has installed such a kernel keeps working until it boots into it. `uname -r` is not enough to tell whether a host is affected, because distributions add the change to older kernel versions. If a container has the mount, remove it. These commands show what is mounted:

```sh
# the server, or a standalone agent (use tierplan-agent for the agent)
docker inspect -f '{{range .Mounts}}{{or .Name .Source}} -> {{.Destination}}{{println}}{{end}}' tierplan
# a swarm agent: on a manager, first the service's name, then its mounts
docker service ls --filter label=tierplan.agent=true
docker service inspect -f '{{range .Spec.TaskTemplate.ContainerSpec.Mounts}}{{.Source}} -> {{.Target}}{{println}}{{end}}' tierplan-agent
```

The commands below work the same before a reboot and after a container has stopped starting. Your data, and an agent's identity, are in volumes and are kept. TierPlan works without the mount: only the subnet picker's check of host routes is skipped. [Host routes](agent.md#host-routes) says how to turn that check on again in a way newer kernels accept.

**Swarm agents.** On a manager (a service installed from the stack file is `<stack>_tierplan-agent`):

```sh
docker service update --mount-rm /host/route tierplan-agent
```

The agents restart one node at a time and keep their identity. Also delete the `/proc/1/net/route` entry from your stack file, if you use one, or the next `docker stack deploy` puts it back.

**The server, or a standalone agent, started with `docker run`.** A mount cannot be taken off a container, so a new container has to be made. Keep the old one, stopped, until the new one works:

1. Save every setting of the old container. **The two files hold secrets** (an encryption key or a join token, if the container has one): keep them private.
2. Stop the old container, keep it from starting again, and rename it.
3. Run a new one with the same image, variables, ports, volumes, networks and labels.
4. Remove the old one only after the new one has started well.

Step 3 passes every variable from the saved file and takes the image name and the data volume from the old container. Docker uses the copy of that image on the host, so the version and the data stay the same, unless you have pulled the same tag since. A variable whose value spans several lines does not fit the file: give it with its own `-e`. An unnamed volume (a long string of letters and digits in the list) is passed on by that name too. Never run the new container without that `-v`: it would start empty.

**The server.** If it still runs, take a backup first ([Before you upgrade](#before-you-upgrade), step 2). Then save the settings and list what you have to give as flags:

```sh
(umask 077
 docker inspect tierplan > tierplan-inspect.json
 docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' tierplan > tierplan.env)
docker inspect -f 'image    {{.Config.Image}}
restart  {{.HostConfig.RestartPolicy.Name}}
ports    {{json .HostConfig.PortBindings}}
{{range .Mounts}}mount    {{or .Name .Source}} -> {{.Destination}}{{if not .RW}} (read-only){{end}}
{{end}}{{range .HostConfig.GroupAdd}}group    {{.}}
{{end}}{{range $name, $_ := .NetworkSettings.Networks}}network  {{$name}}
{{end}}{{range $key, $value := .Config.Labels}}label    {{$key}}={{$value}}
{{end}}' tierplan
```

```sh
docker stop tierplan && docker update --restart no tierplan && docker rename tierplan tierplan-previous
```

The next command has the flags of the [README](../README.md#install). **Change them to match your list before you run it:**

- one `-p` for each port: `"7480/tcp":[{"HostIp":"127.0.0.1","HostPort":"8443"}]` is `-p 127.0.0.1:8443:7480` (leave the address out when `HostIp` is empty);
- one `-v name:path` for each mount other than `/data`, the Docker socket and `/host/route` (add `:ro` where the list says read-only). `/host/route` is the one to leave out, and if your socket has another source than `/var/run/docker.sock`, use yours;
- `--network <name>` for a network other than `bridge` (add a second one afterwards with `docker network connect <name> tierplan`);
- one `--label` for each label of your own (`org.opencontainers.` labels come with the image);
- the `restart` line if it is not `unless-stopped`, `--group-add` for each `group` line, and any other flag you started it with: the saved `.json` file has every setting.

```sh
docker run -d --name tierplan --restart unless-stopped \
  --env-file tierplan.env \
  -p 7480:7480 \
  -v "$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/data"}}{{or .Name .Source}}{{end}}{{end}}' tierplan-previous)":/data \
  -v /var/run/docker.sock:/var/run/docker.sock \
  "$(docker inspect -f '{{.Config.Image}}' tierplan-previous)"
```

Check `docker ps` and `docker logs tierplan`, and sign in. Then:

```sh
docker rm tierplan-previous
rm tierplan-inspect.json tierplan.env
```

**A standalone agent** is the same, with the agent's own flags. Its variables include what the host's owner set, such as `TIERPLAN_AGENT_READ_ONLY` and `TIERPLAN_AGENT_SELF_UPDATE`, as well as the address and pin:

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

Change the next command to match your list, as above: a flag for every other mount, network, group and label (never `/host/route`).

```sh
docker run -d --name tierplan-agent --restart unless-stopped \
  --read-only --cap-drop ALL --cap-add SETUID --cap-add SETGID --security-opt no-new-privileges \
  --env-file tierplan-agent.env \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/tierplan-agent"}}{{or .Name .Source}}{{end}}{{end}}' tierplan-agent-previous)":/var/lib/tierplan-agent \
  --label tierplan.agent=true \
  "$(docker inspect -f '{{.Config.Image}}' tierplan-agent-previous)"
```

When `docker logs tierplan-agent` says it is connected and TierPlan shows the agent online:

```sh
docker rm tierplan-agent-previous
rm tierplan-agent-inspect.json tierplan-agent.env
```

An agent and its old copy have one identity, so only one of them may run. `docker update --restart no` keeps the old one stopped, also when Docker restarts.

An agent that never connected (it was installed on a kernel that refuses the mount) is recovered the same way, while its join token is still valid. If you have since made a new token, run `docker rm -f tierplan-agent` and then the install command TierPlan shows, with the mount line deleted and your own settings added.

**If the new container does not start**, the old one still holds every setting. When `docker ps -a` shows both, remove the new one with `docker rm -f tierplan` (or `tierplan-agent`), correct the command and run it again (do not repeat the steps that save the settings: they would read the wrong container). To go back to the old container instead (for the agent, use `tierplan-agent` in each place, and your own restart policy if it was not `unless-stopped`):

```sh
docker inspect tierplan-previous > /dev/null && docker rm -f tierplan && docker rename tierplan-previous tierplan \
  && docker update --restart unless-stopped tierplan && docker start tierplan
```

Going back works only while this host's kernel still accepts the mount, that is before the reboot. On a kernel that refuses it the old container cannot start, and the way forward is to correct the new command. Remove the two saved files when you are done.

**The server, or a standalone agent, with compose.** Delete the `/proc/1/net/route` line from the file, then:

```sh
docker compose up -d
```

(for the agent's file, `docker compose -f tierplan-agent.yml up -d`). Compose keeps every other setting of the file.

**Updating from TierPlan is not enough on a swarm.** A swarm agent of 0.4.0 or earlier that updates itself keeps the mount, so run the `docker service update` above. A standalone agent of 0.4.0 or earlier that updates itself to a release after 0.4.0 loses the mount, if it can still run to update itself. **Delete the line from your compose or stack file too**, or the next `docker compose up -d` or `docker stack deploy` puts it back.

**TierPlan 0.4.0 and earlier still show the mount** in the install commands, in the compose and stack files they offer, in the manual standalone update command and in the subnet picker's fix. Delete `-v /proc/1/net/route:/host/route:ro` (or the `--mount type=bind,src=/proc/1/net/route,...` part) before you run them.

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

From 0.5.0 on, an install made with `docker run` can also
[update itself with one click](#one-click-updates-and-readiness).
The steps here work either way.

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
     ghcr.io/ianglennon/tierplan:0.4
   ```

   Before you run it, add what your own install has beyond this one, and change what differs: every
   environment variable you set (each as a `-e` option), the published ports, the volumes and bind
   mounts, the network, added groups (`--group-add`), and any other option you used, such as a memory
   limit, a label, a user or a host name. `/data` has to get the same volume or folder as before, or
   you get an empty TierPlan:
   `docker inspect --format '{{json .Mounts}}' tierplan-vX.Y.Z` shows it. An anonymous volume, whose
   name is a long row of letters and digits, carries over when you name it: `-v NAME:/data`.
   Do not add a mount of `/proc/1/net/route` that the list shows: see
   [The host route mount](#the-host-route-mount-remove-it-before-you-reboot).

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

From 0.5.0 on, a compose project can also [update itself with one click](#one-click-updates-and-readiness).
The steps here work either way.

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

   If the file has a `/proc/1/net/route` line, delete it too: see
   [The host route mount](#the-host-route-mount-remove-it-before-you-reboot).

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

From 0.5.0 on, a stack whose TierPlan runs on a manager can also
[update itself with one click](#one-click-updates-and-readiness). The steps here work either way.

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

   If the file has a `/proc/1/net/route` entry, delete it too: see
   [The host route mount](#the-host-route-mount-remove-it-before-you-reboot).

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
From 0.5.0 on, such a service on a manager can also
[update itself with one click](#one-click-updates-and-readiness). The steps here work either way.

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
   needs your login to pull. If the service mounts `/proc/1/net/route`, also add
   `--mount-rm /host/route`, with your own target: see
   [The host route mount](#the-host-route-mount-remove-it-before-you-reboot).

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

A TierPlan that was started with `docker run`, that runs in a Docker Compose project, or that runs as
a swarm service, from a stack or made by hand, can update itself. On a swarm its service has to run on
a manager, with 1 replica and a placement constraint that keeps it on its node;
[What a one-click update needs](#what-a-one-click-update-needs) has the whole list. A TierPlan on a
swarm worker is updated by hand.

One click updates everything TierPlan runs: TierPlan itself first, then its ingress proxies and
virtual IPs, then its agents and their scanner. [What else gets updated](#what-else-gets-updated)
says how the second part goes, and [When an update stops](#when-an-update-stops) what to do when
one of them fails.

When a newer release is on offer, **Settings > About** shows **Update to** that version to instance
admins. TierPlan never starts an update on its own, and nothing else starts one for you: an API token
cannot, and there is no schedule. About says which kind your install is, whether it can be updated in
one click, and what would stop an update right now. Where it cannot, the steps above work as before.

The button comes with 0.5.0, so the step from 0.4.x to 0.5.0 is made by hand. From 0.5.0 on you can
use the button.

### How an update goes

Do not remove or prune containers on this host until the update is done: the old TierPlan container
is the way back. That means no `docker container prune` and no `docker system prune` meanwhile. On a
swarm the host is TierPlan's node, where the old image has to stay for the way back.

Every install starts the same way:

1. Choose **Update to** the new version. If the host does not have the image yet, the dialog offers
   **Download**. TierPlan checks the release's signature and has Docker pull the image by its digest.
   Nothing else changes. Closing the dialog does not stop a download, and a finished download starts
   nothing. An image pulled by digest has no tag, so `docker image prune -a` before you start removes
   it, and it has to be downloaded again.
2. Read what happens, give your own TierPlan password and choose **Update now**. TierPlan checks the
   signature again and repeats the checks. Then it saves a copy of its database, as
   `backups/preupdate-<version>-<time>.db`, and starts a second small container, the helper, named
   `tierplan-update-helper-` and a long ID. On a swarm too the helper is a plain container, on
   TierPlan's node, and no service.

What the helper then does depends on the install:

- **`docker run`:** it stops TierPlan, renames its container, makes a new one under the old name with
  the same settings and the new image, and starts it. TierPlan is away for about a minute.
- **Compose:** the same, without the compose program and without your file. The new container keeps
  your compose labels, so `docker compose ps`, `logs`, `stop` and `down` go on working, and no other
  service of the project is touched. Where your file names the floating tag of the new version's minor
  (`0.5` for 0.5.2), the helper also moves that tag on this host to the new image, as
  `docker compose pull` would, so that a later `up` does not bring the old version back. The next
  `docker compose up -d` then recreates TierPlan once, on the new version.
- **A swarm stack or service:** it makes one update of its own service, with the image pinned by its
  digest, stop-first and one task at a time, whatever the service is set to. Swarm stops the old task
  and starts the new one on the same node. All other settings of the service stay as they are, and the
  rest of the stack is not touched. TierPlan is away while swarm replaces the task. At the end the
  helper writes your update settings back.

A one-click update leaves out a mount of `/proc/1/net/route`, which newer kernels refuse (see
[The host route mount](#the-host-route-mount-remove-it-before-you-reboot)). A compose or stack file
that still has the line puts it back at the next deploy, so delete it there. Going back with
`docker run` or compose starts your old container with the mount, as it was; on a swarm the old
version runs without it. After a reboot into such a kernel that old container no longer starts, and
you have to make it again without the mount, as that section shows.

And it ends the same way:

3. The new version has 3 minutes, plus 1 second for every 5 MB of database, and at most 30 minutes,
   to become ready. It is then watched for 30 seconds. On a swarm it also has to run on TierPlan's
   node with the same data, or TierPlan goes back without waiting.
4. When it passes, the helper removes the old container, where there is one, and itself. Of the copies
   of the database it made for updates, it keeps the newest three.

Your stacks and containers keep running all the while. Until the new TierPlan has passed its checks,
so do your proxies. Open shells and log views end, and agents reconnect by themselves.

### What else gets updated

Before **Update now** the dialog shows **What else gets updated**:

- the proxies and virtual IPs, by environment;
- the agents and their scanner, by environment;
- **Skipped**: what this update leaves out, and why, such as a host that is offline or an
  environment with automatic agent updates off;
- **Needs a command from you**: the agents that TierPlan cannot update, each with its command. Run
  such a command after TierPlan itself has been updated, not before: it brings the agent to the new
  version, which the old server may refuse.

The list is how things stand now. TierPlan looks again before each step, so a node that has joined
meanwhile is updated too. With slow hosts the list can take up to 30 seconds to appear.

The order, after the new TierPlan has passed its checks:

1. **Proxies and virtual IPs, one environment at a time.** In each environment the proxy comes first,
   on a swarm one node at a time, and then the virtual IP. The environments go by name, and the one
   that serves TierPlan's own route goes last, so that you can watch the page for as long as possible.
2. **Agents and scanner, up to 2 environments at a time.** On a swarm the agents go one node at a
   time.

Each part is checked before the next one starts: a proxy has to connect again on the new version and
be ready, a virtual IP has to settle on one node, and an agent has to connect again.

The proxies restart, and connections that go through them are cut briefly. Where only one node can
hold a virtual IP, the address is unreachable for a few seconds. Open shells and log views on a node
end when its agent restarts.

Until a part's turn comes, TierPlan leaves its image alone. A proxy or virtual IP that waits still
gets new settings, and one that is missing is made at the server's version. **Update agent** by hand
is refused until the proxies and virtual IPs of every environment are done and the agent's own turn
has come.

A restart of TierPlan does not matter: the progress is in its database, and it carries on where it
was. The time it was not running counts against no time limit, and neither does the time in which it
let no agent or proxy connect because its own update was not over yet.

**Settings > About** has **View update progress**, which opens the progress page. The bell tells
instance admins when the update stops, is ended or is finished, and the jobs list has a row
**TierPlan update to X.Y.Z**. Only instance admins see the progress page.

Each part has a time limit. When it has passed, the part has failed, and
[the update stops](#when-an-update-stops).

| Part | Time limit |
| --- | --- |
| Proxies of a swarm | 15 minutes, plus 2 minutes for each node |
| Proxy of a standalone host | 5 minutes |
| Virtual IP | 3 minutes, plus 1 minute 15 seconds for each node. Before it starts, up to 5 minutes for another node to be ready to take the address |
| Agents of a swarm | 15 minutes, plus 45 seconds for each node |
| Agent of a standalone host | 13 minutes 30 seconds, of which up to 10 minutes for its image |

The time for the proxy of a standalone host starts when TierPlan has got its image and started it. An
image that takes longer than 30 minutes to arrive has failed too.

An environment that something else is changing is waited for up to 10 minutes and then skipped. A
host that cannot be reached is waited for 2 minutes and then skipped. A skipped part is not a
failure: the update goes on.

The step from 0.4.x to 0.5.0 is not ordered, because 0.4.x knows nothing of this: the proxies and
agents follow by themselves, in no set order. The first update you start with the button from 0.5.0
on is ordered. An update made by hand is not ordered either.

### While the update runs

This is about TierPlan's own step. Once the new version has passed its checks, TierPlan accepts
changes again while it updates the proxies and agents.

TierPlan accepts no change until the update has ended. That includes signing in, scripts, webhooks,
connections of agents, and scheduled work: a task that falls due meanwhile may wait until its next
time. A refused request is not kept. A script should wait and send it again: the API answers
`503 updating` with a `Retry-After` header, and [the API page](api.md#errors-by-code) says more. Send
a webhook again if you need it.

This is what makes going back safe: no change is accepted that could be lost. What a permitted read
writes about itself while the new version is checked, such as the audit entry of a viewed container
log or a last-used time, does go with a rollback.

On the host, leave these alone, in the words of the update dialog:

- **`docker run`:** Don't remove or prune containers on this host until the update is done. The old
  TierPlan container is the way back.
- **Compose:** Don't run docker compose for this project until the update is done. docker compose up
  can delete the old TierPlan container, and then there's no way back. Don't remove or prune containers
  either.
- **A swarm stack:** Until the update is done, don't deploy this stack, change TierPlan's service or
  prune this node. If something else changes the service, TierPlan stops the update and doesn't go back
  by itself.
- **A swarm service:** Until the update is done, don't change TierPlan's service or prune this node. If
  something else changes the service, TierPlan stops the update and doesn't go back by itself.

On a swarm that means no `docker stack deploy` of TierPlan's stack and no `docker service update` or
`docker service scale` of its service. Such a change ends the update as failed, since TierPlan does not
write over what you deployed. About then says so, and names the copy of the database from before the
update. With compose, a `docker compose up` can remove the old container, and then there is no way
back by itself.

### If the new version does not work

When the new version does not start, stops, turns unhealthy or is not ready in time, TierPlan goes
back to the version you had. With `docker run` and compose it removes the new container, puts the
database back as it was just before the update, and starts the old container under its name. On a
swarm it brings the service to 0 replicas, puts the database back, and starts it with the old image,
also when the registry is away. It does not use swarm's own rollback. After that the data from before
the update is the live database again: there is no file to put back by hand. On a swarm, a restart of
Docker or of the node while the new version is watched ends its task, so TierPlan usually goes back
then.

**Settings > About**, under **Last update**, says how the update ended. When it failed, instance
admins can read the end of the new version's log there, and on a swarm also what swarm said of a task
that failed. TierPlan hides the secrets it recognises. Read the lines before you pass them on.

If an update does not end, or TierPlan does not come back, see
[If a one-click update does not finish](#if-a-one-click-update-does-not-finish).

### The health check and your file

The image allows 35 minutes for a start, since a large database can take long to migrate, so swarm
replaces a TierPlan that hangs at its start only after that. A `healthcheck:` of your own in the
compose or stack file, or the health flags on a service, wins over the image's, and a short start
period there can end an update that needs longer.

Keep `update_config.order: stop-first` in your stack file. With `start-first` and
`failure_action: rollback`, a deploy that changes the image cannot take the data lock while the old
task holds it, and swarm rolls it back. With `start-first` and `failure_action: pause`, the default,
swarm stops at the failure and leaves the service naming the version that never ran, and the button
stays off with `spec_not_running` (see [the checks](#what-a-one-click-update-needs)).

### What it does not do

- It does not go back after an update that worked. For that see [Rolling back](#rolling-back).
- It never opens or changes your compose or stack file, which goes on naming what it named, and a
  later `docker compose up` or `docker stack deploy` reads that: see
  [When your file names an older version](#when-your-file-names-an-older-version).
- It does not touch the other services of your stack or project, and there is no schedule.
- It leaves swarm's rollback unused, and so should you. Do not run `docker service rollback` for
  TierPlan, during an update or after one: swarm knows nothing of the database, and a rollback can
  start the older version on the new database. The exception is a service whose last change was a
  deploy that failed while TierPlan went on running (`spec_not_running`): there the rollback only
  takes that deploy back. After a later change of the service, also by the same deploy run a second
  time, a rollback does not take it back: deploy the version and the settings that run instead.
- On Docker Engine 24 a MAC address chosen with `--mac-address` is not kept: the new container gets
  another one. Engine 25 to 29 keep it.
- On an engine with `userns-remap`, TierPlan can use the Docker socket only when its container runs
  with `--userns=host`. Without it there is no button.
- A TierPlan that shares another container's network (`--network container:…`) can't tell which
  container is its own. It has no one-click update, doesn't mark that container as itself on its
  pages, and can't publish itself through its ingress.

The button was tried on linux/amd64: for `docker run` on Docker Engine 24 to 29, and for compose, a
swarm stack and a swarm service on Engines 24 and 29, on a swarm of one node. On Engine 29 all four
were also updated and rolled back on a swarm of three managers and a worker that ran on one machine,
with TierPlan on a manager, and the way back by hand of this guide was run there for compose, a stack
and a service. It was not tried on arm64, with SELinux, with rootless Docker, on slow disks or on
network disks such as NFS. Neither a swarm on several machines nor a node that loses its power in the
middle of the update of a service was tried.

A reboot in the middle of an update of a `docker run` install was tried too: a machine with Debian 13
and Docker Engine 29 lost its power at eight points of an update. Each time TierPlan was back about a
minute later, on the new version or, where the new one had failed, on the old one with its data.

[What else gets updated](#what-else-gets-updated) was tried too, on Engine 29: a swarm of three
managers and a worker that ran on one machine, as one environment with ingress and a virtual IP and
with TierPlan on a manager, and one standalone host beside it. The proxies, the virtual IP and the
agents followed in their order. A proxy that never gets ready and an agent that never connects each
stopped the update, and **Try again**, **Skip and continue** and **End the update** were each used.
No scanner ran in it. It was not tried as a whole on Engine 24, nor on a swarm on several machines,
on a network that is slow or loses packets, on arm64, or with more than two environments on real
engines.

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
| `other_user` | TierPlan runs as another user than 1000, by `--user` or by `user:` in a compose file. The helper runs as user 1000 and could not read what TierPlan writes | Stop it, give everything in its data directory to user 1000 with `chown -R 1000:1000`, and start it again without that setting |
| `auto_remove` | The container was started with `--rm`, so there would be no way back | [Back it up and start it again](#when-you-must-not-replace-the-container) without `--rm` |
| `data_not_mounted` | The data directory is on no volume or bind mount | [Back it up and restore](#when-you-must-not-replace-the-container) into an install with a named volume |
| `data_tmpfs` | The data directory is in memory: a `--tmpfs` mount, or a `local` volume of `type=tmpfs` or `type=ramfs` | [Back it up and restore](#when-you-must-not-replace-the-container) into an install with a named volume |
| `data_anonymous` | The data directory is on an anonymous volume, which is easy to lose | Restore a backup into an install with a named volume |
| `data_not_local` | Only for a swarm service: the data directory is on a volume that every node can reach, such as NFS or CIFS, or on one of another driver than `local`, so its data can't be shown to stay on this node | Update by hand. For one click, take a backup and restore it into a service whose data is on a plain `local` volume or a bind mount |

On a swarm the data has to stay on TierPlan's node, since the new version is started there and nowhere
else. These count as reachable from every node: a volume of another driver than `local`, a `local`
volume of the type `nfs`, `nfs4`, `cifs`, `smb3`, `ceph`, `glusterfs` or `9p`, and one with an `addr=`
among its mount options. A bind mount counts as local, since the engine cannot tell what is behind it:
a network share that is mounted on the node and bound into TierPlan is not recognised. An install with
its data on such a volume is updated by hand, or moved with a backup to a plain `local` volume.

### The readiness checks

**Update readiness** makes five checks when you open the page and when you choose **Check again**.
For a swarm service on a manager it makes a sixth, `swarm`.
Reading them changes nothing on the host
(see [threat-model.md](threat-model.md)). A check that could not be made counts as not ready.

| Check | It passes when | When it does not |
| --- | --- | --- |
| `socket` | TierPlan can write to the Docker socket, the engine answers, and every kind of call an update makes gets through | Give TierPlan's user the socket's group (`TIERPLAN_DOCKER_GID`), mount the socket or set `DOCKER_HOST`, or check that Docker runs. A socket proxy has to let through creating, starting, stopping, restarting, renaming, updating and removing containers, running a command in one, and connecting one to a network, and besides these tagging an image with compose, updating a service on a swarm, and there listing the service's tasks and containers too |
| `swarm` | Only for a swarm service on a manager: the swarm has a leader, TierPlan's node is ready and active, so that swarm would start the new TierPlan on it, swarm is not still updating the service, and TierPlan's own task runs what the service now says. A paused earlier update does not stand in the way by itself | With no leader (`no_quorum`), check that enough managers run and reach each other. With a node that is not ready (`node_not_ready`), look at it with `docker node ls` on a manager. With a paused or drained node (`node_not_active`), make it active with `docker node update --availability active NODE-HOSTNAME`. With an update of the service still running (`update_running`), wait for it to finish, and look with `docker service ps` if it does not. With a service that says something other than what runs (`spec_not_running`), as after a deploy that failed and that swarm paused, an update that failed would go back to what the service says: deploy the version and the settings that run now. Where the failed deploy was the last change to the service, `docker service rollback NAME` on a manager takes it back instead. Then choose **Check again** |
| `space` | The volume of the data directory has enough room free | Free up space there, or make the volume larger |
| `idle` | No job, change to a stack or environment, restore, scheduled backup, certificate order or agent update is in progress | Wait for it to finish. Starting or stopping a container is not counted |
| `verified` | The offered release is verified | Choose **Check now** under **TierPlan updates**. With no release on offer it cannot be checked |
| `pulled` | The host TierPlan runs on has the image with exactly the verified digest. A tag alone does not count | Choose **Download** in the update dialog. For an install the button does not work with, run the `docker pull` command About shows, on that host (on a swarm, on TierPlan's node) |

The space check asks for three times the database, with its write-ahead log, to be free. One is for
the snapshot an update writes itself. Two are for the new version, which needs twice the database's
size free when it [starts on an older database](#what-happens-on-start) and refuses to start without
it, by which time the old one has stopped. `TIERPLAN_SKIP_PRE_MIGRATE_BACKUP` does not change this
check.

## When an update stops

This is about the proxies, virtual IPs and agents, after TierPlan itself was updated. If TierPlan's
own new version does not work, see [If the new version does not work](#if-the-new-version-does-not-work).

When a part fails, the update stops. A part is the proxy, the virtual IP or the agents of one
environment, all its nodes together. Nothing new starts. Work that is already under way finishes.
Then the update waits for you, for as long as it takes. What was not updated yet stays on its old
version, so your hosts run mixed versions until you decide.

### What to do first

1. Open the progress page: **View progress** on the bell, or **View update progress** in
   **Settings > About**. The box **The update stopped** has a block for each failed part: what
   failed, on which nodes, and whether it was rolled back. The steps below the box show which
   version each part is on.
2. Find the cause. The server's log has more. On a swarm, `docker service ps SERVICE --no-trunc` on a
   manager shows why a task failed, where `SERVICE` is `tierplan-ingress`, `tierplan-keepalived` or
   `tierplan-agent` (`<stack>_tierplan-agent` for an install from the stack file).
3. Where the box shows a command, see [Put a part back by hand](#put-a-part-back-by-hand).
4. Choose what happens next: see [Choose what happens next](#choose-what-happens-next).

### What was rolled back

The box says one of these about each failed part:

| The box says | What it means |
| --- | --- |
| It was rolled back and runs X.Y.Z again. | The part is on the version it had. |
| Nothing was changed. | The part never got the new version. |
| It wasn't rolled back. | The part may run the new version, or be only partly updated. |
| TierPlan can't tell whether it was rolled back. Check it on the host. | TierPlan could not read the host. |

Who rolls back depends on the part:

- **Proxies and virtual IPs of a swarm:** swarm does, when a new task does not start, stops or
  turns unhealthy. TierPlan does not write the old version itself. A proxy that is healthy but cannot
  connect to TierPlan is therefore not put back.
- **The proxy of a standalone host:** TierPlan does, onto the image it had. A standalone proxy that
  never becomes ready is reported as **It didn't finish in time.**
- **Agents of a swarm:** swarm does, when a new agent has not connected (the agent's
  [health check](agent.md#the-health-check)). An agent service
  [that still pauses](agent-updates.md#a-swarm-update-that-paused) is put back by TierPlan, through
  an agent on a manager. New agents that connected and are healthy stay, also when the part failed
  for another reason, such as their scanner version.
- **The agent of a standalone host:** the helper that updates it does, when the new agent does not
  connect.

### Put a part back by hand

Where a swarm part was not rolled back, the box can show a command for a manager. It names the exact
image the part had, with its digest, so copy it from the page. It has this form. Run only the line
for the part that failed:

```sh
# the proxy
docker service update --image 'ghcr.io/ianglennon/tierplan-ingress:<version>' 'tierplan-ingress'
# the virtual IP
docker service update --image 'ghcr.io/ianglennon/tierplan-keepalived:<version>' 'tierplan-keepalived'
# the agents, installed with the command
docker service update --image 'ghcr.io/ianglennon/tierplan-agent:<version>' 'tierplan-agent'
# the agents, installed from the stack file
docker service update --image 'ghcr.io/ianglennon/tierplan-agent:<version>' '<stack>_tierplan-agent'
```

TierPlan leaves what you put back alone while the update is stopped, and after **Skip and continue**.
After **End the update** it updates the part again.

A standalone host gets no such command. For its proxy, mend the cause and choose **Try again**. For an
agent that did not come back, see
[Recovering an interrupted standalone update](agent-updates.md#recovering-an-interrupted-standalone-update).

### Choose what happens next

Only an instance admin can choose, in the browser, with their password. Each failed part has its own
**Try again** and **Skip and continue**, and the update goes on once each has been decided.
**End the update** is for the whole update.

- **Try again** updates that part to the new version once more. If it works, the update carries on
  with the rest. If it fails, the update stops again. Choose it when you have mended the cause.
- **Skip and continue** leaves that part out. It stays on the version it has until the next TierPlan
  update, or until you update it by hand. TierPlan goes on with the rest, which starts updates on
  other hosts. Choose it when the part can wait and the rest cannot. If none of an environment's
  proxies was updated and you skip them, its virtual IP is skipped too, unless those proxies already
  answer on the new version.
- **End the update** releases everything at once, what failed and what you skipped after a failure
  included. Everything not updated yet then updates by itself, in no set order, and nothing stops if
  one fails. What failed can fail again. Agents in environments with automatic updates off stay as
  they are. You cannot pick the update up again. Choose it when you want the rest to move now, and
  you will look after what fails yourself.

To update a skipped part by hand:

- **Agents:** open the environment's settings and turn off **Update agents automatically**. Only then
  does its node list offer **Update agent**. Use it, and turn the setting on again once the agents are
  updated.
- **A proxy or virtual IP of a swarm:** run the command above with the version that TierPlan now runs.
- **The proxy of a standalone host** waits for the next TierPlan update.

### A newer update, or another version

While an update is stopped, you can still update TierPlan to a newer release. The dialog says that an
update is waiting and lists what it did not update. Starting it closes the stopped one. If the new
TierPlan does not work and TierPlan goes back, the stopped update is back and waits for you again.

If you put another version of TierPlan on by hand, newer or older, an update that is running or
stopped is closed. Nothing is held any more, and the proxies and agents follow by themselves.

## When your file names an older version

A one-click update changes the container or the service, never your compose or stack file. So the file
goes on naming the image it named before, and a later `docker compose up` or `docker stack deploy` from
it can start that older TierPlan on a database that the newer one has changed. Correct the file after
an update.

About tells you when. Under **Your compose file** or **Your stack file** it shows what the file named
when it was last applied. TierPlan never opens the file. It reads that from a label: a stack deploy puts
one on the service, and a one-click update puts one on the new container of a compose project, saying
what the old one was made from. So only applying the file changes what About says.

### What About says

| About says | What it means |
| --- | --- |
| That matches the TierPlan that's running. | Nothing to do. |
| When it was last applied, your compose file named IMAGE, which is newer than the TierPlan that's running. | No warning. Applying that file upgrades TierPlan, so [back up first](#before-you-upgrade). |
| When it was last applied, your compose file named TierPlan vX.Y.Z. | The file is older than what runs. Change it, as below. The bell carries a warning until then. |
| When it was last applied, your compose file named another image than the one TierPlan runs. | The line names another digest than the one that runs, and no older version can be told. Change it as below, unless you want that image. The bell warns of this too. |
| TierPlan can't tell how that compares with the version that's running. | The file names `edge` or a tag of your own. Make sure that it isn't older than what runs. |
| TierPlan can't tell which version your compose file named. | No image reference could be read. Check the image line. |
| TierPlan couldn't read which image your compose file last named. | The engine did not answer. Choose **Check again** under Update readiness. |
| TierPlan runs on a swarm worker, so it can't read which image your stack file last named. | Check the image line before your next deploy. |

For a stack file the sentences say stack file.

### Change the file and apply it

Change only the image line of TierPlan's service, to the floating tag of the minor version that runs:

```yaml
image: ghcr.io/ianglennon/tierplan:0.5
```

or to the exact version that runs with its digest, `X.Y.Z@sha256:DIGEST`, which About shows filled in.
Keep your own repository if you use a mirror. If the line has a digest after the tag, replace the whole
reference: a new tag alone doesn't mend it, since Docker runs the digest and ignores the tag. If the
file takes the version from a variable, such as `${TIERPLAN_VERSION}`, change the variable instead.
If the file has a `/proc/1/net/route` line, delete it too: see
[The host route mount](#the-host-route-mount-remove-it-before-you-reboot).

Applying the file makes a new container, or on a swarm a new task. About writes no commands where a
new container or task would not have the data, or where it could not read the volume that holds it.
Look before you apply the file then, or `docker compose up` or `docker stack deploy` can start
TierPlan on an empty data directory. On the node that runs TierPlan, with the name that `docker ps`
shows in place of `CONTAINER`:

```sh
docker inspect --format '{{range .Mounts}}{{.Type}} {{.Name}} {{.Source}} -> {{.Destination}}{{println}}{{end}}' CONTAINER
```

Read the line of the data directory (`/data`, or the folder in `TIERPLAN_DATA_DIR`) or, without one,
of the nearest folder above it. A new container or task has the data when that line is:

- a `bind`;
- a `volume` with a name of its own, where `docker volume inspect NAME` shows no `type` of `tmpfs` or
  `ramfs` among its `Options`;
- with compose only, an anonymous volume (its name is 64 hexadecimal digits), which compose gives to
  the next container.

With no such line, with a `tmpfs` line, or on a swarm with an anonymous volume, a new one would not
have the data. Don't apply the file: [back the data up and restore it](#when-you-must-not-replace-the-container)
into an install with a named volume, and correct the file of that install.

Then apply the file. With compose, in the folder of your compose file, with the same `-p`, `-f` and
`--env-file` options as always and with your service's name in place of `tierplan` if it has another:

```sh
docker compose pull tierplan
docker compose up -d --no-deps tierplan
```

This restarts TierPlan once, with either line.

For a stack, on a manager, with the path of your stack file in place of `STACK_FILE` and your stack's
name in place of `tierplan` (`docker stack ls` lists them). Under another name the command can make a
second stack with a second TierPlan.

```sh
docker stack deploy -c STACK_FILE tierplan
```

With the `X.Y` line this restarts TierPlan once, on the version that runs or a newer patch release of
that minor. With the exact line it stays as it is. The whole file is deployed, so set the environment
variables it reads as you did before, keep the update order at `stop-first`, and check the placement
constraint, as under [Upgrade a swarm stack](#upgrade-a-swarm-stack). Add `--with-registry-auth` if you
deploy with it.

The warning goes once the corrected file has been applied. Reload About to check.

### A floating tag

Where your compose file names the floating tag of the minor that runs (`0.5`), an update within that
minor moves that tag on this host to the new image. So compose goes on matching, About says so, and the
next `docker compose up -d` recreates TierPlan once, on the new version. If a socket proxy kept the tag
from being moved, run `docker compose pull tierplan` before your next `up`. A stack needs no such move:
the next `docker stack deploy` looks the tag up in the registry, and restarts TierPlan once, on the
running version or a newer patch release. An update to a new minor (0.5 to 0.6) leaves the file's line
old in both.

### When there is no such warning

A `docker run` install and a swarm service made by hand have no file, so there is nothing to warn of.
Where a script of your own makes the container or the service, change the image there. A TierPlan on a
swarm worker cannot read what your stack file named, and About says so.

### An older TierPlan says that the database is newer

An older TierPlan that was started from the file does not run on the newer database. Its log says
`the database schema is newer than this TierPlan version`, and the database is left as it is. Correct
the image line as above and apply it: the newer TierPlan starts again, with your data as it was. Don't
restore a snapshot for this, which would lose what was saved since the update.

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

A one-click update that fails goes back by itself, and needs none of the steps here; where it could
not, see [If a one-click update does not finish](#if-a-one-click-update-does-not-finish). One that worked
left its copy of the database from before it in `backups/`, as
`preupdate-<version>-<time>.db`. Those are used in the same way as the snapshot below, with the image
of the version you go back to.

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
   A new version that keeps failing to change the database names that snapshot in the log of its last
   start, and keeps only that one of the upgrade. Up to v0.4 a new version took another one at each
   restart, and only the newest three are kept: if there are several from such an upgrade, take the
   oldest.
4. Copy it over the database, with its name in place of `SNAPSHOT`, and delete the write-ahead log,
   so that SQLite does not replay the newer database's log over the restored file:

   ```sh
   docker run --rm --volumes-from tierplan alpine sh -c \
     'cp /data/backups/SNAPSHOT /data/tierplan.db && rm -f /data/tierplan.db-wal /data/tierplan.db-shm'
   ```

5. Start the older image on the same volume.

After you went back from a one-click update that worked, **Last update** on the About page and the audit
log still say that TierPlan was updated. That is right: it was, before you went back.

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

## If a one-click update does not finish

This part is for an update that seems stuck, or a TierPlan that doesn't come back after one. It is
written to be read while TierPlan is down. Everything here is done on the host where TierPlan runs,
with Docker alone. Your stacks and containers keep running meanwhile, and so do your proxies: they
are updated only after TierPlan itself has passed its checks.

Don't remove or prune containers on this host, and don't remove any volume.

Which parts are for you:

- **`docker run`:** [Wait first](#wait-first), then [Look](#look) and the parts that its table names.
- **Compose:** the same. With compose, the names in those parts are your container's, such as
  `tierplan-tierplan-1`. Do not run `docker compose up` before the end. If a `docker compose up`
  has removed the old container already, go to
  [If the old container is gone](#if-the-old-container-is-gone).
- **A swarm stack or service:** [Wait first](#wait-first), then [Look on a swarm](#look-on-a-swarm)
  and the parts that its table names. Work on a manager, and on TierPlan's node, where its containers
  and its data are.

### When TierPlan refuses to start

A TierPlan that finds the database only partly put back does not start, rather than make a new, empty
one. Its log says `TierPlan does not start: an update was putting the database from before it back and did not finish`,
and names the helper and the files. While the helper runs, give it time: it finishes the move. If the
helper is gone, go back by hand, with the step that puts the database back: step 3 of
[Go back by hand](#go-back-by-hand), or step 4 of
[Go back by hand on a swarm](#go-back-by-hand-on-a-swarm). The step after it sets the update aside,
which ends the refusal.

### Wait first

A second container, the helper, does the update. It goes on by itself, also after a restart of Docker
or of the host. Give it time:

- the new version has 3 minutes, plus 1 second for every 5 MB of database, and at most 30 minutes, to
  become ready
- it is then watched for 30 seconds
- going back to the old version can take 3 minutes more
- when Docker itself was away meanwhile, the helper waits for it, and goes on within about 5 minutes
  after Docker is back
- on a swarm, when the service cannot be changed or read on the way back, the helper ends with no
  result, is started again and goes on, until it can

On a swarm, after a restart of the node or of Docker, swarm may make no new task for the new version
by itself. The helper then waits for as long as the new version may take before it goes back, so
allow for that time once more.

For a database under 1 GB, wait 15 minutes. While TierPlan answers in the browser, leave the
containers as they are, unless the next paragraph applies. It looks after the helper itself. When the helper gives no sign and cannot be
started again for 10 minutes, TierPlan
[ends the update itself](#tierplan-ended-the-update-itself).

If changes stay paused for longer, look at TierPlan's log with `docker logs`, or `docker service logs`
on a swarm. When it says `a file of the update cannot be read`, the data volume is damaged and neither
of the two goes on: go back by hand.

On a swarm the helper can go on ending and being started again and never get through: a manager keeps
answering with an error, the node is no longer a manager, or a file that the helper wrote can't be
read. Each time it ends so, its log says where things stand: the step, whether the data from before the
update is put back, where the snapshot is, what swarm last said of the service and, once the data is
back and the old TierPlan is not started, the command that starts it. Read it on TierPlan's node, with
the helper's name in place of `HELPER-NAME`:

```sh
docker ps -a --format '{{.Names}}' --filter "name=tierplan-update-helper-"
docker logs --tail 20 HELPER-NAME
```

Stop waiting when this has gone on for longer than the times above, the helper ends with the same
error each time, and you can't put the cause right. Then:

- If the log says `the data from before the update is put back` and the old TierPlan runs: do
  steps 1 and 5 of [Go back by hand on a swarm](#go-back-by-hand-on-a-swarm), which remove the helper
  and set the update aside, and put your settings back as the end of that part says. Nothing else is
  needed.
- In every other case: [go back by hand on a swarm](#go-back-by-hand-on-a-swarm), whatever
  `result.json` says, and leave out step 4 only if the log says that the data is put back.

### Look

Open one shell on the host, and run every command of this part in it.

```sh
docker ps -a --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
```

An update uses these names. `tierplan` stands for your container's name, and `ID` for one long text
of letters, digits and dashes, the same in each name of one update.

| Name | What it is | When |
| --- | --- | --- |
| `tierplan` | The old TierPlan | Until the update renames it, and again once it went back |
| `tierplan-ID` | The old TierPlan | From the rename on |
| `tierplan` | The new TierPlan | Beside `tierplan-ID`, and alone once the update worked |
| `tierplan-update-helper-ID` | The helper | While the update runs |

So the name alone does not say which TierPlan is the old one. When `tierplan-ID` is there, it is the
old one and `tierplan` is the new one.

Put your container's name and the ID into the shell. Where no name shows an ID, leave `PASTE-THE-ID`
as it is for now.

```sh
NAME=tierplan
ID=PASTE-THE-ID
OLD="$NAME-$ID"
docker inspect "$OLD" >/dev/null 2>&1 || OLD="$NAME"
echo "$OLD"
```

`echo` shows the name of the old container as it is now. Then read what the update wrote into the data
volume. With `TIERPLAN_DATA_DIR` set, use that folder in place of `/data`, here and below.

```sh
docker run --rm --volumes-from "$OLD" alpine sh -c \
  'cd /data && ls -l . backups; echo; tr "," "\n" < selfupdate/plan.json; echo; if [ -f selfupdate/result.json ]; then tr "," "\n" < selfupdate/result.json; else echo "no result"; fi'
```

`alpine` is a small image that Docker pulls if the host lacks it. Any image with `sh`, `ls`, `cat`,
`tr`, `cp`, `mv` and `grep` does. On an engine with `userns-remap`, add `--userns=host` to every
`docker run` of this page.

Without a `plan.json` but with a `plan.json.unreadable`, TierPlan could not read the file and put it
aside: read what you can from that one.

Write these down from `plan.json`:

- `updateId`: the ID. If you had none, set `ID` and `OLD` again with it.
- `name` and `maximumRetryCount` under `restartPolicy`: the restart policy your container had.
- `snapshot`: the file in `backups/` that holds the database from before the update.
- `imageId` under `from`: the image of the old TierPlan. This command shows the same for `$OLD`,
  unless somebody removed [the old container](#if-the-old-container-is-gone):

  ```sh
  docker inspect --format '{{.Image}}' "$OLD"
  ```

`result.json` says how the update ended. It has not ended when there is `no result`, and also when
the `updateId` in it is not your ID, because that result is of an earlier update. Then choose:

| What `result.json` says | What to do |
| --- | --- |
| no result | [Let TierPlan finish the update](#let-tierplan-finish-the-update) |
| `"outcome":"updated"` | The update worked. [Keep the new version](#when-the-update-worked) |
| `"reason":"restore_failed"` | **Start no TierPlan.** [Go back by hand](#go-back-by-hand) |
| `"reason":"state_changed"` and `"by":"server"` | [TierPlan ended the update itself](#tierplan-ended-the-update-itself) |
| another reason with `"by":"server"` | Nothing was changed. Start TierPlan: `docker start "$NAME"` |
| anything else | [Go back by hand](#go-back-by-hand) |

### Let TierPlan finish the update

This is for an update with no result. A TierPlan that starts in the middle of an update sees it, and
makes a new helper if there is none. The helper then finishes the update: it goes back to the old
version, or carries on with the new one.

Use this only when the listing of `/data` above shows `tierplan.db`. Without it, a TierPlan that
starts refuses to, or makes a new, empty database: [go back by hand](#go-back-by-hand) instead.

1. Remove the helper. It is safe: what it has done is written in the data volume. `No such container`
   means that it is gone already.

   ```sh
   docker rm -f "tierplan-update-helper-$ID"
   ```

2. Choose which TierPlan to start, from the listing under [Look](#look):

   - When there is one TierPlan container, start that one.
   - When there are two and the status of `tierplan` is `Created`, the new one never ran. Start the
     old one, `tierplan-ID`.
   - When there are two and `tierplan` shows anything else, the new one has run. Start `tierplan`.

   Put the name of the one you chose after `docker start`. Two TierPlans must never run on the same
   data, so start no second one.

   ```sh
   docker start "$OLD"
   ```

3. Wait, as under [Wait first](#wait-first). TierPlan starts and makes a new helper. It refuses
   changes, signing in among them, until the outcome is settled. The update has ended when you can
   sign in and no helper is listed any more:

   ```sh
   docker ps -a --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
   ```

   While the helper is listed, it is still at work, so leave everything as it is.

4. Sign in. **Settings > About**, under **Last update**, says how it ended.

If the TierPlan you started stops again, if no new helper shows up within a minute, or if nothing
changes for 15 minutes, [go back by hand](#go-back-by-hand).

### Go back by hand

This puts the old TierPlan back, with the database from before the update. Follow every step in this
order. The database is touched only after nothing of TierPlan runs any more.

1. Stop the helper, then every TierPlan of the update, and remove the helper. `No such container`
   only says that one of them is not there.

   ```sh
   docker stop "tierplan-update-helper-$ID"
   docker stop "$NAME"
   docker stop "$OLD"
   docker rm -f "tierplan-update-helper-$ID"
   ```

2. Make sure that none of them runs. This must print nothing:

   ```sh
   docker ps --format '{{.Names}}' | grep -E "^($NAME|$NAME-$ID|tierplan-update-helper-$ID)\$"
   ```

   If it prints a name, stop that container and run this again. Don't go on while it prints anything.

3. Put the database back, **only** when `result.json` said `"reason":"restore_failed"`, when there was
   no result, or when TierPlan refused to start
   [with the database partly put back](#when-tierplan-refuses-to-start). In every other case leave the
   database as it is, and go on with step 4.

   The file to take is the one `snapshot` names in `plan.json`, and no other. List the folder again:

   ```sh
   docker run --rm --volumes-from "$OLD" alpine ls -l /data /data/backups
   ```

   If that file is not in `backups/` and `tierplan.db` is there, it has been put back already: go on
   with step 4. If that file is not in `backups/` and `tierplan.db` is not there either, stop: do not
   go on with these steps, and start no TierPlan, or it makes a new, empty database. A backup of your
   own is then the way back, as under [Rolling back](#rolling-back). If the file is there, put its name
   in place of `SNAPSHOT` and run this. It copies, so the file stays in `backups/`, and it needs free
   space for one more database.

   ```sh
   docker run --rm --volumes-from "$OLD" alpine sh -c \
     'cp -p /data/backups/SNAPSHOT /data/tierplan.db.new && rm -f /data/tierplan.db-wal /data/tierplan.db-shm && mv /data/tierplan.db.new /data/tierplan.db && echo "the database is back"'
   ```

   Go on only when it printed `the database is back`. When it did not, the database is as it was:
   free some space and run it again.

4. When there are two TierPlan containers, save the log of the new one, then remove it. Never add
   `-v`. With one container this does nothing.

   ```sh
   if [ "$OLD" != "$NAME" ] && docker inspect "$OLD" "$NAME" >/dev/null 2>&1; then
     docker logs "$NAME" > tierplan-new-version.log 2>&1
     docker rm "$NAME"
   fi
   ```

5. Give the old container its name back:

   ```sh
   [ "$OLD" = "$NAME" ] || docker rename "$OLD" "$NAME"
   ```

6. Give it its restart policy back, with the `name` from `restartPolicy` in place of `POLICY`. With
   `on-failure`, add `maximumRetryCount` after a colon, as in `on-failure:3`. Leave the step out when
   the name is empty or `no`.

   ```sh
   docker update --restart=POLICY "$NAME"
   ```

7. Set the update aside, then start TierPlan. Without the first command TierPlan would see an update
   that has not ended and make a new helper to carry it on.

   ```sh
   docker run --rm --volumes-from "$NAME" alpine mv /data/selfupdate/plan.json /data/selfupdate/plan.json.ended
   docker start "$NAME"
   docker logs --tail 100 "$NAME"
   ```

8. Sign in and check the version at the foot of the page. **Settings > About**, under **Last update**,
   records the update as not done. Where it had no result, TierPlan says that it stopped before the
   update began: that is how it records an update that was ended by hand.

If TierPlan stops at once and its log says that `the database schema is newer than this TierPlan
version`, the data of the new version is still in place. Stop it, put the file that `snapshot` names
back with the command of step 3, and start it again.

### When the update worked

The new TierPlan is the one named `tierplan`, and its database is the live one. Copy nothing. If it is
stopped, start it with `docker start "$NAME"`. Once it answers, the helper and the stopped old
container can go, if they are still there:

```sh
docker rm -f "tierplan-update-helper-$ID"
docker rm "$NAME-$ID"
```

### If the old container is gone

Somebody removed it, so there is no container to go back to. The container named `tierplan` is the new
version, and it may be stopped. Keep it: remove the helper, stop the container, set the update aside,
give the container the restart policy from `plan.json` (see step 6 of
[Go back by hand](#go-back-by-hand)) and start it.

```sh
docker rm -f "tierplan-update-helper-$ID"
docker stop "$NAME"
docker run --rm --volumes-from "$NAME" alpine mv /data/selfupdate/plan.json /data/selfupdate/plan.json.ended
docker update --restart=POLICY "$NAME"
docker start "$NAME"
```

If your container had more than one network, check that the new one has them all, and add a missing
one with `docker network connect`. `networks` in `plan.json` lists them.

To have the old version instead, stop the new one, put the database back and remove the new container,
in this order. Take the file that `snapshot` names in place of `SNAPSHOT`. This loses whatever was
changed since the update. Run the commands one at a time, and go on only when the copy printed
`the database is back`.

```sh
docker rm -f "tierplan-update-helper-$ID"
docker stop "$NAME"
docker run --rm --volumes-from "$NAME" alpine sh -c \
  'cp -p /data/backups/SNAPSHOT /data/tierplan.db.new && rm -f /data/tierplan.db-wal /data/tierplan.db-shm && mv /data/tierplan.db.new /data/tierplan.db && echo "the database is back"'
docker run --rm --volumes-from "$NAME" alpine mv /data/selfupdate/plan.json /data/selfupdate/plan.json.ended
docker rm "$NAME"
```

`No such file` from the command with `mv` only says that the update had been set aside already.

Then start the old version with the `docker run` command of
[Upgrade with docker run](#upgrade-with-docker-run), with the image tag of the old version. With
compose, put the old image in your compose file, by its exact version (`X.Y.Z`), and run steps 3 and
4 of [Upgrade with compose](#upgrade-with-compose).

### TierPlan ended the update itself

When the helper gave no sign and could not be started again for 10 minutes, the TierPlan that is
running ends the update. **Last update** then says that it failed, and that TierPlan can't say that
everything is as it was. The version that runs works with the live database and accepts changes.
Nothing was stopped, removed or put back.

Look at the version at the foot of the page first. The server log names what is left: for each
container its ID, its name now and whether it runs, and the snapshot.

```sh
docker logs "$NAME" 2>&1 | grep "the update helper is lost"
```

If that says `No such container`, the running TierPlan is still `tierplan-ID`: use `"$NAME-$ID"` in
the command. Set `NAME`, `ID` and `OLD` as under [Look](#look).

**The old version runs.** Keep it. Remove the helper, and the new container if there is one. Then give
the old one its name, and check its restart policy. If Docker says that the container named
`tierplan` is running, do not force it: check the version again.

```sh
docker rm -f "tierplan-update-helper-$ID"
if [ "$OLD" != "$NAME" ] && docker inspect "$OLD" >/dev/null 2>&1; then
  docker inspect "$NAME" >/dev/null 2>&1 && docker rm "$NAME"
  docker rename "$OLD" "$NAME"
fi
docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "$NAME"
```

If that is not the policy you chose, set it: `docker update --restart=unless-stopped "$NAME"`.

**The new version runs.** Keep it: nothing is missing. Remove the helper, and once you are content,
the stopped old container. The snapshot in `backups/` can stay or be deleted.

```sh
docker rm -f "tierplan-update-helper-$ID"
docker rm "$NAME-$ID"
```

Never start the old container while the new one runs.

Going back from the new version is possible with the snapshot only, and **everything that was changed
since the update is lost**. An update by hand to a newer version is usually better. If you go back all
the same, do it before you remove the old container: follow [Go back by hand](#go-back-by-hand), and
do its step 3 although `result.json` says `"by":"server"`.

### Look on a swarm

Open one shell on TierPlan's node, which has to be a manager, and run every command of these parts in
it. Put your service's name into it: a stack named `tierplan` has the service `tierplan_tierplan`, and
`docker service ls` lists them all.

```sh
SERVICE=tierplan_tierplan
```

```sh
docker service ps --no-trunc "$SERVICE"
docker ps -a --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
docker service inspect --format '{{.Spec.Mode.Replicated.Replicas}} {{.Spec.TaskTemplate.ContainerSpec.Image}}' "$SERVICE"
docker service inspect --format '{{range .Spec.TaskTemplate.ContainerSpec.Mounts}}{{.Type}} at {{.Target}}, from:{{println}}{{.Source}}{{println}}{{end}}' "$SERVICE"
```

The first shows the tasks and why one failed. The second shows the containers: TierPlan's are named
after the service, and the helper `tierplan-update-helper-` and a long ID. The third shows how many
replicas the service has and which image it names. The last shows the mounts: for each a line with its
type and target, and on the next line its source, which is a volume's name or a folder of the node. The
data's mount is the one whose target is `/data`, or the folder in `TIERPLAN_DATA_DIR`. Where no mount
has that target, it is the one of the nearest folder above it.

Put its source into the shell, between the quotes and as it stands: a folder's name may hold a space.
A volume name with a typing error makes a new, empty volume, so copy it.

```sh
DATA="PASTE-THE-SOURCE"
```

Some installs keep a part of the data on a mount of its own, such as a share at `/data/backups`: a
line whose target lies below the data's target. Add every such line to each `docker run` of these parts,
after `-v "$DATA":/data`, at the same place below `/data`, as in `-v "SOURCE":/data/backups` with the
line's source in place of `SOURCE`. Without it, these commands show an empty folder there.

Then read what the update wrote into the data. A service's containers come and go with its tasks, so
this reads through the volume itself. Mount it at `/data`, as the command does, also with
`TIERPLAN_DATA_DIR` set. Where the data directory lies below that mount's target, as with
`TIERPLAN_DATA_DIR=/data/tp` on a volume at `/data`, the data is in that subfolder: in every command
of these parts write `/data/tp` wherever it names `/data` or something in it, but leave
`-v "$DATA":/data` as it is.

```sh
docker run --rm -v "$DATA":/data alpine sh -c \
  'cd /data && ls -l . backups; echo; tr "," "\n" < selfupdate/plan.json; echo; if [ -f selfupdate/result.json ]; then tr "," "\n" < selfupdate/result.json; else echo "no result"; fi'
```

`alpine` is a small image that Docker pulls if the node lacks it. On an engine with `userns-remap`,
add `--userns=host` to every `docker run` of these parts. Without a `plan.json` but with a
`plan.json.unreadable`, read what you can from that one.

Write these down from `plan.json`:

- `updateId`: the ID.
- `snapshot`: the file in `backups/` that holds the database from before the update.
- `image` under `service`: the image the service named before the update.
- `imageId` and `version` under `from`: the old TierPlan.
- `updateSettings` under `service`, if it is there: your update settings.

```sh
ID=PASTE-THE-ID
```

`result.json` says how the update ended. It has not ended when there is `no result`, and also when
the `updateId` in it is not your ID. First look for the helper. While it is listed as `Up`,
[wait](#wait-first) and leave everything as it is. If it is listed but not running, start it with
`docker start "tierplan-update-helper-$ID"` and wait. With no helper, choose:

| What stands there | What to do |
| --- | --- |
| no result, and a task of TierPlan is running, and `tierplan.db` is there | Wait. TierPlan makes a new helper, which finishes the update |
| no result, and the service has 0 replicas or no task stays running | **TierPlan cannot leave this by itself**: [go back by hand](#go-back-by-hand-on-a-swarm), with step 4. If the node was drained, [see below](#if-the-node-was-drained) first |
| `"outcome":"updated"` | The update worked. Keep the new version |
| `"outcome":"rolled_back"` | The data is back. If the old version runs, there is nothing to do. If the service has 0 replicas, go back by hand, without step 4 |
| `"reason":"restore_failed"` | **Start no TierPlan.** Go back by hand, with step 4 |
| `"reason":"old_unhealthy"` | The data is back and the service names the old image. Look why it does not start, with `docker service ps --no-trunc` and `docker service logs` |
| `"reason":"create_failed"` and `"by":"helper"` | TierPlan couldn't change its service. With `"nothingChanged":true` it runs as before. With `"dataRestored":true` the data is back: if the service has 0 replicas, go back by hand, without step 4. With neither, the service stays with the new version on its data, and `snapshot` is in `backups/`: keep the new version if it works, or go back by hand, with step 4 |
| `"reason":"state_changed"` and `"by":"helper"` | Somebody else changed the service, and TierPlan left it as they made it. With `"dataRestored":true` the data from before the update is back. Without it the data is as it was then, and `snapshot` is still in `backups/`. To return to the old version, go back by hand, with step 4 only if `dataRestored` is not `true` |
| `"reason":"state_changed"` and `"by":"server"` | TierPlan ended the update itself: see below |
| another reason with `"by":"server"` | Nothing was changed. TierPlan runs as before |
| anything else | If you can sign in, there is nothing to do. Otherwise go back by hand, without step 4 |

Going back from a version that has been in use loses what was changed since the update.

When TierPlan ended the update itself, it could not start the helper again for 10 minutes. The version
that runs works with the live database, so keep it: nothing was stopped, removed or put back. Its log
says what is left:

```sh
docker service logs "$SERVICE" 2>&1 | grep "the update helper is lost"
```

The service may still have the update settings that the update used: stop-first, parallelism 1, pause
on failure. Set yours back, as under [Go back by hand on a swarm](#go-back-by-hand-on-a-swarm), and
remove the helper if it is listed, with `docker rm -f "tierplan-update-helper-$ID"`.

### Go back by hand on a swarm

This puts the old TierPlan back into the service. `SERVICE`, `ID` and `DATA` are set as under
[Look on a swarm](#look-on-a-swarm). Follow every step in this order. The database is touched only
after nothing of TierPlan runs any more. Do not use `docker service rollback`: it knows nothing of the
database, and it can start the newer version on it.

1. Stop the helper and remove it. `No such container` only says that it is not there.

   ```sh
   docker stop "tierplan-update-helper-$ID"
   docker rm -f "tierplan-update-helper-$ID"
   ```

2. Take the service's replica away. The command waits until swarm has done it.

   ```sh
   docker service scale "$SERVICE=0"
   ```

3. Make sure that nothing of the update runs. This must print nothing:

   ```sh
   docker ps --format '{{.Names}}' --filter "label=com.docker.swarm.service.name=$SERVICE"
   docker ps --format '{{.Names}}' --filter "name=tierplan-update-helper-$ID"
   ```

   If it prints a name, wait a moment and run it again. If the helper is listed again, a TierPlan that
   started meanwhile has made a new one: remove it as in step 1. Don't go on while it prints anything.

4. Put the database back, **only** when the table or [Wait first](#wait-first) said so, or when
   TierPlan refused to start. In every other case leave the database as it is, and go on with step 5. The file to take is the one
   `snapshot` names in `plan.json`. List the folder:

   ```sh
   docker run --rm -v "$DATA":/data alpine ls -l /data /data/backups
   ```

   If that file is not in `backups/` and `tierplan.db` is there, it has been put back already: go on
   with step 5. If that file is not in `backups/` and `tierplan.db` is not there either, stop: do not
   set the update aside, or TierPlan starts on a new, empty database. Look whether the command has
   every mount of the data, as under [Look on a swarm](#look-on-a-swarm). If the file is nowhere, a
   backup of your own is the way back, as under [Rolling back](#rolling-back). If the file is there,
   put its name in place of `SNAPSHOT` and run this. It copies, so the file stays in `backups/`, and
   it needs free space for one more database.

   ```sh
   docker run --rm -v "$DATA":/data alpine sh -c \
     'cp -p /data/backups/SNAPSHOT /data/tierplan.db.new && rm -f /data/tierplan.db-wal /data/tierplan.db-shm && mv /data/tierplan.db.new /data/tierplan.db && echo "the database is back"'
   ```

   Go on only when it printed `the database is back`.

5. Set the update aside. `No such file` only says that it had been set aside already.

   ```sh
   docker run --rm -v "$DATA":/data alpine mv /data/selfupdate/plan.json /data/selfupdate/plan.json.ended
   ```

6. Choose the old image. Take `image` under `service` if it ends in `@sha256:` and a long number.
   Otherwise take `imageId` under `from`, which starts with `sha256:`. Put it into the shell:

   ```sh
   IMAGE=PASTE-THE-IMAGE
   ```

7. Start it, with one replica:

   ```sh
   docker service update --no-resolve-image --update-order stop-first --update-failure-action pause \
     --image "$IMAGE" --replicas 1 "$SERVICE"
   ```

   If the command says `No such image` and that the update is paused, the node no longer has that image.
   Use the old release from the registry instead, with `from`'s `version` without the `v` in place of
   `X.Y.Z`:

   ```sh
   docker service update --update-order stop-first --update-failure-action pause \
     --image ghcr.io/ianglennon/tierplan:X.Y.Z --replicas 1 "$SERVICE"
   ```

8. Look that it runs:

   ```sh
   docker service ps --no-trunc "$SERVICE"
   docker service logs --tail 100 "$SERVICE"
   ```

9. Sign in and check the version at the foot of the page. **Settings > About**, under **Last update**,
   records the update as not done.

If its log says that `the database schema is newer than this TierPlan version`, the data of the new
version is still in place: take the replica away again, as in step 2, do step 4 and start it as in
step 7.

Then put your settings back:

- **A stack:** the next `docker stack deploy` applies your stack file, settings and all. Check its image
  line first, as under [When your file names an older version](#when-your-file-names-an-older-version),
  or the deploy starts whatever the line names.
- **A service made by hand:** set your update settings again, with the three values of `updateSettings`
  in `plan.json` in place of `N`, `ACTION` and `ORDER`. Without `updateSettings` there is nothing to do.

  ```sh
  docker service update --update-parallelism N --update-failure-action ACTION --update-order ORDER "$SERVICE"
  ```

What swarm said of the task that failed stays in `docker service ps --no-trunc` while swarm's task
history limit allows it.

### If the node was drained

A drained or paused node gets no new task, and TierPlan is not moved to another one, since its data is
on this node. Make the node active again, with its name from `docker node ls` in place of
`NODE-HOSTNAME`:

```sh
docker node update --availability active NODE-HOSTNAME
```

The service then starts TierPlan there again, unless it has 0 replicas. Then go back by hand.

## Version checks

A release build of TierPlan looks for newer TierPlan releases and tells instance admins about one,
in the bell and in **Settings > About**, with its release notes. The check installs and downloads
nothing. An update happens only when you start it, with
[the button](#one-click-updates-and-readiness) or by replacing the container yourself. While the check
is off no release is on offer, so the button shows none and downloads nothing.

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
