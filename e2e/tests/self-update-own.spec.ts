// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// What the pages of TierPlan's own service, stack and container show, in a real browser at the width
// of a phone and of a desktop (SELF-06; D-55): what the server refuses is not offered, or says why,
// the link goes to About, the logs and the copy items work, and nothing scrolls sideways. At the small
// width the names are of 255 characters, none of them with a place to break.
//
// The server under test runs in no swarm, so every answer about the environments, their services,
// stacks and containers comes from this file, typed by the types generated from openapi.json. No
// request that changes anything reaches that server: the questions the pages ask with a POST are
// answered here, and every other such request fails the test. The other reads are the server's own.

import type { BrowserContext, Locator, Page, Route } from "@playwright/test";

import type { components } from "../../web/src/api/schema";
import { AUTH_STATE, at, BASE_PATH, ORIGIN } from "./env";
import { expect, PHONE, test } from "./helpers";
import { open, screens, settle } from "./self-update-screens";

type S = components["schemas"];

test.use({ storageState: AUTH_STATE, viewport: PHONE });
// Each test here loads pages many times over and checks a screen after each.
test.describe.configure({ timeout: 90_000 });

const DESKTOP = { width: 1280, height: 860 } as const;

const SWARM = "01950000-0000-7000-8000-0000000000e1";
const HOST = "01950000-0000-7000-8000-0000000000e2";
const STACK_ID = "01950000-0000-7000-8000-0000000000a1";
const OTHER_STACK_ID = "01950000-0000-7000-8000-0000000000a2";
const SERVICE_ID = "k3v9q2m7t1x8w4n6r5p0s2d8f";
const NEIGHBOUR_ID = "h7c2b9n4m6v1z8x3k5j0l2q4w";
const SECRET_ID = "s4n8d2f6g1h3j5k7l9z0x2c4v";
const NODE_ID = "n1o2d3e4i5d6a7b8c9d0e1f2g";
const DIGEST = `sha256:${"0123456789abcdef".repeat(4)}`;
const AT = "2026-12-20T10:00:00Z";

// What the server says in an own_stack refusal, kept by it as why an automatic deploy did not run.
const OWN_STACK_SENTENCE =
  "This is the stack TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed.";

const SERVICE_REASON = "TierPlan runs in this service. Update it in Settings > About.";
const STACK_REASON = "TierPlan runs in this stack. Update it in Settings > About.";
const PROJECT_REASON = "TierPlan runs in this project. Update it in Settings > About.";
const MARK = "TierPlan (this instance)";

// The names of the objects. PLAIN is what the pictures show; LONG is what has to fit.
interface Cast {
  env: string;
  host: string;
  // The swarm stack, and the compose project, TierPlan runs in.
  stack: string;
  own: string;
  neighbour: string;
  container: string;
  neighbourContainer: string;
  secret: string;
  node: string;
}

const PLAIN: Cast = {
  env: "prod-swarm",
  host: "media-host",
  stack: "tierplan",
  own: "tierplan_server",
  neighbour: "tierplan_proxy",
  container: "tierplan-server-1",
  neighbourContainer: "tierplan-proxy-1",
  secret: "tierplan_smtp_password",
  node: "swarm-manager-01",
};

// A word of this length, 255 characters where not said, with no place to break it in.
const long = (word: string, length = 255) =>
  word.repeat(Math.ceil(length / word.length)).slice(0, length);

const LONG: Cast = {
  // An environment's name has at most 64 characters.
  env: long("productionswarm", 64),
  host: long("mediahost", 64),
  stack: long("tierplanstack"),
  own: long("tierplanserverservice"),
  neighbour: long("tierplanproxyservice"),
  container: long("tierplanservercontainer"),
  neighbourContainer: long("tierplanproxycontainer"),
  // Swarm takes 64 characters for a secret, and the next version adds three.
  secret: long("tierplansmtppassword", 61),
  node: long("swarmmanagernode"),
};

const VIEWS = [
  { view: "375px, names of 255 characters", cast: LONG, viewport: PHONE, shots: "" },
  { view: "375px", cast: PLAIN, viewport: PHONE, shots: "phone" },
  { view: "desktop width", cast: PLAIN, viewport: DESKTOP, shots: "desktop" },
] as const;

// The server the browser is given. gitBacked makes the own stack one from a git repository.
class OwnServer {
  // The requests that nothing here answers. The test fails on any.
  readonly unexpected: string[] = [];
  gitBacked = false;

  constructor(readonly cast: Cast) {}

  async serve(context: BrowserContext): Promise<void> {
    await context.route(new RegExp(`^https://[^/]+${BASE_PATH}/api/`), (route) =>
      this.handle(route),
    );
  }

  private async handle(route: Route): Promise<void> {
    const request = route.request();
    const method = request.method();
    const url = new URL(request.url());
    const path = url.pathname.slice(BASE_PATH.length);
    if (method !== "GET" && method !== "HEAD") return this.question(route, method, path);

    switch (path) {
      // The real server's stream would put its own environments over the ones answered here.
      case "/api/environments/stream":
        return this.stream(
          route,
          `event: snapshot\nretry: 3600000\ndata: ${JSON.stringify(this.environments())}\n\n`,
        );
      case "/api/environments":
        return this.json(route, this.environments());
      case "/api/stacks":
        return this.json(route, this.fleet());
      case "/api/warnings":
      case "/api/environments/warnings":
      case "/api/me/warnings":
        return this.json(route, { items: [] });
    }
    const [, envId, rest] = /^\/api\/env\/([^/]+)\/(.*)$/.exec(path) ?? [];
    if (envId !== SWARM && envId !== HOST) return route.continue();
    if (rest === "events/stream") return this.stream(route, "");
    if (rest === "events") {
      return this.json(route, { items: [] } satisfies S["EventListBody"]);
    }
    if (rest === "vulns/summary") return this.json(route, this.vulns());
    const answer = envId === SWARM ? this.swarmRead(rest ?? "") : this.hostRead(rest ?? "");
    if (rest === `services/${SERVICE_ID}/logs/stream`) return this.logs(route);
    if (answer === undefined) {
      this.unexpected.push(`${method} ${path}`);
      return route.fulfill({ status: 404, json: { status: 404, title: "x", type: "not_found" } });
    }
    return this.json(route, answer);
  }

  // A request that is not a read. None reaches the server under test: the two questions the pages
  // ask with a POST and the note of an environment a person opened are answered, and everything else
  // would change something.
  private async question(route: Route, method: string, path: string): Promise<void> {
    if (method === "PUT" && path.startsWith("/api/me/recent-environments/")) {
      return route.fulfill({ status: 204 });
    }
    if (method === "POST" && path === `/api/env/${SWARM}/stacks/${STACK_ID}/review`) {
      return this.json(route, this.review());
    }
    if (method === "POST" && path === `/api/env/${SWARM}/secrets/${SECRET_ID}/rotate/preview`) {
      return this.json(route, this.rotatePreview());
    }
    this.unexpected.push(`${method} ${path}`);
    await route.abort("blockedbyclient");
  }

  private async json(route: Route, body: unknown): Promise<void> {
    await route.fulfill({ json: body });
  }

  private async stream(route: Route, body: string): Promise<void> {
    await route.fulfill({ contentType: "text/event-stream", body: `: open\n\n${body}` });
  }

  private async logs(route: Route): Promise<void> {
    const lines = [
      { t: "2026-12-29T08:00:01Z", s: "o", m: "level=INFO msg=listening addr=:7480" },
      { t: "2026-12-29T08:00:02Z", s: "o", m: "level=INFO msg=ready" },
    ];
    await this.stream(
      route,
      `event: ready\ndata: {"tty":false,"tasks":[]}\n\n` +
        `event: log\ndata: ${JSON.stringify({ lines })}\n\n`,
    );
  }

  private environments(): S["EnvironmentListBody"] {
    const env = (
      id: string,
      name: string,
      envType: "swarm" | "standalone",
    ): S["EnvironmentBody"] => ({
      id,
      name,
      kind: "local",
      envType,
      type: envType === "swarm" ? "swarm-manager" : "standalone",
      createdAt: AT,
      enabled: true,
      engine: {},
      engineVersion: "29.0.0",
      agentVersion: null,
      isLocalSocket: true,
      isSelfHost: true,
      lastSeen: AT,
      status: { state: "online" },
      updateAvailable: false,
      addressSpace: null,
      agents: null,
      failingServices: null,
      nodes: null,
    });
    return {
      items: [env(SWARM, this.cast.env, "swarm"), env(HOST, this.cast.host, "standalone")],
    };
  }

  private summary(envId: string): S["EnvironmentSummaryBody"] {
    const swarm = envId === SWARM;
    return {
      environment: {
        id: envId,
        name: swarm ? this.cast.env : this.cast.host,
        status: { state: "online" },
        type: swarm ? "swarm-manager" : "standalone",
      },
      counts: {
        containers: 2,
        containersRunning: 2,
        containersStopped: 0,
        images: 2,
        networks: 2,
        volumes: 1,
        ...(swarm ? { nodes: 1, services: 2 } : {}),
      },
      engine: { memTotal: 8_000_000_000, ncpu: 4, version: "29.0.0" },
      byNode: [],
      notReporting: [],
      isWorker: false,
      fetchedAt: AT,
    };
  }

  // Nothing of a host managed through the socket is scanned.
  private vulns(): S["VulnSummaryBody"] {
    const count = (n: number) => ({
      block: n,
      blockMin: 9,
      critical: n,
      estimated: n,
      fixable: n,
      high: n,
      ignored: n,
      low: n,
      medium: n,
      noFix: n,
      notify: n,
      notifyCritical: n,
      notifyHigh: n,
      notifyLow: n,
      notifyMedium: n,
      notifyMin: 4,
      unscored: n,
      worstScore: n,
    });
    return {
      blockMin: 9,
      notifyMin: 4,
      local: true,
      scanOn: false,
      scans: [],
      containers: [],
      services: [],
      stacks: [],
      environment: {
        id: "",
        name: "",
        nodeId: "",
        images: 0,
        unscanned: 0,
        state: "not_scanned",
        reason: "",
        failCode: "",
        dbAgeDays: 0,
        dbLevel: "none",
        verdict: count(0),
        coverage: {
          agentNeeded: 0,
          failed: 0,
          notScanned: 0,
          queued: 0,
          revoked: 0,
          scanning: 0,
          stale: 0,
          unscannable: 0,
        },
      },
    };
  }

  private updateOffer(): S["UpdateInfoBody"] {
    return {
      state: "update_available",
      reason: "",
      registry: "ghcr.io",
      repository: "ianglennon/tierplan",
      tag: "0.5",
      runningDigest: DIGEST,
      remoteDigest: `sha256:${"b".repeat(64)}`,
      changedPlatforms: [],
      checkedAt: AT,
      successAt: AT,
      note: "",
      task: false,
      refusal: "own_service",
    };
  }

  private serviceItem(own: boolean): S["ServiceItem"] {
    return {
      id: own ? SERVICE_ID : NEIGHBOUR_ID,
      name: own ? this.cast.own : this.cast.neighbour,
      image: own ? "ghcr.io/ianglennon/tierplan:0.5" : "caddy:2",
      mode: "replicated",
      running: 1,
      desired: 1,
      stack: this.cast.stack,
      tierplanStackId: STACK_ID,
      own,
      agent: false,
      ingress: false,
      hasPreviousSpec: true,
      ports: own ? ["7480:7480/tcp"] : ["443:443/tcp"],
      createdAt: AT,
      updatedAt: AT,
      updateState: "completed",
      updateMessage: "update completed",
      ...(own ? { update: this.updateOffer() } : {}),
    };
  }

  private serviceDetail(own: boolean): S["ServiceDetailBody"] {
    const item = this.serviceItem(own);
    return {
      id: item.id,
      name: item.name,
      mode: item.mode,
      running: 1,
      desired: 1,
      stack: item.stack,
      tierplanStackId: STACK_ID,
      own,
      agent: false,
      ingress: false,
      createdAt: AT,
      updatedAt: AT,
      image: { ref: `${item.image}@${DIGEST}`, tag: "0.5", digest: DIGEST, pinned: true },
      ports: [{ published: own ? 7480 : 443, target: 443, protocol: "tcp", mode: "host" }],
      mounts: own
        ? [{ type: "volume", source: "tierplan-data", target: "/data", readOnly: false }]
        : [],
      secrets: [
        {
          id: SECRET_ID,
          name: this.cast.secret,
          file: "smtp_password",
          uid: "0",
          gid: "0",
          mode: "0444",
        },
      ],
      configs: [],
      networks: [],
      env: [],
      envMasked: false,
      resources: { cpuLimit: 0, cpuReservation: 0, memoryLimit: 0, memoryReservation: 0 },
      placement: {
        constraints: [`node.hostname==${this.cast.node}`],
        preferences: [],
        maxReplicas: 0,
      },
      labels: {},
      updateStatus: "completed",
      updateMessage: "update completed",
      hasPreviousSpec: true,
      muted: false,
      ...(own ? { update: this.updateOffer() } : {}),
    };
  }

  private gitSummary(): S["StackGitSummary"] {
    return {
      repoId: "01950000-0000-7000-8000-0000000000b1",
      repoName: "homelab-stacks",
      repoHost: "git.example.com",
      repoPath: "ops/homelab-stacks",
      ref: "main",
      refKind: "branch",
      folder: "tierplan",
      composeFiles: ["compose.yaml"],
      deployedSha: "1".repeat(40),
      headSha: "2".repeat(40),
      behind: 1,
      behindCapped: false,
      checking: false,
      checkedAt: AT,
      status: "behind",
      pollEnabled: true,
      pollMinutes: 5,
      autoDeploy: true,
      autoDeployPaused: false,
      autoDeployOwner: { id: "01950000-0000-7000-8000-0000000000c1", name: "admin" },
      reasonCode: "auto_deploy_blocked",
      reasonDetail: OWN_STACK_SENTENCE,
    };
  }

  private stackItem(id: string, name: string, own: boolean, target: "swarm" | "standalone") {
    const git = own && this.gitBacked;
    return {
      id,
      name,
      target,
      source: git ? "git" : "inline",
      managed: true,
      state: "running",
      servicesRunning: 2,
      servicesTotal: 2,
      lastDeployedAt: AT,
      lastDeployedBy: "admin",
      hasDraft: false,
      ...(own ? { own: true } : {}),
      ...(git ? { git: this.gitSummary() } : {}),
      ...(own ? { update: { state: "update_available", count: 1, notCheckable: [] } } : {}),
    } satisfies S["StackItem"];
  }

  private stackDetail(envId: string): S["StackDetail"] {
    const swarm = envId === SWARM;
    return {
      ...this.stackItem(STACK_ID, this.cast.stack, true, swarm ? "swarm" : "standalone"),
      envId,
      sourceRef: "",
      createdAt: AT,
      createdBy: "admin",
      stopped: false,
      draftSavedAt: AT,
      draftSavedBy: "admin",
      janitor: { declared: false, excluded: false },
      rollback: { available: true, deployedAt: AT, deployedBy: "admin", revision: 1 },
      deployedRevision: 2,
    };
  }

  private stackServices(): S["StackServicesBody"] {
    const service = (own: boolean): S["StackServiceBody"] => ({
      id: own ? SERVICE_ID : NEIGHBOUR_ID,
      name: own ? this.cast.own : this.cast.neighbour,
      short: own ? "server" : "proxy",
      image: own ? "ghcr.io/ianglennon/tierplan:0.5" : "caddy:2",
      pinned: DIGEST,
      pinState: "pinned",
      mode: "replicated",
      running: 1,
      desired: 1,
      state: "running",
      ports: own ? ["7480:7480/tcp"] : ["443:443/tcp"],
      updateState: "completed",
      containers: [],
    });
    return { items: [service(true), service(false)] };
  }

  private stackList(envId: string): S["StackListBody"] {
    const target = envId === SWARM ? "swarm" : "standalone";
    return {
      items: [
        this.stackItem(STACK_ID, this.cast.stack, true, target),
        this.stackItem(OTHER_STACK_ID, "shop", false, target),
      ],
      total: 2,
      unfilteredTotal: 2,
      capped: false,
      discoveryFailed: false,
      kindCounts: { all: 2, managed: 2, unmanaged: 0 },
      statusCounts: {
        degraded: 0,
        stopped: 0,
        draft: 0,
        deployFailed: 0,
        drifted: 0,
        behind: this.gitBacked ? 1 : 0,
        syncError: 0,
      },
    };
  }

  private fleet(): S["AllStacksBody"] {
    const list = this.stackList(SWARM);
    return {
      groups: [
        {
          envId: SWARM,
          envName: this.cast.env,
          target: "swarm",
          stacks: list.items,
          counts: list.statusCounts,
          kindCounts: list.kindCounts,
          discoveryFailed: false,
        },
      ],
      failedEnvironments: [],
      total: list.total,
      unfilteredTotal: list.total,
      capped: false,
      statusCounts: list.statusCounts,
      kindCounts: list.kindCounts,
    };
  }

  private review(): S["StackReviewBody"] {
    const none = { added: 0, changed: 0, removed: 0 };
    return {
      draftVersion: 3,
      deployedSeq: 2,
      revision: 3,
      services: [
        {
          name: this.cast.own,
          short: "server",
          change: "changed",
          settings: 1,
          hiddenChanges: [],
          current: { image: "ghcr.io/ianglennon/tierplan:0.5" },
          next: { image: "ghcr.io/ianglennon/tierplan:0.6" },
        },
      ],
      summary: {
        services: { ...none, changed: 1 },
        networks: none,
        volumes: none,
        secrets: none,
        configs: none,
        imagesNew: 1,
        imagesPinned: 0,
        ownershipOnly: 0,
        revertsDrift: 0,
      },
      images: [],
      objects: [],
      pins: {},
      problems: [],
      needsAdmin: [],
      revertsDrift: [],
      revertsDriftUnavailable: false,
      yaml: { changedLines: 0, hunks: [], lines: [] },
    };
  }

  private rotatePreview(): S["RotatePreviewBody"] {
    const user = (own: boolean): S["RotateUserBody"] => ({
      serviceId: own ? SERVICE_ID : NEIGHBOUR_ID,
      service: own ? this.cast.own : "mailer",
      stack: "",
      file: "smtp_password",
      uid: "0",
      gid: "0",
      mode: "0444",
      skipped: own,
      ...(own ? { code: "own_service" as const } : {}),
    });
    return {
      id: SECRET_ID,
      kind: "secret",
      name: this.cast.secret,
      newName: `${this.cast.secret}_v2`,
      nameTaken: false,
      labels: {},
      templating: "",
      skipped: 1,
      users: [user(true), user(false)],
    };
  }

  private drift(): S["StackDriftBody"] {
    return {
      state: "none",
      count: 0,
      causes: 0,
      revision: 2,
      deployedAt: AT,
      deployedBy: "admin",
      checkedAt: AT,
      services: [],
    };
  }

  private swarmRead(rest: string): unknown {
    switch (rest) {
      case "summary":
        return this.summary(SWARM);
      case "services":
        return {
          items: [this.serviceItem(true), this.serviceItem(false)],
          total: 2,
          unfilteredTotal: 2,
          capped: false,
          noManager: false,
          fetchedAt: AT,
          statusCounts: { degraded: 0, updating: 0, problem: 0, loop: 0 },
        } satisfies S["ServiceListBody"];
      case `services/${SERVICE_ID}`:
        return this.serviceDetail(true);
      case `services/${NEIGHBOUR_ID}`:
        return this.serviceDetail(false);
      case `services/${SERVICE_ID}/rollout`:
      case `services/${NEIGHBOUR_ID}/rollout`:
        return {
          state: "none",
          message: "",
          updated: 0,
          total: 0,
          latestTaskError: "",
        } satisfies S["RolloutBody"];
      case `services/${SERVICE_ID}/spec`:
        return {
          version: 7,
          name: this.cast.own,
          mode: "replicated",
          stack: this.cast.stack,
          tierplanStackId: STACK_ID,
          agent: false,
          ingress: false,
          own: true,
          masked: true,
          spec: { Name: this.cast.own },
        } satisfies S["ServiceSpecBody"];
      case `services/${SERVICE_ID}/tasks`:
        return { global: false, retention: 5, total: 0, slots: [] } satisfies S["ServiceTasksBody"];
      case "nodes":
        return {
          items: [],
          total: 0,
          unfilteredTotal: 0,
          noManager: false,
          tasksKnown: true,
          fetchedAt: AT,
          counts: { managers: 1, workers: 0, drained: 0, down: 0 },
        } satisfies S["NodeListBody"];
      case "secrets":
        return {
          items: [
            {
              id: SECRET_ID,
              name: this.cast.secret,
              createdAt: AT,
              updatedAt: AT,
              labels: {},
              owner: "",
              ownerKind: "",
              tierplanStackId: "",
              ingress: false,
              usedBy: 2,
            },
          ],
          total: 1,
          unfilteredTotal: 1,
          capped: false,
        } satisfies S["SecretListBody"];
      case "stacks":
        return this.stackList(SWARM);
      case `stacks/${STACK_ID}`:
        return this.stackDetail(SWARM);
      case `stacks/${STACK_ID}/services`:
        return this.stackServices();
      case `stacks/${STACK_ID}/git`:
        return this.gitSummary();
      case `stacks/${STACK_ID}/drift`:
        return this.drift();
      case `stacks/${STACK_ID}/routes`:
        return { routes: [] } satisfies S["StackRoutesBody"];
      default:
        return undefined;
    }
  }

  private hostRead(rest: string): unknown {
    switch (rest) {
      case "summary":
        return this.summary(HOST);
      case "containers":
        return {
          items: [this.container(true), this.container(false)],
          nodes: [this.cast.host],
          notReporting: [],
          total: 2,
          unfilteredTotal: 2,
          truncated: false,
          stoppedCount: 0,
          statusCounts: { running: 2, exited: 0, paused: 0, restarting: 0, unhealthy: 0 },
        } satisfies S["ContainerListBody"];
      case "stacks":
        return this.stackList(HOST);
      case `stacks/${STACK_ID}`:
        return this.stackDetail(HOST);
      case `stacks/${STACK_ID}/services`:
        return this.stackServices();
      case `stacks/${STACK_ID}/drift`:
        return this.drift();
      case `stacks/${STACK_ID}/routes`:
        return { routes: [] } satisfies S["StackRoutesBody"];
      default:
        return undefined;
    }
  }

  private container(own: boolean): S["ContainerItem"] {
    return {
      id: own ? "1f".repeat(32) : "2e".repeat(32),
      name: own ? this.cast.container : this.cast.neighbourContainer,
      image: own ? "ghcr.io/ianglennon/tierplan:0.5" : "caddy:2",
      project: this.cast.stack,
      service: own ? "server" : "proxy",
      stack: this.cast.stack,
      tierplanStackId: STACK_ID,
      state: "running",
      status: "Up 3 days",
      health: own ? "healthy" : "none",
      node: this.cast.host,
      nodeId: NODE_ID,
      ports: own ? ["7480:7480/tcp"] : ["443:443/tcp"],
      isSelf: own,
      selfKind: own ? "server" : "",
      ingressOwned: false,
      readOnly: false,
      created: AT,
    };
  }
}

const main = (page: Page) => page.getByRole("main");
const button = (scope: Page | Locator, name: string | RegExp) =>
  scope.getByRole("button", { name, exact: typeof name === "string" });
const menuItem = (page: Page, name: string | RegExp) =>
  page.getByRole("menuitem", { name, exact: typeof name === "string" });
const toast = (page: Page, text: string) =>
  page.locator("[data-sonner-toast]").filter({ hasText: text });

// A control that is off says why: it is marked off, its description is the reason, and pressing it
// shows the reason and opens nothing. A person on a phone has no hover.
async function expectOff(control: Locator, reason: string, what: string) {
  await expect(control, what).toHaveAttribute("aria-disabled", "true");
  await expect(control, what).toHaveAccessibleDescription(reason);
}

async function press(page: Page, control: Locator, reason: string, what: string) {
  await expectOff(control, reason, what);
  // Playwright takes aria-disabled for disabled and would wait; a person can press it.
  await control.click({ force: true });
  await expect(toast(page, reason).first(), what).toBeVisible();
  await expect(page.getByRole("dialog"), what).toHaveCount(0);
  await expect(page.getByRole("alertdialog"), what).toHaveCount(0);
}

// What scrolls sideways in the page's body and is not the card of a table: a list's table is wider
// than a phone and scrolls inside its card.
async function scrollsBesideTables(page: Page): Promise<string[]> {
  return main(page).evaluate((root) =>
    [root, ...root.querySelectorAll<HTMLElement>("*")]
      .filter((el) => {
        const { overflowX } = getComputedStyle(el);
        const scrolls = overflowX === "auto" || overflowX === "scroll";
        return scrolls && el.scrollWidth > el.clientWidth + 1;
      })
      .filter((el) => !el.querySelector("table, [role=tablist]"))
      .map((el) => `${el.tagName} ${el.className}`),
  );
}

// A list is looked at as far as the screen holds it: the page does not scroll sideways, nothing but
// the table's card does, and the mark of TierPlan's own row is reached in that card.
async function expectList(
  page: Page,
  name: string,
  heading: string,
  look: (name: string, on: Locator[]) => Promise<void>,
): Promise<void> {
  const mark = main(page).getByText(MARK);
  await expect(mark, name).toBeVisible();
  await look(name, [main(page).getByRole("heading", { level: 1, name: heading })]);
  expect(await scrollsBesideTables(page), `${name}: scrolls sideways`).toEqual([]);
  await mark.scrollIntoViewIfNeeded();
  await expect(mark, name).toBeInViewport({ ratio: 0.99 });
  // Back to where the list opens.
  await main(page).evaluate((root) => {
    for (const el of root.querySelectorAll("*")) el.scrollLeft = 0;
  });
}

// A page of one object has tables in cards and a bar of tabs that scroll inside themselves. So it is
// looked at by what of it says that the object is TierPlan's own, by the page as a whole not scrolling
// sideways, and by nothing but those scrolling in its body.
async function expectObjectPage(
  page: Page,
  name: string,
  look: (name: string, on: Locator[], buttons?: Locator[]) => Promise<void>,
  on: Locator[],
  buttons: Locator[] = [],
): Promise<void> {
  await look(name, on, buttons);
  expect(await scrollsBesideTables(page), `${name}: scrolls sideways`).toEqual([]);
  // Back to the top, where the page opens.
  await page.evaluate(() => window.scrollTo(0, 0));
  await main(page).evaluate((root) => {
    for (let el: Element | null = root; el; el = el.parentElement) el.scrollTop = 0;
  });
}

// The picture of a screen, for a person to look at: where TIERPLAN_E2E_SCREENS names a folder.
async function shot(page: Page, shots: string, name: string): Promise<void> {
  const folder = process.env.TIERPLAN_E2E_SCREENS;
  if (!folder || !shots) return;
  // A toast of an earlier press is not part of the screen.
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 15_000 });
  await settle(page);
  await page.screenshot({ path: `${folder}/${name}-${shots}.png`, animations: "disabled" });
}

async function copied(page: Page): Promise<string> {
  return page.evaluate(() => navigator.clipboard.readText());
}

for (const { view, cast, viewport, shots } of VIEWS) {
  test.describe(`at ${view}`, () => {
    test.use({ viewport, permissions: ["clipboard-read", "clipboard-write"] });

    test("its own service: the list, the page, the logs, the edit page and a rotation", async ({
      page,
      tracker,
    }) => {
      const server = new OwnServer(cast);
      await server.serve(page.context());
      const { looked, expectScreen } = screens(server);
      const look = (name: string, on: Locator[], buttons: Locator[] = []) =>
        expectScreen(name, { page, tracker, on, buttons });
      const env = `/env/${SWARM}`;

      // The services list: the own service carries the mark, and its row's menu offers no change.
      await open(page, `${env}/services`);
      await expectList(page, "the services list", "Services", look);
      await shot(page, shots, "services-list");
      await button(main(page), `Actions for ${cast.own}`).click();
      for (const name of [/^Scale/, /^Force update/, /^Roll back/, /^Remove/]) {
        await expectOff(menuItem(page, name), SERVICE_REASON, `the list's ${name}`);
      }
      await shot(page, shots, "services-list-menu");
      await page.keyboard.press("Escape");

      // The service's page.
      await open(page, `${env}/services/${SERVICE_ID}`);
      const notice = main(page)
        .locator('[data-slot="alert"]')
        .filter({ hasText: "TierPlan runs in this service" });
      await expect(notice).toContainText(
        "It isn't changed from here. To update TierPlan, open Settings > About. You can still read its logs and inspect it.",
      );
      // The notice of a service of a stack says it can still be scaled and rolled back: not this one.
      await expect(main(page).getByText(/Managed by stack|You can still scale/)).toHaveCount(0);
      const off = ["Edit…", "Scale…", "Force update…", "Update"].map((name) =>
        button(main(page), name),
      );
      for (const control of off) {
        await expectOff(control, SERVICE_REASON, "the page's buttons");
      }
      const mark = main(page).getByText(MARK);
      await expectObjectPage(page, "the service page", look, [mark, notice], off);
      await shot(page, shots, "service-page");
      await press(page, button(main(page), "Scale…"), SERVICE_REASON, "Scale");

      await button(main(page), "More actions").click();
      for (const name of [/^Roll back/, /^Remove/]) {
        await expectOff(menuItem(page, name), SERVICE_REASON, `the page's ${name}`);
      }
      await shot(page, shots, "service-page-menu");
      await menuItem(page, "Copy service ID").click();
      expect(await copied(page)).toBe(SERVICE_ID);

      await page.getByRole("tab", { name: "Logs" }).click();
      await expect(main(page).getByText("msg=ready")).toBeVisible();
      await expectObjectPage(page, "the logs of the service", look, [notice]);

      await notice.getByRole("link", { name: "Open About" }).click();
      await expect(page).toHaveURL(`${ORIGIN}${at("/settings/about")}`);
      await expect(page.getByRole("heading", { name: "How TierPlan was installed" })).toBeVisible();

      // The edit page, which only its address reaches.
      await open(page, `${env}/services/${SERVICE_ID}/edit`);
      const cannot = main(page).getByText("TierPlan's own service can't be edited here");
      await expect(cannot).toBeVisible();
      await expect(button(main(page), /Review|Save|Apply/)).toHaveCount(0);
      await expect(main(page).getByRole("link", { name: "Back to service" })).toBeVisible();
      await look("the edit page", [main(page)]);
      await shot(page, shots, "service-edit-page");

      // A service beside it in the same stack: its notice does not offer a deploy.
      await open(page, `${env}/services/${NEIGHBOUR_ID}`);
      const neighbour = main(page)
        .locator('[data-slot="alert"]')
        .filter({ hasText: "TierPlan runs in this stack, so it isn't deployed from here." });
      await expect(neighbour).toContainText(
        "You can still scale, force update and roll back here, until your own file sets those again.",
      );
      await expect(button(main(page), "Scale…")).not.toHaveAttribute("aria-disabled", "true");
      await expectObjectPage(page, "the page of a neighbour", look, [neighbour]);
      await shot(page, shots, "neighbour-page");

      // A rotation of a secret the own service uses.
      await open(page, `${env}/secrets`);
      await button(main(page), `New version of ${cast.secret}`).click();
      const dialog = page.getByRole("dialog");
      // The value of this test is no secret of anything.
      await dialog.getByLabel("Value", { exact: true }).fill("an example value");
      await button(dialog, "Review services").click();
      await expect(dialog).toContainText(
        "TierPlan runs in this service. Point it at the new secret yourself",
      );
      await expect(dialog).toContainText("TierPlan leaves 1 service as it is.");
      await expectScreen("the rotation dialog", { page, tracker, on: [dialog], covering: true });
      await dialog.getByText("TierPlan leaves 1 service as it is.").scrollIntoViewIfNeeded();
      await shot(page, shots, "rotate-dialog");

      expect(looked).toEqual([
        "the services list",
        "the service page",
        "the logs of the service",
        "the edit page",
        "the page of a neighbour",
        "the rotation dialog",
      ]);
    });

    test("its own stack: both lists, the page, the review and the git tab", async ({
      page,
      tracker,
    }) => {
      const server = new OwnServer(cast);
      await server.serve(page.context());
      const { looked, expectScreen } = screens(server);
      const look = (name: string, on: Locator[], buttons: Locator[] = []) =>
        expectScreen(name, { page, tracker, on, buttons });
      const env = `/env/${SWARM}`;

      await open(page, `${env}/stacks`);
      await expect(main(page)).toContainText(`Stacks on ${cast.env}.`);
      await expectList(page, "the stacks of the swarm", "Stacks", look);
      await shot(page, shots, "stack-list");
      await button(main(page), `Actions for ${cast.stack}`).click();
      for (const name of [/^Stop/, /^Remove/]) {
        await expectOff(menuItem(page, name), STACK_REASON, `the list's ${name}`);
      }
      await shot(page, shots, "stack-list-menu");
      await page.keyboard.press("Escape");

      await open(page, "/stacks");
      await expectList(page, "the stacks of all environments", "Stacks", look);
      await shot(page, shots, "stack-list-all");
      await button(main(page), `Actions for ${cast.stack}`).click();
      for (const name of [/^Stop/, /^Remove/]) {
        await expectOff(menuItem(page, name), STACK_REASON, `the fleet list's ${name}`);
      }
      await page.keyboard.press("Escape");

      await open(page, `${env}/stacks/${STACK_ID}`);
      const notice = main(page)
        .locator('[data-slot="alert"]')
        .filter({ hasText: "It isn't deployed, stopped or removed from here." });
      await expect(notice).toContainText(
        "It isn't deployed, stopped or removed from here. To update TierPlan, open Settings > About. You can still edit the draft, compare it and read the logs.",
      );
      const off = [/^Update stack/, "Update images…", "Stop stack…"].map((name) =>
        button(main(page), name),
      );
      for (const control of off) {
        await expectOff(control, STACK_REASON, "the page's buttons");
      }
      const mark = main(page).getByText(MARK);
      await expectObjectPage(page, "the stack page", look, [mark, notice], off);
      await shot(page, shots, "stack-page");
      await press(page, button(main(page), "Stop stack…"), STACK_REASON, "Stop stack");

      await button(main(page), `More actions for ${cast.stack}`).click();
      await expectOff(menuItem(page, /^Remove/), STACK_REASON, "the page's Remove");
      await shot(page, shots, "stack-page-menu");
      await menuItem(page, "Copy stack name").click();
      expect(await copied(page)).toBe(cast.stack);

      // Deploy… stays on and leads to the review, where the deploy itself is off.
      await main(page)
        .getByRole("link", { name: "Deploy…" })
        .or(button(main(page), "Deploy…"))
        .click();
      const deploy = button(main(page), "Deploy stack");
      await expectOff(deploy, STACK_REASON, "Deploy stack");
      await expectObjectPage(page, "the review", look, [notice], [deploy]);
      await shot(page, shots, "stack-review");
      await press(page, deploy, STACK_REASON, "Deploy stack");

      await notice.getByRole("link", { name: "Open About" }).click();
      await expect(page).toHaveURL(`${ORIGIN}${at("/settings/about")}`);
      await expect(page.getByRole("heading", { name: "How TierPlan was installed" })).toBeVisible();

      // The same stack, made from a git repository: nothing deploys it by itself.
      server.gitBacked = true;
      await open(page, `${env}/stacks/${STACK_ID}/git`);
      const git = main(page).getByText(
        "TierPlan runs in this stack, so automatic deploys and webhooks don't run for it.",
      );
      await expect(git.first()).toBeVisible();
      // Pull & redeploy… stays on: it changes the draft and leads to the review, where the deploy is off.
      await expect(button(main(page), "Pull & redeploy…").first()).not.toHaveAttribute(
        "aria-disabled",
        "true",
      );
      await expectObjectPage(page, "the git tab", look, [notice, git.first()]);
      await git.first().scrollIntoViewIfNeeded();
      await shot(page, shots, "stack-git-tab");

      expect(looked).toEqual([
        "the stacks of the swarm",
        "the stacks of all environments",
        "the stack page",
        "the review",
        "the git tab",
      ]);
    });

    test("its own container and compose project: the container list, the stack list and page", async ({
      page,
      tracker,
    }) => {
      const server = new OwnServer(cast);
      await server.serve(page.context());
      const { looked, expectScreen } = screens(server);
      const look = (name: string, on: Locator[], buttons: Locator[] = []) =>
        expectScreen(name, { page, tracker, on, buttons });
      const env = `/env/${HOST}`;

      await open(page, `${env}/containers`);
      await expectList(page, "the container list", "Containers", look);
      await shot(page, shots, "container-list");
      await button(main(page), `Actions for ${cast.container}`).click();
      await expect(menuItem(page, /^Stop/)).toBeVisible();
      await shot(page, shots, "container-list-menu");
      await page.keyboard.press("Escape");

      await open(page, `${env}/stacks`);
      await expect(main(page)).toContainText(`Stacks on ${cast.host}.`);
      await expectList(page, "the projects of the host", "Stacks", look);
      await button(main(page), `Actions for ${cast.stack}`).click();
      await expectOff(menuItem(page, /^Stop/), PROJECT_REASON, "the project's Stop");
      await page.keyboard.press("Escape");

      await open(page, `${env}/stacks/${STACK_ID}`);
      const notice = main(page)
        .locator('[data-slot="alert"]')
        .filter({ hasText: "TierPlan runs in this project" });
      await expect(notice).toContainText("It isn't deployed, stopped or removed from here.");
      await expectOff(button(main(page), "Stop stack…"), PROJECT_REASON, "Stop stack");
      const projectMark = main(page).getByText(MARK);
      await expectObjectPage(page, "the project page", look, [projectMark, notice]);
      await shot(page, shots, "project-page");

      expect(looked).toEqual([
        "the container list",
        "the projects of the host",
        "the project page",
      ]);
    });
  });
}
