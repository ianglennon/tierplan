<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->

# Team access

TierPlan has users, teams and three roles. This page explains who can do what, how to
give people access, and how to get someone back in when they have lost their password.
The exact list of what each role may do is in [permissions.md](permissions.md), which is
generated from the code and cannot drift from it.

## Instance admins

An **instance admin** is a flag on a user. It is not a role. Instance admins manage users,
teams, settings, backups and the full audit log, add and remove environments, and handle
join tokens. On every environment they hold Admin with every extra permission.

- The flag is set per user, on the user's page in **Settings, Access, Users**. It cannot be
  given through a team, so the list of people with full control is always one visible list.
- The first account you create at setup is an instance admin. So is the Admin of a database
  that came from before roles existed.
- **TierPlan always keeps at least one active instance admin.** The last one cannot be
  demoted, disabled or deleted. The server refuses it, and the buttons are disabled with the
  reason. Make someone else an instance admin first.
- An instance admin can use every part of TierPlan, including container shells and secrets.
  To separate duties, give people environment roles instead of the flag.

## Roles and what they allow

A role applies inside one environment, or inside every environment (see below). There are
three, and they are fixed in 0.x:

| Role | What it can do |
|------|----------------|
| **Viewer** | Read only. See everything on the environment and read logs. Environment variable values stay hidden. |
| **Operator** | Day-to-day operations: deploy, update and redeploy stacks, start, stop, restart and scale, and pull images. Everything a Viewer can do. |
| **Admin** | Everything an Operator can do, plus create and delete stacks, networks, volumes, secrets and configs, manage nodes and agents, manage the environment's enrolment, and give access on this environment. Holds every extra permission. |

[permissions.md](permissions.md) lists every permission against every role. There is no
roles page in the web interface.

## Extra permissions

Five powerful actions are not part of the Operator role. They are granted on the access
entry itself, so "Operator on production, with container shell" is a single row:

| Extra | Lets the person |
|-------|-----------------|
| Container shell | Open a terminal inside containers |
| Reveal secrets | Show the values of secrets and hidden environment variables |
| Delete volumes | Delete volumes and the data in them |
| Change janitor policy | Change what the janitor cleans up and when |
| Override a vulnerability block | Deploy or update an image past a vulnerability block (used once blocking is turned on) |

- An **Admin** always holds all five. An **Operator** holds only the ones ticked. A **Viewer**
  can never hold any: the server refuses a Viewer with extras.
- Holding the permission is enough. TierPlan does not ask for the password again. Every use is
  audited, and destructive actions ask you to type the resource's name.

## All environments, and how access adds up

An access entry is for one environment, or for **All environments**. All-environments access
covers environments you add later, and the interface labels access that comes from it as
inherited.

A person's access to an environment is the **union** of everything that applies to them:
their own entries, the entries of every team they are in, and any all-environments entry.
The highest role wins, the extras of every entry add up, and **there are no deny rules**.
Removing one source never takes away what another still gives.

The user's page has an **Access** card that answers "why can this person do that": one row per
environment with the role, the extras and every source ("Instance admin", "All environments",
"Team name" or "Direct").

Access takes effect on the next request. A person who loses an environment is refused at once,
and their open log and event streams for it close. Their sessions stay valid.

### Environments a person cannot see

An environment with no access for a user does not exist as far as that user can tell. It is not
in the switcher, the lists or the command palette, and its address shows **Page not found**,
the same as an environment that was never there. A person with no access to any environment
sees a page that says so and names the instance admins to ask. (That page shows the usernames
of all instance admins to any signed-in user.)

## Teams

Teams give the same access to several people at once. A team holds only a name and its
members. Create a team in **Settings, Access, Teams**, add members, then give the team a role
on an environment, from the team's page or from the environment's Access tab.

- Only instance admins create, rename and delete teams and change who is in them. This stops
  anyone from widening their own access through a team.
- **Deleting a team, or removing a member, shows what changes first**: which people lose which
  environment, worked out under the union rule above. The change is then one audit entry with
  that list attached. Members keep every other entry they hold.

## Environment Admins giving access

An environment Admin sees an **Access** tab on the environment's settings page
(**Settings, Environments, the environment, Access**). It lists every team and person with
access, and where each one's access comes from.

An environment Admin can give existing users and teams the Admin, Operator or Viewer role,
and the extras, **on that environment only**. They cannot:

- give all-environments access or make anyone an instance admin;
- change an instance admin's access;
- create users or teams, or change who is in a team.

Environment Admins also manage their own environment's enrolment: renaming it, updating agents
and switching auto-update, revoking, blocking and unblocking nodes, and adopting a changed
cluster. Adding or removing an environment and handling the join token stay with instance
admins.

The audit log shows an environment Admin the entries for the environments they administer,
including refused attempts there. It does not show sign-ins, user and team changes or settings
changes.

## Adding people

An instance admin creates a user in **Settings, Access, Users, Create user** with a username,
and optionally a display name and an email. Nothing uses the email yet, and **TierPlan sends no
email**.

- TierPlan then shows a **one-time invite link**. It is hidden until you choose Show link.
  Send it to the person yourself, privately, because anyone who has it can set the password.
  The dialog cannot show it again once closed.
- The link works once and expires after 72 hours. Change the time with `TIERPLAN_INVITE_TTL`
  (from `1h` to `720h`). The token sits after a `#` in the link, so it is not sent to TierPlan's
  server or a reverse proxy in the request, and it is stored only as a hash.
- The person opens the link, chooses a password (12 characters or more) and is sent to the
  sign-in page. The link never signs anyone in by itself.
- A link that was not used shows "Invite pending", or "Invite expired" after its time. Choose
  **Regenerate invite link** in the row menu for a new one. The old one stops working.
- Usernames are 3 to 32 characters (letters, numbers, dot, dash, underscore), not
  case-sensitive, and cannot be changed afterwards.

## Lost passwords

There is no "forgot password" page. An instance admin opens the user's page or the row menu and
chooses **Reset password**. Their sessions end, and TierPlan shows a one-time link to give them,
exactly like an invite link. The setting `TIERPLAN_INVITE_TTL` applies to it too.

If the person who lost their password is the only instance admin, use the command line on the
host:

```sh
docker exec tierplan tierplan user reset-password <username>
```

It ends their sessions and prints a one-time link. The link is built from the stored public URL
and base path. Without a stored public URL it prints `/invite#token=…` for you to open on your
TierPlan address. The command is recorded in the audit log as `system:cli`. If an account is
locked after too many failed sign-ins (five failures lock it for 30 minutes), use **Unlock** on
the user's page or `docker exec tierplan tierplan user unlock <username>`.

## Disabling and deleting

- **Disable** signs the user out everywhere and refuses their sign-in with the usual generic
  message. Their access and team memberships are kept, and **Enable** restores everything.
- **Delete** cannot be undone. The user's access, team memberships, sessions and pending links
  are removed. The username is kept as a reserved tombstone and can never be used again, so the
  audit log still reads "alice (deleted)" and nobody can pose as a former user. The dialog asks
  you to type the username.
- A disabled user's [API tokens](#api-tokens) are refused until the user is enabled, and a
  deleted user's tokens are revoked.
- A [service account](#service-accounts) is disabled, enabled and deleted the same way, from its own
  page in **Settings, Access, Service accounts**.

## Sessions

Each person sees and ends their own sessions from the user menu: **Sessions** lists where they
are signed in, with Revoke for one and **Sign out everywhere else**. An instance admin can see a
user's sessions on the user page and end them all with **End all sessions**. Every revoke is
audited.

Changing a password, resetting one, disabling a user and restoring a backup also end sessions.

## API tokens

An API token lets a script or a dashboard such as Homepage call TierPlan without a sign-in. The
tokens described here are personal: they start with `tpu_` and act as you. A script that should
not depend on one person's account uses a [service account](#service-accounts) instead. A
token is either **read-only** or **read and write**, and it covers either **all environments** or
only the ones you choose. It acts as you and never as more than you: it can do what you can do
now, so if your access shrinks or grows, so does the token's. A read-only token cannot create,
change or delete anything. A read-and-write token can do what you can do on the routes open to
tokens, such as scaling a service or starting a deploy of a stack that already exists. Some things
are never open to a token, even a read-and-write one: the audit log, container logs and shells,
revealing a secret's value, creating a stack or a git sync (so a token cannot set up something
that TierPlan keeps running after it), and changing any setting. A read-and-write token can
create, rotate and delete swarm secrets and configs where you can, because that sets a value and
never shows one. The list of what a token can reach is in
[token-routes.md](token-routes.md).

**Create one** from the user menu: **API tokens**, then **Create token**. Give it a name you will
recognise (up to 64 characters, and each of your live tokens needs its own name) and pick when it
expires: 30, 90 or 365 days, a date of your choosing, or never. Then choose two more things:

- **Access.** **Read-only** is the default. **Read and write** asks for your current password
  before the token is made, because the token can then change things as you. A wrong password is
  refused and audited. The password check shares its limit with changing your password: five
  attempts between the two, then one more every 12 seconds, so guessing here cannot get around
  the limit there.
- **Environments.** **All environments** is the default, and it includes environments added
  later. **Chosen environments** lets you tick the ones the token may use, from the environments
  you can see now. A chosen list never grows: an environment added later is not on it. An
  environment that is not on the list answers exactly as one that does not exist, and a token
  whose list is empty can reach nothing. If you lose access to a listed environment, the token
  loses it too on its next request, and has it again if you get it back.

TierPlan shows the token **once**, when you create it, and keeps only a hash, so copy it then.
If you lose it, revoke it and create another. You can have at most 50 live tokens; an expired
token no longer counts toward that limit and no longer holds its name.

**A token's access and environments cannot be changed after it is made.** To change either,
create a new token and revoke the old one.

**Use it** by sending the token in the `Authorization: Bearer` header of each request, never in a
URL. [api.md](api.md) is the page for whoever writes the script: it shows how, with an example that
starts a deploy and waits for it, and lists the errors a script can get and the limits that apply.
Whatever is wrong with a token, the caller is given the same refusal, so the reason is only in the
audit log (see "What the audit log records" below).

**List and revoke** your tokens in the same dialog. It shows each token's name, access,
environments, expiry, when it was last used and from which address, never the token itself.
**Revoke** stops a token at once; an event stream that is open with it ends within about 15
seconds. Revoking cannot be undone.

A token you revoked yourself leaves your list at once. A token that an instance admin revoked stays
in it, marked **Revoked by**, with the admin's name and the time, so that you can see what happened
to your script. When TierPlan no longer knows the admin, it reads "Revoked by an admin". An expired
token stays in the list too, marked **Expired**. A token that has been revoked or has expired is
removed for good 90 days after the first of the two; its audit entries stay.

**Rotate one** when a token is about to expire or you want a fresh secret: choose **Rotate** on its
row. The token keeps its name, access and environments, gets a new secret and a new expiry (the
same choices as when you create one), and the new secret is shown once, like the first. Rotating a
read-and-write token asks for your current password again. The old secret keeps working for **1
hour**, so you have time to update a script or a dashboard, or until the token's old expiry if
that comes sooner; a token that has already expired gets no overlap. Choose **Stop the old secret
now** if the old secret leaked, and it stops at once. While the overlap runs the list shows **Old
secret works until** and the time. A token keeps only one old secret, so rotating twice ends the
oldest at once. Use of the old secret is recorded in the audit log, and after the hour it is
refused like any wrong token. An event stream that was opened with the old secret ends within about
15 seconds of the old secret stopping; a stream opened with the new secret carries on.

**Before a token expires,** the bell in the header warns its owner 14 days, 7 days and 1 day before,
and for 7 days after it has expired. A token gives one item at a time, at the nearest of these it has
reached, and the item suggests rotating it. The first two are warnings; the one for the last day and
the one for an expired token are errors. A token is warned about only for a stage that is shorter
than its whole life, so a token made for 6 days first warns on its last day, and one made for a day
or less is never warned about. A token that never expires gives no item. Rotating a token to a later
expiry, or revoking it, removes its item, and an item cannot be dismissed. The warnings do not depend
on the switches below: they show while tokens are turned off too.

Each person sees the warnings for their own tokens only. An instance admin sees their own and also
those of every service account's tokens: two or more at the same stage are one item that counts
them, and a single one is named, with a link to its service account.

**If your account is disabled**, your tokens are refused with the same `401` while it stays
disabled, and they work again when an admin enables you. To stop a token for good, revoke it; for
the token of a disabled person, an instance admin can revoke it from the list of every token
(below). **Deleting a user revokes every token they own.**

**Every token on the server.** An instance admin finds the tokens of everyone, people and service
accounts, in **Settings, Access, API tokens**. **Review all API tokens**, under **Allow API tokens**
in Settings > General, opens it. The table shows each token with its owner (a service account has a
**Service account** badge, and a disabled owner a **Disabled** badge), its status, access,
environments, when it was created, when it expires, when it was last used and from which address.
It lists the tokens that are active or expired. The **Status** filter changes that to **Active**,
**Expired**, **Revoked** or **All statuses**, the **Owner** filter narrows it to users or to service
accounts, and a search takes part of a token's name or of its owner's name. A revoked token shows
who revoked it and when. **Revoke** stops any token at once, and it works while tokens are turned
off and for a disabled owner. When the token belongs to a person, that person sees in their own list
that an admin revoked it. An admin can revoke any token but cannot see a secret, and cannot rotate
or change the token of somebody else. The revoked tokens of a service account are not on its page's
**API tokens** card: they are here, under **Revoked**.

**Turning tokens off for everyone.** An admin with permission to change settings can switch
**Allow API tokens** off in Settings > General. While it is off every token is refused with
`403 api_tokens_disabled`, including tokens that already exist, and open streams that use them
end. Nothing is deleted: tokens work again when the switch goes back on, and people can still
list and revoke their tokens (they cannot create one). The variable `TIERPLAN_API_TOKENS=on` or
`off` sets the switch from the environment and locks it in Settings; every attempt to change it
answers `409 api_tokens_locked`. The stored value is kept and used again if you remove the
variable, and any value other than `on`, `off`, `true` or `false` stops TierPlan at startup.

**Turning write tokens off for everyone.** An admin with permission to change settings can switch
**Allow write tokens** off in Settings > General, under **Allow API tokens**. While it is off,
read-and-write tokens act as read-only: they keep reading, and a request that writes is refused
with `403 api_writes_disabled`. An open stream that needs a write is ended at its next check, and
a stream that only reads keeps running. Jobs a token already started keep running. Creating or
rotating a read-and-write token answers `409 api_writes_disabled`, and the create form disables
the choice and says why; read-only tokens can still be made, and every token can still be listed
and revoked. Turning the switch back on restores every token with nothing to redo. The variable
`TIERPLAN_API_TOKEN_WRITES=on` or `off` sets the switch from the environment and locks it in
Settings; every attempt to change it answers `409 api_token_writes_locked`. The stored value is
kept and used again if you remove the variable, and any value other than `on`, `off`, `true` or
`false` stops TierPlan at startup. If **Allow API tokens** is off, no token works at all, so the
writes switch has no effect until it is back on.

**A restore removes every token.** Restoring a backup deletes all API tokens, personal and service
account ones, and service accounts come back with their roles and no tokens. Every script then needs
a new token ([After a restore: API tokens](backup.md#after-a-restore-api-tokens)).

**Changing your password does not revoke your tokens.** A token is separate from your sign-in:
changing or resetting your password ends your sessions but leaves your tokens working. If you
change your password because a token may have leaked, revoke the token, or rotate it and choose
**Stop the old secret now**.

**Failed attempts are limited** for each address. Behind a reverse proxy that is not in
`TIERPLAN_TRUSTED_PROXIES`, every client seems to come from the proxy, so a few bad attempts from
anyone use up the one budget they all share, and every token is refused until it fills again. List
your proxy in that variable ([reverse-proxy.md](reverse-proxy.md)). The numbers are in
[Limits](api.md#limits).

**What the audit log records.** `token.created`, `token.rotated` and `token.revoked` (with the
reason `owner` when the owner revoked it, `owner_deleted` when deleting a user revoked it and
`admin` when an instance admin revoked it),
`token.expired` (the first refused use after a token's expiry, once per token for each run of the
server, so a restart can write it again), and `token.used`: one row per token, address and hour,
so a busy script does not fill the log. A use of the old secret during a rotation's overlap is a
`token.used` row with `previous` set to `true`. All five rows have the target type `api_token` and
the token's public ID as the target, so filtering the log by that ID gives the history of one
token; the details carry the same ID as `credential_id`, and the owner's ID as `owner_id` on
created, rotated, revoked and expired. Every refused use of a token is recorded with the reason
and the token's identity; a refusal of the old secret after its hour has the reason `rotated`. A use
of a token that has already been removed after its 90 days is recorded as `unknown_token`, because
TierPlan no longer knows whose it was.
Changes to the writes switch are recorded as settings changes. No row holds a token or any part
of one.

## Service accounts

A **service account** is an identity for a script, not a person. Use one for a CI pipeline or a
deploy script ([api.md](api.md) shows how a script calls TierPlan), so its API tokens do not
depend on one person's account. When that person leaves or is disabled, the tokens carry on, and
the audit log shows what the script did under the service account's own name.

Only an instance admin creates, edits, disables, enables and deletes service accounts, and only an
instance admin creates, lists, rotates and revokes their tokens. All of it is on the browser side:
the service-account routes are open to a signed-in instance admin only, never to an API token
(they are listed as session-only in [token-routes.md](token-routes.md)).

**Create one** in **Settings, Access, Service accounts**: choose **Create service account**, then
give it a name and, if you like, a description. The name follows the rules for usernames (3 to 32
characters, not case-sensitive, cannot be changed afterwards), and users and service accounts
share one set of names. The description can be up to 200 characters and is the only thing you can
edit later, on the service account's page with **Save description**.

**What it can never do.** A service account cannot sign in. It has no password, and TierPlan makes
no invite link and no reset link for it. It has no profile and no sessions, and the personal
pages under your user menu do not exist for it. It is never an instance admin: there is no control
for that, and the server refuses it. It does not count towards "at least one active instance
admin", so it can never be the account that keeps the last admin in place. And it owns no
automations: a Git sync or a webhook cannot be handed to it.

**Give it access** the way you give it to a user. On an environment's **Access** tab, an
environment Admin can give a service account the Admin, Operator or Viewer role and the extras on
that environment only, and **All environments** access is for an instance admin, as for any user.
The **Who** list there has its own group, **Service accounts**. An instance admin adds it to
teams from its **Teams** card, or from a team's page. It can hold the Admin role on an
environment. Its tokens still reach only the routes open to tokens (see
[API tokens](#api-tokens)), so Admin there does not give a token user management, secrets or
shells. The page's **Access** card shows where its access comes from, as it does for a user.

A service account with no access at all has tokens that reach nothing, and its page says so.

**Create its tokens** on its page, in the **API tokens** card: **Create token**. A service account's
token starts with `tps_`, where a personal token starts with `tpu_`. The choices are the same as
for your own tokens: a name, an expiry (30, 90 or 365 days, a date or never), **Read-only** or
**Read and write**, and **All environments** or **Chosen environments**. The environments you can
choose are the ones the service account can see now. A token acts as the service account and never
as more than it, so what it can do follows the account's access as that changes.

- **A read-and-write token asks for your own password**, the password of the admin making it, not
  one for the service account. The account has no password. The check and its limit are the same
  as for your own read-and-write tokens.
- Each service account can have at most 50 live tokens. The limit is per account, so it does not
  use up your own 50.
- The token **belongs to the service account**, not to you. It is shown once when it is created
  and TierPlan keeps only a hash, so copy it into your CI system's secret store and nowhere else.
  If you lose it, revoke it and create another.
- **Rotate** and **Revoke** work as for personal tokens, from the same card: the old secret works
  for 1 hour after a rotation unless you stop it, and rotating a read-and-write token asks for
  your password again. The card shows the list of tokens with their access, environments, expiry
  and last use.
- The same switches apply. **Allow API tokens** and **Allow write tokens** in Settings > General
  turn service-account tokens off or to read-only like any others, and the failed-attempt limit
  is the same. The audit log records token activity as for personal tokens, with the service
  account as the token's owner.

**Tokens outlive the people who made them.** A service account's tokens are stopped by disabling
the account or by deleting it, not by anything that happens to the admin who created them. If an
admin leaves, rotate or revoke the tokens you do not trust, or disable the account.

**Disable, enable and delete.** On the page's **Account** card, or the row menu in the list:

- **Disable service account** stops every token on its next request, and ends open log and event
  streams within about 15 seconds. Its roles and team memberships are kept. While it is disabled,
  creating or rotating a token is refused (`409 service_account_disabled`), and the page says so.
  You can still list and revoke its tokens.
- **Enable service account** makes the tokens that were not revoked work again. To stop a token for
  good, revoke it.
- **Delete service account** cannot be undone. Every token is revoked, and its roles and team
  memberships are removed. The name stays reserved, so the audit log still reads "name (deleted)".
  The dialog shows how many live tokens it will revoke.

A **Service account** badge marks it wherever people are listed: the **Who** list when you give
access, a team's member list and the add-members list, an environment's Access tab, the "who
loses access" previews (which count the live tokens affected) and the audit log. **Settings, Access,
Users** lists people only, so a service account is never mixed in with them. Audit entries for
creating, editing, disabling, enabling and deleting a service account are named
`service_account.created`, `service_account.updated`, `service_account.disabled`,
`service_account.enabled` and `service_account.deleted`.

## Automations and ownership

Git syncs and webhooks (added in later phases) run with the permissions of the user who set them
up, and TierPlan checks those permissions again on every run. If the owner is disabled, deleted,
or no longer holds enough access, the automation **pauses** with a visible reason and an audit
entry. An instance admin can **transfer ownership** to another user who has enough access, from
the owner's page or when deleting the owner. The delete dialog lists what the user owns and lets
you reassign each item or leave it paused.

## Compose files that need Admin

A stack whose compose file asks for a host-escalation feature can be deployed only by an Admin
on that environment (or an instance admin). Operators are refused, and the error names the
offending keys and lines. The features are those that give a container more reach than a
normal one has over the host:

- `privileged`, `cap_add`, `devices` and `device_cgroup_rules`;
- `pid`, `ipc`, `uts`, `cgroup`, `cgroup_parent`, `userns_mode` and `network_mode` set to the
  host or another container;
- a `security_opt` that turns confinement off;
- volumes that mount the Docker socket or runtime sockets, the host's root or Docker data
  directories;
- any value that holds an interpolation TierPlan cannot resolve before deploying, because it
  could be any of the above.

The check is deliberately cautious: a false alarm costs an Admin one click, and a miss costs a
host. The stack screens that use it arrive in later phases; the rule and its policy hook are
already in place.
