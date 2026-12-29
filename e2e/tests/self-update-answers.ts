// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The server self-update.spec.ts gives the browser in place of TierPlan's: the answers of an install
// that can update itself, and one state that the spec moves on. No update is ever started on the
// server under test. Every request that changes something is answered here or refused here, and one
// that is refused here fails the spec. The answers are typed by the types generated from
// openapi.json, so that a change of the API that they do not follow fails the type check.

import type { BrowserContext, Route } from "@playwright/test";

import type { components } from "../../web/src/api/schema";
import { BASE_PATH } from "./env";

type Schemas = components["schemas"];
type State = Schemas["SelfUpdateBody"];
type Readiness = Schemas["ReadinessBody"];
type Check = Schemas["ReadinessCheckBody"];
type Releases = Schemas["ReleaseStateBody"];
type Job = Schemas["JobBody"];
type Warning = Schemas["WarningBody"];
type Last = Schemas["SelfUpdateLastBody"];

// The names an update is told with. PLAIN is what the pictures show; LONG is what has to fit.
export interface Cast {
  from: string;
  to: string;
  startedBy: string;
  // The data directory, in the space check.
  dir: string;
}

export const PLAIN: Cast = {
  from: "v0.5.0",
  to: "v0.5.1",
  startedBy: "maria.okafor",
  dir: "/data",
};

// A version with a long pre-release part, and a name and a path of 200 characters, none of them with
// a place to break.
export const LONG: Cast = {
  from: "v0.5.0",
  to: `v0.5.1-rc${"candidate".repeat(9)}`,
  startedBy: "maximilianetheodora".repeat(11).slice(0, 200),
  dir: `/srv/${"backups".repeat(28)}`.slice(0, 200),
};

// A password of no account: it is typed, so it can be in a trace of a failed run.
export const PASSWORD = "not-a-real-password";

// Hosts the release notes link to and draw from. Neither may ever be asked.
export const LINK_HOST = "https://elsewhere.example/notes";
export const IMAGE_HOST = "https://images.example/picture.png";

const DIGEST = `sha256:${"0123456789abcdef".repeat(4)}`;
const SOURCE = "https://github.com/ianglennon/tierplan";
const UPDATE_ID = "01950000-0000-7000-8000-000000000001";
const JOB_ID = "01950000-0000-7000-8000-000000000002";
const DOWNLOAD_ID = "01950000-0000-7000-8000-000000000003";
// A few minutes ago, as a person would see them. No test asserts a time.
const STARTED = new Date(Date.now() - 3 * 60_000).toISOString();
const FINISHED = new Date(Date.now() - 60_000).toISOString();
const BYTES = 56_000_000;

export type Ending = "updated" | "rolledBack" | "unchanged" | "failed";

const ENDINGS: Record<
  Ending,
  Pick<Last, "outcome" | "reason" | "nothingChanged" | "dataRestored" | "exitCode" | "hasLog">
> = {
  updated: {
    outcome: "updated",
    reason: "",
    nothingChanged: false,
    dataRestored: false,
    exitCode: null,
    hasLog: false,
  },
  rolledBack: {
    outcome: "rolled_back",
    reason: "restarted",
    nothingChanged: false,
    dataRestored: true,
    exitCode: 1,
    hasLog: true,
  },
  unchanged: {
    outcome: "failed",
    reason: "helper_unclaimed",
    nothingChanged: true,
    dataRestored: false,
    exitCode: null,
    hasLog: false,
  },
  failed: {
    outcome: "failed",
    reason: "restore_failed",
    nothingChanged: false,
    dataRestored: false,
    exitCode: 137,
    hasLog: true,
  },
};

export const LOG_LINES = 200;
// 200 lines, the last but one of 64 KiB without a place to break.
export const LOG = Array.from({ length: LOG_LINES }, (_, i) =>
  i === LOG_LINES - 2
    ? "x".repeat(64 * 1024)
    : `2026-12-27T09:01:00Z level=ERROR msg="migration failed" step=${i + 1}`,
)
  .map((line) => `${line}\n`)
  .join("");

export function check(id: string, state: Check["state"], more: Partial<Check> = {}): Check {
  return {
    id,
    state,
    reason: "",
    free: 0,
    needed: 0,
    dir: "",
    path: "",
    node: "",
    service: "",
    command: "",
    busy: [],
    ...more,
  };
}

const CHECKS = ["socket", "space", "idle", "verified", "pulled"];

export function readiness(
  cast: Cast,
  failed: Check[] = [],
  more: Partial<Readiness> = {},
): Readiness {
  return {
    capability: "yes",
    target: {
      version: cast.to,
      image: `ghcr.io/ianglennon/tierplan:${cast.to}@${DIGEST}`,
      skipped: false,
      rolledBack: null,
    },
    noTarget: "",
    checks: CHECKS.map((id) => failed.find((c) => c.id === id) ?? check(id, "passed")),
    confirmation: `${cast.to}@${DIGEST}`,
    shape: "docker_run",
    fileAfter: { state: "none", tag: "" },
    ...more,
  };
}

const notPulled = (cast: Cast): Check =>
  check("pulled", "failed", {
    reason: "not_pulled",
    command: `docker pull ghcr.io/ianglennon/tierplan:${cast.to}@${DIGEST}`,
  });

// What the server answers once it runs the release: nothing to check a version of.
function upToDate(cast: Cast): Readiness {
  const unchecked = (id: string) => check(id, "unknown", { reason: "no_release" });
  return readiness(cast, [unchecked("verified"), unchecked("pulled")], {
    target: null,
    noTarget: "up_to_date",
    confirmation: "",
  });
}

export function idle(button: State["button"] = "show", download: State["download"] = null): State {
  return { button, inProgress: null, last: null, download };
}

function running(cast: Cast): State {
  return {
    button: "hidden",
    inProgress: {
      updateId: UPDATE_ID,
      from: cast.from,
      to: cast.to,
      startedBy: cast.startedBy,
      startedAt: STARTED,
    },
    last: null,
    download: null,
  };
}

function ended(cast: Cast, ending: Ending): State {
  return {
    // After a good update there is nothing on offer, and so no button.
    button: ending === "updated" ? "hidden" : "show",
    inProgress: null,
    last: {
      updateId: UPDATE_ID,
      from: cast.from,
      to: cast.to,
      startedBy: cast.startedBy,
      startedAt: STARTED,
      finishedAt: FINISHED,
      service: false,
      snapshot: "",
      settingsNotRestored: false,
      ...ENDINGS[ending],
    },
    download: null,
  };
}

function outcomeWarning(cast: Cast, ending: Ending): Warning {
  const { outcome, nothingChanged, dataRestored } = ENDINGS[ending];
  return {
    id: "update_outcome",
    update: {
      updateId: UPDATE_ID,
      outcome,
      nothingChanged,
      dataRestored,
      from: cast.from,
      to: cast.to,
      startedBy: cast.startedBy,
      finishedAt: FINISHED,
    },
  };
}

function releases(running: string, offer: string | null): Releases {
  return {
    enabled: true,
    storedEnabled: true,
    locked: false,
    lockVar: "",
    running,
    unavailableReason: "",
    offer: offer === null ? null : { version: offer },
    skip: null,
    blocked: null,
    lastCheckAt: STARTED,
    lastOkAt: STARTED,
    lastErrorCode: "",
    checking: false,
  };
}

function notes(cast: Cast): Schemas["ReleaseNotesListBody"] {
  return {
    olderOmitted: false,
    releases: [
      {
        version: cast.to,
        truncated: false,
        missing: false,
        body: [
          "## Changes",
          "",
          "- A one-click update saves a copy of the database before it starts.",
          `- [The plan of the release](${LINK_HOST})`,
          "",
          `![A picture of the release](${IMAGE_HOST})`,
          "",
        ].join("\n"),
      },
    ],
  };
}

const INSTALL: Schemas["SelfInstallBody"] = {
  shape: "docker_run",
  reason: "",
  socketPath: "/var/run/docker.sock",
  stack: "",
  project: "",
  service: "",
  container: "tierplan",
  node: { name: "", role: "" },
  projectDir: "",
  image: "ghcr.io/ianglennon/tierplan:0.5",
  capability: { verdict: "yes", reasons: [], partial: false },
  manual: null,
  noCommand: "",
  fileImage: null,
};

function downloadJob(cast: Cast, state: "running" | "done" | "cancelled"): Job {
  const item = state === "running" ? "running" : state;
  return {
    id: DOWNLOAD_ID,
    kind: "self_update_download",
    envId: "",
    state,
    createdAt: STARTED,
    finishedAt: state === "running" ? "" : FINISHED,
    items: [
      {
        id: cast.to,
        label: cast.to,
        parent: "",
        kind: "image",
        state: item,
        code: state === "cancelled" ? "cancelled" : "",
        message: "",
        detail: "",
        current: state === "done" ? BYTES : BYTES / 4,
        total: BYTES,
        unit: "bytes",
        done: 0,
        count: 0,
        result: { phase: "download" },
      },
    ],
  };
}

const API = new RegExp(`^https://[^/]+${BASE_PATH}/api/`);

export class UpdateServer {
  // The version that answers.
  version: string;
  // Changes are refused and every answer says so.
  held = false;
  // Nothing answers.
  away = false;
  state: State = idle();
  // What the next read of readiness gets: an answer, a fault, or nothing at all.
  readiness: Readiness | "fault" | "never";
  releases: Releases;
  warnings: Warning[] = [];
  job: Job;
  signedOut = false;
  // What the request that starts an update gets.
  start: "accept" | "never" | "drop" = "accept";
  giveUpAfterSeconds = 600;

  // The requests that changed something and were answered here, as "METHOD /path".
  readonly changes: string[] = [];
  // Those that nothing here answers. The spec fails on any.
  readonly unexpected: string[] = [];
  // How often the state has been read.
  stateReads = 0;

  constructor(readonly cast: Cast) {
    this.version = cast.from;
    this.readiness = readiness(cast);
    this.releases = releases(cast.from, cast.to);
    this.job = downloadJob(cast, "running");
  }

  // Only the API is answered here. The page and its files are the server's own, and go there without
  // a round trip through the test. Nothing of an update, nor any change, is outside the API.
  async serve(context: BrowserContext): Promise<void> {
    await context.route(API, (route) => this.handle(route));
  }

  // The image is not on the host yet.
  imageMissing(): void {
    this.readiness = readiness(this.cast, [notPulled(this.cast)]);
  }

  downloading(): void {
    this.imageMissing();
    this.job = downloadJob(this.cast, "running");
    this.state = idle("show", { jobId: DOWNLOAD_ID, version: this.cast.to, state: "running" });
  }

  downloaded(): void {
    this.job = downloadJob(this.cast, "done");
    this.readiness = readiness(this.cast);
    this.state = idle("show", { jobId: DOWNLOAD_ID, version: this.cast.to, state: "done" });
  }

  // The old server, holding changes while the update runs.
  hold(): void {
    this.away = false;
    this.held = true;
    this.version = this.cast.from;
    this.state = running(this.cast);
  }

  // The new version, not proven yet.
  holdNew(): void {
    this.hold();
    this.version = this.cast.to;
  }

  // The update has ended.
  end(ending: Ending): void {
    this.away = false;
    this.held = false;
    this.version = ending === "updated" ? this.cast.to : this.cast.from;
    this.state = ended(this.cast, ending);
    this.releases = releases(this.version, ending === "updated" ? null : this.cast.to);
    this.warnings = [outcomeWarning(this.cast, ending)];
    this.readiness = ending === "updated" ? upToDate(this.cast) : readiness(this.cast);
  }

  private async answer(route: Route, json: unknown, status = 200): Promise<void> {
    await route.fulfill({
      status,
      json,
      headers: this.held ? { "X-TierPlan-Updating": "1" } : {},
    });
  }

  private async problem(route: Route, status: number, type: string): Promise<void> {
    await this.answer(route, { status, title: type, type, detail: type }, status);
  }

  private async handle(route: Route): Promise<void> {
    const request = route.request();
    const method = request.method();
    const read = method === "GET" || method === "HEAD";
    const { pathname } = new URL(request.url());
    const path = pathname.startsWith(`${BASE_PATH}/`) ? pathname.slice(BASE_PATH.length) : pathname;
    if (this.away) return route.abort("connectionrefused");
    if (!read) return this.change(route, method, path);

    switch (path) {
      case "/api/version":
        return this.answer(route, {
          version: this.version,
          commit: "0123456789ab",
          display: this.version,
          sourceUrl: SOURCE,
          sourceTreeUrl: `${SOURCE}/tree/main`,
        } satisfies Schemas["VersionBody"]);
      case "/api/settings/self-update":
        this.stateReads += 1;
        if (this.signedOut) return this.problem(route, 401, "unauthenticated");
        return this.answer(route, this.state);
      case "/api/settings/update-readiness":
        if (this.held) return this.problem(route, 503, "updating");
        // Left open: the page stays on its loading stage.
        if (this.readiness === "never") return;
        if (this.readiness === "fault") return this.problem(route, 500, "internal");
        return this.answer(route, this.readiness);
      case "/api/settings/releases":
        return this.answer(route, this.releases);
      case "/api/settings/releases/notes":
        return this.answer(route, notes(this.cast));
      case "/api/settings/install":
        return this.answer(route, INSTALL);
      case "/api/settings/self-update/log":
        return this.answer(route, {
          text: LOG,
          truncated: true,
          taskError: "",
        } satisfies Schemas["SelfUpdateLogBody"]);
      case `/api/jobs/${DOWNLOAD_ID}`:
        return this.answer(route, this.job);
      case "/api/warnings":
        return this.answer(route, { items: this.warnings } satisfies Schemas["WarningsBody"]);
      case "/api/environments/warnings":
      case "/api/me/warnings":
        return this.answer(route, { items: [] });
      // A stream has no end to fetch.
      case "/api/environments/stream":
        return route.continue();
    }
    if (!this.held) return route.continue();
    // Every answer of a held server says so, a plain read of the real server's included.
    const response = await route.fetch();
    await route.fulfill({
      response,
      headers: { ...response.headers(), "X-TierPlan-Updating": "1" },
    });
  }

  private async refuse(route: Route, method: string, path: string): Promise<void> {
    this.unexpected.push(`${method} ${path}`);
    await route.abort("blockedbyclient");
  }

  // A request that changes something. None of these reaches the server under test.
  private async change(route: Route, method: string, path: string): Promise<void> {
    const request = route.request();
    const name = `${method} ${path}`;
    const posted = method === "POST";
    // A held server refuses every change, the sign-out and a new team included.
    const refusable =
      name === "POST /api/settings/self-update/start" ||
      name === "POST /api/auth/logout" ||
      name === "POST /api/teams";
    if (refusable && this.held) {
      this.changes.push(name);
      return this.problem(route, 503, "updating");
    }
    if (name === "POST /api/settings/self-update/start") {
      const body = request.postDataJSON() as Schemas["StartSelfUpdateBody"];
      const sent =
        body.currentPassword === PASSWORD &&
        this.readiness !== "fault" &&
        this.readiness !== "never" &&
        body.confirmation === this.readiness.confirmation;
      if (!sent) return this.refuse(route, method, `${path} with another body`);
      this.changes.push(name);
      if (this.start === "never") return;
      if (this.start === "drop") return route.abort("connectionreset");
      return this.answer(
        route,
        {
          updateId: UPDATE_ID,
          jobId: JOB_ID,
          statusUrl: `${BASE_PATH}/api/jobs/${JOB_ID}`,
          giveUpAfterSeconds: this.giveUpAfterSeconds,
        } satisfies Schemas["StartedSelfUpdateBody"],
        202,
      );
    }
    if (name === "POST /api/settings/self-update/download") {
      this.changes.push(name);
      this.downloading();
      return this.answer(route, { jobId: DOWNLOAD_ID }, 202);
    }
    if (posted && path === `/api/settings/self-update/download/${DOWNLOAD_ID}/cancel`) {
      this.changes.push(name);
      this.job = downloadJob(this.cast, "cancelled");
      this.state = idle();
      return this.answer(route, this.job);
    }
    if (name === "POST /api/settings/self-update/dismiss") {
      const body = request.postDataJSON() as Schemas["DismissSelfUpdateOutcomeInputBody"];
      // It names the notice that was shown, by its update and its outcome.
      const shown = this.warnings.some(
        (w) => w.update?.updateId === body.updateId && w.update?.outcome === body.outcome,
      );
      if (!shown) return this.refuse(route, method, `${path} with another body`);
      this.changes.push(name);
      this.warnings = [];
      return route.fulfill({ status: 204 });
    }
    return this.refuse(route, method, path);
  }
}
