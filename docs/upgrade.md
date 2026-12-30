# Upgrading TierPlan

Upgrading TierPlan means replacing the container with one from a newer image and keeping the
same `/data` volume. Your users, environments, agents, settings and audit history all live in
that volume, so they carry over. This page covers both `docker run` and compose installs, what
TierPlan does when it starts on an older database, and how to go back.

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

## Before you upgrade

1. Read the release notes for every version between yours and the one you want.
2. Take a backup with `tierplan backup`, or from Settings, Backup. Both write the same
   encrypted `.tierplan` file, and [backup.md](backup.md) covers the passphrase and how to
   restore it:

   ```sh
   docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan
   ```

   A backup does not hold the master key. Also copy `/data/tierplan.key` somewhere safe: the key
   encrypts stored secrets and keys the audit log. If you supply `TIERPLAN_ENCRYPTION_KEY`
   yourself, keep that value too. If your version is older than the one that added
   `tierplan backup`, stop the container and copy `/data/tierplan.db` and `/data/tierplan.key`
   instead.
3. Check free space. TierPlan writes a snapshot of the database before it changes it, and
   refuses to start if the volume has less than twice the database's size free.

## Upgrade with docker run

Use the same volume and the same environment variables as before. Only the image tag changes.

```sh
docker pull ghcr.io/ianglennon/tierplan:0.4
docker rm -f tierplan
docker run -d --name tierplan ... -v tierplan:/data ghcr.io/ianglennon/tierplan:0.4
```

Replace `...` with the flags you used the first time (the published port, the Docker socket
mount, your environment variables). Then check `docker logs tierplan` and confirm TierPlan
started without an error.

A volume that is not named or bind-mounted is lost when the old container is removed. Make sure
`/data` is a named volume or a bind mount before you run `docker rm`.

## Upgrade with compose

Change the image tag in your compose file, then:

```sh
docker compose pull
docker compose up -d
```

Compose recreates the container on the same volume. Check `docker compose logs tierplan`.

## What happens on start

When the new TierPlan finds a database from an older release it:

- Writes a snapshot first, to `/data/backups/tierplan-<old version>-<UTC time>.db`, before it
  changes anything. The newest three snapshots are kept.
- Refuses to start if the volume has less than twice the database's size free, instead of
  filling the volume.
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

To go back to the older version:

1. Stop the container.
2. Move the newest snapshot over the database: copy the newest file in `/data/backups` to
   `/data/tierplan.db`.
3. Delete `/data/tierplan.db-wal` and `/data/tierplan.db-shm` if they exist, so SQLite does not
   replay the newer database's write-ahead log over the restored file.
4. Start the older image on the same volume.

Anything saved after the upgrade started is lost by a rollback, because the snapshot predates
it. Keep `/data/tierplan.key` as it was. If you rotated the master key after the upgrade, the
snapshot is sealed under the old key and opens only while `tierplan.key.old` is kept (see
[backup.md](backup.md)). A backup you took with `tierplan backup` before the upgrade is the other way back: run the
older image and restore it there.

## Version checks

TierPlan never contacts any server to look for, announce or download a new version. It does not
check for updates, and nothing in it phones home. Upgrading is always you replacing the image.
Watch the project's GitHub releases page for new versions.
