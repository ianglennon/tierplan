// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { ReadinessInfo, SelfUpdateInfo } from "@/api/selfupdate";
import { formatBytes } from "@/lib/format";

// The state table of Settings > About, "Update readiness" (51-UI-SPEC, "Update readiness": the
// summary table, the list and "The five checks in three states"; D-16, D-22, D-25) and the swarm check
// of 53-UI-SPEC (D-13). The summary, the order of the checks and every word of them are chosen here and
// nowhere else: the section draws what readinessStatus returns. Rows 1 and 2 of the table, loading and a failed read, have no answer to
// choose from.
//
// A wrong Ready leads to an update that fails half way. So ready is the last row and needs every
// fact: five checks the page knows and each other one the answer has, all passed, a release with its
// version and the capability yes.
// Whatever is missing or not understood is not ready.
//
// What the state of an update says of the button changes one sentence (52-UI-SPEC, "Changes to the
// sections of Phases 50 and 51"; D-73). Until it is read, that sentence names no button.

const KEY = "settings.about.readiness";

export type ReadinessRow =
  | "noTarget" // row 3
  | "notReady" // row 4
  | "notCapable" // row 5
  | "capabilityUnknown" // row 6
  | "ready"; // row 7

export interface Line {
  key: string;
  values?: Record<string, string | number>;
  // Values that are drawn as mono text: a path or a folder.
  mono?: Record<string, string>;
}

type State = "failed" | "unknown" | "passed";

export interface CheckLine {
  id: string;
  state: State;
  sentence: Line;
  // What is in progress, one line for each kind.
  busy: Line[];
  // What is under the sentence, after the busy lines: why, and what to do.
  details: Line[];
  command: string | null;
}

export interface ReadinessStatus {
  row: ReadinessRow;
  summary: Line;
  muted: Line | null;
  // The five checks, each always listed, and the swarm check when the answer has it: failed first,
  // then unknown, then passed.
  checks: CheckLine[];
}

type Check = ReadinessInfo["checks"][number];

// The checks that every answer has.
export const CHECK_IDS = ["socket", "space", "idle", "verified", "pulled"] as const;
// Every check the page has words for, in the fixed order inside a group. The server sends swarm for a
// swarm service on a manager, and the page never adds it itself.
const ORDER = ["socket", "swarm", "space", "idle", "verified", "pulled"] as const;
type Id = (typeof ORDER)[number];

const GROUPS: readonly State[] = ["failed", "unknown", "passed"];

// The reasons of a failed socket check that have words of their own.
const SOCKET_REASONS: readonly string[] = ["socket_denied", "changes_refused", "socket_missing"];
// And those of a failed swarm check.
const SWARM_REASONS: readonly string[] = [
  "no_quorum",
  "node_not_ready",
  "node_not_active",
  "update_running",
  "spec_not_running",
];

const BUSY_KINDS: readonly string[] = [
  "job",
  "operation_lock",
  "restore",
  "backup",
  "acme_order",
  "agent_update",
];

const line = (name: string, values?: Line["values"], mono?: Line["mono"]): Line => {
  const out: Line = { key: `${KEY}.${name}` };
  if (values) out.values = values;
  if (mono) out.mono = mono;
  return out;
};

type Words = Pick<CheckLine, "state" | "sentence"> &
  Partial<Pick<CheckLine, "busy" | "details" | "command">>;

const passed = (sentence: Line): Words => ({ state: "passed", sentence });
const failed = (sentence: Line, ...details: Line[]): Words => ({
  state: "failed",
  sentence,
  details,
});
const notMade = (sentence: Line, ...details: Line[]): Words => ({
  state: "unknown",
  sentence,
  details,
});

// What each row says when nothing more exact can be said of it.
const GENERAL: Record<Id, () => Words> = {
  socket: () => notMade(line("checks.socket.unknown"), line("checks.socket.unknownFix")),
  swarm: () => notMade(line("checks.swarm.unknown"), line("checks.swarm.unknownFix")),
  space: () => notMade(line("checks.space.unknown"), line("checks.space.unknownFix")),
  idle: () => notMade(line("checks.idle.unknown"), line("checks.idle.unknownFix")),
  verified: () =>
    notMade(
      line("checks.verified.unknown.release_unreadable"),
      line("checks.verified.unknownFix.release_unreadable"),
    ),
  pulled: () =>
    notMade(line("checks.pulled.unknown.other"), line("checks.pulled.unknownFix.other")),
};

function socketWords(check: Check): Words {
  if (check.state === "passed") return passed(line("checks.socket.passed"));
  if (check.state !== "failed") return GENERAL.socket();
  if (!SOCKET_REASONS.includes(check.reason)) {
    return failed(line("checks.socket.failed.other"), line("checks.socket.unknownFix"));
  }
  const at = check.reason === "socket_missing" ? { path: check.path } : undefined;
  return failed(
    line(`checks.socket.failed.${check.reason}`, undefined, at),
    line(`checks.socket.fix.${check.reason}`),
  );
}

// What a person runs on a manager about a failed swarm check, drawn as code.
function swarmCommand(check: Check): string {
  if (check.reason === "node_not_ready") return "docker node ls";
  if (check.reason === "node_not_active") {
    // A node reports its own name, so one that a shell would read as more than a name is not put in.
    const node = /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(check.node) ? check.node : "NODE-HOSTNAME";
    return `docker node update --availability active ${node}`;
  }
  if (check.reason === "spec_not_running") return `docker service rollback ${check.service}`;
  return `docker service ps ${check.service}`;
}

function swarmWords(check: Check): Words {
  if (check.state === "passed") return passed(line("checks.swarm.passed"));
  if (check.state !== "failed") return GENERAL.swarm();
  if (!SWARM_REASONS.includes(check.reason)) {
    return failed(line("checks.swarm.failed.other"), line("checks.swarm.unknownFix"));
  }
  const sentence = line(
    `checks.swarm.failed.${check.reason}`,
    check.node ? { node: check.node } : undefined,
  );
  const fix = `checks.swarm.fix.${check.reason}`;
  // Without a leader there is no command that would say more.
  if (check.reason === "no_quorum") return failed(sentence, line(fix));
  return failed(sentence, line(fix, undefined, { command: swarmCommand(check) }));
}

// The two sizes of a failed space check, with one decimal, or with as many more as it takes for
// them not to read as the same number.
function sizeWords(free: number, needed: number) {
  let decimals = 1;
  while (decimals < 6 && formatBytes(free, decimals) === formatBytes(needed, decimals)) {
    decimals++;
  }
  return { free: formatBytes(free, decimals), needed: formatBytes(needed, decimals) };
}

function spaceWords(check: Check): Words {
  if (check.state === "passed") return passed(line("checks.space.passed"));
  if (check.state !== "failed") return GENERAL.space();
  if (check.reason !== "not_enough_space") {
    return failed(line("checks.space.failed.other"), line("checks.space.unknownFix"));
  }
  const sizes = sizeWords(check.free, check.needed);
  return failed(
    line("checks.space.failed.not_enough_space"),
    line("checks.space.fix.not_enough_space", sizes, { dir: check.dir }),
  );
}

// The lines of the work in progress. Kinds the page has no words for are added up. No line names an
// environment, a stack or a person: the answer has no field for one (D-20).
function busyLines(busy: Check["busy"]): Line[] {
  const known = busy.filter((b) => BUSY_KINDS.includes(b.kind));
  const lines = known.map((b) => line(`checks.idle.busy.${b.kind}`, { count: b.count }));
  const others = busy.filter((b) => !BUSY_KINDS.includes(b.kind));
  if (others.length > 0) {
    const count = others.reduce((sum, b) => sum + b.count, 0);
    lines.push(line("checks.idle.busy.other", { count }));
  }
  return lines;
}

function idleWords(check: Check): Words {
  if (check.state === "passed") return passed(line("checks.idle.passed"));
  if (check.state !== "failed") return GENERAL.idle();
  const has = (kind: string) => check.busy.some((b) => b.kind === kind);
  const details = [line("checks.idle.wait")];
  if (has("job") && has("operation_lock")) details.unshift(line("checks.idle.both"));
  return { ...failed(line("checks.idle.failed"), ...details), busy: busyLines(check.busy) };
}

// The two checks about the release name its version. Without one they can't be worded, and they are
// never counted as passed then.
function verifiedWords(check: Check, version: string): Words {
  if (check.state === "passed") {
    return version ? passed(line("checks.verified.passed", { version })) : GENERAL.verified();
  }
  if (check.state === "failed") {
    if (check.reason !== "not_verified") {
      return failed(line("checks.verified.failed.other"), line("checks.verified.otherFix"));
    }
    if (!version) return GENERAL.verified();
    return failed(
      line("checks.verified.failed.not_verified", { version }),
      line("checks.verified.fix.not_verified"),
    );
  }
  if (check.reason !== "no_release") return GENERAL.verified();
  return notMade(
    line("checks.verified.unknown.no_release"),
    line("checks.verified.unknownFix.no_release"),
  );
}

// button says whether the page shows the button that updates to this version, which downloads the
// image too.
function pulledWords(check: Check, version: string, button: boolean): Words {
  if (check.state === "passed") {
    return version ? passed(line("checks.pulled.passed", { version })) : GENERAL.pulled();
  }
  if (check.state === "failed") {
    if (check.reason !== "not_pulled") {
      return failed(line("checks.pulled.failed.other"), line("checks.pulled.unknownFix.other"));
    }
    if (!version) return GENERAL.pulled();
    const sentence = line("checks.pulled.failed.not_pulled", { version });
    // Without a command there is nothing to ask the person to run.
    if (!check.command) return failed(sentence, line("checks.pulled.unknownFix.other"));
    let run = check.node
      ? line("checks.pulled.fix.not_pulled_node", { node: check.node })
      : line("checks.pulled.fix.not_pulled");
    if (button) run = line("checks.pulled.fix.not_pulled_button", { version });
    return { ...failed(sentence, run), command: check.command };
  }
  if (check.reason === "no_release") {
    return notMade(
      line("checks.pulled.unknown.no_release"),
      line("checks.pulled.unknownFix.no_release"),
    );
  }
  // The engine is not asked for the image of a release that is not verified (D-17): the next step is
  // the one of the verified check.
  if (check.reason === "not_verified" && version) {
    return notMade(
      line("checks.pulled.unknown.not_verified", { version }),
      line("checks.pulled.unknownFix.not_verified"),
    );
  }
  return GENERAL.pulled();
}

const WORDS: Record<Id, (check: Check, version: string, button: boolean) => Words> = {
  socket: socketWords,
  swarm: swarmWords,
  space: spaceWords,
  idle: idleWords,
  verified: verifiedWords,
  pulled: pulledWords,
};

const checkLine = (id: string, words: Words): CheckLine => ({
  id,
  busy: [],
  details: [],
  command: null,
  ...words,
});

// A check a newer server makes, or one it sends twice. It is listed when it did not pass, so that
// the summary never counts something the list does not show.
function extraLine(check: Check, index: number): CheckLine {
  const state = check.state === "failed" ? "failed" : "unknown";
  return checkLine(`extra-${index}`, {
    state,
    sentence: line(`checks.extra.${state}`),
    details: [line("checks.extra.fix")],
  });
}

// The lines of every check: the five the page always lists, whether the answer has them or not, the
// swarm check when it has it, then what else did not pass.
function checkLines(checks: readonly Check[], version: string, button: boolean): CheckLine[] {
  const known = new Map<string, Check>();
  const extra: Check[] = [];
  for (const check of checks) {
    if ((ORDER as readonly string[]).includes(check.id) && !known.has(check.id)) {
      known.set(check.id, check);
    } else if (check.state !== "passed") {
      extra.push(check);
    }
  }
  const lines = [
    ...ORDER.flatMap((id) => {
      const check = known.get(id);
      if (check) return [checkLine(id, WORDS[id](check, version, button))];
      return id === "swarm" ? [] : [checkLine(id, GENERAL[id]())];
    }),
    ...extra.map(extraLine),
  ];
  return GROUPS.flatMap((state) => lines.filter((l) => l.state === state));
}

// The summary of a row that is not ready for what some check says.
function counts(failedChecks: number, unknownChecks: number): Line {
  if (unknownChecks === 0) return line("summary.failed", { count: failedChecks });
  if (failedChecks === 0) return line("summary.unknown", { count: unknownChecks });
  return line("summary.both", { failed: failedChecks, unknown: unknownChecks });
}

// The state's word on the button as it is true for this person: the button is drawn only for one who
// may update TierPlan.
// Whether the last update still goes on on the proxies and agents, so that no other can be started
// (D-45). A stopped one does not: the next update closes it.
export function restRuns(progress: SelfUpdateInfo["progress"]): boolean {
  return progress?.state === "running" || progress?.state === "server";
}

export function buttonWord(
  button: SelfUpdateInfo["button"] | undefined,
  mayUpdate: boolean,
): SelfUpdateInfo["button"] | undefined {
  return button === "show" && !mayUpdate ? "hidden" : button;
}

// Whether the page shows the button that updates to the release on offer: the word for this person
// says so and the version is not skipped. The button itself and the sentences that name it ask here.
export function showsUpdateButton(
  button: SelfUpdateInfo["button"] | undefined,
  skipped: boolean | undefined,
): boolean {
  return button === "show" && !skipped;
}

// readinessStatus picks the one row for an answer of the server and words its checks. The rows are
// tried from the top and the first that matches wins. button is the state's word on the button, for
// this person: undefined while it is not read.
export function readinessStatus(
  answer: ReadinessInfo,
  button?: SelfUpdateInfo["button"],
): ReadinessStatus {
  const version = answer.noTarget ? "" : (answer.target?.version ?? "");
  const offered = showsUpdateButton(button, answer.target?.skipped);
  const checks = checkLines(answer.checks, version, offered);
  const count = (state: State) => checks.filter((c) => c.state === state).length;
  const failedChecks = count("failed");
  const unknownChecks = count("unknown");

  // Only the server's own reason says that there is no release: a release that could not be read
  // gives none, and is not called nothing to update to (D-22).
  if (answer.noTarget) {
    const others = checks.some(
      (c) => ["socket", "swarm", "space", "idle"].includes(c.id) && c.state !== "passed",
    );
    return {
      row: "noTarget",
      summary: line("summary.noTarget"),
      muted: others ? line("note.otherChecks") : null,
      checks,
    };
  }
  if (failedChecks + unknownChecks > 0) {
    return { row: "notReady", summary: counts(failedChecks, unknownChecks), muted: null, checks };
  }
  // The capability reasons are listed in the section above, and not again here (D-06).
  if (answer.capability === "no") {
    return {
      row: "notCapable",
      summary: line("summary.notCapable"),
      muted: line("note.seeInstall"),
      checks,
    };
  }
  if (answer.capability !== "yes" || !version) {
    return {
      row: "capabilityUnknown",
      summary: line("summary.capabilityUnknown"),
      muted: line("note.seeInstall"),
      checks,
    };
  }
  const muted = answer.target?.skipped ? line("note.skipped") : null;
  return { row: "ready", summary: line("summary.ready", { version }), muted, checks };
}
