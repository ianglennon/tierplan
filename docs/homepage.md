<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->

# TierPlan on a Homepage dashboard

[Homepage](https://gethomepage.dev) is a dashboard that shows the state of your services as small tiles. This page sets up one tile for TierPlan with four numbers from the Overview, using Homepage's own `customapi` widget and a read-only API token. It also says what this setup does not protect, which is more than you might expect, so read [The certificate](#the-certificate) before you copy anything.

| Label | Field | What it counts |
|---|---|---|
| Need attention | `environments.needAttention` | Environments that are not online, did not answer, or answered for only some of their nodes |
| Failing | `failing.count` | Failing services and containers in the environments TierPlan could read |
| Updates | `updates.count` | Workloads with an image update available |
| Pools near full | `pools.nearFull` | Address pools and overlay networks that are 70% or more used |

## Before you start

- **The version.** This page was tested with Homepage v2.10.0 and with no other version. A different Homepage may show a missing number, limit the number of fields, or check certificates in another way. If something here does not match what you see, the version is the first thing to check.
- **Homepage calls TierPlan from its own server, not from your browser.** The address in the widget must be reachable from the Homepage container, and `localhost` there means Homepage's own container. TierPlan under a subpath has the path in the address: `https://example.com/tierplan/api/fleet/summary` (see [Root or subpath](reverse-proxy.md#root-or-subpath)).
- **You need a TierPlan that Homepage can reach and a Homepage that you can edit**: its `services.yaml` and the compose or stack file that runs it.

## The token

The widget needs a token that can read and nothing else. Never put the token itself in `services.yaml`: that file is often kept in git, and a token in it is a token in your history. Homepage can read a value from a file or from an environment variable and put it into the YAML as it loads, and the examples below do that.

**Make the token.** In TierPlan, open the user menu, choose **API tokens**, then **Create token**. Give it a name you will recognise, such as `homepage`. Leave the access on **Read-only**, set the expiry to **365 days**, and choose **Chosen environments** when the dashboard should show only some of your environments (**All environments** includes the ones you add later). Copy the token when TierPlan shows it: it is shown once. The details of every choice are in [API tokens](access.md#api-tokens).

**Give it to Homepage as a Docker secret.** Create the secret from standard input, so the token is not in a command line or in your shell's history. `read -rs` does not echo what you paste, and `printf '%s'` writes it without a trailing newline.

On a swarm:

```bash
read -rs -p 'API token: ' TIERPLAN_TOKEN; echo
printf '%s' "$TIERPLAN_TOKEN" | docker secret create tierplan_token -
unset TIERPLAN_TOKEN
```

Then add these lines to the Homepage service of your stack file. The variable `HOMEPAGE_FILE_TIERPLAN_TOKEN` holds the path of the file, and Docker mounts a secret under `/run/secrets/`:

```yaml
services:
  homepage:
    environment:
      HOMEPAGE_FILE_TIERPLAN_TOKEN: /run/secrets/tierplan_token
    secrets:
      - tierplan_token

secrets:
  tierplan_token:
    external: true
```

A Docker secret cannot be changed once it exists. When you replace the token, create a new secret under a new name, point the service at it and redeploy.

On a host that is not a swarm, a compose file can give a container a secret from a file. Make the file readable by you only:

```bash
umask 077
read -rs -p 'API token: ' TIERPLAN_TOKEN; echo
printf '%s' "$TIERPLAN_TOKEN" > tierplan_token
unset TIERPLAN_TOKEN
```

```yaml
services:
  homepage:
    environment:
      HOMEPAGE_FILE_TIERPLAN_TOKEN: /run/secrets/tierplan_token
    secrets:
      - tierplan_token

secrets:
  tierplan_token:
    file: ./tierplan_token
```

Keep `tierplan_token` out of git. If you run Homepage as a user other than root, that user must be able to read the file.

**The short way** is an environment variable. Homepage puts the value of `HOMEPAGE_VAR_TIERPLAN_TOKEN` into the YAML where it finds `{{HOMEPAGE_VAR_TIERPLAN_TOKEN}}`, and you set it from an `.env` file that is not in git:

```yaml
services:
  homepage:
    environment:
      HOMEPAGE_VAR_TIERPLAN_TOKEN: ${TIERPLAN_TOKEN}
```

It is shorter and weaker: anyone who can inspect the container, or read `docker inspect` on its host, can read the token. Use the secret when anyone besides you can reach that host.

**A token that does not belong to a person.** A personal token acts as you and stops working when your account is disabled or deleted. When an instance admin sets the widget up for other people, make a [service account](access.md#service-accounts) instead and give it the **Viewer** role on the environments the dashboard should show. Its tokens work the same way here, start with `tps_`, and do not depend on one person.

**When the 365 days are over.** The tile then shows an error (see [When the widget shows an error](#when-the-widget-shows-an-error)). TierPlan's bell warns the token's owner 14, 7 and 1 days before the token expires, and for a service account's token it warns the instance admins. Before then, choose **Rotate** on the token's row in **API tokens**, copy the new secret, put it into Homepage (a new Docker secret, or the new content of the file) and restart Homepage so it reads it again. The old secret keeps working for 1 hour after the rotation.

**After a restore.** A restore of TierPlan from a backup deletes every token, the dashboard's too, so the tile shows the error for a wrong token until you make a new token under **API tokens** and give it to Homepage as above ([After a restore: API tokens](backup.md#after-a-restore-api-tokens)).

## The widget

Add this group to Homepage's `services.yaml`, with your own address in place of `tierplan.example.com`:

<!-- homepage-smoke: widget -->

```yaml
- TierPlan:
    - Fleet:
        icon: mdi-docker
        href: https://tierplan.example.com
        widget:
          type: customapi
          url: https://tierplan.example.com/api/fleet/summary
          refreshInterval: 60000
          headers:
            Authorization: Bearer {{HOMEPAGE_FILE_TIERPLAN_TOKEN}}
          mappings:
            - field: environments.needAttention
              label: Need attention
              format: text
            - field: failing.count
              label: Failing
              format: text
            - field: updates.count
              label: Updates
              format: text
            - field: pools.nearFull
              label: Pools near full
              format: text
```

The widget asks once a minute (`refreshInterval: 60000`, in milliseconds). Every call reads every environment the token can see, so a dashboard that asks every few seconds puts a load on TierPlan and on each of your Docker hosts for no gain. Homepage also asks when a page is opened, so you do not wait a minute for the first numbers.

If you used the short way for the token, write `{{HOMEPAGE_VAR_TIERPLAN_TOKEN}}` in place of `{{HOMEPAGE_FILE_TIERPLAN_TOKEN}}`.

## Reading the numbers

- A **dash** (`-`) means TierPlan could not read that number just now, for example because an environment is not connected. It does not mean zero, and TierPlan does not turn an unknown into a zero.
- A **0** is a real zero: TierPlan read everything the token can see, and the count is zero.
- **Need attention** is never a dash. It is how many environments are not fully online, so a dash in one of the other three is usually the reason it is not zero.
- **Pools near full** counts pools at 70% or more used, and the almost full ones (90% or more) are included in it.

All four mappings use `format: text` for this reason. With `format: number`, Homepage v2.10.0 shows an unknown count as `NaN` and not as a dash, so keep `text`.

**Homepage shows at most four values in a widget, and it drops a fifth without any message.** A fifth mapping in the block does not show an error: it is not there. To show another number, replace one of the four. These are the fields of the summary you can use:

| Field | What it is |
|---|---|
| `environments.total` | The environments the token can see |
| `failing.environments` | How many environments have anything failing; a dash when Failing is |
| `pools.almostFull` | Pools at 90% or more used; a dash when Pools near full is |
| `updates.checksFailed` | Workloads whose last update check failed |
| `updates.lastCheckedAt` | When any workload was last checked, as a date and time; empty when none was |

The other fields of the answer, and what each one means, are in [the API reference](api.md#the-api-reference) under `GET /api/fleet/summary`.

## The certificate

A TierPlan with a certificate from a public authority needs no setting. A self-signed TierPlan needs none either, and this is the part to read twice. Homepage v2.10.0 does not check the certificate of the services it calls. It accepts a self-signed certificate, one for another name, and one that has expired.

What follows from that: **the token goes to whatever answers at that address.** If something else takes the address of TierPlan, because of a wrong DNS entry, a proxy that is not yours or someone on the same network, Homepage sends it the token and shows no error. TierPlan cannot change this, and nothing in the widget can switch it on. So:

- Run Homepage and TierPlan on a network you trust, and prefer an address that stays inside it.
- Use a token that can only read, and only the environments the dashboard needs. That is what the steps above give you, and it limits what a stolen token can do. It does not make the theft harmless.
- Give the token an expiry, and rotate it when it ends.

If a later Homepage starts to check certificates, a self-signed TierPlan will stop working for it until Homepage trusts the certificate. The setting Node offers for that is `NODE_EXTRA_CA_CERTS` with the path of TierPlan's certificate. This has not been tested with Homepage, and Homepage v2.10.0 does not need it.

## Is TierPlan up?

The widget shows numbers, not whether TierPlan answers. Homepage's own site monitor does that, and it needs no token, because `/healthz` is open to anyone who can reach TierPlan ([token-routes.md](token-routes.md)). Add this as a second service to the TierPlan group, below the Fleet widget:

```yaml
- Is TierPlan up:
    icon: mdi-docker
    href: https://tierplan.example.com
    siteMonitor: https://tierplan.example.com/healthz
```

Homepage shows the time TierPlan took to answer in green when it is up, and a status in red when it is not. This tile is separate from the widget. It can be green while the widget shows an error, for example for a wrong token, which is why it is worth having. When TierPlan is down, the tile is red and the widget shows its own error.

## When the widget shows an error

When TierPlan refuses or does not answer, the tile shows **API Error** and a link, **Information**. Open it to see what TierPlan answered. This table is what Homepage v2.10.0 showed for each case:

| What the tile shows | What TierPlan answered | What it means and what to do |
|---|---|---|
| API Error, and Information shows `The API token is not valid.` | 401 `invalid_token` | The token is wrong, revoked or expired, or its owner is disabled. Nothing in the answer tells which. Check the token under **API tokens** in TierPlan, and make a new one if you must. |
| The same, after the token's expiry date | 401 `invalid_token` | An expired token looks exactly like a wrong one. The list under **API tokens** shows each token's expiry. Rotate the token, or make a new one, and give it to Homepage again. |
| API Error, and Information shows `API tokens are turned off on this server.` | 403 `api_tokens_disabled` | An admin has switched **Allow API tokens** off in Settings, or `TIERPLAN_API_TOKENS=off` is set. Every token is refused, a good one too, and works again when the switch is back on. |
| API Error, and Information shows `Too many failed token attempts from this address. Try again later.` | 429 `rate_limited` | Homepage's address has used up its failed attempts. Fix the token first, then wait: the address gets one attempt back every 6 seconds. See the next paragraph. |
| API Error, and Information shows `getaddrinfo EAI_AGAIN` and the host name | none | Homepage could not find or reach TierPlan: a wrong address, a network that does not connect the two, or TierPlan is stopped. Other causes show other words from Homepage, with the same title. Each call takes about 10 seconds to fail, so the page is slow while it lasts. |
| A dash in Failing, Updates or Pools near full, and no error | 200 | TierPlan answered, and could not read that count. See [Reading the numbers](#reading-the-numbers). |

**One bad token can break every TierPlan widget behind the same address.** TierPlan gives each address 10 failed attempts and then one more every 6 seconds. Homepage does not remember a refusal: each time a page is opened or reloaded it asks again for every widget, and a wrong token fails again each time. When an address has no attempts left, TierPlan answers 429 to every request with a token that comes from it, **a good token included**. A budget that is spent refuses good tokens too, so every TierPlan widget of that Homepage shows the error, not only the one with the bad token, until the address has attempts again. Behind a reverse proxy that is not in `TIERPLAN_TRUSTED_PROXIES`, all clients share the proxy's address and its budget ([Limits](api.md#limits)).

The other pages for a token are [API tokens](access.md#api-tokens), [Service accounts](access.md#service-accounts) and [Using the API from a script](api.md).
