# Upgrading TierPlan

Upgrading TierPlan means replacing the container with one from a newer image and keeping the
same `/data` volume. Your users, environments, agents, settings and audit history all live in
that volume, so they carry over. This page covers both `docker run` and compose installs, what
TierPlan does when it starts on an older database, and how to go back.

TierPlan is on 0.x versions, so a minor release can change behaviour. Read the release notes of
the version you are moving to before you upgrade, and pin an `X.Y` tag (for example `0.4`)
rather than a floating tag.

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
in the UI, set the environment variable. With `docker run`:

```sh
docker run -d --name tierplan -e TIERPLAN_RELEASE_CHECK=off ... -v tierplan:/data ghcr.io/ianglennon/tierplan:X.Y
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
