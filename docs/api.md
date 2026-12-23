<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->

# Using the API from a script

This page is for someone with a script, a CI job or a dashboard that needs to call TierPlan: how to send a token, what to expect back, which errors mean what, and which limits apply. It does not repeat the buttons. Making, rotating and revoking a token is described in [API tokens](access.md#api-tokens), and a token for a script that should not depend on one person is described in [Service accounts](access.md#service-accounts).

Every example is `bash` with `curl` and `jq`, reads the token from `$TIERPLAN_TOKEN`, and never has a token written into a command.

## Five minutes to a first call

1. In TierPlan, open the user menu, choose **API tokens**, then **Create token**. Leave the access on **Read-only** and copy the token when it is shown. TierPlan shows it once ([the details](access.md#api-tokens)).
2. Put it into your shell without typing it on a command line, so it does not land in your shell's history. `read -rs` does not echo what you paste:

   ```bash
   export TIERPLAN_URL=https://tierplan.example.com
   read -rs -p 'API token: ' TIERPLAN_TOKEN; echo
   export TIERPLAN_TOKEN
   ```

3. Ask for the four counts of the Overview:

   ```bash
   printf '%s\n' "Authorization: Bearer $TIERPLAN_TOKEN" |
     curl --silent --show-error -H @- "$TIERPLAN_URL/api/fleet/summary" | jq .
   ```

   `-H @-` makes `curl` read the header from standard input, so the token does not show in the machine's process list.

   You get a JSON object with `environments`, `failing`, `updates` and `pools`. A count that TierPlan could not read is `null`, never `0`.

The token goes in the `Authorization: Bearer` header and nowhere else. A token in the URL, in any query parameter, is refused (see [Limits](#limits)). A request is answered on one credential: a request that carries two tokens is refused, and a token that is refused is never rescued by a session cookie sent beside it.

**A self-signed certificate.** TierPlan serves its own certificate until you give it another one ([HTTPS](https.md)). Give `curl` that certificate and it checks it as it would any other. Copy `server.crt` from TierPlan's data folder (`/data/tls/server.crt`) to the machine that runs the script, and name it for `curl`:

```bash
export CURL_CA_BUNDLE=$HOME/tierplan-server.crt
```

Do not turn the certificate check off: the token travels in every request, and a check that is off hands it to whatever answers.

For a Homepage dashboard, [homepage.md](homepage.md) has a widget that is ready to copy.

## Read-only or read and write

A token is **read-only** or **read and write**. You choose when you make it, and it cannot be changed afterwards. A token never does more than its owner can: if your role on an environment is Viewer, a read and write token of yours cannot deploy there, and it is refused with `403`, as you would be.

- A **read-only** token can call the routes that only read: lists, details, the Overview, a job's status.
- A **read and write** token can also call the routes that change things and are open to tokens, such as scaling a service or starting a deploy of a stack that already exists.
- A few calls that change nothing need a read and write token as well, because they are sent with `POST`: the previews and checks, such as the subnet check of an environment.

Each route's operation in [the API reference](#the-api-reference) says which token it takes in the field `x-tierplan-token`: `read` (a read-only token is enough), `write` (only a read and write token), `never` (no token, because the route's permission is closed to tokens: a token is refused with `token_not_permitted`), `session-only` (no token, because the route acts on your own account or session: a token is refused with `session_required`) or `public` (no credential at all). In 0.5.0 the operations that no token may call because their permission is closed to tokens changed from `session-only` to `never`. Before 0.5.0 they were labelled `session-only`, so a script that read `session-only` as "no token" should accept both. [token-routes.md](token-routes.md) lists every route with its class. The routes that this page uses:

| Route | Token it needs |
|---|---|
| `GET /api/fleet/summary` | read-only |
| `GET /api/environments` | read-only |
| `GET /api/env/{envId}/stacks` | read-only |
| `GET /api/env/{envId}/stacks/{stackId}/draft` | read-only |
| `POST /api/env/{envId}/stacks/{stackId}/deploys` | read and write |
| `GET /api/jobs/{jobId}` | read-only |

A read-only token that calls a route that needs more is refused `403 token_read_only`. A read and write token is refused `403 api_writes_disabled` while an admin has turned write tokens off ([Limits](#limits)).

## Narrow a token to some environments

A token covers **all environments**, or only the ones chosen when it was made. A chosen list never grows: an environment added later is not on it. An environment that is not on the list answers `404 environment_not_found`, exactly as one that does not exist. So a 404 can mean "not for this token", and a script cannot tell the two apart. The same goes for a job: a token sees a job only in an environment it can still reach.

If you lose access to a listed environment, the token loses it too on its next request, and has it again if you get it back.

### Rotate a token

When a token is about to expire or may have leaked, rotate it in TierPlan ([the steps](access.md#api-tokens)). It keeps its name, access and environments and gets a new secret. The old secret still works for 1 hour, so you have time to change your script, and you can stop it at once if it leaked.

## Start a deploy and wait for it

This script starts a deploy of a stack that already exists, waits until the deploy has ended, and exits 0 only if it worked. It needs a **read and write** token, because starting a deploy changes things. It reads four variables, and stops with a message when one is missing:

- `TIERPLAN_URL`, the address of TierPlan, with its base path if you use one
- `TIERPLAN_TOKEN`, the token
- `ENV_ID`, the environment's ID
- `STACK_ID`, the stack's ID

You find the IDs with two read calls: `curl ... "$TIERPLAN_URL/api/environments" | jq '.items[] | {id, name}'` and `curl ... "$TIERPLAN_URL/api/env/$ENV_ID/stacks" | jq '.items[] | select(.managed) | {id, name}'`, sent with the same header as above. Only a stack that TierPlan manages has an ID to deploy.

<!-- api-example: deploy -->
```bash
#!/usr/bin/env bash
# Deploy the saved draft of a stack and wait for the result.
set -euo pipefail

for v in TIERPLAN_URL TIERPLAN_TOKEN ENV_ID STACK_ID; do
  [ -n "${!v:-}" ] || { echo "$v is not set" >&2; exit 2; }
done
for c in curl jq; do
  command -v "$c" >/dev/null || { echo "$c is needed" >&2; exit 2; }
done

BASE=${TIERPLAN_URL%/}
# statusUrl already starts with TierPlan's base path, so it is joined to the scheme and host only.
ORIGIN=$(printf '%s' "$BASE" | sed -E 's#^(https?://[^/]+).*#\1#')

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# call METHOD URL [JSON]: one request. It leaves the status code in $status, the headers in
# $tmp/h and the body in $tmp/b. The token goes to curl on standard input, so it is in no
# command line and no process list.
call() {
  local method=$1 url=$2 data=${3:-}
  local args=(--silent --show-error --max-time 70 --request "$method"
    --dump-header "$tmp/h" --output "$tmp/b" --write-out '%{http_code}'
    -H @- -H 'Accept: application/json')
  if [ -n "$data" ]; then
    printf '%s' "$data" >"$tmp/in"
    args+=(-H 'Content-Type: application/json' --data-binary @"$tmp/in")
  fi
  status=$(printf '%s\n' "Authorization: Bearer $TIERPLAN_TOKEN" | curl "${args[@]}" "$url") ||
    { echo "could not reach $url" >&2; exit 1; }
}

# retry_after: the seconds the server asked us to wait (2 when it did not say).
retry_after() {
  local s
  s=$(awk 'tolower($1) == "retry-after:" { gsub(/\r/, "", $2); v = $2 } END { print v }' "$tmp/h")
  case $s in '' | *[!0-9]*) s=2 ;; esac
  echo "$s"
}

# problem: the error code and the sentence of the last answer.
problem() {
  jq -r '"\(.type // "error"): \(.detail // .title // "")"' "$tmp/b" 2>/dev/null || true
}

# 1. The deploy takes the stack's saved draft, and must name the version of the draft you mean.
call GET "$BASE/api/env/$ENV_ID/stacks/$STACK_ID/draft"
[ "$status" = 200 ] || { echo "could not read the draft: HTTP $status $(problem)" >&2; exit 1; }
version=$(jq -r '.version' "$tmp/b")
[ "$version" -ge 1 ] 2>/dev/null ||
  { echo "the stack has no saved draft: save one in TierPlan first" >&2; exit 1; }

# 2. Start the deploy. 202 means it started, and the answer holds the address of its status.
body=$(jq -n --argjson v "$version" '{draftVersion: $v}')
started=
for _ in 1 2 3 4 5 6 7 8 9 10; do
  call POST "$BASE/api/env/$ENV_ID/stacks/$STACK_ID/deploys" "$body"
  case $status in
    202) started=yes; break ;;
    429) pause=$(retry_after)
         echo "too many jobs are running; trying again in ${pause}s" >&2
         sleep "$pause" ;;
    *)   echo "the deploy was refused: HTTP $status $(problem)" >&2; exit 1 ;;
  esac
done
[ -n "$started" ] || { echo "the deploy did not start: still 429 after 10 tries" >&2; exit 1; }

job_id=$(jq -r '.jobId' "$tmp/b")
status_url=$(jq -r '.statusUrl // empty' "$tmp/b")
[ -n "$status_url" ] || { echo "the answer has no statusUrl" >&2; exit 1; }
echo "deploy $job_id started"

# 3. Wait. With wait=true TierPlan holds the request until the job ends or the timeout is up.
refused=0
while :; do
  call GET "$ORIGIN$status_url?wait=true&timeout=30"
  case $status in
    200) break ;;                                  # the job has ended
    202) refused=0                                 # still running: ask again
         sleep "$(retry_after)" ;;
    429 | 503)                                     # not now: ask again after the pause it names
         refused=$((refused + 1))
         [ "$refused" -lt 20 ] ||
           { echo "gave up waiting for job $job_id: HTTP $status 20 times in a row. The deploy may still be running." >&2; exit 1; }
         sleep "$(retry_after)" ;;
    404) echo "TierPlan no longer knows job $job_id: it expired, TierPlan restarted, or you cannot see it." >&2
         echo "Look at the stack's page in TierPlan to see how the deploy ended." >&2
         exit 1 ;;
    *)   echo "waiting for job $job_id failed: HTTP $status $(problem)" >&2; exit 1 ;;
  esac
done

# 4. Done only if the state is done. Anything else lists the items that did not finish.
state=$(jq -r '.state' "$tmp/b")
echo "deploy $job_id ended: $state"
[ "$state" = done ] && exit 0
jq -r '.items[] | select(.state != "done") | "  \(.label // .id): \(.state) \(.code // "") \(.message // "")"' "$tmp/b" >&2 || true
exit 1
```

How it behaves:

- **202 from the start** means the deploy started. The answer holds `jobId`, `statusUrl` and the revision it took. The start also answers `Location` and `Retry-After` headers with the same address and the seconds to wait before a first look; with `?wait=true` you do not need to wait first.
- **`?wait=true`** holds the request until the job ends, for 30 seconds here (the most is 50). A **200** is the job as it ended. A **202** is the job as it stands when the time ran out: it is still running, so ask again after `Retry-After`. A timeout is not an error.
- **429 and 503 with `Retry-After`** mean "not now". The script waits that many seconds and asks again, and gives up after 20 such answers in a row to the wait, so it cannot hold a CI job for ever. A 503 `jobs_unavailable` does not mean the job is gone.
- **404** means TierPlan does not know the job: it ended more than 7 days ago, it was one of the older jobs beyond the newest 5,000 (a job that ended in the last 24 hours is never dropped for that), or the job is not one this token can see. A restart of TierPlan does not lose a job. The script stops and tells you where to look.

The states of a finished job:

| `state` | What it means |
|---|---|
| `done` | Every item worked. The script exits 0. |
| `partial` | Some items worked and some did not. The script lists the others and exits 1. |
| `failed` | Nothing worked, and at least one item failed. The script lists them and exits 1. |
| `cancelled` | The job was stopped before any item finished. The script exits 1. |
| `interrupted` | TierPlan stopped before the job had ended. How far it got is only known for the items that had finished. The script exits 1. |

An `interrupted` job was cut off because TierPlan stopped. When TierPlan was stopped cleanly, an item that had finished keeps its state and the others read `failed` with the code `interrupted`. After a crash nothing that happened after the start was recorded, so every item reads so. A job without items carries no sentence about how far it got: the state alone tells it. Look at the stack's page before you run the script again.

**Stopping the script does not stop the deploy.** The deploy is a job inside TierPlan. If you press Ctrl-C, or the wait ends for any reason, it carries on. **Running the script again while that deploy runs starts nothing**: TierPlan refuses it with `409 operation_locked`, because only one stack operation runs at a time on an environment, and the script prints the refusal and exits 1. To follow the deploy that is already running, ask for its status at the address the first run printed.

**The stack must exist already.** No token can create a stack, so create it in TierPlan first and save the draft you want deployed.

**On a machine that other people use,** a token on a command line can show in the process list. The examples here avoid that by giving curl the header on standard input (`-H @-`). In your own one-off commands do the same, or put the header line in a file that only you can read and use `-H @"$HOME/.tierplan-header"`.

### Calls that answer when they are done

Not every call that takes time is a job. These do their work first and answer when it is done, so a script waits for the answer itself:

- **Bulk container and image actions** (start, stop, restart and remove many containers, remove or untag images). Send at most about 12 containers in one call when a proxy with a 60-second limit stands in front of TierPlan: a stop that waits for a slow container can take long, and the proxy gives up before TierPlan answers. The work goes on when the proxy gives up. A call may hold up to 25.
  - **Removing containers** (`POST /api/env/{envId}/containers/remove`). A request with more than one target **or with a `bulkId`** is a bulk, so send a `bulkId` with every chunk of a long removal, the last one of one container included. A bulk answers `skipped` for a container it leaves alone, with code `own_container`, `ingress_owned`, `kept` (the `tierplan.keep=true` label or the Janitor page), `stack_stopped`, `update_in_progress` or `cannot_tell`. A running container sent without `force` answers `failed` with `container_running`. See [containers.md](containers.md#removing-in-bulk).
  - **Removing images** (`POST /api/env/{envId}/images/remove`). `scope` may be left out and then means `dangling`: in a request of more than one image, or with a `bulkId`, a named image is `skipped` with `not_dangling`. With `scope: unused` tagged images are removed too, each only if nothing is found to use it, and an image that is left alone answers `skipped` with code `image_in_use`, `named_by_stack`, `kept`, `recently_pulled`, `cannot_tell` or `name_added`; `users`, `userCount`, `source` and `until` say what held it. Such a request holds the environment's operation lock, so it is refused whole with `409 operation_locked` while a deploy, an update, a janitor run or another such delete runs. It is not queued: try again.
- **Update checks** (`POST /api/env/{envId}/updates/check` and `POST /api/fleet/updates/check`). A check that takes longer than 60 seconds answers `504 check_timed_out`. What it learned is kept, and it is safe to try again.
- **The first git fetch of a large repository** (`POST /api/env/{envId}/stacks/{stackId}/git/pull`) can be slow, because it brings the whole repository over. Later fetches are quick.

## Errors by code

An error answers with a status and a JSON body of type `application/problem+json`. Its `type` is the code, `title` is the words for the status, and `detail` is a sentence for a person. A script should act on the status and the code, and only show the sentence. Two answers have no code, and the table says so.

| Status | Code | What it means | What to do |
|---|---|---|---|
| 400 | `token_in_query` | The request carried a token in its URL. | Send the token in the `Authorization: Bearer` header only. Treat the token as leaked: rotate or revoke it. |
| 400 | `idempotency_key_invalid` | The `Idempotency-Key` header is empty, longer than 255 characters, sent twice, or holds something other than visible ASCII. Nothing was started. | Send one key, for example a UUID. |
| 401 | none | No credential was sent. | Send the header. |
| 401 | `invalid_token` | The token is wrong, unknown, revoked or expired, or its owner is disabled. The answer never says which; the audit log does. | Check the token, or make a new one. Do not retry the same token in a loop: every failure counts against the budget for failed attempts. |
| 403 | `token_read_only` | A read-only token called a route that changes things. | Use a read and write token. |
| 403 | `token_not_permitted` | No token may call this route, even a read and write one. | Do it in the browser. [What a token can never do](#what-a-token-can-never-do). |
| 403 | `session_required` | The route is only for a person who signed in. | Do it in the browser. |
| 403 | `api_tokens_disabled` | An admin has turned API tokens off for everyone. | Ask an admin. Tokens work again when the switch is back on. |
| 403 | `api_writes_disabled` | An admin has turned write tokens off, and this call needed a write. | Ask an admin. Reads still work. |
| 403 | none | The token's owner may not do this on this environment. | Ask for the role, or use another token. |
| 404 | `environment_not_found` | The environment does not exist, or it is not on this token's list. The answer is the same for both. | Check the ID, and the environments the token covers. |
| 404 | `job_not_found` | The job is unknown, has expired or been dropped, was lost in a restart, or is not visible to this token. | Look at the stack's page in TierPlan. See [Limits](#limits). |
| 409 | `draft_changed` | The draft is not at the version you named: someone saved or discarded it since you read it. | Read the draft again, look at it, and send the new version. |
| 409 | `concurrent_unacknowledged` | Someone deployed this stack after the draft was started, and a deploy never overwrites a newer one unseen. | Look at what changed in TierPlan. Send `"acknowledgeConcurrent": true` only when you mean to deploy over it. |
| 409 | `operation_locked` | Another operation holds this environment: a stack operation, an update, a janitor run or a bulk delete of unused images, among others. Nothing was started. | Wait until it ends and try again. The `detail` names it. A script run twice meets this. |
| 409 | `job_running` | This request was sent before with this `Idempotency-Key`, and its job still runs. Nothing new was started. | Ask again after `Retry-After` seconds, or read the job at `statusUrl`. A fleet update run names its jobs in `jobs`. |
| 422 | `idempotency_key_mismatch` | This `Idempotency-Key` was already used for another request. Nothing was started. | Use a new key for each new start, and send the same bytes when you repeat one. |
| 429 | `rate_limited` | Too many failed token attempts from this address. | Wait `Retry-After` seconds, and fix the token. |
| 429 | `too_many_deploys` | The owner already has the most jobs running at once. | Wait `Retry-After` seconds and start it again. |
| 429 | `too_many_streams` | The owner already has the most waits and event streams open. | Close one, or wait `Retry-After` seconds. |
| 503 | `jobs_unavailable` | The job's status could not be checked just now. This does not mean the job is gone. | Ask again after `Retry-After` seconds. |
| 504 | `check_timed_out` | An update check took longer than 60 seconds. What it learned is kept. | It is safe to try again. |

`409 job_running`, `429 rate_limited`, `429 too_many_deploys`, `429 too_many_streams` and `503 jobs_unavailable` carry a `Retry-After` header in whole seconds. No other answer in this table does. Other routes have codes of their own, and each operation of [the API reference](#the-api-reference) lists them.

## Limits

| Limit | What it is |
|---|---|
| Failed token attempts | Each address may make 10 failed attempts, then one more every 6 seconds. When an address has none left, every request it sends with a token, a good one too, answers `429 rate_limited` with `Retry-After`, before any lookup. This limit is separate from the sign-in limit and does not affect signing in. Behind a proxy that is not in `TIERPLAN_TRUSTED_PROXIES`, every client looks like the proxy, so they share one budget and a few bad attempts from anyone can make the proxy's address answer `429` for every token. |
| Successful requests | Not limited. There is no rate limit on a token's successful calls. |
| Running jobs | At most 5 jobs running at once for one owner, the owner's browser included. A service account has its own 5. The sixth start answers `429 too_many_deploys` with `Retry-After`. |
| Waits | At most 8 waits at once for one owner. Open event streams have a count of their own, so neither takes a place from the other. The ninth answers `429 too_many_streams` with `Retry-After`. |
| Length of a wait | From 1 to 50 seconds with `?wait=true&timeout=`, 30 by default. |
| Finished jobs | A job's status is kept for 7 days after it ends, a restart of TierPlan included. Only the 5,000 newest ended jobs are kept, so an older one can be dropped sooner, but never one that ended in the last 24 hours. A job whose items come to above 256 KiB of JSON is stored without its detail texts, and if that is not enough without its results; read from the record, it says `"shortened": true`. No item, state, code or message is left out. None of this is a setting. |
| Live tokens | At most 50 live tokens for one owner. An expired token does not count. |

Also:

- **A token in a URL is refused.** A request with a token in any query parameter answers `400 token_in_query` and the token is not looked up, because URLs end up in proxy and server logs. Treat such a token as leaked and rotate it.
- **Two switches can turn tokens off for everyone.** While an admin has **Allow API tokens** off, every token is refused `403 api_tokens_disabled`. While **Allow write tokens** is off, a read and write token acts as read-only: it keeps reading, and a write is refused `403 api_writes_disabled`. A deploy that was already started keeps running. The environment variables `TIERPLAN_API_TOKENS` and `TIERPLAN_API_TOKEN_WRITES` set the two switches and lock them in Settings ([the details](access.md#api-tokens)).
- **No token works after a restore.** Every token issued before a restore is refused, revoked ones included, and a script must be given a new one ([After a restore: API tokens](backup.md#after-a-restore-api-tokens)).
- **A 404 on a job** means the job is unknown, ended more than 7 days ago, was one of the older jobs beyond the newest 5,000, or is not visible to this token. The answer is the same for all four.

## What a token can never do

Some things are never open to a token, even a read and write one: the audit log, container logs and shells, revealing a secret's value, creating a stack or a git sync (so a token cannot set up something that TierPlan keeps running after it), and changing any setting. A read and write token can create, rotate and delete swarm secrets and configs where its owner can, because that sets a value and never shows one. A route like that answers `403 token_not_permitted`. The pages of your own account, your sessions, users and service accounts answer `403 session_required`, because they are for a person who signed in. [token-routes.md](token-routes.md) lists every route and its class, and [API tokens](access.md#api-tokens) explains why.

## Service accounts

A [service account](access.md#service-accounts) is an identity for a script, not a person, so its tokens do not depend on one person's account. Only an instance admin makes one and its tokens, in the browser. Its token starts with `tps_` where a personal one starts with `tpu_`, is sent exactly the same way and acts as the service account, never as more than it can do. The audit log shows what a script did under the account's own name.

## The API reference

Every release from v0.4.0 on carries the file `tierplan-api-reference.html`: one self-contained page that loads nothing from another site, with each route's parameters, answers and token class. Open it in a browser, or from a release's page. It is made from `openapi.json`, which is the same description the server is built from, and it has the title of its version. Its links to these pages open the newest version of them, which may describe a later TierPlan than yours: the same pages at your version are in the repository under its release tag.

It holds the routes TierPlan describes as typed operations, with the token class of each. It does not hold the event and log streams, the browser shell, the downloads or the health checks: [token-routes.md](token-routes.md) lists those. TierPlan does not serve the file itself.
