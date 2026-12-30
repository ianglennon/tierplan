// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import type { ReadinessInfo, SelfUpdateInfo } from "@/api/selfupdate";
import { type CheckLine, type Line, readinessStatus } from "@/features/settings/readiness-status";
import i18n from "@/i18n";

// The state table of Settings > About, "Update readiness" (SELF-02; D-16, D-20, D-22, D-25, D-52).
// The sentences are the UI spec's, written out in full.

type Check = ReadinessInfo["checks"][number];
type Button = SelfUpdateInfo["button"];

const IDS = ["socket", "space", "idle", "verified", "pulled"] as const;
type Id = (typeof IDS)[number];

const PULL = `docker pull ghcr.io/ianglennon/tierplan:0.5.0@sha256:${"0123456789abcdef".repeat(4)}`;

const check = (id: string, state = "passed", over: Partial<Check> = {}): Check => ({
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
  ...over,
});

// An answer that is ready, with any of its checks put in another state.
function answer(
  over: Partial<Record<Id, Partial<Check>>> = {},
  rest: Partial<ReadinessInfo> = {},
): ReadinessInfo {
  return {
    capability: "yes",
    target: { version: "v0.5.0", skipped: false, image: "", rolledBack: null },
    noTarget: "",
    confirmation: "",
    shape: "docker_run",
    fileAfter: { state: "none", tag: "" },
    checks: IDS.map((id) => check(id, "passed", over[id])),
    ...rest,
  };
}

const failed = (reason: string, over: Partial<Check> = {}) => ({
  state: "failed",
  reason,
  ...over,
});
const unknown = (reason: string) => ({ state: "unknown", reason });

// The words a line says.
const say = (line: Line) => i18n.t(line.key, { ...line.values, ...line.mono, ns: "settings" });

const read = (info: ReadinessInfo) => {
  const status = readinessStatus(info);
  return {
    row: status.row,
    summary: say(status.summary),
    muted: status.muted ? say(status.muted) : null,
  };
};

const words = (line: CheckLine) => ({
  state: line.state,
  sentence: say(line.sentence),
  busy: line.busy.map(say),
  details: line.details.map(say),
  command: line.command,
});

const wordsOf = (info: ReadinessInfo, id: Id) => {
  const line = readinessStatus(info).checks.find((c) => c.id === id);
  if (!line) throw new Error(`no line for ${id}`);
  return words(line);
};

const ids = (info: ReadinessInfo) => readinessStatus(info).checks.map((c) => `${c.id} ${c.state}`);

const READY = "Ready to update to v0.5.0.";
const NOTHING_TO = "There's nothing to update to.";
const OTHERS = "Other checks would also block an update.";
const NOT_CAPABLE = "Every check passed, but this install doesn't support one-click updates.";
const CANT_TELL =
  "Every check passed, but TierPlan can't tell whether this install supports one-click updates.";
const SEE_INSTALL = "See How TierPlan was installed.";
const SKIPPED = "You skipped this version.";

// Without a release the server says of the last two checks that they could not be made.
const NO_RELEASE = { verified: unknown("no_release"), pulled: unknown("no_release") };
const noTarget = (over: Partial<Record<Id, Partial<Check>>> = {}, why = "up_to_date") =>
  answer({ ...NO_RELEASE, ...over }, { target: null, noTarget: why });

describe("update readiness: the summary", () => {
  it.each([
    "up_to_date",
    "none_offered",
    "check_off",
    "not_release",
    "other_source",
    "never_checked",
    "never_succeeded",
    "a_new_code",
  ])("says that there is nothing to update to for %s", (why) => {
    expect(read(noTarget({}, why))).toEqual({
      row: "noTarget",
      summary: NOTHING_TO,
      muted: null,
    });
  });

  it.each([
    ["the socket check failed", { socket: failed("socket_denied") }],
    ["the space check could not be made", { space: unknown("unreadable") }],
    ["work is in progress", { idle: failed("busy") }],
  ])("adds with no release that other checks would block, when %s", (_what, over) => {
    expect(read(noTarget(over))).toEqual({ row: "noTarget", summary: NOTHING_TO, muted: OTHERS });
  });

  it.each([
    ["one failed", { socket: failed("socket_denied") }, "Not ready. 1 check failed."],
    [
      "two failed",
      { socket: failed("socket_denied"), idle: failed("busy") },
      "Not ready. 2 checks failed.",
    ],
    ["one not made", { space: unknown("unreadable") }, "Not ready. 1 check couldn't be made."],
    [
      "two not made",
      { space: unknown("unreadable"), idle: unknown("unreadable") },
      "Not ready. 2 checks couldn't be made.",
    ],
    [
      "both",
      { space: failed("not_enough_space"), idle: failed("busy"), pulled: unknown("unreadable") },
      "Not ready. 2 failed, 1 couldn't be checked.",
    ],
  ])("counts the checks: %s", (_what, over, summary) => {
    expect(read(answer(over))).toEqual({ row: "notReady", summary, muted: null });
  });

  it.each(["yes", "no", "unknown"])(
    "puts a check that did not pass before the capability %s",
    (capability) => {
      const info = answer({ idle: failed("busy") }, { capability });
      expect(read(info).summary).toBe("Not ready. 1 check failed.");
    },
  );

  it.each([
    ["no", "notCapable", NOT_CAPABLE],
    ["unknown", "capabilityUnknown", CANT_TELL],
  ])("says when all passed and the capability is %s", (capability, row, summary) => {
    expect(read(answer({}, { capability }))).toEqual({ row, summary, muted: SEE_INSTALL });
  });

  it("says ready only when all passed on a capable install", () => {
    expect(read(answer())).toEqual({ row: "ready", summary: READY, muted: null });
  });

  it("says of a ready release that it was skipped", () => {
    const info = answer(
      {},
      { target: { version: "v0.5.0", skipped: true, image: "", rolledBack: null } },
    );
    expect(read(info)).toEqual({ row: "ready", summary: READY, muted: SKIPPED });
  });

  // A release that could not be read is no release there is nothing to update to (D-22).
  it("never says that there is nothing to update to when the release could not be read", () => {
    const info = answer(
      { verified: unknown("release_unreadable"), pulled: unknown("release_unreadable") },
      { target: null, noTarget: "" },
    );
    expect(read(info)).toEqual({
      row: "notReady",
      summary: "Not ready. 2 checks couldn't be made.",
      muted: null,
    });
  });
});

describe("update readiness: what is not understood is never ready", () => {
  const without = (id: Id) => ({
    ...answer(),
    checks: answer().checks.filter((c) => c.id !== id),
  });

  it.each(IDS)("without the %s check", (id) => {
    const info = without(id);
    expect(read(info).row).toBe("notReady");
    expect(read(info).summary).toBe("Not ready. 1 check couldn't be made.");
    // All five are still listed (D-16).
    expect(ids(info)).toHaveLength(5);
    expect(ids(info)[0]).toBe(`${id} unknown`);
  });

  it("with no check at all", () => {
    const info = answer({}, { checks: [] });
    expect(read(info).summary).toBe("Not ready. 5 checks couldn't be made.");
    expect(ids(info)).toEqual(IDS.map((id) => `${id} unknown`));
  });

  it.each(IDS)("with a state of the %s check that the page does not know", (id) => {
    const info = answer({ [id]: { state: "later" } });
    expect(read(info).row).toBe("notReady");
    expect(ids(info)[0]).toBe(`${id} unknown`);
  });

  it.each(["", "later", "YES"])("with the capability %j", (capability) => {
    expect(read(answer({}, { capability })).row).toBe("capabilityUnknown");
  });

  it.each([
    ["no target and no reason", { target: null, noTarget: "" }],
    [
      "a target without a version",
      { target: { version: "", skipped: false, image: "", rolledBack: null }, noTarget: "" },
    ],
  ])("with %s", (_what, rest) => {
    const info = answer({}, rest);
    // The two checks about a release can't be worded without one, and are not counted as passed.
    expect(read(info)).toEqual({
      row: "notReady",
      summary: "Not ready. 2 checks couldn't be made.",
      muted: null,
    });
    expect(ids(info).slice(0, 2)).toEqual(["verified unknown", "pulled unknown"]);
  });

  it("with a target and a reason why there is none", () => {
    expect(read(answer({}, { noTarget: "up_to_date" })).row).toBe("noTarget");
  });

  it.each([
    ["a check of a newer server", "disk", "failed", "Another check failed."],
    ["one that could not be made", "disk", "unknown", "Another check couldn't be made."],
    ["a second socket check", "socket", "failed", "Another check failed."],
  ])("with %s that did not pass, which is listed", (_what, id, state, sentence) => {
    const info = answer();
    info.checks.push(check(id, state));
    expect(read(info).row).toBe("notReady");
    const lines = readinessStatus(info).checks;
    expect(lines).toHaveLength(6);
    expect(lines.map(words)[0]).toEqual({
      state,
      sentence,
      busy: [],
      details: ["Reload this page, then choose Check again."],
      command: null,
    });
  });

  it("leaves out an extra check that passed", () => {
    const info = answer();
    info.checks.push(check("disk"));
    expect(read(info).row).toBe("ready");
    expect(readinessStatus(info).checks).toHaveLength(5);
  });
});

const CHECK_LOG = "Choose Check again. If it keeps failing, see the server log.";

// A swarm service on a manager has one check more (D-13). The page lists it only when the answer has
// it, in its place after the socket.
describe("update readiness: the swarm check", () => {
  const PASSES = "The swarm can carry out an update now.";
  const NO_PLACE = "Swarm wouldn't start the new TierPlan on it.";
  const swarm = (
    over: Partial<Check> = {},
    others: Partial<Record<Id, Partial<Check>>> = {},
    rest: Partial<ReadinessInfo> = {},
  ): ReadinessInfo => {
    const info = answer(others, rest);
    info.checks.splice(1, 0, check("swarm", over.state ?? "passed", over));
    return info;
  };
  const lineOf = (info: ReadinessInfo) => {
    const line = readinessStatus(info).checks.find((c) => c.id === "swarm");
    if (!line) throw new Error("no line for swarm");
    return line;
  };

  it.each<[string, Partial<Check>, string, string[]]>([
    ["it passed", {}, PASSES, []],
    [
      "no_quorum",
      failed("no_quorum"),
      "The swarm has no leader, so no service can be changed.",
      ["Check that enough managers are running and can reach each other, then choose Check again."],
    ],
    [
      "node_not_ready",
      failed("node_not_ready", { node: "swarm-02" }),
      "swarm-02 isn't ready in the swarm.",
      [`${NO_PLACE} Check it with docker node ls on a manager, then choose Check again.`],
    ],
    [
      "node_not_active",
      failed("node_not_active", { node: "swarm-02" }),
      "swarm-02 is paused or drained.",
      [
        `${NO_PLACE} Make it active with docker node update --availability active swarm-02 on a manager, then choose Check again.`,
      ],
    ],
    [
      "update_running",
      failed("update_running", { service: "infra_tierplan" }),
      "Swarm is still updating TierPlan's service.",
      [
        "Wait for it to finish, then choose Check again. If it doesn't finish, run docker service ps infra_tierplan on a manager.",
      ],
    ],
    [
      "spec_not_running",
      failed("spec_not_running", { service: "infra_tierplan" }),
      "TierPlan's service is no longer set to what TierPlan runs.",
      [
        "An update that failed would go back to what the service says, not to this TierPlan. Deploy the version and settings that run now, then choose Check again. Where a deploy that failed was the last change to the service, docker service rollback infra_tierplan on a manager takes it back instead.",
      ],
    ],
    ["an unknown reason", failed("a_new_code"), "The swarm check failed.", [CHECK_LOG]],
    ["a reason named like a method", failed("toString"), "The swarm check failed.", [CHECK_LOG]],
    ["not checked", unknown("engine_no_answer"), "TierPlan couldn't check the swarm.", [CHECK_LOG]],
    [
      "not checked, any reason",
      unknown("no_quorum"),
      "TierPlan couldn't check the swarm.",
      [CHECK_LOG],
    ],
    [
      "a state of a newer server",
      { state: "later" },
      "TierPlan couldn't check the swarm.",
      [CHECK_LOG],
    ],
  ])("words %s", (_what, over, sentence, details) => {
    const line = lineOf(swarm(over));
    expect(words(line)).toEqual({
      state: over.state === "failed" ? "failed" : over.state ? "unknown" : "passed",
      sentence,
      busy: [],
      details,
      command: null,
    });
    expect(line.sentence.key).not.toContain("extra");
  });

  it.each([
    ["node_not_ready", {}, "docker node ls"],
    [
      "node_not_active",
      { node: "swarm-02.example" },
      "docker node update --availability active swarm-02.example",
    ],
    ["node_not_active", {}, "docker node update --availability active NODE-HOSTNAME"],
    [
      "node_not_active",
      { node: "a; reboot" },
      "docker node update --availability active NODE-HOSTNAME",
    ],
    ["update_running", { service: "infra_tierplan" }, "docker service ps infra_tierplan"],
    ["spec_not_running", { service: "infra_tierplan" }, "docker service rollback infra_tierplan"],
  ])("sets the command of %s as code", (reason, over, command) => {
    const [detail] = lineOf(swarm(failed(reason, over))).details;
    expect(detail?.mono).toEqual({ command });
    // The words come from the page and the command is put in: it is not written into the text.
    expect(i18n.getResource("en", "settings", detail?.key ?? "")).toContain("{{command}}");
  });

  it("is listed only when the answer has it", () => {
    expect(ids(answer())).toEqual(IDS.map((id) => `${id} passed`));
  });

  it("is second in the fixed order, whatever order the checks came in", () => {
    const info = swarm();
    info.checks.reverse();
    expect(ids(info)).toEqual(
      ["socket", "swarm", "space", "idle", "verified", "pulled"].map((id) => `${id} passed`),
    );
    expect(read(info)).toEqual({ row: "ready", summary: READY, muted: null });
  });

  it("is second within its group", () => {
    const info = swarm(failed("no_quorum"), {
      socket: failed("changes_refused"),
      idle: failed("busy"),
    });
    expect(ids(info).slice(0, 3)).toEqual(["socket failed", "swarm failed", "idle failed"]);
  });

  // Without a leader the socket question gets no answer either: both rows are shown.
  it("stands before a socket check that could not be made when it failed", () => {
    const info = swarm(failed("no_quorum"), { socket: unknown("engine_no_answer") });
    expect(ids(info).slice(0, 2)).toEqual(["swarm failed", "socket unknown"]);
    expect(read(info).summary).toBe("Not ready. 1 failed, 1 couldn't be checked.");
  });

  it.each([
    ["failed", failed("update_running"), "Not ready. 1 check failed."],
    ["not checked", unknown("engine_no_answer"), "Not ready. 1 check couldn't be made."],
  ])("is counted when it %s", (_what, over, summary) => {
    expect(read(swarm(over))).toEqual({ row: "notReady", summary, muted: null });
  });

  it.each([
    ["failed", failed("no_quorum"), OTHERS],
    ["passed", {}, null],
  ])("counts with no release to move to when it %s", (_what, over, muted) => {
    const info = swarm(over, NO_RELEASE, { target: null, noTarget: "up_to_date" });
    expect(read(info)).toEqual({ row: "noTarget", summary: NOTHING_TO, muted });
  });
});

describe("update readiness: the order of the checks", () => {
  it("keeps the fixed order for checks that all passed, whatever order they came in", () => {
    const info = answer();
    info.checks.reverse();
    expect(ids(info)).toEqual(IDS.map((id) => `${id} passed`));
  });

  it("lists the failed first, then the unknown, then the passed", () => {
    const info = answer({
      socket: unknown("engine_no_answer"),
      space: {},
      idle: failed("busy"),
      verified: unknown("release_unreadable"),
      pulled: failed("not_pulled"),
    });
    expect(ids(info)).toEqual([
      "idle failed",
      "pulled failed",
      "socket unknown",
      "verified unknown",
      "space passed",
    ]);
  });
});

const ENGINE =
  "The engine didn't answer as expected. Check that Docker is running, then choose Check again.";
const CHECK_NOW = "Choose Check now under TierPlan updates, then Check again.";
const NOTHING_RELEASED = "There's no release to update to.";
const RUN_HOST = "Run this on the host where TierPlan runs, then choose Check again.";

describe("update readiness: the five checks in words", () => {
  const passed: [Id, string][] = [
    ["socket", "TierPlan can write to the Docker socket."],
    ["space", "There's enough free space for a snapshot."],
    ["idle", "Nothing is in progress that an update would interrupt."],
    ["verified", "TierPlan v0.5.0 is verified."],
    ["pulled", "The TierPlan v0.5.0 image is on this host."],
  ];
  it.each(passed)("says that %s passed, with nothing under it", (id, sentence) => {
    expect(wordsOf(answer(), id)).toEqual({
      state: "passed",
      sentence,
      busy: [],
      details: [],
      command: null,
    });
  });

  // Each reason code that ReadinessCheckBody documents, and one that nobody does.
  it.each<[Id, string, string, Partial<Check>, string, string[]]>([
    [
      "socket",
      "failed",
      "socket_denied",
      {},
      "TierPlan isn't allowed to write to the Docker socket.",
      [
        "Give TierPlan's user the socket's group, for example with TIERPLAN_DOCKER_GID, and restart TierPlan.",
      ],
    ],
    [
      "socket",
      "failed",
      "changes_refused",
      {},
      "The Docker socket refuses calls that an update needs.",
      [
        "A socket proxy is blocking requests. TierPlan's log names the one it blocked. Allow it in the proxy, or mount the engine's own socket.",
      ],
    ],
    [
      "socket",
      "failed",
      "socket_missing",
      { path: "/var/run/docker.sock" },
      "There's no Docker socket at /var/run/docker.sock.",
      ["Mount the Docker socket, or set DOCKER_HOST to where it is."],
    ],
    ["socket", "failed", "a_new_code", {}, "The Docker socket check failed.", [ENGINE]],
    [
      "socket",
      "unknown",
      "engine_no_answer",
      {},
      "TierPlan couldn't check the Docker socket.",
      [ENGINE],
    ],
    ["socket", "unknown", "a_new_code", {}, "TierPlan couldn't check the Docker socket.", [ENGINE]],
    [
      "space",
      "failed",
      "not_enough_space",
      { free: 1_610_612_736, needed: 3_221_225_472, dir: "/data" },
      "There isn't enough free space for a snapshot.",
      [
        "1.5 GiB is free on the volume that holds /data, and 3 GiB is needed: three times the database. Free up space there, or make the volume larger.",
      ],
    ],
    // Two sizes that are the same number at one decimal get as many as it takes to differ (IN-C2).
    [
      "space",
      "failed",
      "not_enough_space",
      { free: 3_170_000_000, needed: 3_221_225_472, dir: "/data" },
      "There isn't enough free space for a snapshot.",
      [
        "2.95 GiB is free on the volume that holds /data, and 3 GiB is needed: three times the database. Free up space there, or make the volume larger.",
      ],
    ],
    [
      "space",
      "failed",
      "not_enough_space",
      { free: 1_073_741_000, needed: 1_073_741_824, dir: "/data" },
      "There isn't enough free space for a snapshot.",
      [
        "1,023.999 MiB is free on the volume that holds /data, and 1 GiB is needed: three times the database. Free up space there, or make the volume larger.",
      ],
    ],
    ["space", "failed", "a_new_code", {}, "The free space check failed.", [CHECK_LOG]],
    [
      "space",
      "unknown",
      "unreadable",
      {},
      "TierPlan couldn't measure the free space.",
      [CHECK_LOG],
    ],
    [
      "space",
      "unknown",
      "a_new_code",
      {},
      "TierPlan couldn't measure the free space.",
      [CHECK_LOG],
    ],
    [
      "idle",
      "failed",
      "busy",
      {},
      "Something is in progress.",
      ["Wait for it to finish, then choose Check again."],
    ],
    [
      "idle",
      "unknown",
      "unreadable",
      {},
      "TierPlan couldn't check for work in progress.",
      [CHECK_LOG],
    ],
    [
      "idle",
      "unknown",
      "a_new_code",
      {},
      "TierPlan couldn't check for work in progress.",
      [CHECK_LOG],
    ],
    ["verified", "failed", "not_verified", {}, "TierPlan v0.5.0 isn't verified.", [CHECK_NOW]],
    ["verified", "failed", "a_new_code", {}, "The release verification check failed.", [CHECK_LOG]],
    ["verified", "unknown", "no_release", {}, "There's no release to verify.", [NOTHING_RELEASED]],
    [
      "verified",
      "unknown",
      "release_unreadable",
      {},
      "TierPlan couldn't check the release.",
      ["TierPlan couldn't read the release information. Choose Check again."],
    ],
    [
      "verified",
      "unknown",
      "a_new_code",
      {},
      "TierPlan couldn't check the release.",
      ["TierPlan couldn't read the release information. Choose Check again."],
    ],
    ["pulled", "failed", "a_new_code", {}, "The image check failed.", [CHECK_LOG]],
    ["pulled", "unknown", "no_release", {}, "There's no release to download.", [NOTHING_RELEASED]],
    [
      "pulled",
      "unknown",
      "not_verified",
      {},
      "TierPlan v0.5.0 isn't verified, so its image wasn't looked for.",
      [CHECK_NOW],
    ],
    ...["release_unreadable", "engine_no_answer", "unreadable", "a_new_code"].map(
      (reason): [Id, string, string, Partial<Check>, string, string[]] => [
        "pulled",
        "unknown",
        reason,
        {},
        "TierPlan couldn't check for the image on this host.",
        [CHECK_LOG],
      ],
    ),
  ])("words %s %s for %s", (id, state, reason, over, sentence, details) => {
    const info = answer({ [id]: { state, reason, ...over } });
    expect(wordsOf(info, id)).toEqual({ state, sentence, busy: [], details, command: null });
  });

  it("draws a path and a folder as mono values", () => {
    const info = answer({
      socket: failed("socket_missing", { path: "/run/x.sock" }),
      space: failed("not_enough_space", { free: 1, needed: 2, dir: "/srv/data" }),
    });
    const [socket, space] = readinessStatus(info).checks;
    expect(socket?.sentence.mono).toEqual({ path: "/run/x.sock" });
    expect(space?.details[0]?.mono).toEqual({ dir: "/srv/data" });
  });

  it.each([
    ["on the host", "", RUN_HOST],
    ["on the node of a swarm", "swarm-01", "Run this on swarm-01, then choose Check again."],
  ])("says where to download the image: %s", (_what, node, detail) => {
    const info = answer({ pulled: failed("not_pulled", { node, command: PULL }) });
    expect(wordsOf(info, "pulled")).toEqual({
      state: "failed",
      sentence: "The TierPlan v0.5.0 image isn't on this host yet.",
      busy: [],
      details: [detail],
      command: PULL,
    });
  });

  it("asks nobody to run a command that did not come", () => {
    const info = answer({ pulled: failed("not_pulled") });
    expect(wordsOf(info, "pulled")).toMatchObject({ details: [CHECK_LOG], command: null });
  });
});

describe("update readiness: work in progress", () => {
  const WAIT = "Wait for it to finish, then choose Check again.";
  const BOTH = "One task can be counted in both.";
  const busy = (...pairs: [string, number][]) =>
    wordsOf(
      answer({ idle: failed("busy", { busy: pairs.map(([kind, count]) => ({ kind, count })) }) }),
      "idle",
    );

  it.each([
    ["job", 1, "1 running job"],
    ["job", 2, "2 running jobs"],
    ["operation_lock", 1, "1 change to a stack or environment"],
    ["operation_lock", 3, "3 changes to stacks or environments"],
    ["restore", 1, "A restore"],
    ["restore", 2, "A restore"],
    ["backup", 1, "A scheduled backup"],
    ["acme_order", 1, "1 certificate order"],
    ["acme_order", 2, "2 certificate orders"],
    ["agent_update", 1, "1 agent update"],
    ["agent_update", 4, "4 agent updates"],
    ["a_new_kind", 1, "1 other task"],
    ["a_new_kind", 5, "5 other tasks"],
  ])("words %s times %i", (kind, count, line) => {
    expect(busy([kind, count])).toMatchObject({ busy: [line], details: [WAIT] });
  });

  it("adds up the kinds it has no words for", () => {
    expect(busy(["one", 1], ["restore", 1], ["two", 2]).busy).toEqual([
      "A restore",
      "3 other tasks",
    ]);
  });

  it("says that a task can be counted in both, only with a job and a change", () => {
    expect(busy(["job", 1], ["operation_lock", 1])).toMatchObject({
      busy: ["1 running job", "1 change to a stack or environment"],
      details: [BOTH, WAIT],
    });
    expect(busy(["job", 1], ["restore", 1]).details).toEqual([WAIT]);
    expect(busy(["operation_lock", 1], ["agent_update", 1]).details).toEqual([WAIT]);
  });
});

// Where the page has a button that updates, the missing image is not only for a person at the host
// to get (52-UI-SPEC, "Changes to the sections of Phases 50 and 51"; D-73).
describe("update readiness: with the state of an update", () => {
  const BUTTON_OR_HOST =
    "Choose Update to v0.5.0 under TierPlan updates to download it, or run this on the host where TierPlan runs, then choose Check again.";
  const missing = (over: Partial<Check> = {}, rest: Partial<ReadinessInfo> = {}) =>
    answer({ pulled: failed("not_pulled", { command: PULL, ...over }) }, rest);
  const pulled = (info: ReadinessInfo, button?: Button) => {
    const line = readinessStatus(info, button).checks.find((c) => c.id === "pulled");
    if (!line) throw new Error("no line for pulled");
    return words(line);
  };
  const summaryOf = (info: ReadinessInfo, button?: Button) => {
    const status = readinessStatus(info, button);
    return {
      row: status.row,
      summary: say(status.summary),
      muted: status.muted ? say(status.muted) : null,
    };
  };

  it.each([
    ["on the host", ""],
    ["on a node with a name", "swarm-01"],
  ])("names the button that downloads the image, %s", (_what, node) => {
    expect(pulled(missing({ node }), "show")).toMatchObject({
      details: [BUTTON_OR_HOST],
      command: PULL,
    });
  });

  it.each([undefined, "hidden"] as const)("names no button when the state says %s", (button) => {
    expect(pulled(missing(), button)).toMatchObject({ details: [RUN_HOST], command: PULL });
  });

  it("names no button for a version that was skipped, which has none", () => {
    const info = missing(
      {},
      { target: { version: "v0.5.0", skipped: true, image: "", rolledBack: null } },
    );
    expect(pulled(info, "show").details).toEqual([RUN_HOST]);
  });

  it("asks nobody to run a command that did not come, button or not", () => {
    const info = answer({ pulled: failed("not_pulled") });
    expect(pulled(info, "show").details).toEqual([CHECK_LOG]);
  });

  it.each([undefined, "show", "hidden"] as const)("says ready when the state says %s", (button) => {
    expect(summaryOf(answer(), button)).toEqual({ row: "ready", summary: READY, muted: null });
  });

  it.each([
    ["no release", noTarget(), "noTarget"],
    ["a failed check", answer({ socket: failed("socket_denied") }), "notReady"],
    ["an install that can't", answer({}, { capability: "no" }), "notCapable"],
    ["an install not known", answer({}, { capability: "unknown" }), "capabilityUnknown"],
  ])("keeps the row of %s when there is a button", (_what, info, row) => {
    expect(readinessStatus(info, "show").row).toBe(row);
  });

  it("says nowhere on About that TierPlan does not download the image (D-73)", () => {
    const about = i18n.getResourceBundle("en", "settings").settings.about;
    expect(JSON.stringify(about)).not.toMatch(/(doesn't|does not|never) download/i);
  });
});
