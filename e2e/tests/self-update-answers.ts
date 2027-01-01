// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The server the specs of the self-update project give the browser in place of TierPlan's: the answers
// of an install that can update itself, in each of the shapes that can, and one state that a spec
// moves on, with the update of the proxies, virtual IPs and agents that follows it. No update is ever
// started on the server under test. Every request that changes something is answered here or refused here, and one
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
type Install = Schemas["SelfInstallBody"];
type FileImage = Schemas["FileImageBody"];
type Log = Schemas["SelfUpdateLogBody"];
export type Plan = Schemas["SelfUpdatePlanBody"];
export type Rollout = Schemas["SelfUpdateRolloutBody"];
export type Run = Schemas["SelfUpdateRolloutRunBody"];
export type Row = Schemas["SelfUpdateRolloutRowBody"];
type PlannedEnvironment = Schemas["SelfUpdatePlanEnvironmentBody"];
type RolloutFacts = Schemas["WarningRollout"];

// The installs that can be updated in one click.
export type Shape = "docker_run" | "compose" | "swarm_stack" | "swarm_service";
// What the readiness answer says the compose or stack file will name after the update.
export type FileAfter = "older" | "stays" | "unknown" | "none";
export type FileKind = "compose" | "stack";
export type FileState = "matches" | "newer" | "older" | "other_image" | "unknown" | "unreadable";

export const isSwarm = (shape: Shape) => shape === "swarm_stack" || shape === "swarm_service";

// The shapes that come from a file, and which kind it is.
const FILE_OF: Partial<Record<Shape, FileKind>> = { compose: "compose", swarm_stack: "stack" };

// The names an update is told with. PLAIN is what the pictures show; LONG is what has to fit.
export interface Cast {
  from: string;
  to: string;
  startedBy: string;
  // The data directory, in the space check.
  dir: string;
  // The swarm node, the compose project or stack and the service of TierPlan.
  node: string;
  stack: string;
  service: string;
  // The compose file the project was started from.
  path: string;
  // The repository of the image that the file names, without a tag.
  repository: string;
  // An environment whose proxies and agents are updated after TierPlan.
  environment: string;
}

export const PLAIN: Cast = {
  from: "v0.5.0",
  to: "v0.5.1",
  startedBy: "maria.okafor",
  dir: "/data",
  node: "swarm-manager-01",
  stack: "tierplan",
  service: "tierplan_tierplan",
  path: "/srv/tierplan/compose.yaml",
  repository: "ghcr.io/ianglennon/tierplan",
  environment: "production",
};

// A word of this length, with no place to break it in.
const unbroken = (word: string, length: number) =>
  word.repeat(Math.ceil(length / word.length)).slice(0, length);

// A version with a long pre-release part, a user name of 200 characters, and names and a path of 255,
// none of them with a place to break. The image reference has 255 characters with its tag.
export const LONG: Cast = {
  from: "v0.5.0",
  to: `v0.5.1-rc${"candidate".repeat(9)}`,
  startedBy: unbroken("maximilianetheodora", 200),
  dir: `/srv/${unbroken("backups", 250)}`,
  node: unbroken("swarmmanagernode", 255),
  stack: unbroken("tierplanstack", 255),
  service: unbroken("tierplanservice", 255),
  path: `/srv/${unbroken("composefiles", 250)}`,
  repository: unbroken("tierplanmirror", 251),
  environment: unbroken("productionenvironment", 255),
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
const RUN_ID = "01950000-0000-7000-8000-000000000004";
// A few minutes ago, as a person would see them. No test asserts a time.
const STARTED = new Date(Date.now() - 3 * 60_000).toISOString();
const FINISHED = new Date(Date.now() - 60_000).toISOString();
const BYTES = 56_000_000;
// The copy of the database from before an update, and what swarm can say of a task that never ran:
// both as long as they can be, without a place to break.
export const SNAPSHOT = `${unbroken("beforetheupdate", 252)}.db`;
export const TASK_ERROR = `starting container failed: ${unbroken("mountsourcepath", 997)}`;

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

// A swarm has one check more, after the one of the socket.
const checkIds = (shape: Shape) => [
  "socket",
  ...(isSwarm(shape) ? ["swarm"] : []),
  "space",
  "idle",
  "verified",
  "pulled",
];

export function readiness(
  cast: Cast,
  failed: Check[] = [],
  more: Partial<Readiness> = {},
): Readiness {
  const shape = (more.shape ?? "docker_run") as Shape;
  return {
    capability: "yes",
    target: {
      version: cast.to,
      image: `ghcr.io/ianglennon/tierplan:${cast.to}@${DIGEST}`,
      skipped: false,
      rolledBack: null,
    },
    noTarget: "",
    checks: checkIds(shape).map((id) => failed.find((c) => c.id === id) ?? check(id, "passed")),
    confirmation: `${cast.to}@${DIGEST}`,
    shape,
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
function upToDate(cast: Cast, shape: Shape): Readiness {
  const unchecked = (id: string) => check(id, "unknown", { reason: "no_release" });
  return readiness(cast, [unchecked("verified"), unchecked("pulled")], {
    shape,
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

function ended(cast: Cast, ending: Ending, more: Partial<Last>): State {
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
      ...more,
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

// An environment as the list of what gets updated names it. i makes its ID and name its own.
export function plannedEnvironment(
  cast: Cast,
  i: number,
  more: Partial<PlannedEnvironment> = {},
): PlannedEnvironment {
  return {
    id: `01950000-0000-7000-8000-0000000000f${i + 1}`,
    name: `${cast.environment.slice(0, 253)}-${i + 1}`,
    proxyNodes: 1,
    agentNodes: 1,
    vip: false,
    vipSingleNode: false,
    servesTierplan: false,
    ...more,
  };
}

// What an install of one environment with a proxy and an agent has to follow TierPlan.
function planOf(cast: Cast): Plan {
  return {
    environments: [plannedEnvironment(cast, 0, { servesTierplan: true })],
    skipped: [],
    manual: [],
  };
}

export function runOf(cast: Cast, state: string, more: Partial<Run> = {}): Run {
  return {
    id: RUN_ID,
    updateId: UPDATE_ID,
    state,
    from: cast.from,
    to: cast.to,
    startedBy: cast.startedBy,
    startedAt: STARTED,
    endedAt: null,
    endedBy: null,
    stoppedAt: state === "halted" ? FINISHED : null,
    ...more,
  };
}

let rows = 0;

// A row of an agent that waits, unless the spec says otherwise. Each has an ID of its own.
export function rowOf(cast: Cast, more: Partial<Row> = {}): Row {
  rows += 1;
  return {
    id: `row-${rows}`,
    kind: "agent",
    environmentId: "01950000-0000-7000-8000-0000000000f1",
    environment: cast.environment,
    node: cast.node,
    state: "queued",
    reason: "",
    note: "",
    rollback: "",
    command: "",
    fromVersion: cast.from,
    toVersion: cast.to,
    scanner: "",
    servesTierplan: false,
    ...more,
  };
}

// The rows that the update lists for what a plan names.
function rowsFor(cast: Cast, plan: Plan): Row[] {
  return plan.environments.flatMap((e) => {
    const of = (kind: string) =>
      rowOf(cast, {
        kind,
        environmentId: e.id,
        environment: e.name,
        servesTierplan: e.servesTierplan,
      });
    return [
      ...(e.proxyNodes > 0 ? [of("proxy")] : []),
      ...(e.vip ? [of("keepalived")] : []),
      ...(e.agentNodes > 0 ? [of("agent")] : []),
    ];
  });
}

// The bell's entry about the proxies and agents. Only an update that has finished or was ended can be
// dismissed, and names itself for that.
export function rolloutWarning(
  cast: Cast,
  id: "rollout_stopped" | "rollout_finished" | "rollout_ended",
  facts: Partial<RolloutFacts> = {},
): Warning {
  const runId = id === "rollout_stopped" ? {} : { runId: RUN_ID };
  return { id, since: FINISHED, rollout: { to: cast.to, ...runId, ...facts } };
}

// The installed version, without its v, and its minor.
const bare = (cast: Cast) => cast.from.slice(1);
const minorOf = (version: string) => version.slice(1).split(".").slice(0, 2).join(".");

// A compose service has no stack's name before it, as a service of a swarm stack has.
const composeService = (cast: Cast) => cast.service.slice(cast.service.indexOf("_") + 1);

// What the compose or stack file named when it was last applied, as the server compares it with what
// runs. The lines and the commands are the server's, long as it writes them.
export function fileImage(
  cast: Cast,
  kind: FileKind,
  state: FileState,
  more: Partial<FileImage> = {},
): FileImage {
  const repo = cast.repository;
  const drifted = state === "older" || state === "other_image";
  const references: Record<FileState, [image: string, named: string]> = {
    matches: [`${repo}:${minorOf(cast.from)}`, minorOf(cast.from)],
    newer: [`${repo}:0.6`, "0.6"],
    older: [`${repo}:0.4`, "0.4"],
    other_image: [`${repo}:${minorOf(cast.from)}@sha256:${"fedcba9876543210".repeat(4)}`, ""],
    unknown: [`${repo}:edge`, ""],
    unreadable: ["", ""],
  };
  const [image, named] = references[state];
  const folder = cast.path.slice(0, cast.path.lastIndexOf("/"));
  const compose =
    `docker compose -p ${cast.stack} --project-directory '${folder}' ` +
    `--env-file '${folder}/.env' -f '${cast.path}'`;
  const steps =
    kind === "compose"
      ? [
          { kind: "compose_pull", command: `${compose} pull ${composeService(cast)}` },
          { kind: "compose_up", command: `${compose} up -d --no-deps ${composeService(cast)}` },
        ]
      : [{ kind: "stack_deploy", command: `docker stack deploy -c STACK_FILE ${cast.stack}` }];
  return {
    kind,
    state,
    reason: state === "unreadable" ? "not_read" : "",
    image,
    named,
    running: cast.from,
    minor: state === "unreadable" ? "" : minorOf(cast.from),
    proposedLine: drifted ? `image: ${repo}:${minorOf(cast.from)}` : "",
    exactLine: drifted ? `image: ${repo}:${bare(cast)}@${DIGEST}` : "",
    service: kind === "compose" ? composeService(cast) : cast.service,
    paths: kind === "compose" && drifted ? [cast.path] : [],
    steps: drifted ? steps : [],
    withheld: "",
    ...more,
  };
}

// The bell's entry about that file.
export function fileWarning(kind: FileKind, state: "older" | "other_image"): Warning {
  return {
    id: "file_outdated",
    file: { kind, state, named: state === "older" ? "0.4" : "" },
  };
}

// How TierPlan was installed, capable of an update in one click and with a file that needs nothing.
export function installOf(cast: Cast, shape: Shape): Install {
  const base: Install = {
    shape,
    reason: "",
    socketPath: "/var/run/docker.sock",
    stack: "",
    project: "",
    service: "",
    container: "tierplan",
    node: null,
    projectDir: "",
    image: "ghcr.io/ianglennon/tierplan:0.5",
    capability: { verdict: "yes", reasons: [], partial: false },
    manual: null,
    noCommand: "",
    fileImage: null,
  };
  if (shape === "docker_run") return base;
  const image = `${cast.repository}:0.5`;
  if (shape === "compose") {
    return {
      ...base,
      project: cast.stack,
      service: composeService(cast),
      container: `${cast.stack}-${composeService(cast)}-1`,
      projectDir: cast.path.slice(0, cast.path.lastIndexOf("/")),
      image,
    };
  }
  return {
    ...base,
    stack: shape === "swarm_stack" ? cast.stack : "",
    service: cast.service,
    container: `${cast.service}.1.0123456789abcdefghijklmno`,
    node: { name: cast.node, role: "manager" },
    image,
  };
}

// What a swarm whose data is not on a node-local volume says of the install, with the steps by hand
// that it keeps.
export function notLocal(cast: Cast, shape: Shape): Install {
  const step = (kind: string, command: string) => ({ kind, command, network: "", files: [] });
  const image = `ghcr.io/ianglennon/tierplan:${cast.to}@${DIGEST}`;
  return {
    ...installOf(cast, shape),
    capability: {
      verdict: "no",
      reasons: [{ code: "data_not_local", node: "", dir: cast.dir, path: "" }],
      partial: false,
    },
    manual: {
      version: cast.to,
      skipped: false,
      block: "update",
      steps: [
        step(
          "backup",
          "docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan",
        ),
        shape === "swarm_stack"
          ? step("stack_deploy", `docker stack deploy -c STACK_FILE ${cast.stack}`)
          : step(
              "service_update",
              `docker service update --update-order stop-first --image ${image} ${cast.service}`,
            ),
      ],
      oldName: "",
      restartPolicy: "",
      scaleDown: `docker service scale ${cast.service}=0`,
      scaleUp: `docker service scale ${cast.service}=1`,
      missingEnv: [],
      missingOptions: [],
      dataDir: cast.dir,
      fileService: cast.service,
    },
  };
}

// What the file names now, when the readiness answer says this of it after the update.
function filedFor(cast: Cast, kind: FileKind, after: FileAfter): FileImage {
  const repo = cast.repository;
  switch (after) {
    case "older":
      return fileImage(cast, kind, "matches", {
        image: `${repo}:${bare(cast)}`,
        named: bare(cast),
      });
    case "stays":
      return fileImage(cast, kind, "matches");
    case "unknown":
      return fileImage(cast, kind, "unknown");
    case "none":
      return fileImage(cast, kind, "newer");
  }
}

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
  // What the request that starts an update gets. refused is the answer while the last update is still
  // running on proxies and agents.
  start: "accept" | "never" | "drop" | "refused" = "accept";
  // What an update would cover beside the server, as the dialog asks.
  plan: Plan | "fault" | "never";
  // The latest update of the proxies, virtual IPs and agents.
  rollout: Rollout | "fault" | "never" = { run: null, rows: [] };
  // What a decision about a stopped update gets.
  decide: "accept" | "wrong_password" | "moved_on" | "drop" = "accept";
  giveUpAfterSeconds = 600;
  // How TierPlan was installed, and what the file will name after the update.
  shape: Shape = "docker_run";
  fileAfter: Readiness["fileAfter"] = { state: "none", tag: "" };
  install: Install;
  log: Log = { text: LOG, truncated: true, taskError: "" };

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
    this.install = installOf(cast, "docker_run");
    this.plan = planOf(cast);
  }

  // A server as it is before any update, installed this way. What the readiness answer says of the
  // file and what the file named when it was last applied are told together, as the server does.
  as(shape: Shape, fileAfter: FileAfter = "none"): void {
    this.held = false;
    this.away = false;
    this.version = this.cast.from;
    this.state = idle();
    this.warnings = [];
    this.releases = releases(this.cast.from, this.cast.to);
    this.shape = shape;
    const named = fileAfter === "older" || fileAfter === "stays";
    this.fileAfter = { state: fileAfter, tag: named ? minorOf(this.cast.to) : "" };
    this.install = installOf(this.cast, shape);
    const kind = FILE_OF[shape];
    if (kind) this.install.fileImage = filedFor(this.cast, kind, fileAfter);
    this.readiness = this.ready();
    this.start = "accept";
    this.plan = planOf(this.cast);
    this.rollout = { run: null, rows: [] };
    this.decide = "accept";
  }

  // The update of the proxies, virtual IPs and agents stands here, and the state of updates says so.
  roll(state: string, rows: Row[], run: Partial<Run> = {}): void {
    this.rollout = { run: runOf(this.cast, state, run), rows };
    const progress = { state, hasRows: rows.length > 0, to: run.to ?? this.cast.to };
    this.state = { ...this.state, progress };
  }

  // What the update lists when it is started.
  private listed(): Row[] {
    return typeof this.plan === "string" ? [] : rowsFor(this.cast, this.plan);
  }

  // The proxies and agents have followed too: the bell then says so, in place of the outcome.
  finish(): void {
    const { rows } = this.rollout as Rollout;
    this.roll(
      "done",
      rows.map((row) => ({ ...row, state: "done" })),
      { endedAt: FINISHED },
    );
    this.warnings = [
      rolloutWarning(this.cast, "rollout_finished", { notUpdated: 0, needsAttention: false }),
    ];
  }

  // The readiness answer of this install, with these checks not passed.
  ready(failed: Check[] = [], more: Partial<Readiness> = {}): Readiness {
    return readiness(this.cast, failed, { shape: this.shape, fileAfter: this.fileAfter, ...more });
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
    this.roll("server", this.listed());
  }

  // The new version, not proven yet.
  holdNew(): void {
    this.hold();
    this.version = this.cast.to;
  }

  // The server's update has ended. After a good one the proxies and agents go on, if there are any.
  end(ending: Ending, more: Partial<Last> = {}): void {
    this.away = false;
    this.held = false;
    this.version = ending === "updated" ? this.cast.to : this.cast.from;
    this.state = ended(this.cast, ending, { service: isSwarm(this.shape), ...more });
    this.releases = releases(this.version, ending === "updated" ? null : this.cast.to);
    this.readiness = ending === "updated" ? upToDate(this.cast, this.shape) : this.ready();
    const rows = this.listed();
    const follows = ending === "updated" && rows.length > 0;
    this.roll(
      ending !== "updated" ? "failed" : follows ? "running" : "done",
      rows,
      follows ? {} : { endedAt: FINISHED },
    );
    // The outcome is told until the whole update is done, and then the entry about that takes its
    // place (the server does the same).
    this.warnings =
      ending === "updated" && !follows
        ? [rolloutWarning(this.cast, "rollout_finished", { notUpdated: 0, needsAttention: false })]
        : [outcomeWarning(this.cast, ending)];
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
        return this.answer(route, this.install);
      case "/api/settings/self-update/log":
        return this.answer(route, this.log);
      // Read from the database alone, so answered also while changes are held.
      case "/api/settings/self-update/rollout":
        if (this.rollout === "never") return;
        if (this.rollout === "fault") return this.problem(route, 500, "internal");
        return this.answer(route, this.rollout);
      case "/api/settings/self-update/rollout/plan":
        if (this.held) return this.problem(route, 503, "updating");
        if (this.plan === "never") return;
        if (this.plan === "fault") return this.problem(route, 500, "internal");
        return this.answer(route, this.plan);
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
      name === "POST /api/teams" ||
      DECISION.test(name);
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
      if (this.start === "refused") return this.problem(route, 409, "rollout_running");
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
    if (name === "POST /api/settings/self-update/rollout/dismiss") {
      const body = request.postDataJSON() as Schemas["RolloutDismissBody"];
      const shown = this.warnings.some((w) => w.rollout?.runId === body.runId);
      if (!shown) return this.refuse(route, method, `${path} with another body`);
      this.changes.push(name);
      this.warnings = this.warnings.filter((w) => w.rollout?.runId !== body.runId);
      return route.fulfill({ status: 204 });
    }
    const decision = DECISION.exec(name)?.[1];
    if (decision) return this.decision(route, decision, method, path);
    return this.refuse(route, method, path);
  }

  // A decision about a stopped update: it names the run and, but for End, a failed row of it.
  private async decision(
    route: Route,
    decision: string,
    method: string,
    path: string,
  ): Promise<void> {
    const body = route.request().postDataJSON() as Partial<Schemas["RolloutPartBody"]>;
    const { run, rows } = typeof this.rollout === "string" ? { run: null, rows: [] } : this.rollout;
    const failed = rows.find((row) => row.id === body.rowId && row.state === "failed");
    const sent =
      body.currentPassword === PASSWORD &&
      run?.state === "halted" &&
      body.runId === run.id &&
      (decision === "end" || failed !== undefined);
    if (!run || !sent) return this.refuse(route, method, `${path} with another body`);
    this.changes.push(`${method} ${path}`);
    switch (this.decide) {
      case "wrong_password": {
        const errors = [
          { location: "body.currentPassword", message: "current_password_incorrect" },
        ];
        return this.answer(route, { status: 422, title: "Unprocessable Entity", errors }, 422);
      }
      case "moved_on":
        return this.problem(route, 409, "rollout_moved_on");
      case "drop":
        return route.abort("connectionreset");
    }
    const kept = { from: run.from, to: run.to };
    if (decision === "end") {
      this.roll("ended", rows, { ...kept, endedAt: FINISHED, endedBy: this.cast.startedBy });
    } else {
      // It stands for every failed row of its part: its environment and its kind.
      const next = rows.map((row) => {
        const ofPart =
          row.state === "failed" &&
          row.environmentId === failed?.environmentId &&
          row.kind === failed.kind;
        if (!ofPart) return row;
        const now =
          decision === "retry"
            ? { state: "updating", reason: "" }
            : { state: "skipped", reason: "after_failure" };
        return { ...row, ...now, rollback: "", command: "" };
      });
      const state = next.some((row) => row.state === "failed") ? "halted" : "running";
      this.roll(state, next, kept);
    }
    this.warnings = this.warnings.filter((w) => w.id !== "rollout_stopped");
    return route.fulfill({ status: 204 });
  }
}

// The three decisions about a stopped update.
const DECISION = /^POST \/api\/settings\/self-update\/rollout\/(retry|skip|end)$/;
