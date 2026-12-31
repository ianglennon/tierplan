<!-- SPDX-License-Identifier: Apache-2.0 -->
<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->

# Testing

CI should pass or fail only because of a real defect. A test that fails one run in fifty is a defect in the test or in the code, and it costs the maintainer more than it finds, so this page sets out what "stable" means, how a test may wait, when a test may be quarantined, and how to reproduce a failure. `make lint` enforces the mechanical parts, so a change that breaks them fails before review.

The commands to run the suites are in the [make targets table](../CONTRIBUTING.md#make-targets).

## The stability bar

A Go package is stable when all of these pass on a machine that is under the load CI puts on it, that is, with another suite running beside it:

- `go test -race -count=20 -shuffle=on`. One failure in the 20 means the package is not stable.
- `-cpu=1` and `-cpu=4`, once each. A test that passes at only one parallelism level is flaky.

The web (Vitest) suite is stable when it passes ten runs in a row, each with a different shuffle seed.

The Docker-backed jobs (the integration matrix, the swarm legs, e2e, proxy-smoke and the upgrade smoke) are too slow to repeat twenty times. They are proved by repeated full CI runs of one commit instead: five in a row, all green, with no code change between them (`scripts/ci-gate.sh` judges such a series). The series must be of a commit that changes code, because a docs-only commit skips those jobs (see "Changes that touch only documentation") and `ci-gate` counts a skipped job as fine.

Shuffling is permanent. `make test` always runs with `-shuffle=on`, and the web suite always runs shuffled, so order dependence shows up as it is written and every failure prints the seed that reproduces it.

To check a package yourself:

```sh
# 20 shuffled race runs with every CPU busy beside the test
scripts/with-load.sh auto -- go test ./internal/<pkg> -race -count=20 -shuffle=on -timeout 6h

# the same bar for one share of the whole suite (api, core, rest or agent-web)
make test-stress STRESS_SHARD=api
```

The `-timeout` covers the whole run, not one iteration, so it has to fit the slowest package. `internal/server` is that package: with a busy loop on every CPU one iteration takes 11 to 12 minutes, and the 20 took 3.9 hours (14002 s, measured on 2026-11-09). A `-timeout 3h` kills that run at 3h0m0s with no failing test. Six hours leaves room for a slower machine.

`scripts/with-load.sh N -- command` starts N CPU busy loops (`auto` is one per CPU) and stops them when the command ends. The command runs in its own session and a signal reaches its whole process group, so the test binaries `go test` compiled and anything they started end with it. `make test-stress` runs the stability bar for one shard (see "Stress runs"); a shard takes hours, so run it on a machine you can leave alone.

Two more sweeps find tests that rely on timing:

- `TIERPLAN_TEST_PROBE_DELAY=150ms go test ./internal/<pkg>` makes every fake Docker engine answer its first probes late. A test that treats "the environment is online" as "the environment is ready to use" fails under it. Run it over any package that starts a monitor or a session.
- `-cpu=1` squeezes every goroutine onto one thread, which exposes a test that only works because two things happen to run at once.

## Waiting in tests

A test waits for the thing its next assertion depends on, never for a length of time. Waiting a fixed time is either too short on a loaded machine, which makes the test flaky, or longer than it needs to be everywhere else, which makes the suite slow.

Choose the way to wait in this order:

1. **A signal from the code under test.** Use the seam that exposes one:
   - `Monitor.AwaitStatus` (internal/envs) waits for an environment to reach a status.
   - the events hub's `Await` waits for a condition over its state.
   - `Session.AwaitStatus` and `Hub.AwaitSession` (internal/tunnel) wait for an agent session to reach a state.
   - `Fake.Await` (internal/dockerx/dockertest) waits for a request to reach the fake engine.
   - `FakeConfig.ProbeHold` holds the fake's `/_ping` answers on a channel the test closes, so the test decides when the engine becomes ready.
   - `testsupport.Await` and `testsupport.AwaitWithin` receive from a channel and fail with a message naming what was awaited. `testsupport.Context` gives a context that ends after the shared deadline.
2. **An injected clock or tick.** Code driven by time takes a clock or a ticker channel in its constructor, and the test advances it. `testing/synctest` is the right tool for pure in-process timers. It does not fit code that uses real sockets, files or processes, because those do not run on the fake clock.
3. **Polling, only for a condition outside the test's control.** `testsupport.WaitFor` and `testsupport.Poll` check a condition on an interval with a deadline and a message naming what was awaited. Use them only when something other than your own process brings the condition about: a real Docker engine, an operating-system lock, a child process writing a file. A test with no integration or swarm build tag must mark each call with `// testsupport: external, <what is external>` on the call line or the line above, and `scripts/poll-check.sh` (part of `make lint`) fails a call without it. If code in the same process makes the condition true, it has a signal; add one (an `Await` method or a channel) instead of polling.

Other rules:

- **No `time.Sleep` in a test file.** `make lint` fails on it. A sleep that is the behaviour under test, such as a fake that answers slowly on purpose or a window in which something must not happen, is allowed with a reason: `time.Sleep(d) //nolint:forbidigo // the handler streams one byte every 100 ms; the pace is what the read-timeout check measures`. A sleep used to "give it a moment" is not behaviour under test.
- **Assert that something did not happen only after a later event.** To show an event was ignored, send a second event that must be processed after the first, wait for that, and then assert the first had no effect. Do not sleep and hope the event would have arrived by then.
- **Use generous failure deadlines.** `testsupport.Deadline` is 30 seconds. A deadline only decides how long a broken test takes to fail, so a long one costs nothing when the test passes and a short one is a flake on a loaded runner.
- **Every top-level test in `internal/api` runs in parallel.** The `paralleltest` linter fails a test there that does not call `t.Parallel()`. Where a fixture shares state (a fixed port, a package variable, one store), remove the sharing instead of leaving the test serial.
- **Test helpers stay out of shipped code.** `proto/testsupport` may be imported by `_test.go` files and by the test helper packages (`internal/acme/acmetest`, `internal/ingressrender/traefiktest`, `internal/ingresshub/ingresstest`, `internal/dockerx/dockertest`, `internal/tunnel/tunneltest`, `internal/server/servertest`, `internal/store/storetest`), nowhere else. `make lint` fails an import from product code.

### The wall-clock gate

A short wait on real time is a flake that has not failed yet. `scripts/wallclock-check.sh` (part of `make lint`) fails a line that waits on, or is bounded by, a short stretch of real time and says nothing about why that is safe. It checks:

- **Go (`_test.go`).** A call to `time.After(`, `time.NewTimer(`, `context.WithTimeout(`, `context.WithDeadline(` or `time.Since(`, and any `...Timeout:` struct field set to a short duration literal (`Timeout: 5 * time.Second`). Not a finding: a line that uses `testsupport.` (its deadlines are generous), holds a literal of 30 s or more (`N * time.Second` with N >= 30, `time.Minute`, `time.Hour`), or is a `t.Log`/`t.Logf` call. `proto/testsupport/` implements the waits and is exempt.
- **Web (`*.test.ts`, `*.test.tsx`).** `shouldAdvanceTime: true` (the fake clock then follows real time), `timeout: <n>` below `asyncUtilTimeout`, a per-test `}, <n>)` below `testTimeout`, and `vi.waitFor(` with no timeout (Vitest then waits only 1 s). The two thresholds are read from `web/src/test-setup.ts` (`asyncUtilTimeout`) and `web/vitest.config.ts` (`testTimeout`), so they follow the configured deadlines. A value the script cannot read is an error (exit 2), never a pass.

A finding is fixed in this order: wait on a signal or a `testsupport` deadline (above), compare against a frozen clock (`vi.useFakeTimers({ toFake: ["Date"] })` with a fixed time) instead of real elapsed time, or keep the line with its reason as a marker at the end of the line or on the line above:

```go
case <-time.After(100 * time.Millisecond): // wall-clock: CloseAll cannot return before release on a correct registry, so this window can only false-pass, never fail a correct run
```

```ts
// wall-clock: the test measures how a real timer paces a retry, so the clock must follow real time
vi.useFakeTimers({ shouldAdvanceTime: true });
```

The marker needs a reason; an empty one fails. A good reason says why the window is the behaviour under test and why it cannot fail a correct run (a lower bound, because a timer cannot fire early; an absence check that can only miss a late wrong answer, never fail a correct one), or that the line is not a wait at all (a request field, a container's own healthcheck setting).

What the gate cannot see is a short duration held somewhere else and used as a deadline later: a `within` parameter, a `timeout` variable, `Timeout: timeout`. The value is not on the line that uses it, and a rule that guessed would flag half the helpers in the tree. Keep those out by passing `testsupport.Deadline` (or nothing) from the caller, and mark the one place that must take a duration (the helper's own `context.WithTimeout(ctx, d)` line is checked, so it carries a marker saying the callers pass a long one). Review catches the rest.

When a flake turns out to be a real race or ordering bug in the product, fix the product code and add a regression test that fails every time without the fix. A test-only workaround that hides a product race is not acceptable.

### Bounded contexts in slow tests

The shape is one context made with a deadline before slow setup and used after it. `ctx := testsupport.Context(t)` (or `context.WithTimeout`) starts a 30 second clock; an image load, a swarm start and a service create then spend it, and every engine call that uses `ctx` afterwards fails at once, with a deadline error that names none of that setup. The wall-clock gate cannot see it, because each line is fine on its own (`testsupport.` and a literal of 30 s or more both pass).

Fix it in this order:

1. **Call `testsupport.Context(t)` where the context is used.** Each call is a fresh context, bounded by `testsupport.Deadline` and cancelled when the test ends: `h.Sh(testsupport.Context(t), "true")`.
2. **Use `testsupport.Steps(t)` for many calls.** `step := testsupport.Steps(t)` returns a function; `step()` is `testsupport.Context(t)`. It suits a closure that makes an engine call each time it runs: `node.Exec(step(), ...)`.
3. **Make the context after the slow setup.** A context made once the load and the start are done has all its budget left.
4. **Let slow-setup helpers make their own contexts.** A helper that loads an image or starts a swarm takes `t`, not a context, and bounds its own work; its caller has nothing to carry across it.

Do not lengthen the deadline, retry or skip the test instead. A longer budget only moves the failure to a slower runner.

**The gate.** `scripts/boundedctx-check.sh` (part of `make lint`) reads every `_test.go` whose first `//go:build` line names `integration` or `swarm` without negating it; other files are not read. It uses Go's own scoping, so a `ctx` declared again inside a closure is a different variable. A variable is a bounded context when it is assigned from `testsupport.Context`, `context.WithTimeout`, `context.WithDeadline`, or a call of a variable assigned from `testsupport.Steps`. It is a finding when a slow-setup call ends after the declaration and the variable is used after that call ended. A context passed into the slow call itself is not reuse. A closure assigned to a local variable counts where it is called or passed, not where it is written, so `poll := func() { ... ctx ... }` followed by `dockertest.Wait(t, d, "...", poll)` after a load is a finding at the `Wait`.

The slow-setup calls are matched by name (a selector's last name or a plain identifier), in six groups kept in `slowCalls` at the top of `scripts/boundedctx-check.go`:

- `dockertest` loads, Docker-in-Docker starts, pushes, service creates and engine waits (`LoadImage`, `StartSwarm`, `StartHost`, `PushVariant`, `CreateLoggingService`, `WaitRunningTasks`, `Wait` with an argument, and the others listed there), plus `testsupport.Poll` and `WaitFor`.
- `traefiktest` and `acmetest` container and image starts (`NewEnv`, `StartTraefik`, `StartPebble` and the others listed there).
- The `ingressdeploy` harness's job waits and the helpers that run a deployer or stack job and wait for it (`waitJob`, `runDeploy`, `enable`, `disable`, `enableVIP`, `disableVIP`, `deployStack`, `redeploy`, `rollback`, `remove`, `lifecycle`). These wait up to `jobBound` (8 minutes), so a context made before one has no budget left after it.
- The `stackops` real-engine deploy helpers `deployStandalone` and `deployStandaloneWithin`, which wait for a deploy job for up to `realEngineDeployBound` (5 minutes).
- Engine API client methods that create, pull, load, push or build: `ServiceCreate`, `ImagePull`, `ImageLoad`, `ImagePush`, `ImageBuild`, `SwarmInit`, `SwarmJoin`.
- Shell-driven setup: a call named `sh` or `Sh` whose command is a string literal, or a `+` concatenation that starts with one, beginning with `docker service create`, `docker pull`, `docker image pull`, `docker load`, `docker image load`, `docker push`, `docker image push`, `docker build`, `docker swarm init` or `docker swarm join` (the list `slowShell`).

A declaration that is right as it stands carries `// bounded-context: <reason>` at the end of its line or on the line above:

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Hour) // bounded-context: one hour covers every step of this smoke test; each step is far shorter
```

The marker needs a reason; an empty one fails. A good reason says why the budget cannot run out before the last use (a deadline an order of magnitude past the whole test, or setup that does nothing on this path), not that the test is slow.

**Adding a slow-setup helper.** A new helper in `dockertest`, `testsupport`, `traefiktest` or `acmetest` that starts a container, pulls, loads or pushes an image, creates a service or waits on the engine belongs in the list in the same change that adds it:

1. Add its name to `slowCalls` (or a shell command prefix to `slowShell`) in `scripts/boundedctx-check.go`.
2. Add a function that uses it to `scripts/testdata/boundedctx/unmarked_test.go.txt`, and an `expect_out` line for its declaration line in `scripts/test-scripts.sh`.
3. Run `make test-scripts` and `scripts/boundedctx-check.sh`.

**What it cannot see.** A context stored in a struct field; a slow call it does not know by name; a package-local helper that wraps a listed call (a test's own `loadAll(t)` that calls `LoadImage`); a shell command built by `fmt.Sprintf` or held in a variable. Review catches those, and a helper that is wrapped often is a reason to add the wrapper's name to the list.

### Scan test fixtures

Tests of the image scan feature never reach a registry, a scanner download or the network. `proto/scantest` (standard library only, imported by test files and test helper packages only) supplies the pieces:

- **The fake scanner.** `scantest.Run` answers the way the real wrapper's Trivy call does (`image --input PATH`, or the tar on stdin) and writes the canned Trivy report for the image whose identity it reads from the tar's `manifest.json`. Call it in process with `scantest.Run`, or as a real subprocess: a test binary that needs one calls `scantest.MaybeRunFake()` first in `TestMain`, and `scantest.Command(args...)` then starts it.
- **The fixture image.** `scantest.FixtureTar()` is a tiny Alpine 3.12 docker-archive, built the same byte for byte on every call; `scantest.FixtureIdentity()` is its identity key (the config digest) and `scantest.FixtureCVE` the vulnerability the canned report lists for zlib.
- **The fixture DB and the Java stub.** `scantest.WriteScannerCache(dir)` writes a trimmed Trivy vulnerability DB and an empty Java DB stub into `dir` in Trivy's cache layout (`db/trivy.db`, `db/metadata.json`, `java-db/trivy-java.db`, `java-db/metadata.json`), for a test that runs the real scanner with `--cache-dir dir --skip-db-update --skip-java-db-update --offline-scan`. It sets directories to 0755 and files to 0644 itself, so the process umask cannot narrow them: the production scan profile runs the scanner as uid 65532, which must be able to read what a root or developer test process wrote. A scanner that only works as root would hide a real failure.

**Regenerating the DB.** Run `scripts/scan-fixture-db.sh` by hand when the shelf-life guard fails, or when the Trivy pin moves (`scantest.TrivyVersion`, `scantest.TrivyImage`). It needs the network, rebuilds `proto/scantest/testdata/trivy-db`, `java-db` and `fixture-db.provenance.json`, and checks the result against the real scanner; `--verify` repeats that check offline. CI never runs it: CI scans offline with the committed files. Commit the regenerated files with the change that needed them.

**The shelf-life rule.** Trivy itself applies no age rule offline: with `--skip-db-update` it checks only that the DB's schema `Version` equals its own (2 for the pinned Trivy), so an old DB still scans. The age limit is the project's, a maximum of 365 days since the DB's `UpdatedAt`, to keep the fixture's record format close to current Trivy output. `TestFixtureDBShelfLife` fails 60 days before that, and at once when the schema version differs from `scantest.TrivyDBSchemaVersion`. Its message names `scripts/scan-fixture-db.sh` and the date the fixture ages out.

**Staleness tests inject a clock.** The rule is the pure function `scantest.CheckShelfLife(meta, now)`, tested on both sides of the deadline with a fixed `now` and a fixed `DBMetadata`. No test reads the fixture's real age to decide its behaviour; only `TestFixtureDBShelfLife` reads the real clock, because that is its job. A new test that needs an old or a new DB builds a `DBMetadata` and passes the time it wants.

### Scan tests run offline

`make test-offline` (CI job `offline`) runs the scan test packages and the release check (`internal/release`) with the network removed, so a hidden network dependency (a registry, a DB download, a DNS lookup) fails CI instead of passing on a runner that happens to be online. For each entry of `OFFLINE_PKGS` in the Makefile it builds the package as a static test binary on the host (`CGO_ENABLED=0 go test -c`, because compiling needs the module cache), then runs it in `docker run --network none --read-only` as uid 65532 on an empty image made locally with `docker import` (no pull), with `TIERPLAN_EXPECT_OFFLINE=1`. There is no `-race` in this step (the race detector needs cgo); `make test-go` runs the same packages with it. Docker is used rather than `unshare -n` because unprivileged user namespaces are refused on hosts with AppArmor's restriction on, and every runner has the Docker that `make ci-preflight` checks.

**Adding a package.** Append a `module:package` pair to `OFFLINE_PKGS`, for example `agent:./internal/scan`. The module is the directory of its `go.mod` (`.` for the server). An empty list, a malformed pair or a package with no test files fails the target. The target requires the probe below to pass in every binary it runs, so the new package's tests must contain `TestNetworkIsBlocked` too: copy it from `proto/scantest/offline_test.go` (it needs only the standard library and `proto/testsupport`).

**The probe.** `TestNetworkIsBlocked` (`proto/scantest/offline_test.go`) skips unless `TIERPLAN_EXPECT_OFFLINE=1`. Under it, a TCP dial to `1.1.1.1:443` and a lookup of `example.com` must both fail, and only a loopback interface may be up. The target fails a package whose output lacks `--- PASS: TestNetworkIsBlocked`, so the step cannot pass with the network silently present, and the probe cannot pass by skipping. Run on a machine with a network, `TIERPLAN_EXPECT_OFFLINE=1 go test ./scantest -run TestNetworkIsBlocked` (in `proto/`) fails: that is the check that the probe can fail.

**Real-scanner tests.** A test that runs the real Trivy runs it with `--network none` as well, the production scan profile (read-only root, `--cap-drop ALL`, no new privileges, uid 65532, memory and process limits), against the committed fixture DB. `TestRealScannerAgreesWithTheFakeOffline` (`internal/dockerx`, `make test-int`) does that inside a dind engine and checks that the real report, normalised, equals the fake's canned one, so the fake cannot drift from the scanner it stands in for. `TestScanFixtureLoadsWithItsIdentity` checks that `dockertest.LoadScanFixture` loads the fixture with `ImageLoad` (no pull, no registry) and that the engine saves it back with the same identity, on the classic and the containerd image store.

## Tests run over verified TLS

TierPlan serves HTTPS only, so no suite talks plain HTTP to it, and none turns certificate verification off:

- **The dev loop.** `make dev` serves the Go server and the Vite dev server over https. Vite's proxy verifies the Go server's own certificate (the mirror at `<data>/tls/server.crt`) as its only trust anchor. `make dev-tls-check` proves this with a client that verifies: the API answers through the proxy, a different certificate is refused, and there is no plain dev UI.
- **End to end.** `make e2e` runs Playwright through Caddy with both hops verified. Chromium trusts the harness proxy's certificate by SPKI pin only, and Caddy verifies TierPlan's own certificate. The agent golden path carries both TierPlan's pin and the proxy's pin in one `TIERPLAN_AGENT_PIN` list.
- **Docker smokes.** The smoke, image, upgrade, restore and proxy scripts call TierPlan (or the proxy in front of it) with `curl --cacert`, trusting the certificate the server presents, which TierPlan also writes to `/data/tls/server.crt`.
- **Go suites.** A test server uses the same certificate source as production, and the test client trusts only that server's `server.crt`. A plain connection is closed with no answer, and the tests assert that.

**The insecure-TLS gate.** `scripts/insecure-tls-check.sh` (part of `make lint`) fails on any switch that turns verification off. In Go the one reviewed file allowed to name Go's skip-verification setting is `agent/internal/connect/tls.go`, where it is replaced by a check. The gate also scans `e2e/`, `scripts/` and `docs/proxy/`, and the Vite configs (`web/vite*.ts`), for the Playwright, Node, Caddy, Traefik, nginx and curl spellings of "do not verify". A new test helper trusts a pinned certificate or a generated CA instead.

## The real-certificate HTTPS UAT

`make uat-https` runs the real-certificate UAT that the release checklist's ingress item describes, as one command: a labelled stack and TierPlan's own route, each served with a Let's Encrypt production certificate that a client verifying the chain accepts. Pebble and the fake DNS provider prove the code. Only a real order proves the account, the zone and the chain, so run it for the release UAT, and again after a change to certificates or ingress.

What it does, in order:

1. Checks the Cloudflare token (one call to the token verify endpoint). It prints only the HTTP status, the token's `status` and its `expires_on`, and stops before it builds anything when the token is not active or lapses within `UAT_MIN_TOKEN_HOURS`.
2. Builds the server, agent and ingress images from HEAD (`make e2e-image agent-image ingress-image`).
3. Starts a throwaway swarm: one privileged `docker:29-dind` container named `tp-uat-https` and labelled `tierplan.uat-https=true`, with the images loaded into it. It installs TierPlan from the stack file in [install-in-swarm.md](install-in-swarm.md), completes setup, adds the swarm and its agent, and switches ingress on. Every call to TierPlan uses `curl --cacert` on TierPlan's own generated certificate, read from its data volume. Nothing turns verification off.
4. Registers `UAT_DOMAIN` with the production issuer and the token, accepts Let's Encrypt's terms of service for the throwaway install, deploys a one-service stack labelled `${UAT_PREFIX}-app.${UAT_DOMAIN}`, and waits for its one order.
5. Checks what is served: `curl --resolve <host>:443:<address>` without `-k`, against the system roots, must answer 200, and `openssl s_client` must show an issuer that contains `Let's Encrypt` and not `STAGING`.
6. Switches TierPlan's own route on for `${UAT_PREFIX}-self.${UAT_DOMAIN}`, adds the `tierplan-self` lines, deploys again, waits for the route to serve and runs the same checks on it.
7. Measures the self route's restart window. It restarts TierPlan's task and records, in `restart-window.txt`, the milliseconds from TierPlan passing its own health check to the first 200 through the route (0 when the route never stopped answering).
8. Scans the evidence directory for the token (below) and tears everything down.

**Modes.** `make uat-https` or `scripts/uat-https.sh run` is the real run. `scripts/uat-https.sh rehearse` runs steps 2 and 3, deploys an unlabelled stack through the API, checks that the proxy answers on port 443 and measures a restart window on TierPlan's own port, then tears down. It makes no Cloudflare call, so it cannot register a domain, and a stack with a route label is refused without one: the rehearsal proves that refusal (`ingress_refused`) and nothing past it. `scripts/uat-https.sh down` tears the throwaway host down the same way a run does.

**Variables.** All are optional.

| Variable | Default | Meaning |
|---|---|---|
| `UAT_CF_TOKEN_FILE` | `tokens/cf` | The Cloudflare token file, needing Zone:DNS:Edit and Zone:Zone:Read for the domain. A path inside the work tree is refused unless git ignores it. |
| `UAT_DOMAIN` | `homelab.org.uk` | The registered domain the hostnames sit under. |
| `UAT_PREFIX` | `uat36` | The hostnames are `${UAT_PREFIX}-app.${UAT_DOMAIN}` and `${UAT_PREFIX}-self.${UAT_DOMAIN}`. |
| `UAT_LEDGER` | `.devdata/uat-https-orders.ledger` | The order ledger (below): one hostname per line, with `#` comment lines allowed. It sits outside the evidence directory and the throwaway host. |
| `UAT_EVIDENCE` | `.devdata/uat-https` | Where the evidence goes: `steps.txt` (one line per step), the issuer lines, the served pages, the restart probe log and `restart-window.txt`. |
| `UAT_MIN_TOKEN_HOURS` | `48` | The run stops before it builds when the token lapses sooner. |
| `UAT_PORT` | `7536` | The loopback port TierPlan's 7480 is published on. |
| `UAT_KEEP` | unset | Set to `1` to keep the host up after a successful run, for further checks. |
| `UAT_MAX_FAILED_ATTEMPTS` | `2` | How many failed attempts in a row end a hostname's order. |
| `UAT_ORDER_DEADLINE` | `900` | Seconds to wait for one hostname's certificate. |
| `UAT_SKIP_BUILD` | unset | Set to `1` to reuse the images of an earlier run. For debugging the script only. |
| `UAT_ISSUER` | `production` | `staging` orders from Let's Encrypt's staging directory instead, to diagnose a failed run without touching the production limits. TierPlan never serves a staging certificate, so the run ends for each hostname when its DNS is proven (`dns_proven_on_staging`): no served check and no restart window. It keeps the certificate rows and TierPlan's log for the own route as `failure-self-staging-*` files. A staging run never counts for the checklist. |

**Exit codes.** 0 passed. 1 a step failed. 2 a missing tool or a leftover host (run `down`). 3 a guard refused and nothing was built: the token is not usable, or a hostname is already in the order ledger. 4 a production order failed: `UAT_MAX_FAILED_ATTEMPTS` attempts in a row failed, or no certificate came within `UAT_ORDER_DEADLINE`. A single failed attempt is not the end of an order: TierPlan's issuance governor retries it on Let's Encrypt's schedule (after 1 minute, then 10), and those retries belong to the same order, so the run keeps each failure's evidence as `failure-<app|self>-attempt<N>-*` files and waits. 5 the evidence holds the token or a token-shaped name.

**One order per hostname, never repeated.** The run orders one production certificate for each of its two hostnames and never tries one again. When an order fails, the script withdraws that hostname at once (it removes the labelled stack, or switches the own route off), so that TierPlan's issuance governor cannot try it again, records `order failed: <host>` and exits 4. Rerunning with the same `UAT_PREFIX` would order the same names again, and Let's Encrypt allows 5 certificates for one exact set of names in 7 days (50 per registered domain), so use a new `UAT_PREFIX` after a failure.

**The order ledger.** The throwaway host, and with it TierPlan's own issuance governor, is destroyed at the end of every run, so the script keeps its own memory of what it has ordered: `.devdata/uat-https-orders.ledger` (override with `UAT_LEDGER`), one hostname per line, gitignored with the rest of `.devdata`. A production run reads it before it builds anything and stops with exit 3 when either of its two hostnames is in it, naming the hostname. It writes each hostname to the ledger just before that hostname's order is made (the labelled stack's deploy, and the own-route switch-on), whether or not the order then succeeds, so a failed order stays on record. Take a new `UAT_PREFIX` for every run that ordered. A staging run (`UAT_ISSUER=staging`) neither reads nor writes the ledger. A hostname whose order was made some other way (by hand, or on another machine) can be added to the file by hand, and a line can be removed once its seven-day window has passed and the order is known not to count. The helpers `ledger-ok` and `ledger-claim` are the same checks as plain functions. Before it withdraws the hostname, the run keeps what the teardown would remove: the certificate rows, the budget, the ingress status and the tail of TierPlan's log, as `failure-<app|self>-*` files in the evidence directory.

**The token stays in its file.** It goes into a process-substituted header, never onto a command line, into a log or into the evidence, and the script never traces its own commands. The one place it is sent to TierPlan, the domain registration, passes it on standard input. The run ends with a scan of the evidence directory: it lists the file names (never contents) of any file that holds the token and any file name with a 40-character token-shaped string, and exits 5 on a hit.

**What it leaves behind.** Nothing, unless `UAT_KEEP=1` on a successful run. The stacks and the domain are removed through the API first, so TierPlan withdraws its own records, then the container and its volumes are removed. The persistent dev swarm's `tierplan-dev-*` containers are never touched, and the evidence records them before and after.

The helpers `token-ok`, `token-path-ok`, `scan-names`, `window-of`, `ledger-ok`, `ledger-claim`, `attempt-failed` and `order-failed` are plain functions of their arguments with no network, and `make test-scripts` proves each of them in both directions.

## The swarm suite

Each swarm test needs a real swarm of dind nodes, and starting one costs about half of a test's time. The tests that leave the swarm itself as they found it (they make and remove their own services, secrets, configs, networks and volumes, and install and remove agents) take turns on one swarm of three managers and a worker: they are cases in `sharedSwarmCases`, run as subtests of `TestSwarmShared` (`internal/agents/swarm_shared_test.go`). Each case still gets its own TierPlan and agent environment. After each case `dockertest.Swarm.Reset` removes everything a test can leave (services, secrets, configs, networks, volumes, containers, images, node labels, the test registry's files and sign-in) and checks the swarm against the baseline recorded when it started; a swarm that fails the check is removed and a new one started, and the log says so.

- A test that stops, removes, demotes or promotes a node, makes a node leave, or needs another shape stays a `TestSwarm…` function with a swarm of its own. Two swarms never exist at once.
- The cases run in a shuffled order that follows `-shuffle`; the log names the seed, and `TIERPLAN_SWARM_SHARED_SEED=<seed>` replays it. Run one case with `-run 'TestSwarmShared/Networks$'`.
- A case that leaves something `Reset` does not know about makes the next case start a fresh swarm: that is safe but slow, so teach `Reset` about it.

### Shards

One swarm leg took 62 to 78 CI minutes against an 80-minute `go test` limit, so the suite is split into shards, each with its own limit and its own JSON file:

- The suite is split by top-level test name into `shared` (`TestSwarmShared` alone, whose subtests share one swarm and are never split) and `rest` (every other swarm-tagged test). `scripts/swarm-shards.sh` is the one definition: `names` lists the shards, `flags SHARD` prints the `go test` flag that selects one, and `check` is the guard. `rest` is the complement of the explicit shards, so a new swarm test runs in `rest` unless a shard pattern claims it.
- `make test-swarm SWARM_SHARD=shared` or `SWARM_SHARD=rest` runs one shard and writes `.devdata/test/swarm-SHARD.json`. With no `SWARM_SHARD` the whole suite runs and writes `swarm.json`, as before.
- `make lint` runs `scripts/swarm-shards.sh check`. It fails on a swarm test in no shard or in two, on a shard that selects nothing, and on CI jobs whose shards differ from the script's, that miss a shard on an engine, that do not pass `SWARM_SHARD=${{ matrix.shard }}`, or that could run two swarm legs on one physical host.
- CI runs two jobs. `swarm` runs `shared` on Engine 24 (`bp-a`) and Engine 29 (`bp-b`) at the same time. `swarm-rest`, which needs `swarm`, then runs `rest` on the same two VMs. `bp-a` shares a physical host with `bp-c`, and `bp-b` with `bp-d`, so this puts one swarm leg on each host at a time. The aim is headroom against each limit, not a shorter run: the total wall time is about what one leg took before. Both jobs keep `go test -timeout 80m` and a 90-minute job limit.
- `swarm-rest` runs even when `swarm` failed, so both shards report. A run that is cancelled stops it, and a docs-only change skips it.
- Each leg uploads its JSON on every outcome as `go-test-json-swarm-ENGINE-SHARD` (kept 7 days), so `scripts/test-timings.sh` over those files gives each leg's time.
- A release needs both shards green on both engines (see [release-checklist.md](release-checklist.md)).
- On Engine 29, alone on one 4-core build machine (2026-12-31), `make test-swarm SWARM_SHARD=shared` took 47 minutes of `go test` and `SWARM_SHARD=rest` 51 minutes, of the 80 that each may take; with the image builds the two targets took 50 and 52 minutes.

### The network and address-space cases

Phase 10 adds four cases to `sharedSwarmCases`, so they share the one swarm and each gets its own TierPlan:

- `TestSwarmShared/AddressSpacePools` checks the numbers of a real swarm through the Address space route: the pool (`10.0.0.0/8` at `/24`, capacity 65,536, measured and not estimated), ingress counted once, and each overlay's used and capacity. A test-only reader clock (`WithAddressSpaceClock`, `servertest.Options.AddressSpaceClock`) lets the case move the 5-second cache without sleeping.
- `TestSwarmShared/HostRoutes` installs the agent on the swarm with the command TierPlan generates, which mounts nothing of `/proc`, turns the route check on with the command the picker shows (from a service that has another mount at `/host/route`, which the command removes), and reads a node's routes back through the tunnel. It proves that a swarm service accepts a read-only bind mount of the directory `/proc/1/net`.
- `TestSwarmShared/OrphanMatrix` judges real networks on the swarm with the reader's clock a day and an hour on, so none is held back by the grace period (`sharedCaseOptions` gives the case its own server options). The list must hold a labelled overlay whose stack is gone and an unlabelled unused one, and must not hold the ones that look idle and are not: an overlay a service scaled to zero names, an overlay only a service's previous spec names, and an attachable overlay a standalone container on the worker uses. Deleting the orphan saves its inspect to the audit log first; deleting the previous-spec overlay is refused as in use again and nothing reaches the engine.
- `TestSwarmShared/SubnetOverlap` holds the rule of UAT gap G-10-8 against a real swarm: an overlay over an overlay is refused `subnet_overlap_swarm` with `createAnyway` on the network route and on service create with a staged network, with nothing left on any manager; a worker bridge over the overlay is created anyway and a second bridge on the same subnet is `subnet_refused`; `dockerx.NetworkCreateAllocated` reports an overlapping overlay not allocated and removed and a free one allocated; and a stack whose network overlaps the overlay fails its networks step with `network_not_allocated` and leaves no network or service. It uses subnets of `10.231.0.0/16` to `10.234.0.0/16` and runs on Engine 29 and Engine 24.

Run them on their own with `go test -tags=swarm ./internal/agents/ -run 'TestSwarmShared/(HostRoutes|AddressSpacePools|OrphanMatrix|SubnetOverlap)' -count=1 -timeout 80m`.

**The Engine 24 run.** `TIERPLAN_TEST_ENGINE=24` starts the swarm on Docker Engine 24 instead of the default 29. Run `TIERPLAN_TEST_ENGINE=24 go test -tags=swarm ./internal/agents/ -run 'TestSwarmShared/AddressSpacePools' -count=1 -timeout 80m` to see what an older engine gives: the pool figures are still computed, and an overlay's address counts read *Not measured*, because only Engine 29 reports them. Run `TIERPLAN_TEST_ENGINE=24 go test -tags=swarm ./internal/agents/ -run 'TestSwarmShared/SubnetOverlap$' -count=1 -timeout 80m` as well: the override rule and the read-back hold on both ends. All of these runs belong to the phase gate.

### The janitor case

Phase 11 adds `TestSwarmShared/Janitor` to the same swarm. A service of two replicas whose task exits at once and restarts after two seconds leaves exited task containers on the nodes, a second one carries the container label `tierplan.keep=true`, and an overlay labelled with a stack that does not exist is an orphan. With the janitor's clock and the address-space reader's clock 48 hours on (`sharedCaseOptions`), the case checks that:

- the containers carry the swarm labels the planner groups by (`com.docker.swarm.service.id`, `service.name`, `task.id` and `task.name`), and that the preview lists exactly the containers beyond the newest two of each slot, as the engines themselves hold them, on the node each is on;
- the labelled service's containers are protected, and the orphan overlay is removable;
- Clean now removes exactly those and nothing else, and the network is saved (`network.inspect_saved`) before it is removed (`network.removed`, source janitor);
- the task history limit reads as Docker's 5 through a manager's agent, is set to 7 through the agent's swarm update route, reads back as 7 and is put back, because the shared swarm's reset does not restore the cluster spec.

Run it with `go test -tags=swarm ./internal/agents/ -run 'TestSwarmShared/Janitor$' -count=1 -timeout 80m`, and again with `TIERPLAN_TEST_ENGINE=24`: the labels and the spec round trip hold on both.

Two integration-tagged tests prove the standalone half on real engines (`make test-int` runs them with the rest):

- `TestSmallSubnetHashStableOnARealEngine` (`internal/stackops`) deploys a standalone stack with small subnets on at `/26`, then deploys it again with the setting off, with a service changed and rolled back, and checks the network keeps its ID and subnet: the Compose engine stamps a hash of the whole network on it, so sending a different subnet would recreate it under its running containers. A stack deployed before the setting was turned on also keeps its network when it is deployed again with the setting on.
- `TestStandaloneAgentReportsHostNet` (`internal/agents`) installs a standalone agent with the generated command, which mounts nothing of `/proc`, and checks its `hostNet` fact is `unmounted`; recreates it with the command that turns the route check on and checks `ok` and that its routes come back through the server; then recreates it without the mount and the variable and checks `unmounted` again.

The Docker Hub `toomanyrequests` failure can appear in these runs. It is the registry's limit and not a defect; run the step again.

`make test-int` as a whole took 2750 s on Engine 24 and 3660 s on Engine 29 (2026-12-31, two 4-core build machines of unlike speed, one run on each). The longest package is `internal/ingressdeploy`, 44 and 54 minutes of the 70 that its test binary may take.

## The self-update runs

TierPlan's update of itself is tried on throwaway engines: each is one privileged `docker:NN-dind` container that a script starts and removes, and every call goes into it. The exceptions are the run of the four install shapes and [the rollout run](#the-rollout-run), which need the dev swarm. The images are builds of this tree. No run is part of CI; [the release checklist](release-checklist.md) asks for the first two.

- **`make self-update-smoke`** (`scripts/self-update-smoke.sh`) puts an old server with settings of a person's own on the engine and runs the update in the good ways and the bad ones: a new version that migrates and ends, never gets ready, turns unhealthy or is slow, and a helper or a whole engine killed after a step. `SELF_UPDATE_ENGINES` (default `29`; `24` to `29` and `29-userns`) and `SELF_UPDATE_SCENARIOS` (default `good`, `all` for every one) say what runs. All 17 scenarios take about 16 minutes on one engine. No registry is used. It needs Docker with buildx, pnpm, curl, jq, openssl and python3. To start from a published release instead of the old server built here, pull it and set `SELF_UPDATE_OLD_IMAGE`, with `SELF_UPDATE_OLD_VERSION` and `SELF_UPDATE_NEW_VERSION` as the two versions call themselves; a published release can run every scenario but those that kill.
- **`make self-update-route-smoke`** (`scripts/self-update-route-smoke.sh`) updates through the API as a browser does: it downloads the new release from a registry inside the engine, starts it with the password, and then takes a second release that fails. It takes about 5 minutes after the build. It also needs the image `registry:2`, which is pulled when the host lacks it.
- **`make self-update-reboot`** (`scripts/self-update-reboot.sh`) does the same update on a virtual machine that loses its power in the middle of it: Debian 13 with Docker Engine 29 from Docker's packages, run by QEMU in a container, so nothing is installed on the host. `TIERPLAN_REBOOT_AT` names the stages, by default all eight: `stopped`, `renamed`, `created`, `started` and `soak` of a good update, `new_removed`, `db_restored` and `old_started` of a failing one. For each it kills QEMU and the server of its disk, starts them again and looks for one TierPlan in a good state. The disk has a write-back cache that dies with it, so everything the machine had not flushed is lost, as when the plug is pulled; the script first proves that on a file of its own. A disk that keeps only some of the unflushed writes is not simulated. All stages take about 15 minutes after the build. It needs `/dev/kvm`, about 2.5 GB of memory, 10 GB of disk and `ssh`, and says so and fails where there is no `/dev/kvm`. It fetches Debian's cloud image, checked against its published checksum, and Docker's packages; the machine itself reaches nothing outside itself. Run it after a change to the helper's steps, its resume or its files.
- **`make self-update-shapes-smoke`** (`scripts/self-update-shapes-smoke.sh`) updates all four install shapes on the dev swarm, one after another on the first manager: `docker run`, a compose project in a folder with a space in its name, a swarm service made by hand and the stack of [install-in-swarm.md](install-in-swarm.md) with one more service. Each is updated and then rolled back from a release that fails. For compose and the stack the warning of a file that names an older version is shown and cleared with the commands of the page. For all but `docker run` the helper is taken away in the middle of a failing update, and the way back by hand of [upgrade.md](upgrade.md#go-back-by-hand-on-a-swarm) is run as the page writes it. It needs the dev swarm (`scripts/dev-swarm.sh up`), Docker with buildx, pnpm, curl, jq, openssl, python3 and the images `registry:2`, `alpine:latest` and `docker:29-dind`. On the first manager a registry answers as `ghcr.io` and the script writes that name's certificate authority there; port 7480 and 443 of that node have to be free. It changes nothing else of the dev swarm and compares it before and after. `SHAPES` names the shapes to run, by default all four. All four take about 10 minutes after the build. It is not part of CI, and it holds the lock of `make install-shape-smoke`. Run it after a change to the helper, to a shape's switch or way back, or to the pages of the way back by hand.
- **The tests on a throwaway swarm** (`internal/agents`, build tag `swarm`) update TierPlan in a swarm of one node that the test makes and removes: `TestServerSelfUpdate` a stack that is updated and one that fails after its migration, a service made by hand, and an engine that is restarted during the watch; `TestServerSelfUpdateCompose` a compose project that is updated, one set to the exact line and one that fails. Both need the three server images of `make self-update-test-images` and the agent image of `make agent-image`, and both are in the `rest` shard: `make test-swarm SWARM_SHARD=rest` builds the images first. Alone, after `make self-update-test-images agent-image`: `go test -tags=swarm ./internal/agents/ -run '^TestServerSelfUpdate' -count=1 -timeout 30m`, 6 to 11 minutes by the machine, and again with `TIERPLAN_TEST_ENGINE=24`.

The first two contact no public registry but for the engine's image and `registry:2`. The old and the failing servers are built with the build tag `selfupdatetest`, which lets a test build stop after a step, fail on purpose and take its releases from a file. No published binary has it: goreleaser runs `scripts/release-tags-check.sh` in a post-build hook on every binary of every platform, so a release or an `:edge` build that holds it stops before anything is signed or pushed, and `make scanner-context` runs it on the scanner's two binaries.

The tests of what only a test build does (the faults, and the releases read from a file) are built with the tag alone. `make test-selfupdate` runs them, and `make test-go`, so CI's `test` job, runs them too; `scripts/tagged-packages.sh` lists their packages and names, so a new one is picked up by itself. `make lint` lints with the tag, and lints `internal/selfupdate/faults` and `internal/server` once more without it, which is the code that ships.

The update helper's tests that cut a run off at each of its places (`internal/selfupdate/helper`) cost much CPU, and many times more under the race detector. Under `-race` they take only some of the places, about one in four (`stride_race_test.go`), and `make test-go` then runs the package once more without the detector, where every place is taken. After a change of the helper run `go test ./internal/selfupdate/helper -count=1` too: a run with `-race` alone leaves most places untried.

The pages of an update are tried apart from these, by the `self-update` project of `make e2e`, which runs in CI: it walks the button, the dialog, the waiting screen, the banner, Last update and the bell at 375 px, then the whole way for a good and a rolled back update with a second page beside it. The browser answers every request of an update itself, so no update runs, and the endings other than those two are drawn from made-up data only. `self-update-shapes.spec.ts` does the same at 375 px for what each install that can be updated shows its own way (`docker run`, compose, a swarm stack and a swarm service: the checks, the dialog, the file section and its bell entry, Last update of a service and the late words), with names of 255 characters; the project takes every spec whose name begins with `self-update`.

## The rollout run

`make rollout-smoke` (`scripts/rollout-smoke.sh`) is the update of everything that follows an update of TierPlan, on a real swarm and a real standalone host. The server runs on the first manager of a dev swarm, the swarm is one environment with ingress and a virtual IP, and a throwaway engine with an agent and a proxy is the second. One install is updated up to four times in a row, one click each. It is not part of CI; run it before a release and after a change to the order of a rollout, its gate, its limits or what rolls back. Install nothing else of TierPlan on that swarm while it runs: it refuses to start beside another agent or proxy, but at its end it removes every service, network and secret of TierPlan's that has come since.

| Scenario | From, to | What it shows | Took |
|---|---|---|---|
| `success` | v0.5.0 to v0.5.1 | The list names both environments, nothing is touched while the new server is on probation, then proxies one environment at a time, the virtual IP, the agents, with the server restarted once in the agent stage. Every image is the new one, a route answers through the virtual IP, the audit log and the bell have the rollout. | 6 min |
| `proxy` | v0.5.1 to v0.5.2, whose proxy never gets ready | It halts at the first environment, the proxies are back on the version before and answer, no agent was touched. A wrong password is refused. With the good image under the tag, Try again finishes it. | 19 min |
| `agent` | v0.5.2 to v0.5.3, whose agent never connects | Only the first node is changed, the service rolls back by itself. Skip and continue finishes the rest, and the skipped agents stay on their version over two more rounds of the loop. | 9 min |
| `end` | v0.5.3 to v0.5.4 with the broken proxy again | It halts, the good image is put under the tag, End, and without a restart the loops bring every proxy and agent to v0.5.4, the skipped ones too. | 15 min |

All four took 51 minutes after the build of the images, most of it waiting for the swarm to give a broken proxy up, which is about 13 minutes each time, so give the run an hour. `ROLLOUT_SCENARIOS` takes scenarios from the front of that list, by default all four, since each needs what the ones before it left: `ROLLOUT_SCENARIOS=success make rollout-smoke`. The last line is `ROLLOUT PASS` or `ROLLOUT FAIL`, each passed scenario has its line `PASS scenario NAME`, and `NOTE:` lines carry the times, among them how long each part of a rollout took, which is what the limits in `internal/rollout/limits.go` are held to. `ROLLOUT_LOG_DIR` keeps the logs of a scenario that failed.

It needs a dev swarm (`scripts/dev-swarm.sh up`), Docker with buildx, pnpm, curl, jq, openssl and the images `registry:2`, `nginx:alpine` and `docker:29-dind`. A swarm of your own that holds agents of yours stays as it is: give the run a second one, with another name and another subnet for both commands, and take it down after:

```sh
export DEV_SWARM_PREFIX=tierplan-run DEV_SWARM_SUBNET=172.31.251.0/24
scripts/dev-swarm.sh up
make rollout-smoke
scripts/dev-swarm.sh down
```

It refuses to start, names what is in the way and changes nothing, when a node is not there or not running, or the swarm holds a TierPlan agent, proxy or keepalived, their volumes, networks or secrets, a published port 80, 443, 7480 or 7483, images of TierPlan 0.5, another address for `ghcr.io`, or one of the addresses it needs that is taken. It holds the lock of `make self-update-shapes-smoke` and `make install-shape-smoke`. What it makes it removes, also after an interrupt, and it compares the swarm before and after.

## The git fixtures

The git tests use a real git server, never a stand-in, and a real mirror on disk. `internal/gitx/gittest` builds them:

- `gittest.NewRepo` makes a bare repository and a working tree. `Commit`, `CommitMany`, `Orphan`, `Branch`, `Tag`,
  `Ref`, `DeleteRef`, `Symlink` and `Submodule` make the history and the hostile content a test needs, with fixed dates so
  commit IDs are stable.
- `gittest.NewHTTPServer` serves one repository over smart HTTP with `git-http-backend`, optionally over TLS with a
  certificate the test trusts through its `CAPEM`, with basic auth, and with the server-side switch for asking a commit by
  its ID. `Requests` counts the ref advertisements, which the tests of polling and deduplication assert on.
- `gittest.NewSSHServer` serves a repository over SSH in the test process, with a host key `RotateHostKey` can change, to
  test trust on first use and a changed key.

**`git` and `git-http-backend` must be installed**, on a developer machine and on the runners. A fixture **fails the test**
when either is missing, never skips it, because a skipped test would pass the git code unchecked.
`scripts/ci-preflight.sh`, the first step of every Docker-heavy CI job, fails the job with the missing tool named before
any test runs. `git-http-backend` lives in the directory `git --exec-path` prints; the `git` package of Debian and Ubuntu includes it.

The git tests follow the rest of this page: time is a clock the test moves (the poller, the mirror sweep and the webhook
limiters all take one), a wait is a channel the code under test signals, and nothing sleeps.

## Quarantine

Quarantine is a last resort, not a parking lot. Use it only when a failing test cannot be fixed in the change that found it.

A quarantined test calls `testsupport.Quarantine(t, "<date> <tracking reference and reason>")` as its first line. The reason must start with the date in `YYYY-MM-DD` form and a space, and the helper rejects anything else. A quarantined test:

- is skipped in pull request CI;
- runs in `make test-stress` (`TIERPLAN_RUN_QUARANTINED=1` turns the skip off), so a stress run by hand tells you whether it has become stable;
- is listed in the table below, with the same date and a reason. `scripts/quarantine-check.sh` (part of `make lint`) fails when a call site and a table row disagree, in either direction;
- must be fixed or deleted before the next phase of the project ships. A phase does not exit with a quarantined test, and `scripts/quarantine-check.sh --none` is the check for that.

Add the row in the same change as the call, and remove both together.

## Quarantined tests

| Test | Package | Since | Reason |
|------|---------|-------|--------|

No test is quarantined.

## Reproducing a failure

Every failure names the package and test, and prints the shuffle seed. The failing-test summary at the end of a CI log and in the job summary lists both. Order dependence is the common cause of a failure that does not repeat, so reproduce it with the same seed.

Go: take the seed from the package's `-test.shuffle <seed>` line (the summary shows it as "shuffle seed N") and run

```sh
go test ./internal/<pkg> -run '^TestName$' -shuffle=<seed> -count=1 -race
```

Drop `-run` to replay the whole package in the order that failed, since an order failure usually needs the other tests that ran before it. Add `-count=20` for a failure that depends on timing rather than order, and run it under `scripts/with-load.sh` to match a busy runner.

Web: the seed is printed at the start of the run (`test-web: seed N`) and named in the summary.

```sh
make test-web WEB_SEED=<seed>
```

## No retries

There are none, anywhere. No test, job or step reruns itself, `gotestsum` is never given a rerun option, Playwright's `retries` is 0, and a network call in a script does not retry silently. `scripts/no-retries-check.sh` (part of `make lint`) fails on a retry option.

Do not rerun a failed CI job to get a green tick. A test that fails once is a defect to find, and a rerun that passes hides it until it fails again on someone else's change. The only reruns are the ones that measure: running a green commit in full again to see whether it stays green.

## Stress runs

`make test-stress STRESS_SHARD=<shard>` runs the stability bar over one of four shards of the Go suite and the web suite (`api`, `core`, `rest`, `agent-web`), including quarantined tests. No workflow runs it: the scheduled nightly stress workflow was removed on 2026-10-18, because five green CI runs of one commit cover the Docker-backed jobs and the per-package load runs cover the rest, and the runners' time is better spent elsewhere. Run a shard by hand before a release, or when chasing a flake; `make test-summary` then lists each failing test with how often it failed ("failed 2/20") and the seed.

A shard runs inside one time budget, `STRESS_BUDGET` in the Makefile (330 minutes): every go test pass and every web run gets the time left in it as its `-timeout`, and a pass that finds no time left fails the shard instead of being skipped. `scripts/stress.sh` refuses a `-timeout` of its own, because the budget governs. A shard also fails, naming the module, when `go list` fails or lists nothing, and it removes the previous run's `stress-web-*` results before the web runs, so a green shard means every package ran this time. If a workflow ever runs a shard again, its job must allow 10 minutes or more above the budget, which `scripts/timeouts-check.sh` checks.

The runners share their Docker daemons, so CI runs one at a time across every branch (one concurrency group). GitHub keeps one running and one pending run per group, and a newer pending run replaces an older one. A run that has already started is never cancelled.

A pending push-to-main run can be displaced the same way, by a later pull request run. This is accepted: it is the price of one run at a time on the shared Docker daemons. After merging, check that main's head commit has a run that was not cancelled:

```bash
gh run list --workflow CI --branch main --limit 1 --json headSha,conclusion
```

The `headSha` must be main's head commit and the `conclusion` must not be `cancelled`. If it is, start that run again with `gh run rerun <id>`. (This is a rerun that measures a commit that never ran, not a rerun of a failure; see "No retries".)

If main's head commit changed only documentation, its run skipped the suite and `edge` by design (see "Changes that touch only documentation"), so check the run of the last commit before it that changed code. `scripts/ci-changes.sh <sha>~1 <sha>` says which commits changed code.

## Changes that touch only documentation

A change to prose does not need the full suite, which takes about 2.5 hours and about 10 runner-hours. So CI starts with a `changes` job that runs `scripts/ci-changes.sh` over the change set: a pull request from where it left main (`base...head`, so a main that moved on does not count), a push to main from the previous main to the new one. It prints `code=false` when every changed path is prose, and `code=true` otherwise.

Prose is `*.md` under `docs/` (at any depth), images under `docs/` (png, jpg, jpeg, gif, svg, webp), and the top-level `README.md`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md` and `SECURITY.md`. There are two exceptions, each a page that a job outside `make docs-check` reads, so a change to either runs everything:

- `docs/reverse-proxy.md`: `scripts/proxy-smoke.sh` checks each line of `docs/proxy/*` against it, and the proxy-smoke job is skipped on this path.
- `docs/homepage.md`: `scripts/homepage-smoke.sh` takes the widget's YAML from it and runs that YAML in a real Homepage, and the smoke is a step of the e2e job, which is skipped on this path. The people who copy the page copy that YAML, so an edit that breaks it must not pass unseen.

A doc that a job outside `make docs-check` starts to read goes on that exception list in the same change, in `scripts/ci-changes.sh`, with a case in `scripts/test-scripts.sh`, here and in the comment at the top of `.github/workflows/ci.yml`. Anything else, including a `.md` file elsewhere and a non-markdown file under `docs/`, is code. A rename is judged by both of its paths.

On `code=false` only `changes`, `spdx`, `dco` (pull requests only) and `docs` run. Every other job is skipped, including `edge`, so a docs-only push to main publishes no `:edge` image: `edge` needs `changes` and its `if` requires `code == 'true'`, and GitHub skips a job whose needs were skipped. `main` has no required checks, so a skipped job blocks nothing.

The `docs` job runs `make docs-check`, which is exactly the checks that read prose:

- The Go tests named `TestDocs*`. `scripts/docs-check.sh` lists each module's packages with `go list`, keeps those whose directory holds a `func TestDocs` and runs `go test -run '^TestDocs'` on only those (today `cmd/tierplan`, `internal/acme`, `internal/api` and `internal/server`). A `TestDocs` test added to a new package is picked up with no edit. The target fails when it finds none, so it cannot pass empty. It does not run `-race`; the `test` job does, on every code change.
- The web tests named `*.docs.test.ts(x)`, through Vitest's file filter, which exits 1 when it matches no file.
- `scripts/quarantine-check.sh`, which reads this page.

`gen-check` is not part of it. Its prose inputs are `docs/permissions.md`, which `TestDocsCommittedPermissionFilesMatchTheGenerator` compares with the generator's output, and `docs/token-routes.md`, which `TestDocsTokenRoutesMatchTheRouter` compares with the router. The `docs` job runs both tests, so a hand edit of either page fails there too.

Expect about 5 to 10 minutes for a docs-only pull request: `changes` takes about a minute, and in parallel `docs` takes 3 to 6 minutes with a warm Go cache (up to about 10 on a cold one), with `spdx` and `dco` under a minute each.

**The naming rule.** A Go test that reads a file under `docs/` or `README.md` is named `TestDocs*`, and a web test that reads one is named `*.docs.test.ts(x)`. `scripts/docs-tests-check.sh` (part of `make lint`) fails on a Go test that reads docs, directly or through a helper of the same directory, and has another name, and on a web test file that reads a file and names `docs/` or `README.md` without the `.docs.test.` name. A test that another job already runs on a prose change can carry a `// docs-tests: <reason>` comment instead (above the func line or at its end in Go, anywhere in the file for web); the reason is required. The check is a parse of the test files, so it cannot see a method used as a helper, a path held in a variable, or a helper in another package: review those. `make test-scripts` proves it in both directions, with seeded fixtures and a real test renamed back. Adding a test is a code change, so `make lint` always runs on the change that would need the rule.

**When in doubt, everything runs.** An empty diff, an empty or all-zero base (the first push of a branch), a base or head that is not in the clone (after a force-push), a shallow clone, a failing `git diff` and a missing merge base all give `code=true`.

To see what CI decided, run `scripts/ci-changes.sh origin/main HEAD` (the reason is on stderr). To run the prose checks yourself, run `make docs-check`. After a docs-only merge, main's run shows only those four jobs; see "Stress runs" for how that changes the post-merge check.

## The documentation checks in the e2e job

Two checks of the documentation that need a real browser run in the e2e job, after `make e2e-copy` and `make e2e`, because the other runners have no Chromium. Neither is retried, and neither sleeps: each waits on a condition with a deadline.

- **`make homepage-smoke`** runs the widget block of `docs/homepage.md` in a real Homepage against a real TierPlan and reads the four values off the page in Chromium. It starts TierPlan (the `tierplan:e2e` image, which `make e2e` has just built; run `make e2e-image` first when it is not there) and Homepage on a private Docker network, once with no environments, once with one agent environment that never connected, and once with a revoked token, and prints one PASS or FAIL line per check. It needs Docker, curl, jq, Node and the Chromium of `e2e/` (the target installs that), and takes about 10 seconds with the images present. The Homepage image is pinned by version and digest in one place, the `HOMEPAGE_IMAGE` line of `scripts/homepage-smoke.sh`, and is pulled from `ghcr.io` the first time a machine runs it (about 400 MB). To move the pin, change the tag and the digest in that line and the version named in `docs/homepage.md` together (`TestDocsHomepageVersion` fails until they agree), then run `make homepage-smoke`. Everything it creates is named `tierplan-homepage-smoke-<run>` and carries `tierplan.ci.owner=$TIERPLAN_CI_OWNER` (`local-<pid>` when unset), so the e2e job's last always-run step, `make ci-clean`, removes what a cancelled run left, and only that. A run killed with SIGKILL cannot remove its own work directory under `$TMPDIR`; it holds the secrets of a TierPlan that no longer exists in files of mode 0600, so delete it by hand.
- **`make api-reference`** builds `build/api/tierplan-api-reference.html` and its licence notices from the committed `openapi.json`, with the build tool pinned in `tools/api-reference/` (pnpm, Node and jq are all it needs; the gen-check job runs it). **`make api-reference-browser`** builds the page and then opens it from disk in Chromium, uses it (search, open an operation, scroll to the end) and fails when the page asks any host for anything: a request to anything but a file, blob or data address, or a page error, is a failure. It needs no Docker. Run it with `E2E_BROWSER_ARGS=chromium` where `--with-deps` (the default, which uses `apt-get`) is not wanted. To update the pinned tool, change `@redocly/cli` in `tools/api-reference/package.json`, regenerate `tools/api-reference/pnpm-lock.yaml` with `pnpm install` there, run `make api-reference` and `make api-reference-browser`, and then, as the checks say: add any host the new page legitimately names as text to `tools/api-reference/allowed-hosts.txt`, and any licence banner that the build reports as without a notice to `tools/api-reference/extra-notices.txt`.

A change to `docs/homepage.md` runs both, because it is an exception of the classifier in "Changes that touch only documentation".

## Who may run code on the runners

`pull_request` workflows run on the self-hosted runners, which have Docker access, and Docker access is equivalent to root on the runner VM. The repository is public, so a pull request from an outside contributor must not run there until a maintainer has read it.

GitHub enforces this with a repository setting, not with anything in the workflow files: **Settings > Actions > General > Approval for running fork pull request workflows from contributors** is set to **Require approval for all external contributors**. Do not lower it. The weaker choices ask only for a contributor's first pull request. To check the setting:

```sh
gh api repos/ianglennon/tierplan/actions/permissions/fork-pr-contributor-approval
```

The answer must be `{"approval_policy":"all_external_contributors"}`.

Before you approve a run, read the whole diff, above all changes to `.github/`, the `Makefile`, `scripts/`, tests and dependencies: approving runs that code on the runner. Do not add a workflow that runs a pull request's code on `pull_request_target`, because those runs do not wait for approval.

## What CI tells you

- **The summary.** Every test job ends with the failing tests, the hung tests and the packages that did not build, by name, in the log and in the job summary. A test that ran several times and failed some shows "failed k/N". `make test-summary` produces the same list from the result files in `.devdata/test`.
- **Hangs.** The go test time of a job is always at least ten minutes below its `timeout-minutes`, so a hang ends in Go's goroutine dump naming the test instead of a silent kill. A make target that runs several go test passes in a row has one time budget, written as the literal `TEST_BUDGET=<N>m` in its recipe (`TEST_GO_BUDGET`, 120 minutes, for `make test-go`; `STRESS_BUDGET`, 330 minutes, for `make test-stress`), and each pass gets `-timeout <the time left in the budget>`, so the passes cannot add up past the job. `scripts/timeouts-check.sh` (part of `make lint`) reads the budget from `make -n`, adds up the budgets (or, without one, all the `-timeout` values) of the targets a job runs, and fails when the total is within ten minutes of the job's `timeout-minutes`. It also fails on a go test run in a shell loop with no budget, on a job that runs make targets but has no `timeout-minutes`, on a workflow in which it finds no job, and on `-timeout 0`. One limit: go test applies `-timeout` to each package's test binary, so in a pass over many packages a hang in a package that starts late can run past the budget by up to that package's own run. The ten minute margin and the job summary, which names a test that started and never ended as hung, cover that case.
- **The end-to-end run's budget.** Playwright's `globalTimeout` (20 minutes, in `e2e/playwright.config.ts`) and the e2e job's `timeout-minutes` (55, in `.github/workflows/ci.yml`) move together: the job covers the setup before Playwright starts plus the 20 minutes plus a margin, so a hang ends in Playwright's own report, and `scripts/timeouts-check.sh` checks the pair. The job's two steps outside Playwright, `make api-reference-browser` and `make homepage-smoke` (see "The documentation checks in the e2e job"), added about 20 seconds to a warm run and, on a VM that has never pulled the Homepage image, about 400 MB of pull; the limit was raised from 45 to 55 minutes for them, as a ceiling for the slowest runner and not as time the job is expected to use. The `stacks` project (two tests: a stack on the engine TierPlan manages and a stack with a secret file through a real agent) took about 30 seconds in a run of all 43 tests that took about 4 minutes of Playwright time, so neither figure moved. The `updates` project (two tests: a re-pushed tag shown as an update and applied with Update stack, then Skip, the Overview and search) added about 45 seconds, and a run of all 47 tests took about 6 minutes of Playwright time, so neither figure moved again. If the run ever nears 15 minutes, raise both together and write the new figures here. The `stacks` project needs a registry to pin images against, and the two engines have no route to a real one, so each runs a `registry:2` of its own on its loopback (the way the Go integration tests do), loaded from the machine running the suite and removed again at the end of the test. The `updates` project instead uses the `registry` service of the e2e compose file, which the server (for its HEAD checks, through an insecure registry credential) and both engines (through `--insecure-registry=registry:5000`) reach by name; its images are built and pushed from the agent host's engine, so a new build under a tag reaches the managed engine only by a pull. The server lets one caller check an environment once in 10 seconds, so the spec presses Check now again until the server's answer is a 200.
- **Artifacts.** A failing test job keeps its result JSON, and a failing end-to-end run keeps its Playwright report, as job artifacts for seven days. Every upload runs when the job fails or is cancelled, so a job ended by its timeout still leaves them.
- **No leftovers.** The Docker-backed smokes label everything they create with `tierplan.ci.owner`. `make ci-clean TIERPLAN_CI_OWNER=<owner>` removes the containers, networks and volumes with that label and nothing else, and every Docker job runs it at the end whether it passed or not. `make e2e-down` takes the fixed-name e2e stack down and succeeds when nothing is running. `make ci-preflight` prints Docker's disk use and fails naming the filesystem when less than `TIERPLAN_CI_MIN_FREE_GB` (default 20) gigabytes are free, so a full disk shows as itself instead of as a test failure.
- **The same commands.** CI runs thin wrappers over the make targets, so any failure reproduces locally with the same command.
