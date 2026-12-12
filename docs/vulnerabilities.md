<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->

# Vulnerability scanning

TierPlan can scan the images your hosts hold for known vulnerabilities. It shows what it found on one Vulnerabilities page, as a badge beside each stack, service, container and image, and as an alert in the bell. You choose where scanning is on, how often it runs, which scores count, and which findings to ignore. This page says what is scanned and where, what each state in the UI means, and what the scanner can miss.

[agent.md](agent.md#vulnerability-scanning-on-this-host) covers the scanner on the host: its limits, its sandbox and how the vulnerability database reaches it. [permissions.md](permissions.md) lists exactly what each role may do, and [threat-model.md](threat-model.md) says what scanning adds to the risks of running TierPlan.

- [What is scanned and where](#what-is-scanned-and-where)
- [Agent needed: local-socket environments](#agent-needed-local-socket-environments)
- [Thresholds and bands](#thresholds-and-bands)
- [The score of a finding](#the-score-of-a-finding)
- [Unscored findings and est.](#unscored-findings-and-est)
- [Ignores](#ignores)
- [Mutes](#mutes)
- [The Vulnerabilities page](#the-vulnerabilities-page)
- [Badges](#badges)
- [Scanning on demand](#scanning-on-demand)
- [Scan before switch](#scan-before-switch)
- [Settings and the environment card](#settings-and-the-environment-card)
- [The vulnerability database and its age](#the-vulnerability-database-and-its-age)
- [What the offline scanner misses: Java](#what-the-offline-scanner-misses-java)
- [Permissions](#permissions)
- [Data sources and credits](#data-sources-and-credits)

## What is scanned and where

Scanning is off until you turn it on. It is switched on per environment, or for every environment that follows the default, and it needs an agent on the host (see [Agent needed](#agent-needed-local-socket-environments)).

An agent scans the images its own engine holds. It exports an image into a separate scanner container (Trivy) that has no network and no Docker socket, and sends back a report of findings. The image never leaves the host. The scanner works from a copy of the vulnerability database that TierPlan keeps on the server and sends to each agent, so a host needs no route to the internet to be scanned.

- **The schedule.** A scheduled pass scans the images that at least one container uses. The default is daily at 03:30, server time, moved a little for each environment so they do not all start together. A schedule may not run more often than once an hour. Images no container uses are scanned only when you ask (see [Scanning on demand](#scanning-on-demand)).
- **The first pass.** When you turn scanning on for an environment, a pass runs soon after, not at the next slot. On a new install the server is often still downloading its first vulnerability database when that pass starts. Its scans, and any scan you start in the meantime, then wait for the download (up to 30 minutes) and for the database to reach the hosts (up to an hour), instead of failing with no database. If the download fails, nothing waits. A deploy's scan never waits for the download.
- **After a database update.** When the database changes, TierPlan matches the packages it already knows about against the new data. It does not export the image again, and it does this at most once a day for an image.
- **Shared results.** An image has one result no matter how many hosts hold it. A result from one environment can serve another that holds the same image, unless the first environment has switched sharing off. Each result records where it came from.
- **A scan that fails.** The image shows Scan failed with a reason and the next retry. TierPlan does not retry an image that is too large or ran out of time on every pass: it waits a day, then longer. A scan you start yourself ignores that wait.

Only images that a container uses count towards alerts in the bell. The Vulnerabilities page and the badges show every image that has been scanned, used or not.

## Agent needed: local-socket environments

TierPlan reaches the host it runs on through its own Docker socket. The scanner runs beside an agent, so images on that local-socket environment are not scanned. TierPlan never shows them as clean. It shows **Agent needed** instead:

- on the environment's page, as a notice, "Scanning needs an agent on this host", and a dashboard tile that reads "Agent needed" in place of a count;
- on the badges of its stacks, containers and images;
- on the Vulnerabilities page, in a notice that names the environment. The environment is left out of the list, the filter counts and every total;
- in the Settings card for the environment, in place of the switches.

To scan those images, add an agent on the host (**Add an agent** on the notice, for someone with `environments.configure`; the steps are in [agent.md](agent.md)). Someone without that permission sees the notice without the button.

An image with no result is not clean either. It shows **Not scanned**, or **Can't scan** with a reason: the host's agent is too old to scan (update it), or the host's owner turned scanning off there with `TIERPLAN_AGENT_SCAN=off`.

## Thresholds and bands

A threshold is a score from 0.1 to 10.0, with one decimal. A finding counts when its score is at or above the threshold, and a score equal to it counts. There are two thresholds:

- **Notify at** (`notify_min`). Findings at or above it make the badges say Vulnerable and raise alerts in the bell. The default is High, 7.0.
- **Block at** (`block_min`). The default is Critical, 9.0. A badge's tooltip shows how many findings are at or above it. With **Block vulnerable images** on, a switch to an image with a finding at or above Block at is refused (see [Scan before switch](#scan-before-switch)). With it off, which is the default, nothing is stopped by it.

The settings offer the usual bands, or a number of your own:

| Band | At or above |
| --- | --- |
| Critical | 9.0 |
| High | 7.0 |
| Medium | 4.0 |
| Low | 0.1 |
| Custom | any value from 0.1 to 10.0 with one decimal, for example 5.5 |

Both thresholds have an instance default and an optional override for each environment. A field with no override follows the default, so a change to the default reaches every environment that follows it. The environment's card says **Inherited from global** or **Set for this environment** for each one, and **Use global** removes an override.

A change to a threshold, an ignore or a mute takes effect at once. Nothing is scanned again, because TierPlan works out what counts when it reads the findings.

## The score of a finding

A finding is one vulnerability in one package of one image. Scanners and advisories often publish more than one score for it, so TierPlan picks one by a fixed order, and the page shows which it chose, as in `9.8 · v3.1 · nvd`: the score, the CVSS version and the source. The order is:

1. the CVSS v3 score from NVD;
2. the CVSS v4.0 score from NVD;
3. the score from the source that gave the finding its severity, for example Debian, Alpine or GitHub's advisory database, v3 first and then v4.0;
4. any other source's v3 score, GitHub's advisories first and then the rest by name;
5. any other source's v4.0 score, in the same order;
6. a CVSS v2 score from any source, NVD first.

A score of exactly 0 is treated as no score. When the order finds nothing, see [Unscored findings and est.](#unscored-findings-and-est).

The same order is used everywhere: the page, the badges, the alerts and the thresholds. The server works it out. Your browser only shows it.

## Unscored findings and est.

Some findings come with no score at all.

- **Estimated, shown as est.** The data source gave a severity word (Critical, High, Medium or Low) but no number. TierPlan uses the bottom of that band: 9.0, 7.0, 4.0 or 0.1, and shows it as `7.0 est.`. An estimated score counts against the thresholds like any other, because it is the vendor's own judgement. The mark keeps it visible that the number is an estimate.
- **Unscored.** The severity is Unknown or Negligible, or there is none, and there is no number. These findings are never placed in a band. They do not make a badge say Vulnerable, they do not raise an alert, and they are not counted in the severity chips.

Unscored findings are not hidden. The Vulnerabilities page lists them in their own collapsed **Unscored** section after the scored ones, with their own count. A badge whose only findings are unscored says **None found**, and its tooltip adds how many unscored findings it left out.

## Ignores

An ignore hides one finding from the page, the badges and the alerts, with a reason, until it expires. The finding stays stored, so it can be shown again.

- **What it matches.** A vulnerability ID, optionally narrowed to one package. Without a package it matches that ID in every package.
- **Which images.** One repository (the name without its tag or digest, for example `docker.io/library/nginx`) or all images.
- **Which environments.** One environment or all environments. An ignore for all environments changes what other people see in environments you may have no rights in, so it needs `vulns.ignore_all`, which only instance admins hold.
- **Why.** A category is required: **Not affected** (the vulnerable code isn't used here), **Accepted risk** (you know and accept it) or **Mitigated** (something else prevents it).
- **Reason.** Free text, 1 to 500 characters, shown to everyone who sees the ignore. Do not put secrets in it. It is kept in the audit log in full.
- **Expiry.** 30 days, 90 days (the default), never, or a date you pick. An ignore stops applying at the moment it expires. It stays in the list, marked **Expired** and muted, for 90 days and is then removed.

The scope cannot change after the ignore is made. To change it, remove the ignore and add a new one. You can change the category, the reason and the expiry. An ignore that matches an existing one is refused, not added twice.

You add an ignore from a finding's row on the Vulnerabilities page (**Ignore…**), or from a list in Settings. The dialog says how wide the ignore is before you save it. Turn on **Show ignored** on the page to see ignored findings, each with who ignored it, when, why, and when it expires. There you can also remove the ignore from its row, after a confirmation. An ignore for one environment needs `vulns.ignore` there.

## Mutes

A mute silences alerts for one repository in one environment. It is for an image whose alerts you do not want in the bell for now, without saying anything about any single finding.

A mute affects the bell only. Badges, the Vulnerabilities page and the counts still show the repository's findings. The page marks a muted repository with **Muted**.

Choose **Mute alerts** from the actions menu of a repository's row on the Vulnerabilities page. It takes effect at once, with an **Undo mute** button in the toast. The muted repositories are listed in the environment's Settings card, each with **Unmute alerts**. A mute needs `vulns.ignore` on the environment.

### What the bell shows

The bell raises an alert when a finding first crosses the notify threshold, once for that crossing: a rescan, a new database or a second host holding the same image does not raise it again. A finding that stops counting (the image was updated, you ignored it, the threshold went up) and then counts again is a new crossing. The first time scanning finishes for an environment, TierPlan raises one summary ("First scan: N critical, M high across K images") instead of one alert for each repository. Alerts last 7 days. They name the repository, the environment and the vulnerability IDs, and never a reason, a credential or a value from your stack.

## The Vulnerabilities page

The page is **Vulnerabilities** in the sidebar, after the stacks. It is shown to anyone who has `images.read` on at least one environment, and it lists only the environments you can read. Every filter is in the address, so a link keeps its filters, and the pages of an environment, a stack or an image link here already filtered.

- **Group by.** **By image** is the default: one row for each image in each environment, under a header for the environment. Each row shows the worst score, the number of findings in each band at or above the filter, how many have a fix, and where the image runs (stacks, services and containers, as links). Open a row to see its findings. **By CVE** gives one row for each vulnerability ID across every environment, with its worst score and the images it affects.
- **A finding row** shows the severity word, the score with its version and source (or **est.**), the vulnerability ID, the package, the installed version, and the fixed version or **No fix yet**.
- **Filters.** Environments (all you can read, by default); Severity, as chips for all, Medium and above, High and above, and Critical, each with its count from the server; Fix, which is any, **Fix available** or **No fix yet**; **Show ignored**; and a search box for a vulnerability ID, a package or an image. **Clear filters** resets them. On a phone the filters are in a sheet behind the **Filters** button, and the rows become stacked cards.
- **Unscored.** The collapsed section described [above](#unscored-findings-and-est). It follows every filter except the severity chips.
- **Size.** At most 500 rows are drawn. When there are more, the page says how many there are in total, so you can narrow the filters.
- **Freshness.** The page refreshes about every 30 seconds and after a scan, an ignore or a mute.

The page tells apart states that must not look alike:

| What you see | What it means |
| --- | --- |
| "No vulnerabilities found" | Every image in these environments has been scanned and nothing turned up. The scanner can miss some Java libraries (see [below](#what-the-offline-scanner-misses-java)). |
| "No vulnerabilities match these filters" | Every image in the environments you chose has been scanned, and none is left by these filters. |
| "Nothing has been scanned yet" | No image has finished a scan. Turn scanning on, or start a scan. |
| "Scanning is turned off" | Scanning is off, so there is nothing to show. |
| A notice naming environments | An environment needs an agent, has scanning off, or has nothing scanned yet. It is not in the list or the counts. |
| "…couldn't be read" with **Retry environment** | TierPlan could not read that environment just now. The others are still shown. |

A page that is empty because nothing has been scanned never reads like the clean one.

## Badges

A badge sits beside each stack, service, container and image in the lists, and in the header of their pages. Its words are always printed, and its icon never stands alone, so colour is never the only signal. The server works out the state. The browser draws it.

| Badge | What it means |
| --- | --- |
| **2 Critical · 5 High** (the two worst bands, then "+n" if there are more) | Findings at or above the environment's notify threshold. In a narrow column it shortens to the total, with the worst band's colour. It links to the Vulnerabilities page, already filtered. |
| **None found** | Everything behind the row has been scanned with a database that is not out of date, and nothing is at or above the threshold. This is the only state that uses that icon and those words. |
| **Not scanned** | No scan has finished for the image yet. A stack says how many of its images that is. |
| **No running images** | A stack with no container on the engine: it was never deployed, its deploy failed before anything started, or it was removed. A stack's badge rates only what it runs, so an image the scan gate checked before a deploy does not show here; that verdict is in the deploy review, the deploy console and the audit log. A stopped stack keeps its containers, so it is rated as usual. |
| **Queued**, **Scanning…** | A scan is waiting or running. |
| **Scan failed** | The last scan failed. The tooltip gives the reason and when TierPlan tries again. |
| **DB out of date** | The result is from a vulnerability database that is 3 days old or more (red from 7 days). |
| **Can't scan** | The image cannot be scanned: the host's agent is too old, or the host's owner turned scanning off. |
| **Agent needed** | The environment has no agent, so it cannot be scanned. See [Agent needed](#agent-needed-local-socket-environments). |
| **Unavailable** | TierPlan could not read vulnerability data just now. It tries again on its own. |

A stack, service or container counts the findings of every image it uses. When one row has several things to say, the badge shows the most important first: **Agent needed** and **Can't scan** (nothing can be known), then **Vulnerable**, because a real finding is never hidden by a failed rescan or an old database; the gap is added to the tooltip. A row with nothing at or above the threshold shows the first of Scan failed, Scanning, Queued, DB out of date or Not scanned that applies. A row is **None found** only when no image behind it is any of those. A result whose source agent was removed is shown as **Not scanned** until the image is scanned again.

The tooltip carries the detail: how many findings and in which bands, when the scan ran, how many are at or above the blocking threshold (when there are any), and how many unscored findings were not counted.

Lists show their rows at once and fill the badge column in a moment later, from one request for each environment, not one for each row. A badge that is not there yet is a small grey bar. If the request fails, the badge says **Unavailable**, never **None found**.

The environment's dashboard has a **Vulnerabilities** tile. It counts the findings at or above the notify threshold on images a container uses, the same count the bell uses, and shows the two worst bands under it. It reads "—" with a reason (Agent needed, Scanning is off, Nothing scanned yet, Scan failed) whenever a number would not be trustworthy, and "0" only when every image has been scanned and none has a finding.

## Scanning on demand

**Scan now** is in the actions menu of an image, a stack and an environment, and on each environment's header on the Vulnerabilities page. It needs `vulns.scan` on the environment, and scanning must be on for it. A scan of an environment covers every image the environment holds, whether a container uses it or not.

- A scan of an image that is already up to date finishes at once. One whose database has changed is matched again without an export.
- The progress reads "Scanning 3 of 7 images…" on the page, and the badges read **Scanning…** while it runs. When it ends, the page and badges refresh and a message says how many images were scanned and how many failed.
- Leaving the page does not stop the scan. **Cancel scan** stops it from starting any image it has not reached. An image already being scanned finishes, and its result is kept.
- One person can start one scan in each environment every 10 seconds. A second press in that time says so and starts nothing. A scan is kept in the job list for 10 minutes after it ends.

A scan started by hand ignores the wait after a failed scan, so use it to try an image again.

## Scan before switch

When an environment checks images, TierPlan scans the image a service is about to switch to before it changes anything. This section says what is checked, what never is, what the check shows, and what happens when it refuses a switch.

### What is checked

- Swarm and standalone stack deploys, including git auto-deploys and webhook deploys.
- A stack's **Update images**, and the one-click update of a service or a container.
- Each item of a bulk update, on its own.
- On the Services page, **Create service** and **Apply changes**, when the image switches to a new digest. TierPlan runs the write as a job that checks the image first, and the editor follows it (see [services.md](services.md#the-editor)). While that job runs, other operations on the same service are refused with "Service *name* is being changed on *environment*".

Only an image whose digest changes is checked. A redeploy or an edit that keeps every running digest has nothing to scan, and its step reads "No image changes, so nothing needs a scan."

The environment must have scanning on and an agent. Where scanning is off, or on a local-socket environment, nothing is checked: a deploy's step says why, and the switch goes on.

### What is never checked

- Manual rollbacks, including **Roll back to previous version**. It stays offered after a refusal.
- Automatic rollbacks after a failed update.
- TierPlan's own services (its ingress and virtual IP services, and its proxy stack).
- Starting and stopping a stack, which bring back the images it already ran.
- Secret and config rotations, which write a service again with the image it already runs.

A rollback restores a version that ran before, so no new image is switched to. The exemption belongs to the code path, not to anything a request can ask for.

### The scan step

The step is called **Check for vulnerabilities** in a deploy or an update, and **Check the image for vulnerabilities** in the service editor. It sits after the image is looked up (and pulled, where the deploy pulls first) and before the first change. It lists one row for each image and platform:

- **Queued** (behind how many scans), **Pulling** on a node, and **Scanning** on a node with the time so far.
- A result when it is done: nothing at or above the threshold, or how many findings are, with the worst ones listed.

TierPlan checks one image for each platform the service can run on, as its placement allows, on a node that already holds the image where there is one. If none does, it pulls the image on a node, with the credential the deploy itself would use.

A stored result for the same image content that is still current is reused at once, and the row says "Scanned *when* on *node*". Otherwise the check queues a scan ahead of scheduled and on-demand scans. **Cancel** stops the wait. The deploy then stops before changing anything.

### Advisory and blocking

**Block vulnerable images** is a setting of each environment, and it is off by default. With it off, the check is advisory: the step shows what it found, warns where there are findings at or above **Block at**, and the switch goes on.

With it on:

- Findings at or above **Block at** refuse the switch. Unscored findings never block. Ignores apply, so an ignored finding is not counted; mutes only silence alerts and do not change the count.
- It needs scanning on and an agent on the host, so a local-socket environment is never blocked. It can still be switched off while scanning is off. The stored choice is kept, and blocking takes effect again when scanning comes back on.
- A refusal changes nothing: no service is touched, no object is left behind, and the step names the image and the findings.

In deploy and update reviews, the **Vulnerabilities** column always shows each image's stored verdict, or **Not checked** when there is none yet. It is a preview: TierPlan scans again when you deploy, and that result decides.

### Unverified

A check that cannot give an answer is **Unverified**. With blocking on, the switch is refused when a scan fails, runs out of time, finds no vulnerability database on the agent, hits a size or resource limit, or cannot be placed (no node has a scanner agent that can scan the image). With blocking off, the same outcomes only warn and the switch goes on.

An old vulnerability database does not block by itself. A result made against one still counts, and the step shows the age warning next to it (see [the database and its age](#the-vulnerability-database-and-its-age)).

### The 15-minute budget

Each check gets one fixed wait of 15 minutes. It covers the queue, any pull and the scan. It is not a setting, and it is the same where the environment's own scan limits are longer.

- A first scan of a large image that takes longer than this is refused as Unverified with the code `gate_timeout`, when blocking is on. With blocking off, the timeout only warns.
- The queued scan is not cancelled. It goes on, and its result still lands for the badges.
- Deploy again once it has landed. TierPlan reuses the stored result and the check answers at once.

### Overrides

**Allow overrides** is a setting of each environment, and it is on by default. It only matters while blocking is on.

- The permission is `vulns.override`. Admins hold it. Operators hold it only when it is granted.
- A refusal offers **Override and deploy…**, **Override and update…**, **Override and create…** or **Override and apply…**, and the review offers **Deploy anyway…** or **Update anyway…** for an image it already expects to refuse.
- You must give a reason of 1 to 500 characters on one line.
- An override must name each image that is refused, so it names at least one. It covers those images for this one operation, and no other.
- It is checked when you confirm, and checked again when the operation holds the environment, so a permission or a setting that changed meanwhile is respected. An image that changed since you reviewed it is not covered by the old reason.
- It is used once and never stored for later.
- It covers a block and an Unverified refusal alike.
- It is never available to an automatic deploy or update. Open the stack and deploy it by hand.
- It is never available for a whole bulk update. Override one item from its own row.

### What is recorded

- `vuln.block_recorded`, one row for each refused image, with the findings counted, the highest ones, the threshold, or for an Unverified refusal the reason code. The user is the actor, or `system` for an automatic deploy.
- `vuln.override_used`, one row for each image an override covered, with your reason. The reason is held nowhere else.
- The operation's own audit row, such as a deploy, an update, `service.created` or `service.updated`, ends with the code `vuln_blocked` or `vuln_unverified`. A refused automatic deploy fails like any other failed automatic deploy.

### Images pulled only for the check

A check can pull an image to a node that did not hold it. If the switch is then refused, cancelled, or fails before anything is changed, TierPlan removes those images again from each node, without force. An image that was there before, or that a container now uses, stays. The step lists any image that stayed and where, so you can remove it under **Images**.

## Settings and the environment card

**Settings > Vulnerabilities** (open with `settings.read`, change with `settings.write`) has four cards.

1. **Scanning defaults.** Whether new environments, and the ones that follow the default, scan; the schedule; the **Notify at** and **Block at** thresholds; and the two switches of [scan before switch](#scan-before-switch): **Block vulnerable images** (`block_enabled`, off by default) and **Allow overrides** (`override_allowed`, on by default). Each threshold is a band choice, or **Custom…** with a number. Saving shows a message when someone else changed the settings first, so you can reload them.
2. **Vulnerability database.** When the database on the server was built, when TierPlan last refreshed it and the last error, if there was one; a **Refresh now** button; and a table of each environment's database age and state (see [below](#the-vulnerability-database-and-its-age)).
3. **Ignores for all environments.** The list of ignores that apply everywhere, with add, edit and remove. It is shown only to someone with `vulns.ignore_all`.
4. **About the scanner.** What scans the images, the offline limit described [below](#what-the-offline-scanner-misses-java), and a link to this page.

Each environment has a **Vulnerability scanning** card on its settings page, beside the update checks. Each part needs its own permission and is read-only, with a note saying what is needed, when you lack it:

- **Scan images for vulnerabilities**, on or off (`vulns.toggle`).
- **Scan schedule** (`vulns.schedule`).
- **Notify at** and **Block at**, **Block vulnerable images** and **Allow overrides** (`vulns.policy`). Each of the two switches follows the default or is set for the environment. Blocking needs scanning on and an agent, and can be switched off while scanning is off. While scanning is off the card says blocking is paused, and the stored choice comes back with scanning. Allow overrides only matters while blocking is on.
- **Ignores for this environment**, with the all-environment ignores that apply listed below them, read-only (`vulns.ignore`).
- **Muted alerts**, the repositories that are muted, each with **Unmute alerts** (`vulns.ignore`).

The ignores and mutes save as you make each change. The other fields save together with **Save scanning settings**. On an environment that needs an agent, the card says so and shows no switches.

## The vulnerability database and its age

The scanner matches packages against a vulnerability database. TierPlan keeps a copy of Trivy's database and checks for a newer build every 6 hours, only while scanning is on somewhere. It then sends the new build to every agent whose environment scans.

A result is only as current as its database, so TierPlan watches the age of the build, counted from when it was built and not from when it was downloaded:

| State | When | What you see |
| --- | --- | --- |
| **Current** | Under 3 days old | Nothing. |
| **Out of date** (stale) | 3 days or more | A warning in the bell, and **DB out of date** on badges that have nothing at or above the threshold. The tooltip says new vulnerabilities may be missing. |
| **Out of date for 7 days or more** (escalated) | 7 days or more | The warning becomes an error, and the badge icon turns red. |
| **No database yet** | An agent holds no database | Scans on it fail until one arrives. |

An environment's age is the age of the oldest database among its agents, so one agent that has fallen behind shows. The table in Settings lists it for each environment you can read. **Refresh now** (instance admin) asks TierPlan to check for a new build at once instead of at the next check. If the database cannot be refreshed, the last error is shown there.

## What the offline scanner misses: Java

Scanning is offline by design: the agent makes no network lookups for a scan. That has a cost, and it falls on Java. Trivy v0.76.2, used offline, misses Java libraries in two cases:

- a jar that has no `pom.properties` inside it, so Trivy cannot tell which library and version it is;
- a library that has been repackaged into another jar (a shaded or fat jar). Both Trivy and Grype miss these.

For those libraries there is no finding, so an image with a vulnerable jar of that kind can still show **None found**, and the page's "No vulnerabilities found" does not rule it out. If an image matters, check what is in its jars by other means. TierPlan records this as an accepted risk in [threat-model.md](threat-model.md#residual-risks), and the Settings card "About the scanner" says it as well.

More generally, a scan can only report what the scanner can read in the image and what its database knows. **None found** means the scanner found nothing in that, no more.

## Permissions

Seeing findings needs `images.read` on the environment (Viewer). The rest, with the role that holds each by default, are:

| Permission | Role | What it allows |
| --- | --- | --- |
| `images.read` | Viewer | The page, the badges and the lists of ignores and mutes for the environment |
| `vulns.scan` | Operator | **Scan now** and **Cancel scan** |
| `vulns.toggle` | Admin | Scanning on or off for the environment |
| `vulns.schedule` | Admin | The environment's scan schedule and scan limits |
| `vulns.policy` | Admin | The environment's notify and block thresholds, **Block vulnerable images** and **Allow overrides** |
| `vulns.override` | Operator when granted, Admin always | Deploy, update, create or change a service past a vulnerability refusal, with a reason. See [Overrides](#overrides) |
| `vulns.ignore` | Admin | Ignores for the environment, and mutes |
| `vulns.ignore_all` | Instance admin | Ignores for all environments |
| `vulns.share` | Instance admin | Whether an environment's results are shared with other environments |
| `settings.read` | Instance admin | Opens Settings > Vulnerabilities |
| `settings.write` | Instance admin | The defaults, including the two switches, and **Refresh now** |

[permissions.md](permissions.md) is generated from the code and is the exact list. The server checks every one of these again when you act, whatever the page shows.

## Data sources and credits

The vulnerability database TierPlan keeps and sends to the scanner is Aqua Security's trivy-db. TierPlan mirrors it unmodified and does not fetch, filter or rebuild any feed in it. The database is built from the sources below. Each licence asks for the notice shown with it, and the same list is in Settings > About.

This product uses data from the NVD API but is not endorsed or certified by the NVD.

- **[Aqua Security trivy-db](https://github.com/aquasecurity/trivy-db)**. Licence: [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0), text [below](#apache-license-20-text).
  > Vulnerability database built and published by Aqua Security (https://github.com/aquasecurity/trivy-db), mirrored unmodified by TierPlan.

- **[GitHub Advisory Database](https://github.com/advisories)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > Contains data from the GitHub Advisory Database (https://github.com/advisories), licensed under CC BY 4.0 (https://creativecommons.org/licenses/by/4.0/).

- **[Go Vulnerability Database](https://pkg.go.dev/vuln/)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > Contains data from the Go Vulnerability Database (https://pkg.go.dev/vuln/), (c) The Go Authors, licensed under CC BY 4.0.

- **[Red Hat security data](https://access.redhat.com/security/data)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > Contains Red Hat security data, (c) Red Hat, Inc., licensed under CC BY 4.0. Original: https://access.redhat.com/security/data

- **[SUSE security data](https://www.suse.com/support/security/)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > SUSE security data (c) SUSE, licensed under CC BY 4.0, https://www.suse.com/support/security/.

- **[Julia advisories](https://github.com/JuliaLang/SecurityAdvisories.jl)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > Julia ecosystem advisories, JuliaLang/SecurityAdvisories.jl, licensed under CC BY 4.0.

- **[Official Kubernetes CVE feed](https://kubernetes.io/docs/reference/issues-security/official-cve-feed/)**. Licence: [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
  > (c) The Kubernetes Authors, Official Kubernetes CVE Feed, CC BY 4.0, https://kubernetes.io/docs/reference/issues-security/official-cve-feed/

- **[Alpine Linux secdb](https://secdb.alpinelinux.org/)**. Licence: [CC BY-SA 4.0](https://secdb.alpinelinux.org/license.txt).
  > Alpine Linux secdb, https://secdb.alpinelinux.org/, licensed under CC BY-SA 4.0 (https://secdb.alpinelinux.org/license.txt).

- **[Ubuntu CVE Tracker](https://git.launchpad.net/ubuntu-cve-tracker)**. Licence: [CC BY-SA 4.0](https://creativecommons.org/licenses/by-sa/4.0/).
  > Ubuntu CVE data (c) Canonical Ltd., https://git.launchpad.net/ubuntu-cve-tracker; the tracker software is GPL-2.0-or-later. The feed is listed as CC BY-SA 4.0.

- **[Node.js Ecosystem Security Working Group](https://github.com/nodejs/security-wg)**. Licence: [MIT](https://opensource.org/license/mit), text [below](#mit-licence-text).
  > Copyright (c) Node.js Foundation

- **[GitLab Advisory Database Community](https://gitlab.com/gitlab-org/advisories-community)**. Licence: [MIT](https://opensource.org/license/mit), text [below](#mit-licence-text).
  > Copyright (c) 2020 GitLab B.V.

- **[Azure Linux Vulnerability Data](https://github.com/microsoft/AzureLinuxVulnerabilityData)**. Licence: [MIT](https://opensource.org/license/mit), text [below](#mit-licence-text).
  > Copyright (c) Microsoft Corporation

- **[Bitnami Vulnerability Database](https://github.com/bitnami/vulndb)**. Licence: [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0), text [below](#apache-license-20-text).
  > Copyright 2025 Broadcom

- **[Aqua vuln-list-aqua](https://github.com/aquasecurity/vuln-list-aqua)**. Licence: [Apache-2.0](https://www.apache.org/licenses/LICENSE-2.0), text [below](#apache-license-20-text).
  > Vulnerability data published by Aqua Security (https://github.com/aquasecurity/vuln-list-aqua), licensed under Apache-2.0.

- **[Wolfi and Chainguard security data](https://images.chainguard.dev/security)**. Licence: [Chainguard licence (2026-09-01)](https://www.chainguard.dev/legal/chainguard-license-for-commercial-scanners).
  > Contains Wolfi and Chainguard security data created by Chainguard (https://packages.wolfi.dev/os/security.json, https://packages.cgr.dev/chainguard/security.json), subject to the Chainguard License for Commercial Scanners dated 2026-09-01 (https://www.chainguard.dev/legal/chainguard-license-for-commercial-scanners).

The feeds that are released under CC0 or the Unlicense ask for nothing, so they are not listed.

### MIT licence text

The three MIT-licensed sources above (Node.js Ecosystem Security Working Group, GitLab Advisory Database Community and Azure Linux Vulnerability Data) each give their copyright line in the notice shown with them. This is the licence text that goes with all three.

<details>
<summary>MIT licence text</summary>

```text
Permission is hereby granted, free of charge, to any person obtaining a copy of
this software and associated documentation files (the "Software"), to deal in
the Software without restriction, including without limitation the rights to
use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
the Software, and to permit persons to whom the Software is furnished to do so,
subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
```

</details>

### Apache License 2.0 text

The three Apache-2.0 sources above (Aqua Security trivy-db, Bitnami Vulnerability Database and Aqua vuln-list-aqua) are licensed under this text. Where the notice shows a copyright line, it is the holder's own.

<details>
<summary>Apache License 2.0 text</summary>

```text
                                 Apache License
                           Version 2.0, January 2004
                        http://www.apache.org/licenses/

   TERMS AND CONDITIONS FOR USE, REPRODUCTION, AND DISTRIBUTION

   1. Definitions.

      "License" shall mean the terms and conditions for use, reproduction,
      and distribution as defined by Sections 1 through 9 of this document.

      "Licensor" shall mean the copyright owner or entity authorized by
      the copyright owner that is granting the License.

      "Legal Entity" shall mean the union of the acting entity and all
      other entities that control, are controlled by, or are under common
      control with that entity. For the purposes of this definition,
      "control" means (i) the power, direct or indirect, to cause the
      direction or management of such entity, whether by contract or
      otherwise, or (ii) ownership of fifty percent (50%) or more of the
      outstanding shares, or (iii) beneficial ownership of such entity.

      "You" (or "Your") shall mean an individual or Legal Entity
      exercising permissions granted by this License.

      "Source" form shall mean the preferred form for making modifications,
      including but not limited to software source code, documentation
      source, and configuration files.

      "Object" form shall mean any form resulting from mechanical
      transformation or translation of a Source form, including but
      not limited to compiled object code, generated documentation,
      and conversions to other media types.

      "Work" shall mean the work of authorship, whether in Source or
      Object form, made available under the License, as indicated by a
      copyright notice that is included in or attached to the work
      (an example is provided in the Appendix below).

      "Derivative Works" shall mean any work, whether in Source or Object
      form, that is based on (or derived from) the Work and for which the
      editorial revisions, annotations, elaborations, or other modifications
      represent, as a whole, an original work of authorship. For the purposes
      of this License, Derivative Works shall not include works that remain
      separable from, or merely link (or bind by name) to the interfaces of,
      the Work and Derivative Works thereof.

      "Contribution" shall mean any work of authorship, including
      the original version of the Work and any modifications or additions
      to that Work or Derivative Works thereof, that is intentionally
      submitted to Licensor for inclusion in the Work by the copyright owner
      or by an individual or Legal Entity authorized to submit on behalf of
      the copyright owner. For the purposes of this definition, "submitted"
      means any form of electronic, verbal, or written communication sent
      to the Licensor or its representatives, including but not limited to
      communication on electronic mailing lists, source code control systems,
      and issue tracking systems that are managed by, or on behalf of, the
      Licensor for the purpose of discussing and improving the Work, but
      excluding communication that is conspicuously marked or otherwise
      designated in writing by the copyright owner as "Not a Contribution."

      "Contributor" shall mean Licensor and any individual or Legal Entity
      on behalf of whom a Contribution has been received by Licensor and
      subsequently incorporated within the Work.

   2. Grant of Copyright License. Subject to the terms and conditions of
      this License, each Contributor hereby grants to You a perpetual,
      worldwide, non-exclusive, no-charge, royalty-free, irrevocable
      copyright license to reproduce, prepare Derivative Works of,
      publicly display, publicly perform, sublicense, and distribute the
      Work and such Derivative Works in Source or Object form.

   3. Grant of Patent License. Subject to the terms and conditions of
      this License, each Contributor hereby grants to You a perpetual,
      worldwide, non-exclusive, no-charge, royalty-free, irrevocable
      (except as stated in this section) patent license to make, have made,
      use, offer to sell, sell, import, and otherwise transfer the Work,
      where such license applies only to those patent claims licensable
      by such Contributor that are necessarily infringed by their
      Contribution(s) alone or by combination of their Contribution(s)
      with the Work to which such Contribution(s) was submitted. If You
      institute patent litigation against any entity (including a
      cross-claim or counterclaim in a lawsuit) alleging that the Work
      or a Contribution incorporated within the Work constitutes direct
      or contributory patent infringement, then any patent licenses
      granted to You under this License for that Work shall terminate
      as of the date such litigation is filed.

   4. Redistribution. You may reproduce and distribute copies of the
      Work or Derivative Works thereof in any medium, with or without
      modifications, and in Source or Object form, provided that You
      meet the following conditions:

      (a) You must give any other recipients of the Work or
          Derivative Works a copy of this License; and

      (b) You must cause any modified files to carry prominent notices
          stating that You changed the files; and

      (c) You must retain, in the Source form of any Derivative Works
          that You distribute, all copyright, patent, trademark, and
          attribution notices from the Source form of the Work,
          excluding those notices that do not pertain to any part of
          the Derivative Works; and

      (d) If the Work includes a "NOTICE" text file as part of its
          distribution, then any Derivative Works that You distribute must
          include a readable copy of the attribution notices contained
          within such NOTICE file, excluding those notices that do not
          pertain to any part of the Derivative Works, in at least one
          of the following places: within a NOTICE text file distributed
          as part of the Derivative Works; within the Source form or
          documentation, if provided along with the Derivative Works; or,
          within a display generated by the Derivative Works, if and
          wherever such third-party notices normally appear. The contents
          of the NOTICE file are for informational purposes only and
          do not modify the License. You may add Your own attribution
          notices within Derivative Works that You distribute, alongside
          or as an addendum to the NOTICE text from the Work, provided
          that such additional attribution notices cannot be construed
          as modifying the License.

      You may add Your own copyright statement to Your modifications and
      may provide additional or different license terms and conditions
      for use, reproduction, or distribution of Your modifications, or
      for any such Derivative Works as a whole, provided Your use,
      reproduction, and distribution of the Work otherwise complies with
      the conditions stated in this License.

   5. Submission of Contributions. Unless You explicitly state otherwise,
      any Contribution intentionally submitted for inclusion in the Work
      by You to the Licensor shall be under the terms and conditions of
      this License, without any additional terms or conditions.
      Notwithstanding the above, nothing herein shall supersede or modify
      the terms of any separate license agreement you may have executed
      with Licensor regarding such Contributions.

   6. Trademarks. This License does not grant permission to use the trade
      names, trademarks, service marks, or product names of the Licensor,
      except as required for reasonable and customary use in describing the
      origin of the Work and reproducing the content of the NOTICE file.

   7. Disclaimer of Warranty. Unless required by applicable law or
      agreed to in writing, Licensor provides the Work (and each
      Contributor provides its Contributions) on an "AS IS" BASIS,
      WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or
      implied, including, without limitation, any warranties or conditions
      of TITLE, NON-INFRINGEMENT, MERCHANTABILITY, or FITNESS FOR A
      PARTICULAR PURPOSE. You are solely responsible for determining the
      appropriateness of using or redistributing the Work and assume any
      risks associated with Your exercise of permissions under this License.

   8. Limitation of Liability. In no event and under no legal theory,
      whether in tort (including negligence), contract, or otherwise,
      unless required by applicable law (such as deliberate and grossly
      negligent acts) or agreed to in writing, shall any Contributor be
      liable to You for damages, including any direct, indirect, special,
      incidental, or consequential damages of any character arising as a
      result of this License or out of the use or inability to use the
      Work (including but not limited to damages for loss of goodwill,
      work stoppage, computer failure or malfunction, or any and all
      other commercial damages or losses), even if such Contributor
      has been advised of the possibility of such damages.

   9. Accepting Warranty or Additional Liability. While redistributing
      the Work or Derivative Works thereof, You may choose to offer,
      and charge a fee for, acceptance of support, warranty, indemnity,
      or other liability obligations and/or rights consistent with this
      License. However, in accepting such obligations, You may act only
      on Your own behalf and on Your sole responsibility, not on behalf
      of any other Contributor, and only if You agree to indemnify,
      defend, and hold each Contributor harmless for any liability
      incurred by, or claims asserted against, such Contributor by reason
      of your accepting any such warranty or additional liability.

   END OF TERMS AND CONDITIONS

   APPENDIX: How to apply the Apache License to your work.

      To apply the Apache License to your work, attach the following
      boilerplate notice, with the fields enclosed by brackets "[]"
      replaced with your own identifying information. (Don't include
      the brackets!)  The text should be enclosed in the appropriate
      comment syntax for the file format. We also recommend that a
      file or class name and description of purpose be included on the
      same "printed page" as the copyright notice for easier
      identification within third-party archives.

   Copyright [yyyy] [name of copyright owner]

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
```

</details>
