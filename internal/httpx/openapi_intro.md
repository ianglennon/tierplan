This is the reference for the TierPlan API: each route, what it takes, what it answers and which kind of credential it accepts. The same description is what the server is built from. A person with a script will find a walk-through, with a complete example that deploys a stack and waits for the result, in [Using the API from a script](https://github.com/ianglennon/tierplan/blob/main/docs/api.md).

## Sending a token

This is the scheme `bearerAuth`. Make an API token in TierPlan (user menu, then API tokens) and send it in the `Authorization` header after the word `Bearer`. Keep the token in a variable, not in the text of the command:

```bash
TIERPLAN_URL=https://tierplan.example.com
printf '%s\n' "Authorization: Bearer $TIERPLAN_TOKEN" |
  curl --silent --show-error -H @- "$TIERPLAN_URL/api/environments"
```

With `-H @-`, `curl` reads the header from standard input, so the token does not show in the process list.

A token in the URL, in any query parameter, is refused: URLs end up in logs. A request with no credential answers `401`.

The other scheme, `sessionCookie`, is the browser's own sign-in. A call that changes something with a session cookie also needs the `X-CSRF-Token` header and an `Origin` header that the server allows, so a script should use a token.

## What each operation accepts

Every operation carries the field `x-tierplan-token`. Its value is the least a caller needs:

| Value | Meaning |
|---|---|
| **read** | A read-only token is enough. |
| **write** | Only a read and write token works. |
| **never** | No token works, because the operation's permission is closed to tokens. A token is refused with `token_not_permitted`. |
| **session-only** | No token works, because the operation acts on the signed-in person's own account or session. A token is refused with `session_required`. |
| **public** | No credential is needed. |

A `never` or `session-only` call needs a person who has signed in, in the browser. Before 0.5.0 the `never` operations were labelled `session-only`, so a script that read `session-only` as "no token" should accept both. A few calls that change nothing, such as previews and checks, are `write`, because they are sent with `POST` and a read-only token is refused there.

The value says what the route accepts. The owner of the token must also hold the permission the operation needs, on the environment it names, or the answer is `403`.

## Errors

Every error is `application/problem+json`. Its `type` is a stable code such as `token_read_only`, its `status` is the HTTP status and its `detail` is a sentence for a person. Act on the status and the code, and only show the sentence. Some refusals have no code: judge those by the status.

## Jobs

A call that starts work answers `202` with a `jobId` and a `statusUrl`. Call that address with `?wait=true` to hold the request until the job ends, and read the final state from the answer.

## What is not here

This document describes the routes that answer with a JSON body. It does not describe the live event and log streams, the browser shell, downloads and the health probes. They are not missing by mistake. [Which routes accept a token](https://github.com/ianglennon/tierplan/blob/main/docs/token-routes.md) lists every route, those included, and says what a token may do on each.

## More

[Using the API from a script](https://github.com/ianglennon/tierplan/blob/main/docs/api.md) walks through a first call, narrowing a token to some environments, rotating one, deploying and waiting, every error code with what to do about it, and the limits that apply.
