# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors

PKG := github.com/ianglennon/tierplan/internal/buildinfo

# The five Go modules: the server (the root), the agent, the ingress supervisor,
# the shared wire protocol they import and the scanner wrapper (Phase 30). Every Go gate
# (test, lint, tidy-check) loops over them, so a new module is covered the day it is added
# to this list.
GO_MODULES := . agent proto ingress scanner

# Set VERSION (and optionally COMMIT) for a release build, for example
#   make build VERSION=v0.1.0
# Without VERSION the binary reports "dev (<commit>)" from Go's VCS data.
LDFLAGS :=
ifneq ($(VERSION),)
LDFLAGS += -X $(PKG).Version=$(VERSION)
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null)
LDFLAGS += -X $(PKG).Commit=$(COMMIT)
endif
ifneq ($(SOURCE_URL),)
LDFLAGS += -X $(PKG).SourceURL=$(SOURCE_URL)
endif

.PHONY: web build gen gen-check tidy-check test test-go test-web test-stress test-recheck test-offline test-summary test-int test-swarm smoke dev dev-go dev-web dev-cert dev-tls-check dev-swarm dev-swarm-down spdx licences web-sbom api-reference api-reference-browser dco hooks test-selfupdate test-scripts docs-check lint-config lint actionlint release-check image image-smoke agent-image agent-release-images agent-image-smoke ingress-image ingress-release-images ingress-image-smoke keepalived-image keepalived-image-smoke scanner-context scanner-image scanner-image-multiarch scanner-image-smoke scanner-db-seed edge-context e2e e2e-down e2e-image e2e-copy homepage-smoke proxy-smoke upgrade-smoke restore-smoke install-shape-smoke manual-steps-smoke self-update-smoke self-update-route-smoke self-update-shapes-smoke rollout-smoke self-update-rebootself-update-test-images ci-clean ci-preflight uat-https

web:
	pnpm -C web install --frozen-lockfile
	pnpm -C web build
	touch web/dist/.gitkeep  # Vite empties outDir

# The web interface's SPDX SBOM (D-25, D-27): written by scripts/web-sbom.sh and checked as an
# exact name@version set against pnpm licenses. The file goes into the server archive and image
# (23-10), so it must exist before goreleaser, `make e2e-image` and `make edge-context` build the
# server image.
WEB_SBOM := build/sbom/tierplan-web.spdx.json

web-sbom:
	scripts/web-sbom.sh $(WEB_SBOM)

# The API reference: one self-contained page, build/api/tierplan-api-reference.html, made from the
# committed openapi.json by the pinned build tool in tools/api-reference/ (never part of the product's
# dependencies). Three callers: the CI job that runs gen-check, goreleaser's before hook and
# release-check. API_REFERENCE_VERSION is the version in the page title.
API_REFERENCE_VERSION ?= dev

api-reference:
	API_REFERENCE_VERSION=$(API_REFERENCE_VERSION) scripts/api-reference.sh

build: web
	CGO_ENABLED=0 go build -trimpath $(if $(LDFLAGS),-ldflags "$(LDFLAGS)") -o bin/tierplan ./cmd/tierplan

# sqlc runs through `go run` at a pinned version, so nothing is added to go.mod.
SQLC_VERSION := v1.31.1

gen:
	go run ./cmd/tierplan openapi > openapi.json
	go run ./cmd/tierplan permissions --format markdown > docs/permissions.md
	go test ./internal/server -run '^TestDocsTokenRoutesMatchTheRouter$$' -count=1 -args -update
	go run ./cmd/tierplan permissions --format typescript > web/src/api/permissions.gen.ts
	pnpm -C web exec openapi-typescript ../openapi.json -o src/api/schema.d.ts
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate
	node scripts/gen-notices.mjs

gen-check: gen tidy-check
	git diff --exit-code -- openapi.json web/src/api/schema.d.ts internal/store/sqlc web/public/third-party-notices.json docs/permissions.md docs/token-routes.md web/src/api/permissions.gen.ts

# go.mod and go.sum of every module must already be tidy: `go mod tidy -diff`
# prints what tidy would change and exits non-zero without touching the files.
tidy-check:
	@set -e; for m in $(GO_MODULES); do \
	  echo "tidy-check: $$m"; \
	  go -C $$m mod tidy -diff; \
	done

# D-21: every Go test target runs through gotestsum, so the end of the log lists
# each failing and each hung test with its package, and --jsonfile leaves the
# go test -json stream in $(TEST_RESULTS) for scripts/test-summary.sh. gotestsum
# runs through `go run` at a pinned version, so nothing is added to go.mod (the
# maintainer approved v1.13.0 at 06.1-01). Never add a retry option to it (D-15):
# a test that fails once is a defect, not noise.
GOTESTSUM_VERSION := v1.13.0
GOTESTSUM := go run gotest.tools/gotestsum@$(GOTESTSUM_VERSION)
TEST_RESULTS := .devdata/test

# The whole unit suite, as it always meant: the Go modules, then the web suite.
# CI runs the two as separate jobs (test and web), so the web minutes are off the
# Go unit job's critical path.
test: test-go test-web

# D-22: a hang must end in Go's goroutine dump, not in the job being killed. A target
# that runs several go test passes in a row therefore has ONE time budget, written
# as the literal TEST_BUDGET=<N>m in its recipe (so `make -n` shows it), and each
# pass gets -timeout <the time left in the budget>, so the passes cannot add up past
# the job's timeout-minutes. scripts/timeouts-check.sh reads the budget from
# `make -n` and keeps it 10 minutes below the job; it refuses a looped go test with
# no budget. TEST_GO_BUDGET is the budget of the test job (135 minutes). go test
# applies -timeout to each package's test binary, so see docs/testing.md for the
# per-binary caveat.
TEST_GO_BUDGET := 120m

# The tests that only a test build has, behind the build tag selfupdatetest: the faults the self-update
# runs rely on (internal/selfupdate/faults) and the releases read from a file. Only the packages with such
# tests run, and only those tests, both lists derived (scripts/tagged-packages.sh), so a new one is never
# missed. make test-go runs them with what is left of its budget, so CI's test job does. $(1) is go test's
# -timeout.
TAGGED_SELFUPDATE_TEST = pkgs="$$(scripts/tagged-packages.sh selfupdatetest)" && run="$$(scripts/tagged-packages.sh --run selfupdatetest)" && $(GOTESTSUM) --format pkgname --jsonfile $(CURDIR)/$(TEST_RESULTS)/go-selfupdatetest.json -- -tags=selfupdatetest -run "$$run" -race -count=1 -shuffle=on -timeout $(1) $$pkgs

test-selfupdate:
	@mkdir -p $(TEST_RESULTS); $(call TAGGED_SELFUPDATE_TEST,10m)

# The ingress no-new-privileges test (D-06) needs AllThreadsSyscall, which a cgo build refuses, and -race
# forces cgo, so under -race it skips. The step after the module loop runs that one test once with cgo off
# and fails unless it passes, so the hardening is proved by a unit test and not only by the image smoke.
# gotestsum cannot wrap `go -C dir test`, so each module runs from a subshell. A
# failing module does not stop the next one, so one red run reports them all. A
# module that finds no time left in the budget fails, it is never skipped quietly.
test-go:
	@TEST_BUDGET=$(TEST_GO_BUDGET); mkdir -p $(TEST_RESULTS); rm -f $(TEST_RESULTS)/go-*.json; rc=0; \
	end=$$(( $$(date +%s) + $${TEST_BUDGET%m} * 60 )); \
	for m in $(GO_MODULES); do \
	  name=$$(basename "$$(cd $$m && pwd)"); [ "$$m" = . ] && name=root; \
	  left=$$(( end - $$(date +%s) )); \
	  if [ "$$left" -le 0 ]; then echo "test-go: the $$TEST_BUDGET budget (TEST_GO_BUDGET) was used up before $$m" >&2; rc=1; continue; fi; \
	  echo "test-go: $$m ($${left}s left of the $$TEST_BUDGET budget)"; \
	  (cd $$m && $(GOTESTSUM) --format pkgname --jsonfile $(CURDIR)/$(TEST_RESULTS)/go-$$name.json -- ./... -race -count=1 -shuffle=on -timeout $${left}s) || rc=1; \
	done; \
	left=$$(( end - $$(date +%s) )); \
	if [ "$$left" -le 0 ]; then echo "test-go: the $$TEST_BUDGET budget (TEST_GO_BUDGET) was used up before the tests of a test build" >&2; rc=1; else \
	  echo "test-go: the tests behind the tag selfupdatetest ($${left}s left of the $$TEST_BUDGET budget)"; \
	  { $(call TAGGED_SELFUPDATE_TEST,$${left}s); } || rc=1; \
	fi; \
	left=$$(( end - $$(date +%s) )); \
	if [ "$$left" -le 0 ]; then echo "test-go: the $$TEST_BUDGET budget (TEST_GO_BUDGET) was used up before the whole crash matrix of the update helper" >&2; rc=1; else \
	  echo "test-go: the whole crash matrix of the update helper, without -race ($${left}s left of the $$TEST_BUDGET budget)"; \
	  $(GOTESTSUM) --format pkgname --jsonfile $(CURDIR)/$(TEST_RESULTS)/go-helper-matrix.json -- ./internal/selfupdate/helper -count=1 -shuffle=on -timeout $${left}s || rc=1; \
	fi; \
	left=$$(( end - $$(date +%s) )); \
	if [ "$$left" -le 0 ]; then echo "test-go: the $$TEST_BUDGET budget (TEST_GO_BUDGET) was used up before the ingress no-new-privileges test" >&2; rc=1; else \
	  echo "test-go: ingress no-new-privileges test, cgo off and without -race ($${left}s left of the $$TEST_BUDGET budget)"; \
	  out=$$(cd ingress && CGO_ENABLED=0 go test ./internal/traefikproc -run '^TestSetNoNewPrivs$$' -count=1 -v -timeout $${left}s 2>&1) || { printf '%s\n' "$$out"; rc=1; }; \
	  printf '%s\n' "$$out" | grep -q -e '--- PASS: TestSetNoNewPrivs ' || { echo "test-go: TestSetNoNewPrivs did not pass (it was skipped or did not run); the prctl must run for real once" >&2; printf '%s\n' "$$out" >&2; rc=1; }; \
	fi; \
	exit $$rc

# The web unit suite, shuffled with a printed seed: WEB_SEED=<n> reproduces a run
# (D-03, D-18). The seed is also left next to the JSON so test-summary can name
# it. In CI the github-actions reporter adds the failures as annotations.
test-web:
	@set -e; seed=$(if $(WEB_SEED),$(WEB_SEED),$$(date +%s)); \
	case "$$seed" in *[!0-9]*) echo "test-web: WEB_SEED must be a number, got $$seed" >&2; exit 1;; esac; \
	mkdir -p $(TEST_RESULTS); rm -f $(TEST_RESULTS)/web.json $(TEST_RESULTS)/web.seed; \
	echo "test-web: seed $$seed (reproduce with make test-web WEB_SEED=$$seed)"; \
	echo "$$seed" > $(TEST_RESULTS)/web.seed; \
	pnpm -C web exec vitest run --sequence.shuffle --sequence.seed=$$seed --reporter=default --reporter=json --outputFile.json=$(CURDIR)/$(TEST_RESULTS)/web.json $(if $(CI),--reporter=github-actions)

# The standing stability bars (D-01, D-02, D-03, D-16) for one share of the suite:
# STRESS_SHARD is api, core, rest or agent-web (scripts/stress.sh documents them).
# Each Go package set runs 20 shuffled -race runs, then once each at -cpu=1 and
# -cpu=4, with quarantined tests included (D-12); agent-web also runs ten shuffled
# Vitest runs. It is run by hand (no workflow runs it since the nightly was removed
# on 2026-10-18). STRESS_BUDGET is the one time budget of a shard (D-22, see
# TEST_GO_BUDGET): every go test pass and every web run gets the time left in it.
# A workflow job that runs a shard must allow 10 minutes or more above it
# (scripts/timeouts-check.sh checks any workflow it is given).
STRESS_SHARD ?= api
STRESS_BUDGET := 330m
test-stress:
	@GOTESTSUM='$(GOTESTSUM)' TEST_RESULTS=$(TEST_RESULTS) TEST_BUDGET=$(STRESS_BUDGET) scripts/stress.sh $(STRESS_SHARD)

# Repeats chosen integration or swarm tests under load (D-05, D-05a). make test-stress
# passes no build tags, so it never runs these tests; this target does, and only the ones
# named. RECHECK_RUN is a go test -run pattern and RECHECK_PKGS the packages, both
# required. It runs the test binary beside RECHECK_LOAD CPU busy loops (scripts/with-load.sh),
# shuffled and with -race. It is run by hand on an idle CI runner, one runner at a time,
# and is not part of any CI job (scripts/timeouts-check.sh does not count it).
# make reads a $ in a value as a variable, so a pattern with a $ before a / (a subtest
# pattern such as '^TestSwarmShared$/^Janitor$') must reach the recipe through the
# environment, not the command line: RECHECK_RUN='^TestSwarmShared$/^Janitor$' make test-recheck ...
# The recipe hands the value to go test through the shell, unchanged.
# Example: RECHECK_RUN='^TestS3NoPreempt$' make test-recheck RECHECK_PKGS=./internal/dockerx/
RECHECK_TAGS ?= integration
RECHECK_COUNT ?= 10
RECHECK_RUN ?=
RECHECK_PKGS ?=
RECHECK_TIMEOUT ?= 180m
RECHECK_LOAD ?= 2
test-recheck:
	@if [ -z "$$RECHECK_RUN" ] || [ -z '$(RECHECK_PKGS)' ]; then \
	  echo "usage: make test-recheck RECHECK_RUN='<go test -run pattern>' RECHECK_PKGS='<packages>' [RECHECK_TAGS=integration] [RECHECK_COUNT=10] [RECHECK_TIMEOUT=180m] [RECHECK_LOAD=2]" >&2; \
	  echo "test-recheck: RECHECK_RUN and RECHECK_PKGS are both required" >&2; exit 2; \
	fi
	scripts/with-load.sh $(RECHECK_LOAD) -- go test -tags=$(RECHECK_TAGS) -race -count=$(RECHECK_COUNT) -shuffle=on -timeout $(RECHECK_TIMEOUT) -v -run "$$RECHECK_RUN" $(RECHECK_PKGS)

# D-22: the scan test packages run with the network removed, so a hidden network
# dependency (a registry, a DB download, a lookup) fails CI instead of passing on a
# runner that happens to be online. OFFLINE_PKGS lists module:package pairs (Phases 30
# and 32 add the agent's and the server's scan packages; internal/vulnscan is Phase 32's
# server package, module "."; internal/release is Phase 50's release check, which verifies
# signatures with no network); an empty list fails the target.
# Each pair is built on the host as a static test binary (cgo off, so no -race here: the
# race run stays in make test-go, and compiling needs the module cache, so it happens
# before the network goes), then run in `docker run --network none` on an empty image made
# locally with docker import (no pull). Docker, not `unshare -n`: unprivileged user
# namespaces are refused by AppArmor on the dev host, and every runner has the Docker
# that ci-preflight checks. TestNetworkIsBlocked (proto/scantest) fails when a dial or a
# lookup succeeds in the run, and the target fails when a binary's output lacks its PASS
# line, so the step cannot pass with the network silently present. TEST_BUDGET is the
# step's one budget (the offline CI job allows 20 minutes); each binary gets at most 5
# minutes of it.
OFFLINE_PKGS := proto:./scantest agent:./internal/scan scanner:./internal/wrap .:./internal/vulnscan .:./internal/release
OFFLINE_IMAGE := tierplan-empty:offline
test-offline:
	@TEST_BUDGET=10m; rc=0; \
	if [ -z "$(strip $(OFFLINE_PKGS))" ]; then echo "test-offline: OFFLINE_PKGS is empty; list the scan test packages as module:package pairs" >&2; exit 1; fi; \
	end=$$(( $$(date +%s) + $${TEST_BUDGET%m} * 60 )); \
	dir=$$(mktemp -d) || exit 1; trap 'rm -rf "$$dir"' EXIT; \
	mkdir "$$dir/bin" && chmod 0755 "$$dir/bin" || exit 1; \
	if ! docker image inspect $(OFFLINE_IMAGE) >/dev/null 2>&1; then \
	  echo "test-offline: creating the empty image $(OFFLINE_IMAGE) with docker import"; \
	  tar -cf - -T /dev/null | docker import - $(OFFLINE_IMAGE) >/dev/null || { echo "test-offline: docker import failed" >&2; exit 1; }; \
	fi; \
	for pair in $(OFFLINE_PKGS); do \
	  case "$$pair" in ?*:?*) ;; *) echo "test-offline: '$$pair' is not a module:package pair" >&2; rc=1; continue;; esac; \
	  mod=$${pair%%:*}; pkg=$${pair#*:}; \
	  name=$$(printf '%s/%s' "$$mod" "$$pkg" | sed -e 's/[^A-Za-z0-9]\{1,\}/-/g' -e 's/^-//' -e 's/-$$//'); \
	  bin="$$dir/bin/$$name.test"; \
	  echo "test-offline: building $$pkg in module $$mod as a static test binary"; \
	  if ! CGO_ENABLED=0 go -C "$$mod" test -c -o "$$bin" "$$pkg"; then rc=1; continue; fi; \
	  if [ ! -f "$$bin" ]; then echo "test-offline: $$pkg in $$mod has no test files" >&2; rc=1; continue; fi; \
	  chmod 0755 "$$bin"; \
	  left=$$(( end - $$(date +%s) )); \
	  if [ "$$left" -le 0 ]; then echo "test-offline: the $$TEST_BUDGET budget was used up before $$pair" >&2; rc=1; continue; fi; \
	  limit=$$left; [ "$$limit" -gt 300 ] && limit=300; \
	  echo "test-offline: running $$pair with --network none ($${limit}s of the $${left}s left of the $$TEST_BUDGET budget)"; \
	  { docker run --rm --pull never --network none --read-only --tmpfs /tmp --user 65532:65532 \
	      $${TIERPLAN_CI_OWNER:+--label tierplan.ci.owner=$$TIERPLAN_CI_OWNER} \
	      -e TIERPLAN_EXPECT_OFFLINE=1 -v "$$dir/bin":/t:ro $(OFFLINE_IMAGE) \
	      "/t/$$name.test" -test.count=1 -test.timeout=$${limit}s -test.v 2>&1; echo $$? > "$$dir/$$name.rc"; } | tee "$$dir/$$name.log"; \
	  st=$$(cat "$$dir/$$name.rc"); \
	  if [ "$$st" != 0 ]; then echo "test-offline: $$pair failed with the network removed (exit $$st)" >&2; rc=1; fi; \
	  if ! grep -q -e '--- PASS: TestNetworkIsBlocked ' "$$dir/$$name.log"; then \
	    echo "test-offline: $$pair has no '--- PASS: TestNetworkIsBlocked' line, so the run did not prove the network was absent" >&2; rc=1; \
	  fi; \
	done; \
	exit $$rc

# Takes the fixed-name e2e stack (project tierplan-e2e, subnet 172.30.0.0/24, ports
# 8443 and 8444, two privileged dind containers) down with its volumes and any
# orphan. Idempotent: it succeeds when nothing is running. The recipe above traps
# EXIT for this, but a make that is terminated under dash never runs the trap
# (RESEARCH CI audit finding 4), so the e2e job also runs it in an if: always() step.
e2e-down:
	$(E2E_COMPOSE) down -v --remove-orphans

# Turns every results file into a list of failing tests, hung tests and build
# failures (stdout, and $GITHUB_STEP_SUMMARY when set). CI runs it with
# `if: always()`; it exits 0 when it read every file, so the job's result stays
# the test step's. A glob that matches nothing is an error from the script.
test-summary:
	scripts/test-summary.sh $(TEST_RESULTS)/*.json

# Real-engine tests (D-28), build tag `integration`. With TIERPLAN_TEST_DOCKER_HOST
# set (CI points it at the dind service) they use that engine; without it each
# run starts docker:<N>-dind (N is TIERPLAN_TEST_ENGINE, default 29) with testcontainers, so the
# machine needs a Docker it can reach. The agent tests always start their own
# dind (they need a network the in-process TierPlan is reachable on) and load the
# agent image into it, so the image is built first. The ingress node tests run the
# real tierplan-ingress image the same way (23-16), so that is built first too.
# The virtual IP tests run the keepalived image (26-01), built first as well. The scan tests
# run the real scanner image (tierplan-scanner:dev, 30-23), so that is built first too.
# TIERPLAN_TEST_REQUIRE_IMAGES=1 makes a test fail when an image it needs is missing. A
# plain `go test` skips it and names the target that builds the image.
#
# Only the packages whose tests change under the tag run (D-05 shuffles them):
# scripts/tagged-packages.sh derives the list, so a newly tagged package is never
# missed, and an empty list fails the target. Every other internal package is the
# unit suite, which `make test` already ran. $(shell) expands inside the recipe
# only, so no other target pays for `go list`.
test-int: agent-image agent-release-images ingress-image keepalived-image scanner-image
	@set -e; pkgs="$(shell scripts/tagged-packages.sh integration)"; \
	if [ -z "$$pkgs" ]; then echo "test-int: no package has integration-tagged tests" >&2; exit 1; fi; \
	echo "test-int: $$pkgs"; \
	mkdir -p $(TEST_RESULTS); rm -f $(TEST_RESULTS)/integration.json; \
	TIERPLAN_TEST_REQUIRE_IMAGES=1 $(GOTESTSUM) --format pkgname --jsonfile $(TEST_RESULTS)/integration.json -- -tags=integration -race -count=1 -shuffle=on -timeout 70m $$pkgs

# The multi-node suite (D-57, D-58), build tag `swarm`: real agents in a dind swarm
# of 3 managers and 1 worker, for the engine TIERPLAN_TEST_ENGINE names (default
# 29). Needs Docker it can reach, with buildx for the agent image; the virtual IP
# case (Phase 26) also needs the ingress and keepalived images, so they are built
# first and the case loads them into the nodes. The tests of TierPlan's update
# of itself need the server images of self-update-test-images. Only the
# swarm-tagged package (internal/agents) runs, derived like test-int's list. The
# suite took 3565 s on the dev host (TestSwarmShared 2138 s of it) and 62 to 78
# minutes per CI leg, so CI runs it as shards (Phase 47). SWARM_SHARD picks one
# (D-05): shared (TestSwarmShared alone) or rest (every other test); the names and
# patterns live in scripts/swarm-shards.sh and nowhere else. With none the whole
# suite runs, as on the dev host, into swarm.json; a shard writes swarm-<shard>.json,
# which make test-summary reads like any other. The 80 minute go test limit (D-07,
# the literal below, which scripts/timeouts-check.sh reads) and CI's 90 minute job
# are unchanged, whatever the shard.
#
# SWARM_SHARD is checked here, when make reads the file, so a bad value stops make
# before any image prerequisite runs. The names come from the script (no user input
# reaches that shell); the value must be exactly one of them. $(filter) takes the
# names as its patterns, so a value with a % or a quote is not one. The flag is
# wrapped in single quotes, so the recipe shell never reads a |, ( ), or $ in a
# pattern; a simply expanded variable is not expanded again in the recipe, so the
# trailing $ of a pattern reaches the shell as is.
SWARM_SHARD ?=
SWARM_JSON := swarm.json
SWARM_SHARD_FLAG :=
ifneq ($(SWARM_SHARD),)
SWARM_SHARD_NAMES := $(shell scripts/swarm-shards.sh names)
ifneq ($(words $(SWARM_SHARD)),1)
$(error test-swarm: unknown SWARM_SHARD '$(SWARM_SHARD)': give one shard, one of: $(SWARM_SHARD_NAMES))
endif
ifeq ($(filter $(SWARM_SHARD_NAMES),$(SWARM_SHARD)),)
$(error test-swarm: unknown SWARM_SHARD '$(SWARM_SHARD)': the shards are: $(SWARM_SHARD_NAMES))
endif
SWARM_FLAGS := $(shell scripts/swarm-shards.sh flags $(SWARM_SHARD))
ifeq ($(SWARM_FLAGS),)
$(error test-swarm: scripts/swarm-shards.sh flags $(SWARM_SHARD) printed nothing)
endif
SWARM_JSON := swarm-$(SWARM_SHARD).json
SWARM_SHARD_FLAG := '$(SWARM_FLAGS)'
endif
test-swarm: agent-image agent-release-images ingress-image ingress-release-images keepalived-image scanner-image self-update-test-images
	@set -e; pkgs="$(shell scripts/tagged-packages.sh swarm)"; \
	if [ -z "$$pkgs" ]; then echo "test-swarm: no package has swarm-tagged tests" >&2; exit 1; fi; \
	echo "test-swarm: shard $(if $(SWARM_SHARD),$(SWARM_SHARD),all): $$pkgs"; \
	mkdir -p $(TEST_RESULTS); rm -f $(TEST_RESULTS)/$(SWARM_JSON); \
	TIERPLAN_TEST_REQUIRE_IMAGES=1 $(GOTESTSUM) --format pkgname --jsonfile $(TEST_RESULTS)/$(SWARM_JSON) -- -tags=swarm -race -count=1 -shuffle=on -timeout 80m $(SWARM_SHARD_FLAG) $$pkgs

smoke:
	scripts/smoke.sh

# Dev loop (D-77, D-08): Go with live reload plus Vite with HMR, both over TLS. Open
# https://localhost:5173/; Vite serves a development certificate (dev-cert) and
# proxies /api and /hooks to the Go server on 127.0.0.1:7480 over https, checking the
# certificate the Go server made for itself (.devdata/tls/server.crt). The browser
# trusts .devdata/dev-tls/ca.pem once (import it, or click through the warning);
# make dev-cert prints its fingerprint. The agents of the dev swarm dial wss with
# TierPlan's pin from the install command, like a real install. There is no plain
# path in this loop and no setting that adds one.
#
# From another machine, make Vite listen beyond loopback and tell both servers the
# address the browser will use:
#   make dev DEV_WEB_HOST=0.0.0.0 DEV_PUBLIC_URL=https://dev.homelab.org.uk:5173
# and open that address. The public URL must be the address in the browser's bar,
# because the Origin check (D-36) compares the two and refuses every change from
# any other origin. Its host name is added to the development certificate; more
# names go in DEV_CERT_NAMES (space separated). DEV_PUBLIC_URL= (empty) leaves the
# public URL unset, so the setup wizard asks for it. Do not do this on a network
# you do not trust.
# DEV_LISTEN=0.0.0.0:7480 is a different thing: it lets the dev swarm's nodes reach
# the Go server (make dev-swarm), and a remote browser does not need it.
# The Go server on :7480 serves web/dist as the last `make web` or `pnpm -C web
# build` left it; the Vite dev server never writes web/dist.
# There is deliberately no dev flag or env var that skips the setup-token gate (D-79).
dev:
	$(MAKE) -j2 dev-go dev-web

# air is run via `go run`, never added to go.mod. All settings are command-line
# overrides, so there is no .air.toml. The devspa tag serves the SPA from
# web/dist on disk as it is at the moment (it is not rebuilt by Vite's dev server).
#
# The Go server runs in its default mode: it makes its own self-signed certificate,
# so the install commands it shows carry its pin. TIERPLAN_AGENT_URL is where agents
# dial: the dev swarm's network sees this machine as DEV_SWARM_GATEWAY. To let the
# dev swarm's nodes reach the server, listen on every interface:
# make dev DEV_LISTEN=0.0.0.0:7480 (the default stays loopback).
DEV_LISTEN ?= 127.0.0.1:7480
DEV_PUBLIC_URL ?= https://localhost:5173
DEV_WEB_HOST ?=
DEV_SWARM_GATEWAY ?= 172.31.250.1
DEV_CERT_NAMES ?=
dev-go:
	TIERPLAN_LISTEN=$(DEV_LISTEN) TIERPLAN_DATA_DIR=./.devdata TIERPLAN_PUBLIC_URL='$(DEV_PUBLIC_URL)' \
	TIERPLAN_AGENT_URL=https://$(DEV_SWARM_GATEWAY):7480 \
	go run github.com/air-verse/air@v1.67.4 \
		-tmp_dir .devdata/air \
		-build.cmd "go build -tags devspa -o .devdata/air/tierplan ./cmd/tierplan" \
		-build.bin .devdata/air/tierplan \
		-build.args_bin serve \
		-build.include_ext go \
		-build.exclude_dir web,bin,.devdata,.git,.planning,.claude,scripts

# The development CA and the certificate Vite serves (scripts/dev-cert.go): made once,
# kept while valid, re-signed by the same CA when a name is added. The public URL's host
# joins the names unless it is localhost.
DEV_PUBLIC_HOST = $(filter-out localhost,$(firstword $(subst /, ,$(subst :, ,$(patsubst https://%,%,$(DEV_PUBLIC_URL))))))
dev-cert:
	go run scripts/dev-cert.go -out .devdata/dev-tls $(foreach n,$(DEV_PUBLIC_HOST) $(DEV_CERT_NAMES),-name $(n))

# TIERPLAN_DEV_PUBLIC_URL lets the public URL's host name past Vite's host check
# (web/vite.config.ts); without it Vite answers only localhost and IP addresses.
# TIERPLAN_DEV_TLS_DIR is the certificate Vite serves; TIERPLAN_DEV_SERVER_CERT is the Go
# server's own certificate, which the proxy trusts for it and for nothing else.
dev-web: dev-cert
	TIERPLAN_DEV_PUBLIC_URL='$(DEV_PUBLIC_URL)' TIERPLAN_DEV_TLS_DIR=$(CURDIR)/.devdata/dev-tls \
	TIERPLAN_DEV_SERVER_CERT=$(CURDIR)/.devdata/tls/server.crt \
	pnpm -C web dev $(if $(DEV_WEB_HOST),--host $(DEV_WEB_HOST))

# Starts the Go server and Vite over https on scratch ports and checks the verified proxy.
dev-tls-check:
	scripts/dev-tls-check.sh

# A local Docker Swarm of three managers and a worker (docker:29-dind, privileged),
# with the agent built from this tree loaded on every node (D-60). The command it
# prints next uses make dev. dev-swarm-down removes exactly what dev-swarm created,
# by name, and never prunes. Needs Docker with buildx; DEV_SWARM_ENGINE picks the
# dind major version.
dev-swarm:
	scripts/dev-swarm.sh up

dev-swarm-down:
	scripts/dev-swarm.sh down

# --- Policy gates (D-68 to D-70, D-74) ---

# D-68: every .go/.ts/.tsx/.sql file carries the two SPDX lines.
spdx:
	scripts/spdx-check.sh

# D-70: Go (linux/amd64 and linux/arm64) and production pnpm dependency licences.
licences:
	scripts/licences-check.sh

# D-69: every non-merge commit in the range is signed off. CI overrides the range.
DCO_BASE ?= origin/main
DCO_HEAD ?= HEAD
dco:
	scripts/dco-check.sh $(DCO_BASE) $(DCO_HEAD)

# Installs the prepare-commit-msg hook that adds Signed-off-by automatically.
hooks:
	git config core.hooksPath scripts/git-hooks

# Fail-first proof: each gate fails on a seeded violation and passes on a clean fixture.
test-scripts:
	scripts/test-scripts.sh

# The checks that read prose, and nothing else: the TestDocs* Go tests, the *.docs.test.* web
# tests and the quarantine check. It is the docs job's one step (docs/testing.md "Changes that
# touch only documentation"); scripts/docs-check.sh finds the Go packages itself.
docs-check:
	scripts/docs-check.sh $(GO_MODULES)

# --- Lint (D-74) ---
# Pinned tool versions. All run through `go run`, so nothing is added to go.mod
# and the linter is built with the local Go toolchain (Pitfall 24).
GOLANGCI_LINT_VERSION := v2.14.0
ACTIONLINT_VERSION := v1.7.12
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint-config:
	$(GOLANGCI_LINT) config verify

# golangci-lint has no -C flag, so each module is linted from inside a subshell.
# The root module's ./... stops at the nested go.mod files, so no package is
# linted twice. The TLS gate keeps the switch that turns off certificate
# verification in the agent's one reviewed file (D-06). The main run has the faults of a
# test build (the tag selfupdatetest), so the two packages that have code for an ordinary
# build only are linted once more without it (.golangci.yml).
lint:
	@set -e; for m in $(GO_MODULES); do \
	  echo "lint: $$m"; \
	  (cd $$m && $(GOLANGCI_LINT) run --build-tags=selfupdatetest ./...); \
	done
	$(GOLANGCI_LINT) run ./internal/selfupdate/faults ./internal/server
	@if (cd agent && go list -deps ./... | grep -q go-acme); then \
	  echo "lint: the agent module depends on go-acme; ACME belongs to the server only (D-11)" >&2; exit 1; \
	fi
	scripts/ingress-deps-check.sh
	scripts/insecure-tls-check.sh
	scripts/ingress-pin-check.sh
	scripts/scanner-pin-check.sh
	scripts/go-toolchain-check.sh
	scripts/timeouts-check.sh
	scripts/swarm-shards.sh check
	scripts/no-retries-check.sh
	scripts/poll-check.sh
	scripts/quarantine-check.sh
	scripts/wallclock-check.sh
	scripts/boundedctx-check.sh
	scripts/docs-tests-check.sh
	pnpm -C web exec biome ci .
	pnpm -C web exec tsc --noEmit
	pnpm -C e2e exec tsc --noEmit

actionlint:
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION) .github/workflows/*.yml

# --- Release (D-62, D-75) ---
# goreleaser runs through `go run` at the pinned version, so nothing is added to
# go.mod. The first run compiles it, which takes a few minutes.
GORELEASER_VERSION := v2.18.2
GORELEASER := go run github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)

# Validates .goreleaser.yaml, builds this machine's server, agent and ingress
# binaries the way a release does (SPA, ldflags, trimpath) and runs each one's
# version output. The last step is a snapshot release that publishes, signs and
# pushes nothing (docker, sbom and sign are skipped): goreleaser's before hook builds
# the API reference, and scripts/release-reference-check.sh then proves that the page
# and its licence notices are in dist/checksums.txt with their real hashes and are
# named under both extra_files lists of dist/config.yaml (45-06, D-11, AM-04). It
# stays last, because --clean empties dist. scripts/release-tags-check.sh proves that
# none of the three binaries is a test build (52-21, D-56).
# Needs no Docker.
release-check:
	$(GORELEASER) check
	@mkdir -p bin
	$(GORELEASER) build --snapshot --clean --single-target --id tierplan --output bin/tierplan-release
	@v="$$(bin/tierplan-release version)"; echo "$$v"; \
	case "$$v" in \
	  v[0-9]*.[0-9]*.[0-9]*-snapshot-*) ;; \
	  *) echo "release-check: the release binary reports '$$v', expected a snapshot build to report vX.Y.Z-snapshot-<sha>, the shape ImageFor maps to :edge" >&2; exit 1 ;; \
	esac
	$(GORELEASER) build --snapshot --clean --single-target --id tierplan-agent --output bin/tierplan-agent-release
	@v="$$(bin/tierplan-agent-release --version)"; echo "$$v"; \
	case "$$v" in \
	  v[0-9]*.[0-9]*.[0-9]*-snapshot-*) ;; \
	  *) echo "release-check: the release agent reports '$$v', expected a snapshot build to report vX.Y.Z-snapshot-<sha>, the shape ImageFor maps to :edge" >&2; exit 1 ;; \
	esac
	$(GORELEASER) build --snapshot --clean --single-target --id tierplan-ingress --output bin/tierplan-ingress-release
	@v="$$(bin/tierplan-ingress-release --version)"; echo "$$v"; \
	case "$$v" in \
	  v[0-9]*.[0-9]*.[0-9]*-snapshot-*) ;; \
	  *) echo "release-check: the release ingress binary reports '$$v', expected a snapshot build to report vX.Y.Z-snapshot-<sha>, the shape ImageFor maps to :edge" >&2; exit 1 ;; \
	esac
	scripts/release-tags-check.sh bin/tierplan-release bin/tierplan-agent-release bin/tierplan-ingress-release
	$(GORELEASER) release --snapshot --clean --skip=docker,sbom,sign
	scripts/release-reference-check.sh dist build/api

# The release image for this machine's engine, built exactly as a release builds
# it but not pushed, signed or SBOM'd. Needs Docker with buildx.
image:
	$(GORELEASER) release --snapshot --clean --skip=publish,sign,sbom

# Runs the image `make image` built: healthy, UID 1000, setup-token through
# docker exec, state kept across docker rm -f, and its own container ID. Needs Docker.
image-smoke:
	scripts/image-smoke.sh

# The agent image for this machine's architecture, tagged AGENT_TAG (default
# tierplan-agent:dev) and loaded into the local engine. The context is laid out as goreleaser lays it
# out: $TARGETPLATFORM/tierplan-agent plus agent/image/state/ plus LICENSE and NOTICE. The binary is a
# plain build (version "dev"); set AGENT_VERSION=v0.1.0 to stamp one. The
# self-update tests need two such images, which agent-release-images builds. Needs Docker with buildx.
AGENT_ARCH ?= $(shell go env GOARCH)
AGENT_CTX := .devdata/agent-image
AGENT_VERSION_PKG := github.com/ianglennon/tierplan/agent/internal/version
AGENT_TAG ?= tierplan-agent:dev
agent-image:
	rm -rf $(AGENT_CTX)
	mkdir -p $(AGENT_CTX)/linux/$(AGENT_ARCH) $(AGENT_CTX)/agent/image
	cp -R agent/image/state $(AGENT_CTX)/agent/image/state
	cp LICENSE NOTICE $(AGENT_CTX)/
	CGO_ENABLED=0 GOOS=linux GOARCH=$(AGENT_ARCH) go -C agent build -trimpath \
		-ldflags "-s -w $(if $(AGENT_VERSION),-X $(AGENT_VERSION_PKG).Version=$(AGENT_VERSION))" \
		-o $(CURDIR)/$(AGENT_CTX)/linux/$(AGENT_ARCH)/tierplan-agent ./cmd/tierplan-agent
	docker buildx build --platform linux/$(AGENT_ARCH) -f agent/Dockerfile -t $(AGENT_TAG) --load $(AGENT_CTX)

# The two agent images the self-update tests move between (internal/agents), built from
# this tree with a release version stamped in: an update from the first to the second.
# One after the other, and after agent-image, because all of them use AGENT_CTX.
#
# After them the two broken ones of the rollback test (Phase 54, D-36), from
# internal/agents/testdata/broken-agent: tierplan-agent:v0.2.2 ends at once, and
# tierplan-agent:v0.2.3 (the real agent stamped v0.2.3, in v0.2.3-base) runs and can never
# connect. They exist on this engine only; no target pushes them. They start FROM a local
# image, so they are built with the default builder, which sees the engine's own images
# (CI's docker-container builder does not).
AGENT_TEST_RELEASES := v0.2.0 v0.2.1
BROKEN_AGENT_DIR := internal/agents/testdata/broken-agent
BROKEN_AGENT_CTX := .devdata/broken-agent
BROKEN_AGENT_BUILD = docker buildx build --builder default --platform linux/$(AGENT_ARCH) -f $(BROKEN_AGENT_DIR)/Dockerfile --load
agent-release-images: agent-image
	@set -e; for v in $(AGENT_TEST_RELEASES); do \
		$(MAKE) --no-print-directory agent-image AGENT_TAG=tierplan-agent:$$v AGENT_VERSION=$$v; \
	done
	@$(MAKE) --no-print-directory agent-image AGENT_TAG=tierplan-agent:v0.2.3-base AGENT_VERSION=v0.2.3
	rm -rf $(BROKEN_AGENT_CTX)
	mkdir -p $(BROKEN_AGENT_CTX)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(AGENT_ARCH) go build -trimpath -buildvcs=false -ldflags "-s -w" \
		-o $(BROKEN_AGENT_CTX)/mute $(BROKEN_AGENT_DIR)/mute.go
	$(BROKEN_AGENT_BUILD) --target exits --build-arg BASE=tierplan-agent:v0.2.1 -t tierplan-agent:v0.2.2 $(BROKEN_AGENT_CTX)
	$(BROKEN_AGENT_BUILD) --target mute --build-arg BASE=tierplan-agent:v0.2.3-base -t tierplan-agent:v0.2.3 $(BROKEN_AGENT_CTX)

# Runs tierplan-agent:dev with the documented hardening flags: UID 1000, no
# root capability left, no-new-privileges (also without the security option, as
# a swarm service runs it), a writable state volume and the Docker socket. Needs
# Docker, python3 and tar.
agent-image-smoke:
	scripts/agent-image-smoke.sh

# The ingress image for this machine's architecture, tagged INGRESS_TAG (default
# tierplan-ingress:dev) and loaded into the local engine. The context is laid out as
# goreleaser lays it out: $TARGETPLATFORM/tierplan-ingress plus ingress/image/state/
# and ingress/image/doc/, and LICENSE and NOTICE at the root. Traefik comes from the digest-pinned official image inside
# the Dockerfile, so building needs the network. The supervisor is a plain build
# (version "dev"); set INGRESS_VERSION=v0.1.0 to stamp one. INGRESS_CTX is overridable
# (a relative path or an absolute one) so two builds on one runner can use separate
# contexts. Needs Docker with buildx.
INGRESS_ARCH ?= $(shell go env GOARCH)
INGRESS_CTX ?= .devdata/ingress-image
INGRESS_VERSION_PKG := github.com/ianglennon/tierplan/ingress/internal/version
INGRESS_TAG ?= tierplan-ingress:dev
ingress-image:
	rm -rf $(INGRESS_CTX)
	mkdir -p $(INGRESS_CTX)/linux/$(INGRESS_ARCH) $(INGRESS_CTX)/ingress/image
	cp -R ingress/image/state $(INGRESS_CTX)/ingress/image/state
	cp -R ingress/image/doc $(INGRESS_CTX)/ingress/image/doc
	cp LICENSE NOTICE $(INGRESS_CTX)/
	CGO_ENABLED=0 GOOS=linux GOARCH=$(INGRESS_ARCH) go -C ingress build -trimpath \
		-ldflags "-s -w $(if $(INGRESS_VERSION),-X $(INGRESS_VERSION_PKG).Version=$(INGRESS_VERSION))" \
		-o $(abspath $(INGRESS_CTX))/linux/$(INGRESS_ARCH)/tierplan-ingress ./cmd/tierplan-ingress
	docker buildx build --platform linux/$(INGRESS_ARCH) -f ingress/Dockerfile -t $(INGRESS_TAG) --load $(INGRESS_CTX)

# The proxy images the rollout tests run (54-28), in the versions of the agent's test releases:
# tierplan-ingress:v0.2.0 and :v0.2.1, and :broken, which is v0.2.1 made never to get ready. The build
# caches leave an image as it is while its inputs are unchanged. The broken one starts from a local
# image, which only the default builder sees. Local tags only: nothing pushes them.
INGRESS_TEST_RELEASES := v0.2.0 v0.2.1
BROKEN_PROXY_DIR := internal/agents/testdata/broken-proxy
ingress-release-images:
	@set -e; for v in $(INGRESS_TEST_RELEASES); do \
		$(MAKE) --no-print-directory ingress-image INGRESS_TAG=tierplan-ingress:$$v INGRESS_VERSION=$$v; \
	done
	docker buildx build --builder default --platform linux/$(INGRESS_ARCH) -f $(BROKEN_PROXY_DIR)/Dockerfile \
		--build-arg BASE=tierplan-ingress:v0.2.1 -t tierplan-ingress:broken --load $(BROKEN_PROXY_DIR)

# The keepalived image for this machine's architecture (D-26), tagged KEEPALIVED_TAG
# (default tierplan-keepalived:dev) and loaded into the local engine. keepalived is
# compiled in the build stage from the source tarball scripts/keepalived-source.sh
# fetches and checks against the pinned sha256, so building needs the network once.
# The context is laid out as goreleaser lays it out: $TARGETPLATFORM/tierplan-ingress
# (the helper, the same plain build as ingress-image) and build/keepalived/ with the
# tarball, plus keepalived/image (the SBOM template, the notice and the licence texts the Dockerfile
# copies) and LICENSE and NOTICE at the root. KEEPALIVED_CTX is overridable (a relative path or an absolute one) so two
# builds on one runner can use separate contexts. Needs Docker with buildx and curl.
KEEPALIVED_ARCH ?= $(shell go env GOARCH)
KEEPALIVED_CTX ?= .devdata/keepalived-image
KEEPALIVED_TAG ?= tierplan-keepalived:dev
keepalived-image:
	scripts/keepalived-source.sh
	rm -rf $(KEEPALIVED_CTX)
	mkdir -p $(KEEPALIVED_CTX)/linux/$(KEEPALIVED_ARCH) $(KEEPALIVED_CTX)/build/keepalived
	cp build/keepalived/keepalived-2.4.3.tar.gz $(KEEPALIVED_CTX)/build/keepalived/keepalived-2.4.3.tar.gz
	mkdir -p $(KEEPALIVED_CTX)/keepalived
	cp -R keepalived/image $(KEEPALIVED_CTX)/keepalived/image
	cp LICENSE NOTICE $(KEEPALIVED_CTX)/
	CGO_ENABLED=0 GOOS=linux GOARCH=$(KEEPALIVED_ARCH) go -C ingress build -trimpath -ldflags "-s -w" \
		-o $(abspath $(KEEPALIVED_CTX))/linux/$(KEEPALIVED_ARCH)/tierplan-ingress ./cmd/tierplan-ingress
	docker buildx build --platform linux/$(KEEPALIVED_ARCH) -f keepalived/Dockerfile -t $(KEEPALIVED_TAG) --load $(KEEPALIVED_CTX)

# Checks the keepalived image (D-26, D-27): keepalived reports 2.4.3; the licence text,
# the SBOM entry, the notice and the helper are in it with a size above zero; there is no
# shell, busybox or package manager; the labels carry the tarball's URL and sha256. Reads
# names and sizes from the archive docker cp makes, never contents. Needs Docker and tar.
keepalived-image-smoke:
	scripts/keepalived-image-smoke.sh

# The scanner image for this machine's architecture (D-14, SCAN-07), tagged SCANNER_TAG
# (default tierplan-scanner:dev) and loaded into the local engine. Trivy is not compiled:
# scripts/scanner-source.sh fetches the release tarballs, verifies the signature of the
# checksums file and each tarball's sha256, and the Dockerfile unpacks the one for the
# target architecture and checks its hash again, so building needs the network once. The
# context is laid out as goreleaser lays it out: $TARGETPLATFORM/tierplan-scanner (a plain
# build of the wrapper), build/scanner/ with the tarballs, LICENSE and NOTICE at the root
# and scanner/image (the Java DB
# stub, the /data directory and the notice the Dockerfile copies). SCANNER_CTX is
# overridable (a relative path or an absolute one) so two builds on one runner can use
# separate contexts. Needs Docker with buildx, cosign and curl.
SCANNER_ARCH ?= $(shell go env GOARCH)
SCANNER_CTX ?= .devdata/scanner-image
SCANNER_TAG ?= tierplan-scanner:dev

# The build context of the scanner image for both architectures, without building an
# image (the scanner release workflow builds the index from it, D-15, SCAN-07): the
# source tarballs verified by scripts/scanner-source.sh, the wrapper cross-compiled for
# linux/amd64 and linux/arm64 under $(SCANNER_CTX)/linux/<arch>/tierplan-scanner,
# build/scanner/, scanner/image, and LICENSE and NOTICE at the context root. goreleaser does
# not build the wrapper, so the check of its hook (no test build) runs on both binaries here.
scanner-context:
	scripts/scanner-source.sh
	rm -rf $(SCANNER_CTX)
	mkdir -p $(SCANNER_CTX)/linux/amd64 $(SCANNER_CTX)/linux/arm64 $(SCANNER_CTX)/build/scanner $(SCANNER_CTX)/scanner
	cp build/scanner/trivy_0.77.0_Linux-64bit.tar.gz build/scanner/trivy_0.77.0_Linux-ARM64.tar.gz $(SCANNER_CTX)/build/scanner/
	cp -R scanner/image $(SCANNER_CTX)/scanner/image
	cp LICENSE NOTICE $(SCANNER_CTX)/
	for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go -C scanner build -trimpath -ldflags "-s -w" \
			-o $(abspath $(SCANNER_CTX))/linux/$$arch/tierplan-scanner ./cmd/tierplan-scanner || exit 1; \
	done
	scripts/release-tags-check.sh $(SCANNER_CTX)/linux/amd64/tierplan-scanner $(SCANNER_CTX)/linux/arm64/tierplan-scanner

scanner-image: scanner-context
	docker buildx build --platform linux/$(SCANNER_ARCH) -f scanner/Dockerfile -t $(SCANNER_TAG) --load $(SCANNER_CTX)

# Both architectures of the scanner image (SCAN-07), tagged tierplan-scanner:dev-amd64 and
# tierplan-scanner:dev-arm64 and loaded into the local engine. Nothing is emulated: the
# wrapper is cross-compiled, Trivy comes from the release tarball for each architecture
# and the one RUN of the Dockerfile is in a stage that runs on the build platform. The
# arm64 image is built and checked by its ELF headers only; no arm64 host runs it here.
# `SCANNER_MULTIARCH=1 make scanner-image-smoke` checks both. Needs Docker with buildx,
# cosign and curl.
scanner-image-multiarch: scanner-context
	for arch in amd64 arm64; do \
		docker buildx build --platform linux/$$arch -f scanner/Dockerfile -t tierplan-scanner:dev-$$arch --load $(SCANNER_CTX) || exit 1; \
	done

# Checks the scanner image (D-14, SCAN-07): labels, user and entrypoint; Trivy reports
# 0.77.0; there is no shell; the sandbox as the agent runs it, seen from inside; a new
# volume gets the layout and idle stops cleanly. Needs Docker and tar.
scanner-image-smoke:
	scripts/scanner-image-smoke.sh

# Places a vulnerability DB into the tierplan-scanner volume of the engine DOCKER_HOST names
# (this machine's by default), the way a host owner does by hand until Phase 31 distributes
# the DB: SCANNER_DB_DIR (default proto/scantest/testdata/trivy-db, the fixture) holds
# trivy.db and metadata.json, SCANNER_IMAGE (default tierplan-scanner:dev) is the image the
# files are copied through. For dev and UAT; see docs/agent.md.
scanner-db-seed:
	scripts/scanner-db-seed.sh

# Runs tierplan-ingress:dev as a node runs it, with and without the hardening
# flags: UID and GID 1000, no capability, no-new-privileges set by the binary, no
# Docker socket, a new volume owned by 1000, and with no cache and no TierPlan an
# unready node (503, empty body) that serves nothing on 8080 and 8443. Needs Docker,
# curl and tar.
ingress-image-smoke:
	scripts/ingress-image-smoke.sh

# The four build contexts for the :edge images: the binaries laid out as
# $TARGETPLATFORM/tierplan (server), $TARGETPLATFORM/tierplan-agent (agent),
# $TARGETPLATFORM/tierplan-ingress (ingress) and $TARGETPLATFORM/tierplan-ingress again
# (the keepalived image's helper, the same binary) next to their Dockerfiles, as goreleaser
# does it, plus the web SBOM the server Dockerfile copies (build/sbom/, which
# goreleaser's before hook has just written), the ingress image's state and doc
# directories, and the keepalived image's keepalived/image and source tarball
# (scripts/keepalived-source.sh, A-09). The ingress image gets no SBOM file (D-26). CI
# pushes them with buildx from the main branch.
edge-context:
	$(GORELEASER) build --snapshot --clean
	rm -rf dist/edge dist/edge-agent dist/edge-ingress dist/edge-keepalived
	mkdir -p dist/edge/linux/amd64 dist/edge/linux/arm64
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan -path '*linux_amd64*' -print | head -n 1)" dist/edge/linux/amd64/tierplan
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan -path '*linux_arm64*' -print | head -n 1)" dist/edge/linux/arm64/tierplan
	cp Dockerfile dist/edge/Dockerfile
	cp LICENSE NOTICE dist/edge/
	mkdir -p dist/edge/build/sbom
	cp $(WEB_SBOM) dist/edge/build/sbom/tierplan-web.spdx.json
	mkdir -p dist/edge-agent/linux/amd64 dist/edge-agent/linux/arm64 dist/edge-agent/agent/image
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan-agent -path '*linux_amd64*' -print | head -n 1)" dist/edge-agent/linux/amd64/tierplan-agent
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan-agent -path '*linux_arm64*' -print | head -n 1)" dist/edge-agent/linux/arm64/tierplan-agent
	cp -R agent/image/state dist/edge-agent/agent/image/state
	cp agent/Dockerfile dist/edge-agent/Dockerfile
	cp LICENSE NOTICE dist/edge-agent/
	mkdir -p dist/edge-ingress/linux/amd64 dist/edge-ingress/linux/arm64 dist/edge-ingress/ingress/image
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan-ingress -path '*linux_amd64*' -print | head -n 1)" dist/edge-ingress/linux/amd64/tierplan-ingress
	cp "$$(find dist -path 'dist/edge*' -prune -o -type f -name tierplan-ingress -path '*linux_arm64*' -print | head -n 1)" dist/edge-ingress/linux/arm64/tierplan-ingress
	cp -R ingress/image/state dist/edge-ingress/ingress/image/state
	cp -R ingress/image/doc dist/edge-ingress/ingress/image/doc
	cp ingress/Dockerfile dist/edge-ingress/Dockerfile
	cp LICENSE NOTICE dist/edge-ingress/
	scripts/keepalived-source.sh
	mkdir -p dist/edge-keepalived/linux/amd64 dist/edge-keepalived/linux/arm64 dist/edge-keepalived/keepalived dist/edge-keepalived/build/keepalived
	cp dist/edge-ingress/linux/amd64/tierplan-ingress dist/edge-keepalived/linux/amd64/tierplan-ingress
	cp dist/edge-ingress/linux/arm64/tierplan-ingress dist/edge-keepalived/linux/arm64/tierplan-ingress
	cp -R keepalived/image dist/edge-keepalived/keepalived/image
	cp build/keepalived/keepalived-2.4.3.tar.gz dist/edge-keepalived/build/keepalived/keepalived-2.4.3.tar.gz
	cp keepalived/Dockerfile dist/edge-keepalived/Dockerfile
	cp LICENSE NOTICE dist/edge-keepalived/

# --- End-to-end (D-80, D-59, RESEARCH Pattern 11) ---
# The built image behind Caddy at https://127.0.0.1:8443/tierplan with a generated
# certificate, under Docker Compose with a docker:29-dind sidecar it manages and a
# second dind daemon that plays the remote host, driven by Playwright through
# setup, sign-in, the dashboard, the audit log, settings and the agent golden
# path (add an environment, run the copied command, switch to it, revoke it).
# Needs Docker with buildx and compose. Build outputs live under .devdata/, which
# is git-ignored. TIERPLAN_E2E_HTTPS_PORT moves the published port off 8443.
E2E_DIST := .devdata/dist-e2e
E2E_TLS := .devdata/e2e-tls
E2E_COMPOSE := docker compose -f e2e/compose.yaml
# --with-deps installs the OS libraries Chromium needs and may use sudo; drop it
# (E2E_BROWSER_ARGS=chromium) on a machine that already has them.
E2E_BROWSER_ARGS ?= --with-deps chromium

# Extra arguments for `playwright test` in `make e2e`, empty by default. A single
# project can be repeated on one stack: make e2e E2E_ARGS='--project=dashboard --repeat-each=2'
E2E_ARGS ?=

# The image under test: a linux/amd64 binary with the SPA embedded, wrapped by
# the release Dockerfile the way goreleaser does it ($TARGETPLATFORM/tierplan in
# the build context), tagged tierplan:e2e and loaded into the local engine. The
# Dockerfile also copies the web SBOM, so it is generated and put into the context
# at build/sbom/ (D-25, D-40). LICENSE and NOTICE go to the context root for the
# Dockerfile's COPY into /licenses/tierplan/.
e2e-image: web web-sbom
	mkdir -p $(E2E_DIST)/linux/amd64
	mkdir -p $(E2E_DIST)/build/sbom && cp $(WEB_SBOM) $(E2E_DIST)/build/sbom/tierplan-web.spdx.json
	cp LICENSE NOTICE $(E2E_DIST)/
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath $(if $(LDFLAGS),-ldflags "$(LDFLAGS)") -o $(E2E_DIST)/linux/amd64/tierplan ./cmd/tierplan
	docker buildx build --platform linux/amd64 -f Dockerfile -t tierplan:e2e --load $(E2E_DIST)

# TierPlan behind Caddy, nginx and Traefik, each with the file in docs/proxy, at
# the root of a host and at /tierplan: the index and its base meta, /api/version, a
# WebSocket upgrade of the agent endpoint, an unbuffered event stream, and three
# deliberately broken nginx setups that TierPlan must notice. Needs Docker, curl
# and jq; the proxy images are pulled when they are not local. One PASS or FAIL
# line per check; any FAIL fails the target.
proxy-smoke: e2e-image
	scripts/proxy-smoke.sh

# D-23: removes the containers, networks and volumes labelled tierplan.ci.owner=
# $TIERPLAN_CI_OWNER (the smokes label what they create) and nothing else. ci.yml runs
# it in an if: always() step of every job that uses Docker. Needs TIERPLAN_CI_OWNER.
ci-clean:
	scripts/ci-clean.sh

# D-23: docker system df, and a failure naming the filesystem when the workspace or
# Docker's root has less than TIERPLAN_CI_MIN_FREE_GB (default 20) free.
ci-preflight:
	scripts/ci-preflight.sh

# The real-certificate HTTPS UAT (HARD-04): checks the Cloudflare token, builds the images from HEAD,
# starts a throwaway swarm (a privileged docker:29-dind container named tp-uat-https), installs TierPlan
# in it, orders ONE production Let's Encrypt certificate for a labelled stack's hostname and ONE for
# TierPlan's own route, checks what is served, measures the self route's restart window and removes
# everything it made. Variables (environment): UAT_CF_TOKEN_FILE (default tokens/cf), UAT_DOMAIN
# (homelab.org.uk), UAT_PREFIX (uat36; take a new one after any run that ordered, the order ledger refuses a repeat), UAT_EVIDENCE
# (.devdata/uat-https), UAT_MIN_TOKEN_HOURS (48), UAT_PORT (7536), UAT_KEEP (set to 1 to keep the host).
# Other modes: `scripts/uat-https.sh rehearse` (everything up to the first order, no Cloudflare call) and
# `scripts/uat-https.sh down`. See docs/testing.md. Needs Docker, curl, jq, openssl and make.
uat-https: scripts/uat-https.sh
	scripts/uat-https.sh run

# The upgrade proof (D-34, PLAT-02, D-11, D-13): run the previous build in TierPlan's
# self-signed mode (TIERPLAN_TLS_SELF_SIGNED=true) behind an https public URL, put state
# into it (setup, an agent environment with a real agent connected over wss with the
# pin from the install command, and a user, a team and a grant when that build has
# them), swap in the current image on the same volume and network alias, and check that
# the SPKI pin is the same, the certificate is valid for about 10 years, the legacy
# /data/tls/selfsigned.key has been imported and removed, sign-in, the first admin's
# instance-admin flag, the agent coming back online by itself, the grant and the audit
# chain. Every request is over https with curl --cacert; no verification is switched
# off. A plain-HTTP baseline is not supported, because upgrading a plain-HTTP install is
# not (D-07). One PASS or FAIL line per check.
#
# The baseline is UPGRADE_BASE_REF, a commit (CI passes the pull request's base, or the
# previous commit on a push). It is BUILT here from a detached git worktree with the
# same recipe as e2e-image (including the web SBOM, and LICENSE and NOTICE from that
# revision's own tree, when that revision's Dockerfile copies them), not pulled: there
# is no released image before v0.1.0 and the repository is private, so a registry has
# nothing to offer and a commit is the only baseline that is both available and honest. The worktree and the build context
# are removed on exit, even when the smoke fails. Needs Docker with buildx, pnpm, curl
# and jq, and the ref reachable in this clone (CI checks out with fetch-depth 0).
UPGRADE_BASE_REF ?= origin/main
UPGRADE_BASE_DIR := .devdata/upgrade-base
UPGRADE_BASE_CTX := .devdata/upgrade-base-ctx
upgrade-smoke: e2e-image agent-image
	@set -e; \
	cleanup() { git worktree remove --force $(UPGRADE_BASE_DIR) >/dev/null 2>&1 || true; git worktree prune; rm -rf $(UPGRADE_BASE_DIR) $(UPGRADE_BASE_CTX); }; \
	trap cleanup EXIT; \
	cleanup; \
	mkdir -p .devdata; \
	git worktree add --detach $(UPGRADE_BASE_DIR) '$(UPGRADE_BASE_REF)'; \
	pnpm -C $(UPGRADE_BASE_DIR)/web install --frozen-lockfile; \
	pnpm -C $(UPGRADE_BASE_DIR)/web build; \
	touch $(UPGRADE_BASE_DIR)/web/dist/.gitkeep; \
	mkdir -p $(UPGRADE_BASE_CTX)/linux/amd64; \
	if grep -q 'COPY LICENSE NOTICE' $(UPGRADE_BASE_DIR)/Dockerfile; then \
		cp $(UPGRADE_BASE_DIR)/LICENSE $(UPGRADE_BASE_DIR)/NOTICE $(UPGRADE_BASE_CTX)/; \
	fi; \
	(cd $(UPGRADE_BASE_DIR) && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o $(CURDIR)/$(UPGRADE_BASE_CTX)/linux/amd64/tierplan ./cmd/tierplan); \
	if grep -q 'build/sbom/' $(UPGRADE_BASE_DIR)/Dockerfile; then \
		(cd $(UPGRADE_BASE_DIR) && scripts/web-sbom.sh $(CURDIR)/$(UPGRADE_BASE_CTX)/build/sbom/tierplan-web.spdx.json); \
	fi; \
	docker buildx build --platform linux/amd64 -f $(UPGRADE_BASE_DIR)/Dockerfile -t tierplan:base --load $(UPGRADE_BASE_CTX); \
	BASE_IMAGE=tierplan:base HEAD_IMAGE=tierplan:e2e AGENT_IMAGE=tierplan-agent:dev scripts/upgrade-smoke.sh

# The widget of docs/homepage.md rendered by a real Homepage (the version and digest
# pinned in scripts/homepage-smoke.sh) against a real TierPlan, in two product states and
# with a revoked token, read off the page in Chromium (DOC-09, D-28 to D-31). It does not
# depend on e2e-image: the e2e job has just built tierplan:e2e and building it again costs
# minutes, so run `make e2e-image` first when the image is not there. Needs Docker, curl,
# jq and Node; the Chromium of e2e/ is installed here (E2E_BROWSER_ARGS as for e2e-copy).
homepage-smoke:
	pnpm -C e2e install --frozen-lockfile
	pnpm -C e2e exec playwright install $(E2E_BROWSER_ARGS)
	scripts/homepage-smoke.sh

# The restore-over-a-running-container proof (D-30, PLAT-03, RESEARCH A3/A5): in the
# shipped image with no restart policy, restore a backup through the web UI's API and
# check that TierPlan re-executed itself with PID 1 intact (same State.Pid, StartedAt and
# RestartCount), the restored accounts sign in, an account made after the backup does not,
# and the audit chain verifies. RESTART_MODE=exit proves the fallback (the process
# exits and a restart policy starts it) with the same checks. One PASS or FAIL line per
# check; the last line is RESTORE SMOKE PASS. Needs Docker, curl, jq and tar.
restore-smoke: e2e-image
	scripts/restore-smoke.sh

# Every install shape on the dev swarm, with a build stamped as an older release so that the
# published one is offered (SELF-01, SELF-02; D-48): TierPlan names its own shape, reading it
# changes nothing, and the manual steps of docker run, compose and a swarm service work as they are
# written. One PASS or FAIL line per check; the last line is INSTALL SHAPE SMOKE PASS. Needs the dev
# swarm (scripts/dev-swarm.sh up), so it is not part of CI. It leaves tierplan:e2e stamped v0.3.0.
install-shape-smoke:
	$(MAKE) e2e-image VERSION=v0.3.0
	scripts/install-shape-smoke.sh

# The manual steps that About prints for docker run and compose, run by a shell on a throwaway
# docker:29-dind engine with the local build in the place of the published image, then the way back.
# VERSION=v0.3.0 as above. Needs Docker with buildx, curl, jq, openssl, python3 and the public
# registry. Not part of CI.
manual-steps-smoke:
	$(MAKE) e2e-image VERSION=v0.3.0
	scripts/manual-steps-smoke.sh

# TierPlan's update of itself on real engines: good, failing, slow and killed (SELF-05, SELF-08;
# scripts/self-update-smoke.sh). SELF_UPDATE_ENGINES (default 29) and SELF_UPDATE_SCENARIOS (default
# good, all for every one) say what runs; all 17 scenarios on one engine take about 25 minutes. The
# images are builds of this tree: the old server (v0.5.0) with the tag selfupdatetest, and as v0.5.1
# one ordinary build and one for each fault of a test build. Their tags are of this run only and are
# removed at the end. Needs Docker with buildx, pnpm, curl, jq, openssl and python3. To start from a
# published release instead of the old server built here, set SELF_UPDATE_OLD_IMAGE to its image,
# pulled beforehand, and SELF_UPDATE_OLD_VERSION and SELF_UPDATE_NEW_VERSION to the two versions.
SELF_UPDATE_DIST := .devdata/dist-selfupdate
SELF_UPDATE_FAULTS := github.com/ianglennon/tierplan/internal/selfupdate/faults
# Shell text for the two targets below: the tags of this run (tierplan-selfupdate:NAME-PID, removed at
# the end for every NAME of $$images) and build NAME VERSION TAGS FAULT, which builds one of them. The
# shell is dash, which runs no EXIT trap when a signal ends it, so an interrupt has to exit of itself.
define SELF_UPDATE_BUILD
set -e; tag=tierplan-selfupdate; run=$$$$; dist=$(SELF_UPDATE_DIST); \
trap 'exit 130' INT TERM HUP; \
trap 'for i in '"$$images"'; do docker rmi "tierplan-selfupdate:$$i-'"$$run"'" >/dev/null 2>&1 || true; done' EXIT; \
mkdir -p "$$dist/linux/amd64" "$$dist/build/sbom"; cp $(WEB_SBOM) "$$dist/build/sbom/tierplan-web.spdx.json"; cp LICENSE NOTICE "$$dist/"; \
build() { \
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags "$$3" \
    -ldflags "-X $(PKG).Version=$$2 -X $(SELF_UPDATE_FAULTS).Server=$$4" -o "$$dist/linux/amd64/tierplan" ./cmd/tierplan; \
  docker buildx build -q --platform linux/amd64 -f Dockerfile -t "$$tag:$$1-$$run" --load "$$dist" >/dev/null; \
}
endef
self-update-smoke: web web-sbom
	@images="old new schema slow timeout sick"; \
	$(SELF_UPDATE_BUILD); \
	build old v0.5.0 selfupdatetest ""; \
	new=$${SELF_UPDATE_NEW_VERSION:-v0.5.1}; \
	build new $$new "" ""; \
	build schema $$new selfupdatetest exit; \
	build slow $$new selfupdatetest slow; \
	build timeout $$new selfupdatetest never_ready; \
	build sick $$new selfupdatetest sick; \
	OLD_IMAGE=$${SELF_UPDATE_OLD_IMAGE:-$$tag:old-$$run} NEW_IMAGE=$$tag:new-$$run NEW_IMAGE_SCHEMA=$$tag:schema-$$run NEW_IMAGE_SLOW=$$tag:slow-$$run \
	  NEW_IMAGE_TIMEOUT=$$tag:timeout-$$run NEW_IMAGE_SICK=$$tag:sick-$$run scripts/self-update-smoke.sh

# One update through the start route on a real engine, forward and back (52-28, D-56;
# scripts/self-update-route-smoke.sh): v0.5.0 downloads v0.5.1 from a registry inside the throwaway
# engine and updates to it, then v0.5.1 takes v0.5.2, which dies after its migration, once it has
# served for a while, and comes back.
# All three are builds of this tree with the tag selfupdatetest, which alone takes releases from a
# file. About 5 minutes after the build. Needs Docker with buildx, pnpm, curl, jq, openssl, python3
# and the image registry:2.
self-update-route-smoke: web web-sbom
	@images="old good bad"; \
	$(SELF_UPDATE_BUILD); \
	build old v0.5.0 selfupdatetest ""; \
	build good v0.5.1 selfupdatetest ""; \
	build bad v0.5.2 selfupdatetest exit_ready; \
	OLD_IMAGE=$$tag:old-$$run GOOD_IMAGE=$$tag:good-$$run BAD_IMAGE=$$tag:bad-$$run scripts/self-update-route-smoke.sh

# TierPlan's update of itself in all four install shapes on the dev swarm (53-24, D-39, D-40;
# scripts/self-update-shapes-smoke.sh): docker run, compose, a swarm service made by hand and the
# stack of the swarm guide are each installed on the first manager, updated, rolled back and, where
# the shape has them, their file corrected and the way back by hand of docs/upgrade.md run. SHAPES
# names the shapes, by default all four. The three server images are those of the route smoke; the
# agent of the witness environment is built beside them. About 10 minutes after the build. Needs the
# dev swarm (scripts/dev-swarm.sh up), Docker with buildx, pnpm, curl, jq, openssl, python3 and the
# images registry:2, alpine:latest and docker:29-dind. Not part of CI.
self-update-shapes-smoke: web web-sbom
	@images="old good bad agent"; \
	$(SELF_UPDATE_BUILD); \
	build old v0.5.0 selfupdatetest ""; \
	build good v0.5.1 selfupdatetest ""; \
	build bad v0.5.2 selfupdatetest exit_ready; \
	ctx=$$dist/agent-ctx; rm -rf "$$ctx"; mkdir -p "$$ctx/linux/amd64" "$$ctx/agent/image"; \
	cp -R agent/image/state "$$ctx/agent/image/state"; cp LICENSE NOTICE "$$ctx/"; \
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go -C agent build -trimpath -ldflags "-s -w -X $(AGENT_VERSION_PKG).Version=v0.5.0" \
	  -o "$(CURDIR)/$$ctx/linux/amd64/tierplan-agent" ./cmd/tierplan-agent; \
	docker buildx build -q --platform linux/amd64 -f agent/Dockerfile -t "$$tag:agent-$$run" --load "$$ctx" >/dev/null; \
	OLD_IMAGE=$$tag:old-$$run GOOD_IMAGE=$$tag:good-$$run BAD_IMAGE=$$tag:bad-$$run AGENT_IMAGE=$$tag:agent-$$run \
	  scripts/self-update-shapes-smoke.sh

# The update of the proxies, keepalived and the agents that follows an update of TierPlan, on the dev
# swarm and a throwaway standalone host (54-30, D-36; scripts/rollout-smoke.sh): a successful one, a
# proxy that never becomes ready, an agent that never connects and an ended rollout.
# ROLLOUT_SCENARIOS takes scenarios from the front of "success proxy agent end", by default all
# four. The images are builds of this tree as v0.5.0 to v0.5.4, the server with the tag
# selfupdatetest, plus the mute agent and the two proxies that never become ready. Their tags
# (tierplan-rollout-*) stay on this engine, so that a second run builds only what changed: a server
# image is left as it is while its sources are. Needs a dev swarm (scripts/dev-swarm.sh up; another
# one than the usual is named by DEV_SWARM_PREFIX and DEV_SWARM_SUBNET, for both),
# Docker with buildx, pnpm, curl, jq, openssl and the images registry:2, nginx:alpine and
# docker:29-dind. About an hour and a half after the build. Not part of CI.
ROLLOUT_IMAGES := tierplan-rollout
ROLLOUT_VERSIONS := v0.5.0 v0.5.1 v0.5.2 v0.5.3 v0.5.4
rollout-smoke: web web-sbom
	@set -e; dist=.devdata/dist-rollout; \
	mkdir -p "$$dist/linux/amd64" "$$dist/build/sbom"; cp $(WEB_SBOM) "$$dist/build/sbom/tierplan-web.spdx.json"; cp LICENSE NOTICE "$$dist/"; \
	sources=$$(git ls-files -z -co --exclude-standard -- cmd internal proto web go.mod go.sum Dockerfile LICENSE NOTICE \
	  | grep -zv '_test\.go$$' | xargs -0 sha256sum | sha256sum | cut -c1-16); \
	for v in $(ROLLOUT_VERSIONS); do \
	  [ "$$(docker image inspect -f '{{index .Config.Labels "tierplan.p54.sources"}}' $(ROLLOUT_IMAGES)-server:$$v 2>/dev/null)" != "$$sources" ] || continue; \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags selfupdatetest -ldflags "-X $(PKG).Version=$$v" -o "$$dist/linux/amd64/tierplan" ./cmd/tierplan; \
	  docker buildx build -q --builder default --platform linux/amd64 -f Dockerfile --label "tierplan.p54.sources=$$sources" \
	    -t $(ROLLOUT_IMAGES)-server:$$v --load "$$dist" >/dev/null; \
	done
	@set -e; for v in $(ROLLOUT_VERSIONS); do \
		$(MAKE) --no-print-directory agent-image AGENT_TAG=$(ROLLOUT_IMAGES)-agent:$$v AGENT_VERSION=$$v; \
		$(MAKE) --no-print-directory ingress-image INGRESS_TAG=$(ROLLOUT_IMAGES)-ingress:$$v INGRESS_VERSION=$$v; \
	done
	@$(MAKE) --no-print-directory keepalived-image KEEPALIVED_TAG=$(ROLLOUT_IMAGES)-keepalived:v0.5.0
	@set -e; for v in $(ROLLOUT_VERSIONS); do docker tag $(ROLLOUT_IMAGES)-keepalived:v0.5.0 $(ROLLOUT_IMAGES)-keepalived:$$v; done; \
	mkdir -p $(BROKEN_AGENT_CTX); \
	CGO_ENABLED=0 GOOS=linux GOARCH=$(AGENT_ARCH) go build -trimpath -buildvcs=false -ldflags "-s -w" -o $(BROKEN_AGENT_CTX)/mute $(BROKEN_AGENT_DIR)/mute.go; \
	$(BROKEN_AGENT_BUILD) --target mute --build-arg BASE=$(ROLLOUT_IMAGES)-agent:v0.5.3 -t $(ROLLOUT_IMAGES)-agent:mute $(BROKEN_AGENT_CTX); \
	for v in v0.5.2 v0.5.4; do \
	  docker buildx build --builder default --platform linux/$(INGRESS_ARCH) -f $(BROKEN_PROXY_DIR)/Dockerfile \
	    --build-arg BASE=$(ROLLOUT_IMAGES)-ingress:$$v -t $(ROLLOUT_IMAGES)-ingress:broken-$$v --load $(BROKEN_PROXY_DIR); \
	done
	SERVER_IMAGES=$(ROLLOUT_IMAGES)-server AGENT_IMAGES=$(ROLLOUT_IMAGES)-agent INGRESS_IMAGES=$(ROLLOUT_IMAGES)-ingress \
	  KEEPALIVED_IMAGES=$(ROLLOUT_IMAGES)-keepalived scripts/rollout-smoke.sh

# The same update on a virtual machine that loses its power in the middle of it, forward and back (D-22,
# D-47; scripts/self-update-reboot.sh). TIERPLAN_REBOOT_AT names the stages, by default all eight. About
# 15 minutes. Needs /dev/kvm, Docker with buildx, pnpm, curl, jq, openssl, python3 and ssh, and fetches
# Debian's cloud image and Docker's packages. Not part of CI.
self-update-reboot: web web-sbom
	@images="old new schema"; \
	$(SELF_UPDATE_BUILD); \
	build old v0.5.0 selfupdatetest ""; \
	build new v0.5.1 "" ""; \
	build schema v0.5.1 selfupdatetest exit; \
	OLD_IMAGE=$$tag:old-$$run NEW_IMAGE=$$tag:new-$$run NEW_IMAGE_SCHEMA=$$tag:schema-$$run scripts/self-update-reboot.sh

# The images that TestServerSelfUpdate and TestServerSelfUpdateCompose (internal/agents, tag swarm)
# update between, a prerequisite of test-swarm: the old server (v0.5.0), the new one (v0.5.1) and one
# whose new server ends after its migration (v0.5.2), all builds of this tree with the tag
# selfupdatetest under fixed local tags. The runs use the API only, so no pnpm is needed: web/dist is
# taken as it is, and the list of the web packages is an empty one.
SELF_UPDATE_TEST_DIST := .devdata/dist-selfupdate-test
self-update-test-images:
	@set -e; dist=$(SELF_UPDATE_TEST_DIST); \
	mkdir -p "$$dist/linux/amd64" "$$dist/build/sbom"; cp LICENSE NOTICE "$$dist/"; \
	printf '{}\n' >"$$dist/build/sbom/tierplan-web.spdx.json"; \
	build() { \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags selfupdatetest \
	    -ldflags "-X $(PKG).Version=$$2 -X $(SELF_UPDATE_FAULTS).Server=$$3" -o "$$dist/linux/amd64/tierplan" ./cmd/tierplan; \
	  docker buildx build -q --platform linux/amd64 -f Dockerfile -t "tierplan-selfupdate-test:$$1" --load "$$dist" >/dev/null; \
	}; \
	build old v0.5.0 ""; \
	build new v0.5.1 ""; \
	build bad v0.5.2 exit

# The clipboard fallback in a real Chromium on an insecure origin (http://tierplan.test
# mapped to 127.0.0.1, so there is no navigator.clipboard), against the real
# CopyableCode plain, inside a Dialog and inside an AlertDialog (G-02-1a). jsdom
# cannot show that bug. Needs no Docker.
e2e-copy:
	pnpm -C web install --frozen-lockfile
	pnpm -C e2e install --frozen-lockfile
	pnpm -C e2e exec playwright install $(E2E_BROWSER_ARGS)
	pnpm -C e2e exec playwright test -c playwright.copy.config.ts

# The built API reference in a real Chromium, with no network: opened from disk, searched, an
# operation opened, scrolled to the end and closed, with every request to anything but a file, blob or
# data URL recorded and any one of them a failure (plan 45-03, AM-03). A target of its own because the
# gen-check runners have no browser; the e2e job has one. Needs no Docker.
api-reference-browser: api-reference
	pnpm -C e2e install --frozen-lockfile
	pnpm -C e2e exec playwright install $(E2E_BROWSER_ARGS)
	node e2e/api-reference/offline.mjs build/api/tierplan-api-reference.html

# The certificate the proxy serves is generated here (7 days, SANs 127.0.0.1,
# localhost and the proxy's address on the compose network) with its SPKI pin,
# which the agent spec gives the agent as TIERPLAN_AGENT_PIN. The agent image is
# built and loaded into the remote host's Docker under the name the install
# command uses for an edge server, so the run needs no registry.
# The browser runs in the stack (the browser service, out of reach of the host's
# network changes), from the e2e packages installed first; the local install is
# for the copy suite and for running a spec by hand without the stack's browser.
# The stack is always torn down, with its volumes, whatever the tests do, and
# the exit status is the tests' own. A failed run prints the container logs.
E2E_BROWSER_WS = ws://127.0.0.1:$${TIERPLAN_E2E_BROWSER_PORT:-8444}/
e2e: e2e-image agent-image
	@set -e; \
	go run scripts/e2e-cert.go -out $(E2E_TLS); \
	pnpm -C e2e install --frozen-lockfile; \
	trap '$(E2E_COMPOSE) down -v --remove-orphans' EXIT; \
	$(E2E_COMPOSE) up -d --wait || { $(E2E_COMPOSE) logs --no-color --tail 100; exit 1; }; \
	docker save tierplan-agent:dev | $(E2E_COMPOSE) exec -T agenthost docker load; \
	$(E2E_COMPOSE) exec -T agenthost docker tag tierplan-agent:dev ghcr.io/ianglennon/tierplan-agent:edge; \
	pnpm -C e2e exec playwright install $(E2E_BROWSER_ARGS); \
	status=0; \
	TIERPLAN_E2E_BROWSER_WS=$(E2E_BROWSER_WS) pnpm -C e2e exec playwright test $(E2E_ARGS) || status=$$?; \
	if [ "$$status" -ne 0 ]; then \
		$(E2E_COMPOSE) logs --no-color --tail 100 tierplan || true; \
		$(E2E_COMPOSE) logs --no-color --tail 50 caddy || true; \
		$(E2E_COMPOSE) exec -T agenthost docker logs --tail 50 tierplan-agent || true; \
	fi; \
	exit $$status
