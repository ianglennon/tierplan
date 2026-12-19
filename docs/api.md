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
   curl --silent --show-error \
     -H "Authorization: Bearer $TIERPLAN_TOKEN" \
     "$TIERPLAN_URL/api/fleet/summary" | jq .
   ```

   You get a JSON object with `environments`, `failing`, `updates` and `pools`. A count that TierPlan could not read is `null`, never `0`.

The token goes in the `Authorization: Bearer` header and nowhere else. A token in the URL, in any query parameter, is refused (see [Limits](#limits)).

**A self-signed certificate.** TierPlan serves its own certificate until you give it another one ([HTTPS](https.md)). Give `curl` that certificate and it checks it as it would any other. Copy `server.crt` from TierPlan's data folder (`/data/tls/server.crt`) to the machine that runs the script, and name it for `curl`:

```bash
export CURL_CA_BUNDLE=$HOME/tierplan-server.crt
```

Do not turn the certificate check off: the token travels in every request, and a check that is off hands it to whatever answers.

## Start a deploy and wait for it

This script starts a deploy of a stack that already exists, waits until the deploy has ended, and exits 0 only if it worked. It needs a **read and write** token, because starting a deploy changes things. It reads four variables, and stops with a message when one is missing:

- `TIERPLAN_URL`, the address of TierPlan, with its base path if you use one
- `TIERPLAN_TOKEN`, the token
- `ENV_ID`, the environment's ID
- `STACK_ID`, the stack's ID

You find the IDs with two read calls: `curl ... "$TIERPLAN_URL/api/environments" | jq '.items[] | {id, name}'` and `curl ... "$TIERPLAN_URL/api/env/$ENV_ID/stacks" | jq '.items[] | {id, name, hasDraft}'`, sent with the same header as above.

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
while :; do
  call GET "$ORIGIN$status_url?wait=true&timeout=30"
  case $status in
    200) break ;;                                  # the job has ended
    202) sleep "$(retry_after)" ;;                 # still running: ask again
    429 | 503) sleep "$(retry_after)" ;;           # not now: ask again after the pause it names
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
- **429 and 503 with `Retry-After`** mean "not now". The script waits that many seconds and asks again. A 503 `jobs_unavailable` does not mean the job is gone.
- **404** means TierPlan does not know the job: it ended more than 10 minutes ago and was dropped, TierPlan restarted, or the job is not one this token can see. The script stops and tells you where to look.

The states of a finished job:

| `state` | What it means |
|---|---|
| `done` | Every item worked. The script exits 0. |
| `partial` | Some items worked and some did not. The script lists the others and exits 1. |
| `failed` | Nothing worked, and at least one item failed. The script lists them and exits 1. |
| `cancelled` | The job was stopped before any item finished. The script exits 1. |

**Stopping the script does not stop the deploy.** The deploy is a job inside TierPlan. If you press Ctrl-C, or the wait ends for any reason, it carries on. **Running the script again while that deploy runs starts nothing**: TierPlan refuses it with `409 operation_locked`, because only one stack operation runs at a time on an environment, and the script prints the refusal and exits 1. To follow the deploy that is already running, ask for its status at the address the first run printed.

**The stack must exist already.** No token can create a stack, so create it in TierPlan first and save the draft you want deployed.

**On a machine that other people use,** a token on a command line can show in the process list. The script avoids that by giving curl the header on standard input (`-H @-`). In your own one-off commands you can do the same, or put the header line in a file that only you can read and use `-H @"$HOME/.tierplan-header"`.
