TierPlan now has API tokens. A script, a CI pipeline or a dashboard can read your environments and start deploys without anyone's password.

**What's new**

- **[Personal API tokens](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/access.md#api-tokens).** Create one from the user menu. It is read-only unless you choose read and write, covers all your environments or only the ones you pick, and can expire. It acts as you and can never do more than you can. Rotating a token keeps the old secret working for an hour, and the bell warns you before a token expires.
- **[Service accounts](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/access.md#service-accounts)** for scripts that should not depend on one person. An instance admin creates them, gives them roles like any user, and makes their tokens. They cannot sign in.
- **[Start a deploy and wait for it](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/api.md#start-a-deploy-and-wait-for-it).** Every job has a status address, and `?wait=true` holds the request until the job ends or the wait times out. The guide has a complete script.
- **[A Homepage widget](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/homepage.md)** with four numbers from the new `GET /api/fleet/summary`: environments that need attention, failing services, updates, and address pools that are nearly full.
- **[An API reference](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/api.md#the-api-reference)** for this version, attached below as `tierplan-api-reference.html`. It is one page that loads nothing from other sites.
- **Control for admins.** Instance admins can see and revoke every token on the server, and turn all tokens, or only writing with them, off in Settings. Creating, using, rotating and revoking tokens is in the audit log.

Some things are never open to a token, whatever its owner can do: container logs and shells, revealing a secret's value, the audit log, creating stacks and changing settings. A read and write token can create, rotate and delete swarm secrets where its owner can, because that sets a value and never shows one. The [full list](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/token-routes.md) says what each route allows.

## Security

- **`golang.org/x/net` 0.64.0 in the server** fixes CVE-2026-97044 and CVE-2026-97047, both rated high. v0.3.2 has the older version. The first one lets a very long non-English hostname use a lot of CPU. In TierPlan, we found that a signed-in user who can edit stacks could reach it through a route's hostname, and an admin through the public URL. The first-time setup form reaches it too, with a limit of 2,048 characters. Route hostnames are now also refused for their length before they are converted.
- **chi 5.4.0 and OpenTelemetry 1.47.0 in the server** fix CVE-2026-114437 and CVE-2026-128085, both rated medium.
- **Traefik v3.7.23 in the ingress image** fixes GHSA-jh7r-pf92-7jp8, GHSA-h7j7-gm2j-mq6j and GHSA-7vpc-68c2-vjw4. TierPlan's configuration uses none of the affected features (the compress middleware, the Kubernetes ingress-nginx provider and TLS on TCP routers).
- **Trivy v0.77.0 in the scanner image** fixes GHSA-fpmh-frq8-7rj8.

## Upgrading

Change the image tag to `0.4.0` (or follow `0.4`) and redeploy, as in [upgrade.md](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/upgrade.md).

**Take a backup first.** Three migrations (00054 to 00056) run at the first start, and 0.3 cannot open the database afterwards. The only way back is the [snapshot TierPlan writes before it migrates](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/upgrade.md#rolling-back), or your backup.

**Nothing uses the API with a token until somebody creates one.** Any signed-in user can create a token for themselves, because both switches are on by default: **Allow API tokens** and **Allow write tokens** in Settings > General. Two new settings can decide instead, and lock the switch while the server runs:

| Setting | `off` means | Unset |
|---|---|---|
| `TIERPLAN_API_TOKENS` | every token is refused | the switch in Settings decides |
| `TIERPLAN_API_TOKEN_WRITES` | tokens can only read | the switch in Settings decides |

To keep tokens off from the first start, set `TIERPLAN_API_TOKENS=off` before you upgrade.

**Tokens and backups.** A restore deletes every API token, so scripts need new ones afterwards. Putting back a copy of the `/data` volume or a VM snapshot is different: it brings the old tokens back, including ones you had revoked. [What to do then](https://github.com/ianglennon/tierplan/blob/v0.4.0/docs/backup.md#if-you-put-back-a-copy-of-the-data-directory-instead).

**Agents.** The agent protocol is unchanged. Agents of v0.3.x connect as before and are offered the update.

**Vulnerability scanning.** The scanner image is new. Each host with scanning on pulls it once, after its agent is updated: about 56 MB on amd64 and 50 MB on arm64. A host with no route to GHCR needs that exact image by `docker save` and `docker load`. If the first scan right after that fails with `no_capable_holder`, the host may still be pulling the scanner: wait a moment and scan again.

**Behind a reverse proxy,** list it in `TIERPLAN_TRUSTED_PROXIES`. Otherwise all clients share one limit on failed token attempts, and a few bad attempts from one of them can block every token for a while.

## Release record

The release tests ran on 2026-12-20 on commit `ef9ac287`.

| Commit | Tree |
|---|---|
| Tested commit `ef9ac287` | `3f9cf9250f68121b8e8525e36f37b411f4fec1c9` |
| Milestone branch after its last merge, `0ed66857` | `3f9cf9250f68121b8e8525e36f37b411f4fec1c9` |
| Release commit on `main`, `fe610239` | `3f9cf9250f68121b8e8525e36f37b411f4fec1c9` |

All three trees are the same. The release pull request's CI run ([50664631478](https://github.com/ianglennon/tierplan/actions/runs/50664631478)) passed on `0ed66857`: integration on Docker Engine 24 to 29, swarm on Engines 24 and 29, browser, upgrade, offline, proxy and licence checks.

**What ran, and passed, on `ef9ac287`**

- The full local test suite: Go, web, 48 browser tests, the proxy and offline tests, and the image smoke tests on amd64. The arm64 keepalived image cannot be built on the test host, so it was not tested there.
- **Real certificates.** Let's Encrypt issued production certificates for a stack and for TierPlan's own route, and both were served. The first attempt for the own route failed because its DNS record was not visible in time, and TierPlan's own retry succeeded. The own route was unavailable for 0.7 seconds while TierPlan restarted. With the proxy removed, the page said so, and TierPlan put the proxy back.
- **Tokens** on a four-node swarm: a deploy with `?wait=true`; a revoked token's open event stream ended after 15 seconds; logs were refused; a disabled service account's token stopped; and no token survived a restore.
- **Upgrade** from v0.3.2 with the published images: the 0.3.2 agent reconnected and was offered the update.
- **Scanning** with the published scanner, including a host with no internet route, a blocked deploy and an override.
- **The Homepage widget** in Homepage v2.10.0 on the test swarm.
- **A Trivy scan** of the server, agent, ingress and keepalived images built from that commit (amd64): no critical or high findings.

**Waived by the maintainer** on 2026-12-20, in answer to the five items below ("Waive all five"):

| Not checked | Reason |
|---|---|
| Replacing the dev server's own certificate while agents are connected | No certificate logic changed since v0.3.2, and this build got two real certificates on a throwaway swarm |
| The virtual IP moving between machines on a real network switch | The virtual IP code is unchanged, but nothing in this release's tests covers the move itself |
| Ingress failures by hand: node reboot, killed proxy, damaged config | Automated tests pass, and the proxy came back by itself after it was removed. The proxy did move up one patch version, to Traefik 3.7.23 |
| Updating the agents on the maintainer's own hosts | Only possible after the release; the v0.3.2 upgrade test passed |
| The "up to 30 seconds" restart gap on Docker Engine 24 | There's no Engine 24 test host; the gap was 0.7 seconds on Engine 29 |

**Checked on the published release** on 2026-12-21:

- The four images verify with cosign against this release's workflow identity, are tagged `0.4.0` and `0.4` for linux/amd64 and linux/arm64, and have no `latest` tag. `checksums.txt` verifies with its signature, and every file it lists matches.
- Both archives hold their five files. The SBOMs list the web packages, Traefik v3.7.23 and keepalived 2.4.3, and the keepalived tarball has the same hash everywhere it appears.
- Every image carries LICENSE, NOTICE and its licence label on both platforms.
- A fresh server from `ghcr.io/ianglennon/tierplan:0.4.0` on a new volume was healthy, reported v0.4.0 and `fe610239` in `/api/version` and Settings > About, and a read-only token made on it read the fleet summary. After the token was revoked, the same call was refused.
- The released agent reports v0.4.0, its scanner pin is the published scanner 0.77.0-1, and a scan of that scanner image no longer reports GHSA-fpmh-frq8-7rj8.

Asked whether the licence notices of the API reference page are enough, the maintainer answered "Notices: enough" (2026-12-20).

## Changelog
### Features
* 5bc6bf186687c9cc9d173a6e088494fb32d4a4df feat(39-02): refuse a token scope on POST /api/me/password with session_required
* 64c11232fd6f8677124d1644713f0c1137eaa439 feat(39-02): validate token annotations and pin the token verdict rules
* acc8026ee6bab2468f63e62ddf614bf4ab79dfbe feat(39-03): close the token bypasses and test every scope shape
* 9a64ef61e56136c18890f9dc030e43a3cd8b0550 feat(39-03): narrow a token principal's access inside Checker.Access
* 2eba6ad729877f7526cdafe28e3dbd3ddc049040 feat(39-04): give every permission its token class and show it on the permissions page
* b11ccde2c2d5e1606cc0c8a7c69155f78f9cbddf feat(39-05): GET /api/me reads under a token, logout is session-only
* bf29023882b4b075c8cbd1e6bbed0e380dc014bf feat(39-05): environments stream is session-only, registry lists and audit are Never
* 342386452924c0ecd7eec9df0f8e360db144bfbb feat(39-05): profile, recent environments, sessions and shell preferences are session-only
* b6066ab94151dca513ff40325341aa0ffe5ff861 feat(39-06): environments list, warnings and search are Read and narrow to the scope
* 12d39b8e6dbdd96e38ee2341d284ee77f0f2bfb2 feat(39-06): fleet pools and updates lists are Read, the update check is Write
* f17f2ce7a87bc21d6ec468161230cbf3f99461e5 feat(39-06): fleet summary and failing are Read, bulk update run and skip are Write
* bff669cc2bf1e9a2e1e9254c2c9db3c3289e0098 feat(39-07): git credential and repository lists, stacks, stack jobs and findings are Read
* 37c3118d25774380b411e5270cf76227e9f6afdd feat(39-07): pull detail is Read, cancel is Write and needs images.pull for a token, the stream is session-only
* 3d1c7e10febd12b86175964af5904a5916911aeb feat(39-07): the pull list is Read and a token sees its owner's pulls only where it may see the environment
* 44eec8ffd39e5a9852235afc0a6b678b8e55639f feat(39-08): container logs are Never for every token scope
* 884d5cdbc252f522308d502f652e02226952a59e feat(39-08): every shell route and the two stack reveal routes are session-only
* a942986009f1e02dccb980de9c3310a639b71021 feat(39-08): service and stack logs, janitor evidence, volume sizes, tag lookups and the scan-policy write are Never
* d25f1af77261f16c8c510a43aaa4215e71af1515 feat(39-09): add the API token schema in migration 00054
* 139c704aa02250cd8f9937b52c44845d387f8850 feat(39-10): docs/token-routes.md lists every route's token class, generated from the router
* 52efb4d2b7cbcf23cdbe29afefc4d291fd20edb3 feat(39-10): registering a self-service route with no token annotation panics at startup
* 2f59dd01000ae9615d11b962feefe82ca725ee58 feat(40-01): a tpu_ bearer reads /api/fleet/summary as its owner
* b5796a3399f9b1a8baeafa8fcdd91f82e50e54cd feat(40-02): token.created audit action, recordable, filterable and labelled
* d8ddc6154900d77fd87d389d60ccd990ee5f7fc5 feat(40-02): token.revoked, token.expired and token.used audit actions
* 79e3349fd01f70c511cb8ab8255bda5bc09a8d2a feat(40-03): hide token shapes in slog output and container log lines
* 30530ac7d7d8513115b278ab324185c66139d6f9 feat(40-03): refuse a token in the query string with 400 token_in_query
* 085ff602aa2f7152be1d7e29bee5aeee7e0e530e feat(40-04): answer a refused bearer with one audited 401 invalid_token
* cc472973be9b8c81781f7ea1fe58bff3295b3c5e feat(40-05): TIERPLAN_API_TOKENS locks the API token switch on the instance
* 1ced5e0de9ff14b79680dd397ce7a4b86cbc1afc feat(40-06): a bearer principal passes the CSRF guard, a session never does
* 4aad02a0c93f0904d86f832dd23b02ffa103b056 feat(40-07): the eleventh failed bearer from one address answers 429
* 1a867d041c5f87e75fa6c11b3be81b653d68c22d feat(40-08): CreateToken stores a hash and hint, audits token.created, and the secret authenticates
* ddd9ca5faa2b16da45fbfd01d7a6e2f9f48aa628 feat(40-08): list, revoke, the limits and revoke-on-delete for personal tokens
* 99f7f5e1e81063c8068c1a2e7d22bd091d6ad398 feat(40-09): list, create and revoke personal tokens through session-only routes
* 6168dc70bdd8fdc2e3648589f3b723b863ea3341 feat(40-10): record a token's last use in memory and flush it once a minute
* 0f65aa10a4ee091220e0cf071c1b0de8e78a4c1e feat(40-11): turn API tokens off and on, and refuse every token first while off
* 5acf22d019c9252f7c93ab3224e37d14912afa8b feat(40-12): API tokens dialog from the user menu lists my tokens
* f46f0446a78beaa62da6d4e634d3a92268befddf feat(40-13): create an API token in the dialog and see its secret once
* 0a6a941d6616ce7c611f7189f24f25e0803611e5 feat(40-14): API tokens card on Settings > General switches tokens on and saves it
* 5154d7f2793f5304b508740476e50d1ee3d1c226 feat(40-14): API tokens card states, lock and the switch-off confirmation
* 0a7258ec40b61b2c7e5f31cff1dcd36f215d5d26 feat(40-15): a token's first use from an address in an hour writes one token.used row
* 223950f68054fe3b3e43d514680a95d03875d888 feat(40-15): token.expired once per token, credential attribution on refusals, audit windows tested
* 69aebffe714f965ad78c08cf5718c3d91f899a40 feat(41-01): the bearer builds the token's real scope
* 6b5a489f167180f1777ee478fd7bbfe87dbb8433 feat(41-02): a stored write token acts as read while write tokens are off
* 63faa5db90590026db3155c89f82386b320f38fa feat(41-03): store the write-tokens switch and lock it with TIERPLAN_API_TOKEN_WRITES
* 62c94776a22b70f89ec50e981f94f9fcb9d6709b feat(41-04): define token.rotated and show it on the audit page
* 2126881530dbfe0c83ec5e0047008f2713fbe634 feat(41-05): add the token rotation columns in migration 00055
* f52ccacf2fa6a5504bb7bff0584b66558f099093 feat(41-06): create write and environment-narrowed tokens in the access service
* 2451b7df00d89c59fdac2effc46a3874b4322cca feat(41-06): list a narrowed token's environments with name and live reachability
* 4f49a4594ee885de5669237da93f843e02a338b1 feat(41-08): GET/PUT /api/settings/api-token-writes and the Checker reads the live writes switch
* 18d30129a3d84e667266fbbccc26ddf998767714 feat(41-09): the bearer accepts a rotated token's previous secret until prev_expires_at
* fef67f89f547f6dc5c214c496042e7153e3eb75a feat(41-10): write tokens are created behind a password re-entry on one shared limiter
* c724e09fee9d7345f76838ebb5e63b5df1b1aaf9 feat(41-11): RotateToken replaces a token's secret in place with a bounded overlap
* 325c01a01626b9f96fdac7952f0ad8eec94f305c feat(41-11): token results carry Envs and PreviousUntil the way the list fills them
* 7d67858cd6129512be7eceb322ff58edb944d201 feat(41-12): the API tokens card gets an Allow write tokens section with its own query, lock and confirmation
* 81b6d22000f638b1315d2904a9fc50a638486858 feat(41-13): the create route takes envScope and envIds and answers refusals as field problems that name no environment
* 20ebc29b08c1be1b0393685e8df4ac3c37628af1 feat(41-13): the token list carries each token's environments, mode and previous-secret end, and listed tokens are proven narrowed on every surface
* 45d3b385d3a582bb827b9254c126a81d0c51ea31 feat(41-14): a session rotates a token through POST /api/me/tokens/{id}/rotate and the old secret stops after its hour on the shared token clock
* 980ce1ea3ceb23c169eda4730eb88c641b8feba5 feat(41-15): the create form answers a wrong password, too many attempts and writes turned off, and never keeps the password
* 35ab1deb8ad5687e62d9884cd6a4d9cebb826462 feat(41-15): the create form offers Read-only or Read and write, and a read-write token is created with the owner's password again
* db021a5381eec26a3e5bc6d8f5d0463d8bc62cef feat(41-18): the create form limits a token to chosen environments from a checklist of the ones the owner can see
* cbc5571e25bd4a94058e18a3878f8f54816de959 feat(41-19): the dialog shows the writes-off notice only while API tokens are on, caps its height and passes both switches to the table
* a1d4677d1cc063bfb878a52a486c0a56bd807194 feat(41-19): the token list shows mode badges, chosen environments with their reachability, and the old-secret overlap line
* 5f33a09fd0b345059dd75f548a27772f4ed16bec feat(41-20): the rotate form sends a rotation and hands back the new secret
* b6074613ebc241c7c11248cfdf17530c95ffe097 feat(41-20): the show-once panel takes a rotated kind with Access, Environments and Old secret rows
* aae14bba8ffcdc7abe33bd568862619080ac6731 feat(41-21): Rotate on a row opens the rotate view and shows the new secret once
* 37f3bb2d2cdbc9ee70a63f5164610a12d7503260 feat(42-02): migration 00056 adds service-account columns and human-only triggers
* 940e9f8a780b3b36ae4e833923e37495b27d0acb feat(42-02): storetest.ExecUnchecked forces a row the CHECK constraints refuse
* 5d78ad056c880f5b95d88ce178f61219d6f98b12 feat(42-03): service_account.created is a defined, filterable, labelled audit action
* 45c869c064e5594860decc21cdb5cdb3a40ec977 feat(42-03): the four remaining service account audit actions and their detail keys
* 46a2095f566b9598a7b2044a94a63bd4d607bedf feat(42-04): the Service account badge renders from the registered serviceAccounts namespace
* b4acfe4380e8e594e98cca1260af165d60082a65 feat(42-04): the whole serviceAccounts copy contract and the impact preview live-token keys
* 886e3c4f0da3537585f963d099e9da536e0038f9 feat(42-05): create, the environment picker and the show-once panel take a TokenSource
* 3af46b1c8ba227072d33629f63d985074ec3374c feat(42-05): rotate takes a TokenSource and the two new result kinds
* 0ab7ae80ad9d2345dd2eb8654c6f59ac45632ae4 feat(42-05): the tokens list and revoke run through a TokenSource
* 38bb3279a2a1e81dc30c94ae6cf08cdb2604943a feat(42-06): an instance admin creates a service account with its audit row and no link
* 80aeabfa9621d49fbd8a16fcf7b7dce2d71eeb8f feat(42-06): list, detail, description edit and the service-account Status rule
* 10bdc744c85164c3080ae66aaf18dfe32018565d feat(42-06): service account name and description edges and the concurrent create
* a9bccf7b8bc0a494b1283c1561ffe01340c70c2e feat(42-07): login refuses a service account with the generic answer and its own audit reason
* 7966c3c1df7b6117e7cb09c0f9d4941a7bbba669 feat(42-07): owner_kind on token.used and token.expired for a service account's token
* eeca16922109906ba2e3730ce16937bcbb0c6dc9 feat(42-07): the session authenticator and Recheck refuse a service account's session
* 8626c3df1d24471660388bd067580cb4a377e209 feat(42-08): a service account never owns an automation
* 561641a3927c232bb732698c6af337c1a39d9352 feat(42-08): the Checker never makes a service account an instance admin
* e2c9b317532c732d36547369e3d23ad5559d6049 feat(42-08): the whom-to-ask list names human admins only
* db94b30be8562c1e809f3154cd26e8292b034ed3 feat(42-09): grant candidates offer an enabled service account with its flag and description
* db42779844370711e05966007815ab427ccb15fa feat(42-09): the audit log marks a service-account actor
* 406957246d17dc220e52d8daecd7fb68ea87127d feat(42-09): the environment Access tab marks a service account and lists humans as instance admins
* 0b588e748cffeb51e43cf862f3dca04da052a730 feat(42-10): an admin disables a service account and the audit says so
* 692e84f63cf65f466d7f1b3717b2ef0289931543 feat(42-10): no invite or reset link is issued for or accepted by a service account
* 256261d4eabc31e075c144eb0b265cb817a8812f feat(42-10): the user lifecycle serves both kinds and the last admin is always a human
* c255de28a80352f6c013629f13865502c8a86459 feat(42-11): the token service checks the owner kind and mints tps_ tokens for a service account
* 344c1d5a6567e7e2bbf15a37ea384411c40603ff feat(42-12): a team member list marks service accounts and never shows them as invited
* 627cbfd05293cea1479daa912e7d52fef6ff7cb4 feat(42-12): impact previews list service accounts with their live-token count
* d83c728e24bb78847e19af0d39a9ee238961ecaf feat(42-13): an instance admin creates and lists service accounts over the API; tokens cannot
* ebd1549b285a35d6339729a27655fc354ccf8ae6 feat(42-13): person routes and the CLI say plainly that an account is a service account
* ee9dcf6dfaf16d29e37716a81c9169626c72a272 feat(42-13): read, edit, disable, enable and delete one service account over the API
* ee7986edd871a4d0a7d60137281113e5cd46cc28 feat(42-14): an audit entry made by a service account shows the badge after the name
* 65ca9d8b3871396d3df875937ddd23c1036b761f feat(42-14): impact preview rows show the service-account badge and live-token count
* ab6b0a1fa63ef04a51bc1c7db5f9f989c29a7576 feat(42-14): the actor filter and the environment Access tab mark service accounts
* bfdc56ddb6440f29c1b897461204016b19d9a0b3 feat(42-15): an instance admin creates, lists, rotates and revokes a service account's tokens over the API
* 9bbcd49c71fbcb3e81f0bc70c1e1f8f91ddc5a5a feat(42-16): an admin opens a service account's page by URL, with the client module, both routes and the first table rows
* 262ef7abfc319731565f49ad8607e141524a30a5 feat(42-16): the Service accounts tab and list with search, states and the sticky scrolling table
* 9a4c6341ba4e56f9465aac761068d09f4e20a82f feat(42-16): the client module's create, update, disable, enable and delete with typed result kinds
* 8820c4ebe9d836fe0bd2a4ad0b61ca2ff674435a feat(42-17): an admin creates a service account from the list and lands on its page
* f7496e7e438af425b181a49bcc2ddec3aa3ec6bd feat(42-17): disable, enable and delete a service account from its row
* f06cea3dd15c9d4bd27d72e2acfa082a027d4099 feat(42-18): the service account page edits the description and offers enable, disable and delete
* 6c3859049bed86a83e587e65b92d95f5df4c3764 feat(42-18): the service account page shows the Access card and grants a role against the account's ID
* cc3e7d9eb75961eeb05b782dee35b38a2915c9bd feat(42-18): the service account page shows the Teams card with a widened prop and onChanged
* aedd4af2d2cc5218533906603f3b0e60999be736 feat(42-19): the add-members popover lists users and service accounts together
* 111469cd0a445978576fb3162fd075887a922f74 feat(42-19): the grant dialog's Who list offers service accounts as a group with the badge
* 4c07f7edc83c2dfb5faed638b267da2040f6d6a7 feat(42-19): the team members card marks service accounts and links to their page
* 5c46a9ffca0d17ff7c3de0d8822be2fafa654528 feat(42-21): an admin creates a token for a service account from its page through serviceAccountTokenSource
* 15c8ff46f17efdf36f2bbd474e2779b0cf4572f2 feat(43-02): GET /api/jobs/{jobId} follows a token deploy to done
* cdec53bc56a4aee3ed6ca410bc2248a1a3519272 feat(43-02): serve GET /api/jobs/{jobId} from the server and class it Read
* 0d20f00beb171ae227baf51c37ddab46fd7f6e0b feat(43-03): link a stack deploy's 202 to its status through one Register hook
* 09b7d72ea05265f9e13c59763846a0f2b1bd248e feat(43-04): link a scan's and a janitor run's answer to their status and give their cap answers Retry-After
* 29d0a4e7b4fc60a31b8e3d604246f22745612a2a feat(43-04): link a stack's removal, stop and start answers to their status
* 639579dafdee3be2d66aaed4457ca20b1a4d5bb1 feat(43-04): link a token's image pull to its status and tell a refused pull when to retry
* fd6f056111925241de6387a1f73d97306a550c13 feat(43-05): link a checked service apply's answer to its status and give the cap answer Retry-After
* a8316c5fa04fbd4fe056d3b6cef2a368340379c9 feat(43-05): link createService's 202 to its status and document the headers on its 202 response
* f1895c83633b146055b03dac2c4f9d895479d2dc feat(43-05): link the seven ingress start answers to their status
* 2a47449c3f9af7d2222f4cd4c6d00c5ee7afb917 feat(43-06): answer an image update with 202 and link it to its status
* b52a84f5540c924e655954234584ddeafb631d14 feat(43-07): answer a fleet update with 202 and link each job to its status
* 1201d5471d5740d52e1e691ac17d9d70ca95e86b feat(43-08): end a wait when its credential or its sight of the job ends
* 7e811b714c75c0c90c8d65e09915c7cef8bfa9d7 feat(43-08): release every job wait when the server stops
* 39768f4ff57db8f130ca63f6a87bf5a0a5ba18b2 feat(43-08): wait for a job with wait=true and answer 202 with its status on timeout
* 0cdfcc07779eedd472a57b3cf8169101ffa86d8d feat(45-02): publish each operation's accepted credentials and token class
* 3c4c3b529344f9681f11e830171b4553d92194db feat(45-03): build the API reference as one checked, self-contained page
* d5bf3f67bbc7fd61ac8f7d8b6fe38098e3d63e2e feat(45-05): the reference opens with how to send a token and what it leaves out
* 237968e3750028b94497ea9b029be60741aae56d feat(45-05): the seven ingress start operations say what they answer at the job cap
* d0ea13a07b947c36a284c748a72dafc59f7bfdca feat(45-06): attach the API reference to a release and prove it in a snapshot
* 5d62e2fa592da40e19169aa8ed2f6548c583db44 feat(45-06): carry the licence notices inside the API reference page itself
* f8509c1c6e24e0970a560329c7e068738cb173f3 feat(45-06): ship the licence notices of the code inside the reference page
* 80dc6a51cba38e59a89eafb76a8534e93f017bad feat(45-09): the widget of docs/homepage.md is rendered by a real Homepage against a real TierPlan
* dc01585ff8459ced008a6c846954f2da4b6d0d52 feat(api): let an instance admin revoke any token by its ID
* 42d7a93746abf5183f24dcc9ed70cbc96a5ba613 feat(backup): delete every token row in the restore's transaction
* e16181b422651614c981c8076a5b931ddc73a9bc feat(backup): tell the admin that API tokens don't survive a restore
* 3ea5bd86bb0ad42bd38f1c8df1b7e43da03694cc feat(bell): a slow or failed token read never hides the other sources, and a person with only tokens never sees No warnings early
* 0b116434db97ddb7206c20399df616c7a9adacf6 feat(bell): each API token stage says how urgent it is, and a service account's token links to its page
* bbacc68fc73b58d88926bda9a24bc924473ece75 feat(bell): everyone signed in sees their expiring API token in the bell and opens their tokens from it
* 86d9895ae8a834c4d6898d754c785b9e4716a22a feat(bell): service account tokens at one stage are one counted item that opens the list filtered to service accounts
* 5bdd032ba400e667b2a0e88ac3aa1bb945f704f7 feat(settings): the API tokens card ends with a link to every token on the server, for anyone who can manage users
* 205a309e876af2b21003b1367e5202d604060e81 feat(tokens): a create, rotate or revoke of an API token makes the bell read its warnings again at once
* 35a940c7845ddd8df8f2f75e67f615d0013cc9dd feat(tokens): a person's token list shows the tokens somebody else revoked
* fa1a9cbb64ea2e4b0a1cea00d13f1d4422ff9f0f feat(tokens): a person's token list shows who revoked a token and when, with nothing to do on that row
* dac589dabdc5f431c64f3f46bd4ac6ca34487bdc feat(tokens): an admin opens Settings > Access > API tokens and reads every token on the server with its owner
* 1120b5c7be6f5196008e9fcf1ee0d7c1115413b9 feat(tokens): an admin revokes any token from its row, after one confirmation that names the token and its owner
* 98dcdebaa9c963adfc3dcf1b2efc1c15d1b0f836 feat(tokens): an instance admin lists every token on the server with its owner
* 821b71801fe8f18b87018101ed8474b72b5da8b2 feat(tokens): any signed-in person can read which of their tokens are about to expire
* 5d41d78147d43e8797e2556ecb7527a50467dc1b feat(tokens): the API tokens dialog explains revoked rows with a 90-day note and keeps working around them
* 007275bcabd995d221294371a738bca4a57a4609 feat(tokens): the admin token list filters, searches and pages by a created time and ID cursor
* decc72945d9c787f4fa020292b68c4bea21cab3d feat(tokens): the admin token list narrows by status, owner kind and search in the URL, and pages with Load more
* 8128e62a7ee27271aff026f7406800d669a36c09 feat(tokens): the admin token list says what it knows and what it does not, at every width and in every failure
* 47b349d9a48adabd835b1c196cd91d69180893e5 feat(tokens): the admin token list takes status, kind, search and cursor, and refuses bad input with a 422
* 97bdefc815d07671f6ad96ff52570fd00fc36388 feat(tokens): the hourly cleanup removes a token 90 days after it was revoked or expired
* 74f3c92816690ab090ac3032031c882f66b6baa3 feat(tokens): the server works out which of a person's tokens are about to expire, from the tokens as they are
### Fixes
* 4e9d1b1bbf696b153c5952531c67c4d8fc29fac4 fix(39): WR-01 auto-deploy route is never for tokens
* 2c4e614d32b0d31fba32c96596b8bfb7e6401955 fix(39): WR-02 GET /api/me serves a token principal without a session
* 96624fec558db17995da13ed8b22be36b2d36b93 fix(39): WR-03 stream recheck fails closed for a token without a rechecker
* e9cac2af1747db2f63bc25a38dbaa8aacf1ae7d4 fix(39): WR-04 GET /api/me lists the instance admins to no token
* 2b74ed222e90e9134cd49654835655f7ce75bc3d fix(39-02): mark the test token header name as not a credential for gosec
* c91e06d4605361a701808383ebb66ade55cfcdc9 fix(40): IN-01 link the custom-date error to its input
* 19ea9636fe33d368ccdb755f4de84e58e7ca71d9 fix(40): IN-02 fail closed when the bearer limiter table is full
* 8d1edc4e24aa961170a6138982fd7f75f3cc07fe fix(40): IN-03 send security headers on the token_in_query 400
* 958a2c08f835569a40d87f7e0d87984eafb08f24 fix(40): IN-04 accept a run of spaces or a tab after the Bearer scheme
* 61b50c479fe276215ffc65e885a354045c82b889 fix(40): IN-05 say a proxy outside the trusted list shares one failure budget
* e647dd52f029060cf94ee038a9993629f1373a14 fix(40): UC-16 the show-once panel stays inside a 320px screen
* dd2049c4ac46da539a3c43ac3855b8b8b0726c42 fix(40): WR-01 refuse an encoded token beside a bad escape in the query
* 7c0828ddd266b3040ac89d6d9e883c0746e99f7f fix(40): WR-02 refuse a custom expiry beyond 100 years
* d259f79b18d72a7f0438a4dfb574f7caf0178fb4 fix(40): WR-03 evict the oldest usage window when the map is full
* 1531ebf6bdb651d02d152fbd64830a74706dec8f fix(40): WR-04 audit token rows by the token, as D-14 says
* b035d78b44b09a510b0158230286772238e495ac fix(40): WR-05 keep the API tokens draft until the turn-off save settles
* a80ad36cf9fc7712c7cd283e76f8a796afc05248 fix(40): WR-06 make a token name or expiry a tab stop only when clipped
* b23b04d0113a7ef3ffbe88d3da470a095dcdbba5 fix(40-17): silence six gosec findings on names and test fixtures in the token code
* bd39329af2659dc6b274717e23d5f261a8d34019 fix(40-17): the Settings General test answers the API tokens card's request
* bef745195160e0409bd263514f9f0a46962aae8e fix(40-17): the user menu test expects the API tokens item
* 87bdb76d3063ec95897ae9d5a44581fecf7e1d73 fix(41): IN-01 require expiresAt on rotate so a missing field never drops an expiry
* abd3910ab6c7b66b661205a822a0512bf8090641 fix(41): IN-02 report previousUntil only while the previous secret still works
* 1aedeb84482f93b598331c6aa538b2a7858abc5a fix(41): IN-03 build the scope once, name the token modes and send the overlap length
* 5b2af1f8b48b3f139f9d40e546e55504a7fac9ad fix(41): IN-04 validate a token request before it spends a password attempt
* 1c4dee363b36bf247e7a1e902999a8c6ed1e8394 fix(41): WR-01 end a stream opened with a retired secret at its next recheck
* 99c3c8d2952e87a15a18eda6ab6c332edc06c988 fix(41): WR-02 say that a write token acts as read-only while writes are off
* 17259cf0a721125f08615463ec99617bdd4e30dc fix(41): a rotation that leaves expiresAt out keeps the token's current expiry
* 72bfd9a4b294b6dfcb3c4716bfad27140a138432 fix(41): no refusal echoes a submitted environment ID or a passphrase
* 562f54a4c31156417bad37871207292d31b1541d fix(41): no schema refusal echoes a password, a whole body or a list
* c7b71eebaaeefd3d5dc528c17c79c6360576612d fix(41): the revoke confirmation wraps a 64-character unbroken token name
* 867d89225ada3354887d5c6c06107f4479f04508 fix(41-22): clear the two lint findings in the token API tests
* 4d9fcc9af400861565f6c7d895d87d95faf25efe fix(41-23): a 64-character token name with no break point no longer widens the rotate dialog
* 12e2946702dca73d55a15d45179e505a69e69988 fix(42-21): drop the 4 s findByText bound the wall-clock check refuses in the tokens card test
* b7e4520ecbe5098111894ba47271ef631987d605 fix(42-23): stack the impact row so a long service account name and its badge stay readable at 320px
* 87e4b1760e6bf6874c1149f9cb32fa80e1a4f81a fix(42-review): IN-01 say what the service-account disable and delete audit rows carry
* eeec9d7c69da4e14c07fddfd9865340e71f55079 fix(42-review): IN-02 name the service account on a refused write-token password attempt
* 6c27c9e929a3e2a83ba81d07de31bdfd8a327ac5 fix(42-review): WR-01 refresh the account rows when a service account's token changes
* 2b091e9e31465a52e7a5fb12109e19443e9057c1 fix(42-review): WR-02 make tierplan user unlock refuse a service account
* 5fb5d9325de0c30a6d15012ea2ab9b2eaeabb07c fix(42-review): WR-03 report a dropped connection on a service-account rotate as unreachable
* 315f496b0748db94b29aadef95dac8fc616c71e2 fix(43-09): clear the lint and poll-check findings of the wait and kind tests
* 2b9417e4adfc294bede27610b227667966142bd2 fix(43-review): answer a failed job lookup with 503 and bound a wait's recheck by the wait
* 0febe32e8e06ae58aa468a15893bee07c0a78ed4 fix(api): ingress starts answer 429 at the job cap, not 500
* b63e0f6d2e5d4cbf1b7eb0c0031aa957da962065 fix(bell): a person whose only source is API tokens is told when the first token read fails
* ef9ac287a9f4c24f25d08581f75e069d42004232 fix(deps): update golang.org/x/net to 0.64.0
* 7f805387b278948e9392d0f205f83db3a568af11 fix(scan): remove a probe container a timed-out create left
* d87bb16c5dc7cdbc1e8f2db6a18f23747b4dda86 fix(scan): sweep stale probe containers at the start of each refresh
* 6047b57238ce489615a90168fbb25003a476d96d fix(tokens): an owner with a badge and a revoked status line get room in the admin tokens table
* 90b4bee5d2a406443a52f8fdbeb1dd63d4faaf54 fix(tokens): the Revoke column of the admin tokens table is pinned to the right edge at every width
* 16e3e266f81c625fc14b0c83e19f6afd25bace6e fix(tokens): the admin tokens search field follows the URL when the search changes from outside
### Documentation
* 3f6a2a4ac6d7781a74612ca89ad8b1ac1590eddf docs(39-10): point the permissions page at token-routes.md and name it as a gen-check input
* aa573f017ffef5f7f6bfb88bd594365b64de3397 docs(40-17): API tokens in the README, access guide and threat model
* d625248927e2817f46d922f2970df8180e1541d8 docs(41): Recheck's comment says a rotated-out stream ends after the overlap
* f715548a8216f88d5fa80ec9c164f2b70e070116 docs(41): the rotate description no longer says a missing expiresAt is a 422
* ad28b428d339b9ab6e98e036a3c980d366e7f686 docs(41-22): document write tokens, narrowing, rotation and the writes switch
* cb3f6d011c8cd7126c5df4026506d53574cd766a docs(41-22): threat model for write tokens, narrowing and rotation
* 8872fabeed8764d443391f113260a9523ed8fb7d docs(42-22): document service accounts, their tokens and how disabling and deleting reach them
* b41acbd138b2d1510959c49b426bade88f045c19 docs(45): the API examples keep the token out of the process list, and the deploy script stops after 20 refusals in a row
* 9b505209a8d4f004088e7b3a3857120627f83189 docs(45-07): a script that deploys a stack and knows whether it worked, run by a test
* ce35e10a7b89dca36affc7f0a6166583db87ee35 docs(45-07): errors by code, tied to the constants both ways, and the order of the page
* 8222cb1c63fe5fe2ee664422d58b936b586a9dac docs(45-07): the rest of the API guide, with its limits and routes tied to the code
* 96bc807e13fd90a77a11c6f1f7cd6187e8df3437 docs(45-08): the Homepage widget guide, held to the API's schema and to its own safety rules
* 58f1fdcbf04a5da4320d30763baf2ecaa5e63863 docs(45-10): access.md describes who revoked a token, the 90 days, the admin list and the bell warnings
* 3a3907b97e082a3cb6d2eeb2142d483a1a8b4961 docs(45-10): script-facing token text lives on docs/api.md, access.md links to it
* a17b14d9966a9e17a608f98dd64ce9f7b376aa18 docs(45-11): the threat model describes Phases 42 to 45, and risks 94 and 99 know that an admin can revoke a token
* 30d86eed6f911a73fa5328fa4797be98225e3562 docs(45-11): the threat model has an overview of the six token threats and residual risks 101 to 106
* 8dd950dc1801fb5794e40d2a04f1884db97593a6 docs(45-13): fix a garbled sentence in the Homepage guide about who can read the host
* d3a33eb78722b29313719b95d4863db89ba8906d docs(45-13): the Homepage guide says a restore deletes the dashboard's token and where to make a new one
* c157c6291ce0adb6d41080c65732c50391ccc596 docs(api): the revoke token description says a token ID over 64 characters answers 422
* addd949ad612070a348304871d566f99b139d22b docs(backup): API tokens are left out of a backup, and what to do after a restore
* b4d024f2dbd3b0d9b17d26fc449fd68426dffb55 docs(release): fix the wording the release review found
* 837dc2e1cad3113cdb02689f2a16089b38e08e97 docs(release): record UAT results and waivers in the release notes
* 4f4ebdf65966276bbb027837a016d06341541e4b docs(release): the order of a release from a milestone branch
* 2f25f28897d64b0fb5e39faa276a3e11201f747a docs(scanner): name Trivy v0.77.0 where the version is stated
* b156ef4fcd7b48ca87df0d85568a345b01a46551 docs(stacks): drop the janitor and image updates from what is missing
* d8489543c6fac3cd6b8f97b2858f54ceff31fd27 docs(testing): outside pull requests wait for approval on the runners
* b905866f7df6bcb660c63a6f6cc7ba79f3920805 docs: README status badges and the current release
* 219f4ebbb03379f8f17e14884afdc9233dfe8468 docs: pin the documented image tag to 0.4
### Build and dependencies
* 1a933f4047479d3590dc6ae40fb6c2f9b5da0a1c build(ingress): pin Traefik v3.7.23
* 9f37671b46922eb030622c61a18207f903b7e049 build(scanner): move the scanner source to Trivy v0.77.0
* 3ec4cecc4c5f310bbc32f2494601267e245d8fe2 chore(41): add SPDX headers to the refusal-echo files
* 58af12669e4b1c5277fb3df8e5c3127b2dac0739 chore(43-09): regenerate the contract with the job route, the wait and the status link
* ea96d6be979c8b9858c4a1cbe819d20fd1d4f514 chore(scanner): pin tierplan-scanner 0.77.0-1 with Trivy v0.77.0
* a84d0d9123a5e7a5963b44359b2533f69c2e7e46 ci(45-06): build the API reference on every run and tell the releaser what to check
* 4913394bb49f668f1427a90d7543aeadbfdb7cb9 ci(45-12): an edit of docs/homepage.md alone runs the full suite, because the widget smoke reads it
* c61e3779914f8577b973c4ef74085c36a079e1ac ci(45-12): the e2e job runs the API reference browser check and the Homepage widget smoke, and cleans up by its owner label
* 73a2dd02bd53ae83e34da5b51f3bb3fff0a38ac3 ci: classify a change set as docs-only or code and gate the suite on it
* 1e7f8d33e2ea2e78a2411ee029c25251c6e1662e ci: give the test and lint jobs more time
* 29ad8e00fc31bace588ac059ee42e95419181457 ci: run only the prose checks on a docs-only change, in a docs job
### Everything else
* 3e1accb6dfcd8d9b8f6d5be9befec36337f41924 Merge main into gsd/v0.4.0-api-access-via-api-keys
* 87b4d60bb9c10fa6ba305b1de6cebe009bee0a0f refactor(41-07): lift PasswordField into its own file
* d5bcc4fafade89ccd976c1460e1f3dbdd3facb57 refactor(41-07): lift the Expires field out of the token create form
* 0da5ea981d2377866af23223d6a87fd27b7e5620 refactor(45-04): name the limits the docs will quote, with no change in value
* b9d631fd964d2e20f1f52acfebf36881619d6357 refactor(scanwire): share the probe container name rule with the uninstall
* 7a55c2e6d62fef9c05e0111321e3cce558633942 style(45-05): rename the introduction test's link constant so gosec G101 does not read it as a credential
* 9c618210ef1aad234ecd7e942a73c38db19309a9 test(39-03): D-15 property tests for token narrowing over 200 fixed seeds
* 5916a6747eb4f42dd2081fd886a4ea8c142d0ee1 test(39-04): pin every permission's token class and run three classes through the gate
* a8e5aaf197c63968c8d20fdda9ad58afca1d6527 test(39-10): an unannotated self-service route must not register
* 6fa53129b794e83c087b103260c45b2e6344d4e0 test(39-10): every route's token class matches independent expectations
* 7c30a41897b8ed633dad05dbf1ea0cf34cdb9378 test(39-11): 48 token principals, the named routes and unseen environments
* 91f1dbb462cf733e4ea7ed5a7b17b7fb74300f96 test(39-11): the enforcement matrix judges a token scope on every route
* f1ccfa801c8f3bcab23ea67998845294fce0a777 test(40-01): pin the token format and the composite credential rules
* 7ba480c19044cdfbc1e4f1f639c233efd6fd49ee test(40-04): every bearer refusal is one identical audited 401
* c01d000ca43ca52b1efb4ea19287b77b51b17db8 test(40-05): the API token switch is stored, applied after commit and reloaded
* 90c280803459f6170f166a4b525280bfdd48a12a test(40-06): the CSRF guard exempts only a token principal without a session
* f9f1e3785af65a1c85a9eee7ffc34bffddef5581 test(40-07): the failure budget, its refill, Retry-After and sign-in isolation
* a68db270ada1999b8e66b494bc9437822a9e7cd3 test(40-09): token management errors, the switch, revoke and the secret staying out of every other body
* 9e891f2c91046c530074e08c8ba16fe92c6b3b20 test(40-10): usage windows, monotonic writes, failed-flush restore, bounds and the stored address
* 700517f575cdb0dfa97385a42bc28c484606f73c test(40-11): the switch lock, no-op, audit, token refusal and the bearer check order
* 53ddafe757ac86997cf88f3eae76d729a2e28c35 test(40-12): token list states, revoke confirmation, switch-off notice and account note
* f7fc960d598d59eee8cf4559a71dd449c84ac06d test(40-13): create validation, errors, expiry, deliberate dismissal and no persistence of the secret
* 8fe8873fcd445595c27c20838893abebc7277335 test(40-16): a revoked token's open event stream ends within one heartbeat
* 9e1bf2c8681dbf54daf7a0183d5fb5a995baa594 test(40-16): a token follows its owner and the switch on streams and per request
* f12f6b8e20b91d88bdc878f675d998336671bf76 test(40-16): the token secret leaves the server exactly once
* 375cb63148283964c0a59106e0907026b36d1fa6 test(41): the refused token log stream waits for its body
* dd8189dd69f25d463bd78ea817bd8815ac6dc25d test(41-01): pin every stored (mode, env_scope) pair to its scope
* e1b64fd9cd883effe0f4f0ceef7840ded002c695 test(41-02): pin the write-tokens-off rule across verdict, Access, properties and streams
* dec75accd5b0ae118ac16d506d2b69759c4aa9da test(41-03): pin reload, lock, independence and untouched token rows for the writes switch
* 076c5767dc72e7ce127d794b9f6fe46bf248b8f9 test(41-04): pin the Phase 41 audit detail keys
* e3cccbb29cd86a7adea40c00341359cf6ab37571 test(41-05): pin the rotation columns, NULL defaults and the prev_hash unique index
* 2070155195422a4a31d0d8c3802149ab214ba551 test(41-06): a listed write token made by the service authenticates to that scope
* 7cf7a9d78ffefcb1d9c9335c11d79061111d0b08 test(41-06): pin token scope validation, audit details, concurrency and the environment list
* fef4141fa4df7cf3f54eaf5854076d4b449141e2 test(41-08): pin the write-tokens switch contract and regenerate openapi, the web schema and the token routes golden
* c08f9aef80f3b8ef566509cc54e2f0f91d2de3a6 test(41-09): pin the rotated token's refusal order, previous-secret audit window and stream recheck
* 2b9e7561f84156342ce50ffcb8c2dc0ed7d155c4 test(41-10): pin the write-create refusals, the shared password budget and the no-echo rules; regenerate the contract
* 0f979daaedd4976fd2dc1615db76e57274a03144 test(41-11): pin every rotation rule, the audit row and PreviousUntil and Envs on the results
* 265d783522c06b755ef9eb0844d9f69c327d7de7 test(41-12): pin the write tokens section's loading, failure, lock, no-effect and read-only rows
* e854b1e73cc7da760864dfc1545e4b25b2146da9 test(41-14): rotation answers every refusal as specified, asks the password only for a write token, and the contract files list the route
* a16ff7e37360d972a1ac3c389920ab5f06d5afb8 test(41-15): pin the create form's password, refusal, writes-off and no-storage rows
* 235e999a023be98ddd852937ed06ab73340d49d7 test(41-16): the full 48-principal matrix runs a second time on a server with write tokens off
* 94cdf1de419a3e96b96685580802fe4ef2386f82 test(41-16): the hand-written token expectation knows the writes flag and a writes-off server answers a write scope api_writes_disabled on the named routes
* cb61ba50dbb47503952c909ffa114a8414ee5f4c test(41-17): a read-write bearer token deploys a stack and scales a service as its owner, a read token cannot
* 0a801fbd5de35bc3700e3b47b5e5c4ae7f629d0d test(41-17): write tokens refused where the owner or the class forbids, the writes switch through the server, open streams, and no secret or password leaks
* 75ec03540a6c44f4deeec67d508c6cc9e35f94dc test(41-18): the environment checklist handles every state and the form sends exactly the chosen scope
* 912680f21a2f750ecadabca50e7c22e259ffcd50 test(41-20): the rotate form handles every state and error, and the panel shows a rotated secret
* 13821f3b9af8768eb8099f9aeed5be9e7eb27e61 test(41-21): Rotate follows the switches, the loading and error states, dismissal, focus and refetch
* af2517e699e137fdf463b479653881a420a0e25e test(42-02): a backup carries a service account without its tokens
* 7b1f394419dd5a1ed06795733fae805c7fef0ec8 test(42-02): every human-only rule of a service account is refused by raw SQL
* 2ebcace2efa2422e342e786e61dfe7162501816e test(42-09): the audit actor list test reads the new service field
* 3730e48feec4c2f2bad1f00e298a970d4c8de48e test(42-11): service-account tokens, owner-kind checks, disabled refusal, SVC-03 edges and the cap under concurrency
* fc09ef210d22d25beb3a44f75de6ee0bc3df17dc test(42-12): a team manager adds and removes a service account; regenerated API types
* 97e3b4cae4fba45e239726ac29cbc5762183259f test(42-12): the impact row fixture carries the new service and liveTokens fields
* 132ad287b4a711a261fa615b4b9f2004faac112e test(42-15): every refusal on the service-account token routes and the admin's password for a write token
* dec5ac3a79f9b2151ec3f667ea2ae8007d2b67e4 test(42-15): list, rotate and revoke a service account's tokens
* 1ad7c040bb6b5973c4ea0e8aa966ec87ba1eb2b7 test(42-20): a script uses a service account's token like a personal one, end to end
* 50f164fa40436546a84c32de855c2bdf8275972c test(42-20): a service account's token stays inside the token classes, grants follow the user rules, the last admin is always human
* 064640d09c48e2e10e1ed375c18dcd908e9d034a test(42-20): disable, enable and delete stop and restore a service account's token and its open stream
* 6979fbddba38270bb6e345d57b86fce8070c790b test(42-21): the tokens card handles a disabled account, the switches, no access and the admin's password
* 299b58f145684def1877bcef4c5fbc6262b54352 test(42-21): the tokens card rotates and revokes a service account's tokens and returns focus as Phase 41 does
* 66f22bcea640e85497ce20411a327d934c17e453 test(43-02): pin the job route's visibility, kind table, whitelist, scrub, 404 and expiry
* 9b68819e9eb76328152419eb616664a064dc9afb test(43-03): cover the roll back link and the stack jobs' cap answer
* 4a40361f7502e78dd7e57e9b7386868e9aafe820 test(43-03): keep the fixture's job hub out of the first build so the fake engine stops after its pulls end
* abcb5a83700c979eb4e935a56d390a71b1adc7f5 test(43-03): pin the job link shapes and the base path; pass the instance base path to the router
* f31986af602d65c1add8615be462790e73a01360 test(43-06): cover the stack update's link and the cap's Retry-After, and assert 202 on the single route
* 4a6e11552ce71536f8b867907d856499d895466c test(43-06): expect 202 from the image update in the shutdown and build-tagged agents tests
* c6844dc264c1d196c9faa4c78a3de17031ceb08b test(43-07): expect 202 from the fleet update where it started a job
* 2ffe8327853ffc5a3879035d233bcd7016e0837b test(43-09): walk every route and require the status link on each start's 202
* 6b9a20e1c91ec3c89eba08fed47764e5a724ecb5 test(45): the API document names the session cookie that the sign-in really sets
* 71e4905dfbfef9cdd16fbed34bba90252fd9485c test(45): the browser check of the API reference fails when the page has lost the token class
* dd58d16a5ac5bed641bc1ec24c7900b0473fc352 test(45-02): walk every published operation through the real gate
* f5dbd00fcc37453dfcaae286d4a6af5b3e46de52 test(45-03): open the built API reference in a real browser and prove it loads nothing from another host
* a2510278151180b8b0734a09adc29e9543935815 test(45-04): tie the job route's published text to the limits in the code
* fc0aa003e10dc846b1b490e72fc2667f25b36312 test(45-09): the page cannot name a Homepage version the smoke test does not run, and a failure prints no secret
* b55819065e0222f8668cea5a7f6cb21422faa612 test(access): pin the admin token revoke for disabled and deleted owners, races and its audit entry
* 1e7b806c0688b1709ccb5864c5878772c08eb2cc test(api): an admin demoted mid-session is refused on the next token list and revoke
* 83f7205d8b08112c735c3c14cafc993b60df176d test(api): an admin's revoke ends an open stream, and every /api/tokens route stays session-only
* 334c845042175f550ab33ffafb0c30bc07b571bf test(api): pin who may revoke a token by its ID and what the route answers
* bfff3358d195616fd1a96c7dece273b6f3af6173 test(api): the revoked-row check reads revokedAt with a checked assertion
* 11b6b4a21bedb5a1d66163742b1e4ee1aac74f4a test(backup): prove a restore never brings a token back through the running server
* 86774f0e376b0fcd32c1b258cec3c42f56c24dac test(envs): wait for the hub's views before reading a gone agent's routes
* 17e0bc8f0b77649bfff52ee86598364bfc14a63e test(scanner): regenerate the version-bearing fixtures with Trivy v0.77.0
* 34a75c8494018bfc7fce089fcaeb10853b456a69 test(server): move the injected clock past the token's expiry in TestBearerSecretNeverLeaks
* b4702299a29279d8212b8e180f567cbc77c1b6bc test(server): the bearer restore test says what it pins and where the restore's delete is pinned
* e83b7f620e9e12d90234bc56228ac6725339f1ec test(tokens): each person reads only their own expiries, and only an active instance admin also the service accounts'
* 8e3307df189548250f46fcd625bd87ada1552737 test(tokens): the admin revoke dialog's pending state and failures, the pinned Actions column and where focus goes
* 90c931ea554685063912231e9ee7d7c9f70dbcb8 test(tokens): the expiry warnings are pinned at every threshold edge, life rule, rotation and owner
* b6c6cc00bc4e3d299fd38fa6bd10b66df90dc27b test(tokens): the purge keeps every live token, removes at exactly 90 days and leaves the audit log alone
* 4ecf8d499ca626a4e06740cf86c6c809867dab39 test(tokens): the revoked-row test keeps the registered Rotate buttons and does not count ref calls
* 3d8f2d72833cf8361d4e96852f43dd37cdc1f968 test(tokens): what a person's and a service account's token list keep and drop


