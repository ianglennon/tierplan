// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setUnauthorizedHandler } from "@/api/client";
import {
  type LastUpdate,
  nextWatch,
  type Observation,
  probe,
  type StateRead,
  startWatch,
  type Watch,
} from "@/features/settings/update-watch";
import { resetBasePathForTests } from "@/lib/base-path";
import { isPaused, resetUpdatingForTests } from "@/lib/updating";

// What a probe means to a page that waits for an update (SELF-08, SELF-09; D-43, D-45; the UI spec's
// "The waiting screen"). The orders of answers are those a real server gave in both directions: the
// held old server, then nothing, then the held new server, and the result at last.

const PAGE = "v0.5.0 (aaaaaaa)";
const NEW = "v0.5.1 (bbbbbbb)";
const T0 = 1_800_000_000_000;
const SECOND = 1000;
const MINUTE = 60 * SECOND;

const RUNNING = {
  updateId: "up-1",
  from: "v0.5.0",
  to: "v0.5.1",
  startedAt: "2026-12-27T08:00:00Z",
  startedBy: "ian",
};

function last(over: Partial<LastUpdate> = {}): LastUpdate {
  return {
    updateId: "up-1",
    outcome: "updated",
    nothingChanged: false,
    dataRestored: false,
    reason: "",
    from: "v0.5.0",
    to: "v0.5.1",
    startedBy: "ian",
    startedAt: "2026-12-27T08:00:00Z",
    finishedAt: "2026-12-27T08:02:00Z",
    exitCode: null,
    hasLog: false,
    service: false,
    snapshot: "",
    settingsNotRestored: false,
    ...over,
  };
}

const EARLIER = last({ updateId: "up-0", outcome: "rolled_back", reason: "exited" });
const ROLLED_BACK = last({ outcome: "rolled_back", reason: "restarted", dataRestored: true });

const running: StateRead = { kind: "read", inProgress: RUNNING, last: null };
const nothing: StateRead = { kind: "read", inProgress: null, last: null };
const ended = (l: LastUpdate): StateRead => ({ kind: "read", inProgress: null, last: l });

const silent: Observation = { kind: "silent" };
const answer = (
  version: "old" | "new",
  state: StateRead,
  { held = false }: { held?: boolean } = {},
): Observation => ({
  kind: "answer",
  version: version === "old" ? "v0.5.0" : "v0.5.1",
  display: version === "old" ? PAGE : NEW,
  held,
  state,
});

const oldHeld = answer("old", running, { held: true });
const newHeld = answer("new", running, { held: true });

const started = () =>
  startWatch({ updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 }, PAGE, T0);
const unknown = (previous?: string) =>
  startWatch({ unknown: true, version: "v0.5.1", previous }, PAGE, T0);

// Feeds the observations two seconds apart, as the screen asks, and returns every watch on the way.
function feed(from: Watch, seen: Observation[], start = T0): Watch[] {
  const all: Watch[] = [];
  let watch = from;
  seen.forEach((observation, i) => {
    watch = nextWatch(watch, observation, start + (i + 1) * 2 * SECOND);
    all.push(watch);
  });
  return all;
}
const run = (from: Watch, ...seen: Observation[]): Watch => feed(from, seen).at(-1) as Watch;
const stages = (from: Watch, ...seen: Observation[]) => feed(from, seen).map((w) => w.stage);
// The same observation over and again for a while, two seconds apart.
const during = (seen: Observation, ms: number): Observation[] =>
  Array.from({ length: ms / (2 * SECOND) + 1 }, () => seen);

describe("the shape of the install", () => {
  const watched = { updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 };

  it("is kept from the start on, whatever is heard after it", () => {
    const from = startWatch({ ...watched, shape: "swarm_stack" }, PAGE, T0);
    expect(from.shape).toBe("swarm_stack");
    const later = feed(from, [oldHeld, silent, newHeld, answer("new", nothing)]);
    expect(later.map((w) => w.shape)).toEqual(Array(4).fill("swarm_stack"));
  });

  it("is kept for a start that got no answer", () => {
    const from = startWatch({ unknown: true, version: "v0.5.1", shape: "compose" }, PAGE, T0);
    expect(run(from, answer("old", running)).shape).toBe("compose");
  });

  it("is not known where the start did not give it", () => {
    expect(started().shape).toBeUndefined();
    expect(unknown().shape).toBeUndefined();
  });

  it("changes neither a stage nor a limit", () => {
    const seen = [oldHeld, silent, newHeld];
    const plain = feed(started(), seen);
    const stacked = feed(startWatch({ ...watched, shape: "swarm_stack" }, PAGE, T0), seen);
    expect(stacked.map(({ shape: _, ...rest }) => rest)).toEqual(
      plain.map(({ shape: _, ...rest }) => rest),
    );
  });
});

describe("nextWatch: the stage", () => {
  it("begins with the saving of the copy, and with the check for a start that got no answer", () => {
    expect(started().stage).toBe("starting");
    expect(unknown().stage).toBe("checking");
    expect(started().end).toBeNull();
  });

  it("follows an update that succeeds: held, silent, held by the new version", () => {
    expect(stages(started(), oldHeld, oldHeld, silent, silent, newHeld)).toEqual([
      "starting",
      "starting",
      "restarting",
      "restarting",
      "proving",
    ]);
    expect(run(started(), oldHeld, silent, newHeld).running).toBe("v0.5.1");
  });

  it("follows a rollback: the new version proves, goes, and the old one answers again", () => {
    expect(stages(started(), oldHeld, silent, newHeld, silent, oldHeld)).toEqual([
      "starting",
      "restarting",
      "proving",
      "restarting",
      "back",
    ]);
  });

  it("does not say that the new version is checked when nothing is held", () => {
    expect(run(started(), oldHeld, silent, answer("new", nothing)).stage).toBe("back");
  });

  it("keeps checking for a start that got no answer, whatever answers", () => {
    expect(stages(unknown(), silent, answer("old", nothing))).toEqual(["checking", "checking"]);
  });

  it("says whether TierPlan answers, for the title of a late update", () => {
    expect(run(started(), silent).answering).toBe(false);
    expect(run(started(), silent, oldHeld).answering).toBe(true);
    expect(run(started(), answer("old", { kind: "unread" })).answering).toBe(true);
  });
});

describe("nextWatch: the end", () => {
  it("ends with updated at the result, not at the new version", () => {
    const watches = feed(started(), [
      oldHeld,
      silent,
      silent,
      newHeld,
      answer("new", ended(last())),
    ]);
    expect(watches.map((w) => w.end?.kind ?? null)).toEqual([null, null, null, null, "updated"]);
  });

  it("ends on a result that the server still holds changes for", () => {
    const end = run(started(), oldHeld, silent, answer("new", ended(last()), { held: true })).end;
    expect(end).toEqual({ kind: "updated" });
  });

  it("goes on waiting while the old version answers with the result updated", () => {
    expect(run(started(), oldHeld, answer("old", ended(last()))).end).toBeNull();
    const later = feed(started(), during(answer("old", ended(last())), 2 * MINUTE));
    expect(later.every((w) => w.end === null)).toBe(true);
  });

  const outcomes: [string, LastUpdate][] = [
    ["a rollback", ROLLED_BACK],
    ["a failure that changed nothing", last({ outcome: "failed", nothingChanged: true })],
    ["a failure", last({ outcome: "failed", reason: "restore_failed" })],
    ["an outcome that this page does not know", last({ outcome: "mislaid" })],
  ];
  it.each(outcomes)("ends with %s as the server tells it", (_, result) => {
    expect(run(started(), oldHeld, silent, answer("old", ended(result))).end).toEqual({
      kind: "outcome",
      last: result,
      changed: false,
    });
  });

  it("follows a version that dies at its start: the old one comes back with the result", () => {
    const end = run(started(), oldHeld, silent, silent, answer("old", ended(ROLLED_BACK))).end;
    expect(end).toMatchObject({ kind: "outcome", changed: false });
  });

  it("says that the version changed when a failure leaves the new one running", () => {
    const failed = last({ outcome: "failed", reason: "state_changed" });
    expect(run(started(), silent, answer("new", ended(failed))).end).toMatchObject({
      changed: true,
    });
  });

  const notEnds: [string, Observation][] = [
    ["a new version without a result", answer("new", nothing)],
    ["no update in progress and no result", answer("old", nothing)],
    ["another update's result", answer("old", ended(EARLIER))],
    ["another update's result beside a new version", answer("new", ended(EARLIER))],
  ];
  it.each(notEnds)("does not end at once on %s", (_, seen) => {
    expect(run(started(), oldHeld, silent, seen).end).toBeNull();
  });

  it("stays ended, whatever comes later", () => {
    const done = run(started(), answer("old", ended(ROLLED_BACK)));
    expect(nextWatch(done, silent, T0 + 60 * MINUTE)).toBe(done);
  });
});

describe("nextWatch: no record", () => {
  it.each([
    ["no result at all", nothing],
    ["another update's result", ended(EARLIER)],
  ])("gives up after 30 seconds of answers with %s", (_, state) => {
    const seen = answer("old", state);
    expect(run(started(), ...during(seen, 28 * SECOND)).end).toBeNull();
    expect(run(started(), ...during(seen, 30 * SECOND)).end).toEqual({
      kind: "noRecord",
      version: "v0.5.0",
      changed: false,
    });
  });

  it("names the version that runs, and says that it changed", () => {
    expect(run(started(), ...during(answer("new", nothing), 30 * SECOND)).end).toEqual({
      kind: "noRecord",
      version: "v0.5.1",
      changed: true,
    });
  });

  it.each([
    ["no answer", silent],
    ["a held server", answer("old", nothing, { held: true })],
    ["an update in progress", oldHeld],
  ])("starts the count again after %s", (_, between) => {
    const quiet = during(answer("old", nothing), 20 * SECOND);
    expect(run(started(), ...quiet, between, ...quiet).end).toBeNull();
  });

  it("counts nothing while the server is held", () => {
    const seen = answer("old", nothing, { held: true });
    expect(run(started(), ...during(seen, 2 * MINUTE)).end).toBeNull();
  });

  it("neither counts nor starts again at a state that could not be read", () => {
    const unread = answer("old", { kind: "unread" });
    expect(run(started(), ...during(unread, 2 * MINUTE)).end).toBeNull();
    const quiet = during(answer("old", nothing), 20 * SECOND);
    expect(run(started(), ...quiet, unread, ...quiet).end?.kind).toBe("noRecord");
  });
});

describe("nextWatch: the session", () => {
  it.each([
    ["old", false],
    ["new", true],
  ] as const)("ends when the session is gone, %s version", (version, changed) => {
    const end = run(started(), oldHeld, silent, answer(version, { kind: "signedOut" })).end;
    expect(end).toEqual({ kind: "signedOut", changed });
  });

  it("ends when this person may not read the state any more", () => {
    const end = run(started(), answer("old", { kind: "forbidden" })).end;
    expect(end).toEqual({ kind: "forbidden" });
  });

  it("goes by the version the update is to when the page's version is not known", () => {
    const blind = startWatch(
      { updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 },
      undefined,
      T0,
    );
    expect(run(blind, answer("new", { kind: "signedOut" })).end).toMatchObject({ changed: true });
    expect(run(blind, answer("old", { kind: "signedOut" })).end).toMatchObject({ changed: false });
  });
});

describe("nextWatch: taking long", () => {
  const at = (watch: Watch, seen: Observation, ms: number) => nextWatch(watch, seen, T0 + ms);

  it("says so after 2 minutes", () => {
    expect(at(started(), silent, 2 * MINUTE - 1).slow).toBe(false);
    expect(at(started(), silent, 2 * MINUTE).slow).toBe(true);
  });

  it.each([
    ["no answer", silent],
    ["an answer", oldHeld],
  ])("is late after the server's limit, with %s, and has not ended", (_, seen) => {
    expect(at(started(), seen, 900 * SECOND - 1).late).toBe(false);
    const late = at(started(), seen, 900 * SECOND);
    expect(late.late).toBe(true);
    expect(late.end).toBeNull();
  });

  it("waits 35 minutes when the limit is not known", () => {
    for (const watch of [
      unknown(),
      startWatch({ updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 0 }, PAGE, T0),
    ]) {
      expect(at(watch, silent, 35 * MINUTE - 1).late).toBe(false);
      expect(at(watch, silent, 35 * MINUTE).late).toBe(true);
    }
  });

  it("is still ended by a result that comes afterwards", () => {
    const late = at(started(), silent, 60 * MINUTE);
    const end = at(late, answer("new", ended(last())), 61 * MINUTE).end;
    expect(end).toEqual({ kind: "updated" });
  });
});

describe("nextWatch: a start that got no answer", () => {
  it("follows an update that is in progress", () => {
    const watch = run(unknown(), answer("old", running, { held: true }));
    expect(watch.updateId).toBe("up-1");
    expect(watch.stage).toBe("starting");
    expect(run(watch, silent, answer("new", ended(last()))).end).toEqual({ kind: "updated" });
  });

  it("names the version of the update it follows", () => {
    const other: StateRead = {
      kind: "read",
      inProgress: { ...RUNNING, to: "v0.5.2" },
      last: null,
    };
    expect(run(unknown(), answer("old", other, { held: true })).version).toBe("v0.5.2");
  });

  it.each([
    ["on a server never updated", undefined, nothing],
    ["with the result of an earlier update", "up-0", ended(EARLIER)],
  ])("says that it did not start after 3 minutes of answers, %s", (_, previous, state) => {
    const seen = answer("old", state);
    expect(run(unknown(previous), ...during(seen, 3 * MINUTE - 2 * SECOND)).end).toBeNull();
    expect(run(unknown(previous), ...during(seen, 3 * MINUTE)).end).toEqual({
      kind: "notStarted",
    });
  });

  // D-IN-02: the server holds nothing while it prepares a start, which takes up to 2 minutes and
  // more, so 30 seconds of calm answers say nothing yet.
  it("still follows a start that begins long after its answer was lost", () => {
    const calm = during(answer("old", nothing), 2 * MINUTE + 30 * SECOND);
    const watch = run(unknown(), ...calm, oldHeld);
    expect(watch.end).toBeNull();
    expect(watch.updateId).toBe("up-1");
  });

  it("counts nothing while the server is held, or gives no answer", () => {
    const held = answer("old", nothing, { held: true });
    expect(run(unknown(), ...during(held, 2 * MINUTE)).end).toBeNull();
    expect(run(unknown(), ...during(silent, 2 * MINUTE)).end).toBeNull();
  });

  it("tells the outcome of an update that began and ended unseen", () => {
    const end = run(unknown("up-0"), silent, answer("old", ended(ROLLED_BACK))).end;
    expect(end).toMatchObject({ kind: "outcome", last: ROLLED_BACK });
    expect(run(unknown("up-0"), silent, answer("new", ended(last()))).end).toEqual({
      kind: "updated",
    });
  });

  it("does not say that nothing was changed when another version runs", () => {
    const seen = answer("new", ended(EARLIER));
    expect(run(unknown("up-0"), ...during(seen, 3 * MINUTE)).end?.kind).toBe("noRecord");
  });

  it("does not say that nothing was changed when the last result is gone", () => {
    const seen = answer("old", nothing);
    expect(run(unknown("up-0"), ...during(seen, 3 * MINUTE)).end?.kind).toBe("noRecord");
  });
});

// D-IN-01: a tab that sat through an earlier update still has the version from before it.
describe("nextWatch: a page older than the version that runs", () => {
  const OLDER = "v0.4.9 (0000000)";
  const stale = () =>
    startWatch({ updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 }, OLDER, T0);

  it("does not take the old server for the new version", () => {
    expect(stages(stale(), oldHeld, silent, oldHeld)).toEqual(["starting", "restarting", "back"]);
    expect(run(stale(), oldHeld).stage).toBe("starting");
  });

  it("still knows the new version when it is the first to answer", () => {
    expect(run(stale(), silent, newHeld).stage).toBe("proving");
  });

  it("says that a lost start did not start", () => {
    const lost = startWatch({ unknown: true, version: "v0.5.1", previous: "up-0" }, OLDER, T0);
    const seen = answer("old", ended(EARLIER));
    expect(run(lost, ...during(seen, 3 * MINUTE)).end).toEqual({ kind: "notStarted" });
  });

  it("still loads the page anew for the version that runs", () => {
    expect(run(stale(), answer("old", ended(ROLLED_BACK))).end).toMatchObject({ changed: true });
  });
});

describe("probe", () => {
  const VERSION = { version: "v0.5.1", display: NEW, commit: "", sourceUrl: "", sourceTreeUrl: "" };
  const STATE = { button: "hidden", inProgress: RUNNING, last: null, download: null };

  let versionAnswer: () => Response | Promise<Response>;
  let stateAnswer: () => Response | Promise<Response>;
  let asked: { url: string; init: RequestInit | undefined }[];

  const problem = (status: number) => () => Response.json({ status, title: "Refused" }, { status });
  const proxyPage = (status: number) => () => new Response("<html>Bad gateway</html>", { status });
  // Answers only when the request is given up.
  let hang: AbortSignal | undefined;
  const never = () =>
    new Promise<Response>((_, reject) => {
      hang?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
    });

  beforeEach(() => {
    versionAnswer = () => Response.json(VERSION);
    stateAnswer = () => Response.json(STATE);
    asked = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        asked.push({ url, init });
        hang = init?.signal ?? undefined;
        return url.endsWith("/api/version") ? versionAnswer() : stateAnswer();
      }),
    );
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    setUnauthorizedHandler(null);
    resetUpdatingForTests();
    document.head.querySelector('meta[name="tierplan-base"]')?.remove();
    resetBasePathForTests();
  });

  it("asks for the version and then for the state, past every session reaction", async () => {
    const unauthorized = vi.fn();
    setUnauthorizedHandler(unauthorized);
    stateAnswer = problem(401);
    expect(await probe()).toEqual({
      kind: "answer",
      version: "v0.5.1",
      display: NEW,
      held: false,
      state: { kind: "signedOut" },
    });
    expect(asked.map((a) => a.url)).toEqual(["/api/version", "/api/settings/self-update"]);
    expect(asked[0]?.init).toMatchObject({ cache: "no-store", credentials: "same-origin" });
    expect(unauthorized).not.toHaveBeenCalled();
  });

  it("asks under the base path", async () => {
    const meta = document.createElement("meta");
    meta.name = "tierplan-base";
    meta.content = "/tp";
    document.head.append(meta);
    resetBasePathForTests();
    await probe();
    expect(asked.map((a) => a.url)).toEqual(["/tp/api/version", "/tp/api/settings/self-update"]);
  });

  it("reads the update in progress and the header of a held server", async () => {
    stateAnswer = () => Response.json(STATE, { headers: { "X-TierPlan-Updating": "1" } });
    expect(await probe()).toMatchObject({
      held: true,
      state: { kind: "read", inProgress: RUNNING, last: null },
    });
    // The pause state is told too, since the banner does not ask while the screen is up.
    expect(isPaused()).toBe(true);
  });

  it.each([
    ["a proxy's 502", proxyPage(502)],
    ["a proxy's 503", proxyPage(503)],
    ["a 200 that is not JSON", proxyPage(200)],
    ["a 200 that is not TierPlan's", () => Response.json({ ok: true })],
    [
      "a dropped connection",
      () => {
        throw new TypeError("Failed to fetch");
      },
    ],
  ])("takes %s for no answer, and asks nothing more", async (_, make) => {
    versionAnswer = make;
    expect(await probe()).toEqual({ kind: "silent" });
    expect(asked).toHaveLength(1);
  });

  it("takes an answer after 3 seconds for no answer", async () => {
    vi.useFakeTimers();
    versionAnswer = never;
    let got: Observation | undefined;
    void probe().then((o) => {
      got = o;
    });
    await vi.advanceTimersByTimeAsync(2999);
    expect(got).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(got).toEqual({ kind: "silent" });
  });

  it.each([
    ["a proxy's 502", proxyPage(502), "unread"],
    ["a body that is not JSON", proxyPage(200), "unread"],
    ["a body that is not the state", () => Response.json({ ok: true }), "unread"],
    ["TierPlan's 500", problem(500), "unread"],
    ["a 401 that is not TierPlan's", proxyPage(401), "unread"],
    ["a 403 that is not TierPlan's", proxyPage(403), "unread"],
    ["TierPlan's 403", problem(403), "forbidden"],
  ])("reads %s of the state as %s", async (_, make, kind) => {
    stateAnswer = make as () => Response;
    expect(await probe()).toMatchObject({ kind: "answer", state: { kind } });
  });
});
