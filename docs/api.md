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

This script starts a deploy of a stack that already exists, waits until the deploy has ended, and exits 0 only if it worked. It needs a **read and write** token, because starting a deploy changes things. It does both with one request, which carries an `Idempotency-Key` and so is safe to send again: after a timeout or a lost connection it asks about the deploy it already started, and starts no second one. It reads four variables, and stops with a message when one is missing:

- `TIERPLAN_URL`, the address of TierPlan, with its base path if you use one
- `TIERPLAN_TOKEN`, the token
- `ENV_ID`, the environment's ID
- `STACK_ID`, the stack's ID

A fifth, `DEPLOY_KEY`, is optional: your own name for this deploy. Without it the script makes a random one. Either way it prints the key on standard error as it starts, so you have it if the script is stopped.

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

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# call METHOD URL [JSON [KEY]]: one request. It leaves the status code in $status (000 when
# there was no answer), the headers in $tmp/h and the body in $tmp/b. The token goes to curl on
# standard input, so it is in no command line and no process list.
call() {
  local method=$1 url=$2 data=${3:-} key=${4:-}
  local args=(--silent --show-error --max-time 70 --request "$method"
    --dump-header "$tmp/h" --output "$tmp/b" --write-out '%{http_code}'
    -H @- -H 'Accept: application/json')
  if [ -n "$data" ]; then
    printf '%s' "$data" >"$tmp/in"
    args+=(-H 'Content-Type: application/json' --data-binary @"$tmp/in")
  fi
  [ -z "$key" ] || args+=(-H "Idempotency-Key: $key")
  : >"$tmp/h"
  : >"$tmp/b"
  status=$(printf '%s\n' "Authorization: Bearer $TIERPLAN_TOKEN" | curl "${args[@]}" "$url") ||
    status=000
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

# 2. Start the deploy and wait for it, with one request that is safe to send again. The key names
# this deploy: TierPlan answers a repeat for the deploy the first request started.
key=${DEPLOY_KEY:-deploy-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')}
echo "DEPLOY_KEY=$key" >&2
body=$(jq -cn --argjson v "$version" '{draftVersion: $v}')
job_id=
refused=0
while :; do
  call POST "$BASE/api/env/$ENV_ID/stacks/$STACK_ID/deploys?wait=true&timeout=30" "$body" "$key"
  code=$(jq -r '.type // empty' "$tmp/b" 2>/dev/null || true)
  case $status:$code in
    200:*) break ;;                              # the deploy has ended
    202:* | 409:job_running)                     # it runs: send the same request again
      refused=0
      [ -n "$job_id" ] || { job_id=$(jq -r '.jobId' "$tmp/b"); echo "deploy $job_id is running"; }
      sleep "$(retry_after)" ;;
    429:* | 502:* | 503:* | 504:* | 000:*)       # not now, or no answer
      refused=$((refused + 1))
      if [ "$refused" -ge 20 ]; then
        echo "gave up: HTTP $status $(problem) 20 times in a row. The deploy may still be running." >&2
        echo "Run this again with DEPLOY_KEY=$key to ask about it instead of starting another." >&2
        exit 1
      fi
      sleep "$(retry_after)" ;;
    *)
      echo "the deploy was refused: HTTP $status $(problem)" >&2
      [ -z "$job_id" ] || echo "deploy $job_id may still be running." >&2
      exit 1 ;;
  esac
done

# 3. Done only if the state is done. Anything else lists the items that did not finish.
job_id=$(jq -r '.jobId' "$tmp/b")
state=$(jq -r '.job.state // "unknown"' "$tmp/b")
echo "deploy $job_id ended: $state"
[ "$state" = done ] && exit 0
jq -r '.job.items[]? | select(.state != "done") | "  \(.label // .id): \(.state) \(.code // "") \(.message // "")"' "$tmp/b" >&2 || true
exit 1
```

How it behaves:

- **200** means the deploy has ended, and `job` in the answer holds it. It is 200 whatever the job's state, a failed one too, so check `job.state` for `done`. A stack deploy in which one service was rejected and the rest was applied ends `partial`, not `failed`.
- **202** means the deploy started and was still running when the 30 seconds of `?wait=true&timeout=30` ran out (the most is 50). It is not an error. The script waits `Retry-After` seconds and sends the same request again.
- **409 `job_running`** is the answer to that repeat while the deploy still runs: TierPlan knows the key, waits again, and starts nothing. **A repeat never starts a second deploy**, and once the deploy has ended it answers 200 with what the first request would have said and the ended job.
- **429, 502, 503, 504 or no answer** mean "not now". The script waits and sends the same request again, and gives up after 20 of these in a row, so it cannot hold a CI job for ever. A 502 or 504 is usually a reverse proxy that cannot reach TierPlan just then.
- **Anything else is a refusal**, printed with its code and sentence, and the script stops. A `422 idempotency_key_mismatch` means the key was already used for another request, for example when `DEPLOY_KEY` is the same as last time and someone has saved the draft since: use a new key.
- **A new deploy needs a new key.** With the same key TierPlan answers for the earlier deploy, a failed or interrupted one too. In a CI system, a key made of the stack and the run number, such as `DEPLOY_KEY="$STACK_ID-run-1234"`, makes a retried job follow the deploy the first try started, or read its result, instead of starting a second one. If a retry should deploy again, put the attempt number in the key too. Quotes around a key count as part of it.
- **Reading the job yourself.** The answers name the job in `jobId` and `statusUrl`: `GET /api/jobs/{jobId}` answers the same job and takes `?wait=true` too (`statusUrl` starts with TierPlan's base path, so join it to the scheme and host only).
- **404** from that address means TierPlan does not know the job: it ended more than 7 days ago, it was one of the older jobs beyond the newest 5,000 (a job that ended in the last 24 hours is never dropped for that), or the job is not one this token can see. A restart of TierPlan does not lose a job.

The states of a finished job:

| `state` | What it means |
|---|---|
| `done` | Every item worked. The script exits 0. |
| `partial` | Some items worked and some did not. The script lists the others and exits 1. |
| `failed` | Nothing worked, and at least one item failed. The script lists them and exits 1. |
| `cancelled` | The job was stopped before any item finished. The script exits 1. |
| `interrupted` | TierPlan stopped before the job had ended. How far it got is only known for the items that had finished. The script exits 1. |

An `interrupted` job was cut off because TierPlan stopped. When TierPlan was stopped cleanly, an item that had finished keeps its state and the others read `failed` with the code `interrupted`. After a crash nothing that happened after the start was recorded, so every item reads so. A job without items carries no sentence about how far it got: the state alone tells it. Look at the stack's page before you run the script again.

**Stopping the script does not stop the deploy.** The deploy is a job inside TierPlan. If you press Ctrl-C, or the script gives up, it carries on. **Run the script again with the same `DEPLOY_KEY` to follow it.** With another key it is a new deploy, and while the first still runs TierPlan refuses that with `409 operation_locked`, because only one stack operation runs at a time on an environment.

**The stack must exist already.** No token can create a stack, so create it in TierPlan first and save the draft you want deployed.

**On a machine that other people use,** a token on a command line can show in the process list. The examples here avoid that by giving curl the header on standard input (`-H @-`). In your own one-off commands do the same, or put the header line in a file that only you can read and use `-H @"$HOME/.tierplan-header"`.

### Sending a start again

Every call that starts a job, not only a deploy, takes `?wait=true` and an `Idempotency-Key` header: stack deploy, start, stop, roll back and remove, service changes, image pulls, update runs, vulnerability scans, cleanups and the fleet update run (which has no wait). [The API reference](#the-api-reference) lists both on each. Restoring a backup takes neither.

- **The key** is 1 to 255 visible ASCII characters without spaces, sent once. A UUID will do.
- **A repeat** is the same method, path, query (`wait` and `timeout` aside) and body, byte for byte: the same JSON with other white space is another request, and answers `422 idempotency_key_mismatch`.
- **What it answers.** While the job runs, `409 job_running` with `jobId`, `statusUrl`, `Location` and `Retry-After`. Once it has ended, interrupted included, `200` with the first answer and, in `job`, the ended job. If TierPlan lost the first answer, that 200 has `jobId`, `statusUrl` and `job`, and its other fields are empty. A repeat never answers 202, carries `Idempotency-Replayed: true`, and passes the access checks of the route: your role on the environment and what your token may reach.
- **While the first request is still being handled**, a repeat waits for it before it answers anything. It takes one of your 8 wait slots for that, whether or not you asked to wait, and answers `429 too_many_streams` when none is free. `timeout` does not bound this first wait, so `?wait=true&timeout=1` can take as long as the first request's own handling and then one second more.
- **Whose key it is.** It belongs to the API token that sent it, or to the person for a signed-in browser. A rotated token keeps its keys. Another token that sends the same key starts its own job.
- **How long.** TierPlan knows a key for 24 hours from its first use, also when the job still runs then. After that the same request starts again. Changing the master key with `tierplan key rotate`, or restoring a backup, makes TierPlan forget the earlier keys.
- **Only a start that made a job is remembered.** After a refusal, or an answer that needed no job (a service change that could be written at once, a certificate that was already good), nothing is kept, so sending the request again applies it again.
- **A fleet update run** (`POST /api/fleet/updates/run`) starts one job per environment under one key, and takes no `wait` or `timeout`. A repeat answers `409 job_running` while any of them runs, with the jobs named in `jobs`, and 200 with the first answer (the same `jobs` and `skipped`) once they have all ended. The selection is not judged again, so use a new key to try what was skipped. A repeat names only the environments you can see now. A run goes on when the client that sent it disconnects, so the answer a repeat gets is about the environments as they were. It has 2 minutes to get to its environments, and stops starting jobs when TierPlan is stopping; the workloads of an environment it did not get to are skipped `jobs_unavailable`. If your session or token ends while the run goes on, the environments it has not started yet are skipped `no_permission`.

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
| 404 | `job_not_found` | The job is unknown, has expired or been dropped, or is not visible to this token. A restart of TierPlan does not lose a job. | Look at the stack's page in TierPlan. See [Limits](#limits). |
| 409 | `draft_changed` | The draft is not at the version you named: someone saved or discarded it since you read it. | Read the draft again, look at it, and send the new version. |
| 409 | `concurrent_unacknowledged` | Someone deployed this stack after the draft was started, and a deploy never overwrites a newer one unseen. | Look at what changed in TierPlan. Send `"acknowledgeConcurrent": true` only when you mean to deploy over it. |
| 409 | `operation_locked` | Another operation holds this environment: a stack operation, an update, a janitor run or a bulk delete of unused images, among others. Nothing was started. | Wait until it ends and try again. The `detail` names it. A script run twice meets this. |
| 409 | `job_running` | This request was sent before with this `Idempotency-Key`, and its job still runs. Nothing new was started. | Ask again after `Retry-After` seconds, or read the job at `statusUrl`. A fleet update run names its jobs in `jobs`. |
| 409 | `own_service` | TierPlan runs in this service, or in the stack or Compose project whose images the request updates. Nothing was changed. A scale of several services, a bulk update and a rotation of a secret or config do the others, and list TierPlan's as skipped with this code. | TierPlan runs in this service (or stack). Update TierPlan in Settings > About. |
| 409 | `own_stack` | TierPlan runs in this swarm stack or Compose project, so it is not deployed, rolled back, started, stopped or removed. Nothing was changed. | TierPlan runs in this service (or stack). Update TierPlan in Settings > About. |
| 409 | `update_unfinished` | A restore was asked for while a one-click update of TierPlan has not ended. Nothing was restored. | Wait for the update to end, then restore. If it does not end, see [the upgrade page](upgrade.md#if-a-one-click-update-does-not-finish). |
| 422 | `idempotency_key_mismatch` | This `Idempotency-Key` was already used for another request. Nothing was started. | Use a new key for each new start, and send the same bytes when you repeat one. |
| 429 | `rate_limited` | Too many failed token attempts from this address. | Wait `Retry-After` seconds, and fix the token. |
| 429 | `too_many_deploys` | The owner, or this API token, already has the most jobs running at once. The `detail` says which. | Wait `Retry-After` seconds and start it again. |
| 429 | `too_many_streams` | The owner already has the most waits open, or the most event streams; each has a count of its own. A start with `wait=true` is a wait, and so is a start whose `Idempotency-Key` another request is still using: this request started nothing. With `Idempotency-Replayed: true` it answers a repeat, and the job an earlier request started is unaffected. | Close one, or wait `Retry-After` seconds. |
| 503 | `jobs_unavailable` | TierPlan could not check a job's status, record a job it was asked to start, or check an `Idempotency-Key`. For a start, nothing was started. For a status, this does not mean the job is gone. | Ask again after `Retry-After` seconds, or send the start again. |
| 503 | `updating` | TierPlan is being updated and accepts no change. A few reads are refused with it too: those that ask a git server, and the readiness of an update. The request was not done, and TierPlan does not keep it. The answer carries `X-TierPlan-Updating: 1`, which every answer carries while the update runs, reads too. | Wait `Retry-After` seconds and send it again. Do so until it is accepted: an update can take several minutes. |
| 504 | `check_timed_out` | An update check took longer than 60 seconds. What it learned is kept. | It is safe to try again. |

`409 job_running`, `429 rate_limited`, `429 too_many_deploys`, `429 too_many_streams`, `503 jobs_unavailable` and `503 updating` carry a `Retry-After` header in whole seconds. No other answer in this table does. Other routes have codes of their own, and each operation of [the API reference](#the-api-reference) lists them.

## Limits

| Limit | What it is |
|---|---|
| Failed token attempts | Each address may make 10 failed attempts, then one more every 6 seconds. When an address has none left, every request it sends with a token, a good one too, answers `429 rate_limited` with `Retry-After`, before any lookup. This limit is separate from the sign-in limit and does not affect signing in. Behind a proxy that is not in `TIERPLAN_TRUSTED_PROXIES`, every client looks like the proxy, so they share one budget and a few bad attempts from anyone can make the proxy's address answer `429` for every token. |
| Successful requests | Not limited. There is no rate limit on a token's successful calls. |
| Running jobs | At most 5 jobs running at once for one owner, the owner's browser included. A service account has its own 5. At most 3 of them for one API token, a service account's token too: a script that started more with one token needs a second token or has to wait. A start beyond either answers 429 with `Retry-After` and the route's code (`too_many_deploys`, `too_many_pulls`, `too_many_scans` or `too_many_jobs`). A fleet update run lists what it could not start under `skipped`, as `too_many_jobs`. |
| Waits | At most 8 waits at once for one owner, starts with `wait=true` included. Open event streams have a count of their own, so neither takes a place from the other. The ninth answers `429 too_many_streams` with `Retry-After`, and a start so refused starts nothing. |
| Length of a wait | From 1 to 50 seconds with `?wait=true&timeout=`, 30 by default. |
| Finished jobs | A job's status is kept for 7 days after it ends, a restart of TierPlan included. Only the 5,000 newest ended jobs are kept, so an older one can be dropped sooner, but never one that ended in the last 24 hours. A job whose items come to above 256 KiB of JSON is stored without its detail texts, and if that is not enough without its results; read from the record, it says `"shortened": true`. No item, state, code or message is left out. What is kept of a service change has secret values in Docker's words masked, so once the job has left memory, 10 minutes after it ends or at a restart, its starter reads the masked text too. None of this is a setting. |
| Idempotency keys | A key is known for 24 hours from its first use, also when its job still runs then. Changing the master key or restoring a backup forgets it sooner. |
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

Every release from v0.4.0 on carries the file `tierplan-api-reference.html`: one self-contained page that loads nothing from another site, with each route's parameters, answers and token class. It is attached to the release, not published as a web page, so GitHub downloads it rather than showing it: save it and open the saved file in a browser.

- The newest release's page: <https://github.com/ianglennon/tierplan/releases/latest/download/tierplan-api-reference.html>
- One version's page: `https://github.com/ianglennon/tierplan/releases/download/vX.Y.Z/tierplan-api-reference.html`, for example [v0.4.0](https://github.com/ianglennon/tierplan/releases/download/v0.4.0/tierplan-api-reference.html). Use the one for the version you run.
- Its licence notices sit beside it as `tierplan-api-reference-licences.txt`, under the same address with that file name. The page also holds them, in "Licence notices" at its foot.
- Both files are listed in the release's `checksums.txt`, which is signed.

It is made from `openapi.json`, which is the same description the server is built from, and it has the title of its version. Its links to these pages open the newest version of them, which may describe a later TierPlan than yours: the same pages at your version are in the repository under its release tag.

It holds the routes TierPlan describes as typed operations, with the token class of each. It does not hold the event and log streams, the browser shell, the downloads or the health checks: [token-routes.md](token-routes.md) lists those. TierPlan does not serve the file itself.
