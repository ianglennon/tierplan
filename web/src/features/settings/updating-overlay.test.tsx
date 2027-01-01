// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import {
  type ReadinessInfo,
  tellUpdateNotStarted,
  type WatchedUpdate,
  watchUpdate,
} from "@/api/selfupdate";
import { focusUpdatingCard } from "@/features/settings/updating-overlay";
import { resetBasePathForTests } from "@/lib/base-path";
import { resetUpdatingForTests } from "@/lib/updating";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The screen that waits for an update (SELF-08, SELF-09; D-43, D-45; the UI spec's screen 3 and
// "Accessibility"). It is drawn over the whole app, so every way out of it is taken here. The answers
// come in the orders a real server gave them in both directions. Its sentences are written out in full.

const ADMIN = makeMe({ instanceAdmin: true });
const AT = "2026-12-27T08:00:00Z";
const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.5.0",
  unavailableReason: "",
  offer: { version: "v0.5.1" },
  skip: null,
  blocked: null,
  lastErrorCode: "",
  checking: false,
  lastCheckAt: AT,
  lastOkAt: AT,
};

const version = (v: string, commit: string) => ({
  version: v,
  display: `${v} (${commit})`,
  commit,
  sourceUrl: "https://example.test",
  sourceTreeUrl: "https://example.test/tree",
});
const OLD = version("v0.5.0", "aaaaaaa");
const NEW = version("v0.5.1", "bbbbbbb");

const RUNNING = {
  updateId: "up-1",
  from: "v0.5.0",
  to: "v0.5.1",
  startedAt: AT,
  startedBy: "ian",
};
const result = (over: object = {}) => ({
  updateId: "up-1",
  outcome: "updated",
  nothingChanged: false,
  dataRestored: false,
  reason: "",
  from: "v0.5.0",
  to: "v0.5.1",
  startedBy: "ian",
  startedAt: AT,
  finishedAt: AT,
  exitCode: null,
  hasLog: false,
  ...over,
});
const EARLIER = result({ updateId: "up-0", outcome: "rolled_back", reason: "exited" });
const ROLLED_BACK = result({ outcome: "rolled_back", reason: "restarted", dataRestored: true });

const stateOf = (inProgress: object | null, last: object | null) => ({
  button: inProgress ? "hidden" : "show",
  inProgress,
  download: null,
  last,
});

// What the server is at a moment.
interface Server {
  down?: boolean;
  version: typeof OLD;
  held: boolean;
  state: (ReturnType<typeof stateOf> & { progress?: object }) | 401 | 403;
}
const idle: Server = { version: OLD, held: false, state: stateOf(null, null) };
const down: Server = { ...idle, down: true };
const oldHeld: Server = { version: OLD, held: true, state: stateOf(RUNNING, null) };
const newHeld: Server = { version: NEW, held: true, state: stateOf(RUNNING, null) };
const updated: Server = { version: NEW, held: false, state: stateOf(null, result()) };
const oldWith = (last: object): Server => ({
  version: OLD,
  held: false,
  state: stateOf(null, last),
});

const CHECKS: ReadinessInfo["checks"] = ["socket", "space", "idle", "verified", "pulled"].map(
  (id) => ({
    id,
    state: "passed",
    reason: "",
    free: 0,
    needed: 0,
    dir: "",
    path: "",
    node: "",
    service: "",
    command: "",
    busy: [],
  }),
);
const READY: ReadinessInfo = {
  capability: "yes",
  target: {
    version: "v0.5.1",
    skipped: false,
    image: `ghcr.io/ianglennon/tierplan:0.5.1@sha256:${"a1".repeat(32)}`,
    rolledBack: null,
  },
  noTarget: "",
  checks: CHECKS,
  confirmation: "confirm-1",
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
};

const GUIDE =
  "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md#if-a-one-click-update-does-not-finish";
const SAVING = "Saving a copy of the database and starting the update.";
const RESTARTING = "TierPlan is restarting. That's expected. This page keeps checking.";
const PROVING =
  "v0.5.1 is running. TierPlan is checking that it stays healthy. Changes are still paused.";
const BACK = "TierPlan is answering again. Waiting to hear how the update ended.";
const CHECKING = "TierPlan didn't answer. Checking whether the update started…";
const NOTE = "This usually takes about a minute. Stacks, containers and proxies keep running.";
const SLOW = "This is taking longer than usual. A large database takes longer to prepare.";
const LATE =
  "This is longer than an update should take. Check the host where TierPlan runs, using the upgrade guide. Don't remove any containers first. This page keeps checking.";
const NOT_STARTED = "The update didn't start. Nothing was changed.";

const WATCHED: WatchedUpdate = { updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 };

let server: Server;
let ready: ReadinessInfo;
let startAnswer: () => Response | Promise<Response>;
// The paths asked past the typed client, which are the screen's own questions, and those asked
// through it.
let probes: string[];
let calls: string[];
let reload: ReturnType<typeof vi.fn>;
let replaced: ReturnType<typeof vi.fn<(...args: unknown[]) => void>>;
// Whether the browser would still have asked before leaving, at the moment of the reload.
let askedAtReload: boolean[];

const unloadAsked = () => {
  const event = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(event);
  return event.defaultPrevented;
};

function problem(status: number) {
  return Response.json({ status, title: "Refused" }, { status });
}

async function serve(input: Request | string): Promise<Response> {
  const own = typeof input === "string";
  const url = new URL(own ? input : input.url, window.location.origin);
  const path = url.pathname.replace(/^\/tp(?=\/)/, "");
  const method = own ? "GET" : input.method;
  if (own) probes.push(path);
  else calls.push(`${method} ${path}`);
  if (path === "/api/settings/self-update/start") return startAnswer();
  if (server.down) throw new TypeError("Failed to fetch");
  const headers: Record<string, string> = server.held ? { "X-TierPlan-Updating": "1" } : {};
  const json = (body: unknown) => Response.json(body, { headers });
  if (path === "/api/version") return json(server.version);
  if (path === "/api/instance") {
    return json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
  }
  if (path === "/api/me") return server.state === 401 ? problem(401) : json(ADMIN);
  if (path === "/api/settings/self-update") {
    return typeof server.state === "number" ? problem(server.state) : json(server.state);
  }
  if (path === "/api/auth/logout") {
    server = { ...server, state: 401 };
    return new Response(null, { status: 204 });
  }
  if (path === "/api/settings/releases") return json(RELEASES);
  if (path === "/api/settings/releases/notes") return json({ releases: [], olderOmitted: false });
  if (path === "/api/settings/update-readiness") return json(ready);
  if (path === "/api/settings/self-update/rollout/plan") {
    return json({ environments: [], skipped: [], manual: [] });
  }
  if (path === "/api/environments") return json({ items: [] });
  return Response.json({}, { status: 404 });
}

beforeEach(() => {
  server = idle;
  ready = READY;
  startAnswer = () =>
    Response.json(
      { updateId: "up-1", jobId: "job-1", statusUrl: "/api/jobs/job-1", giveUpAfterSeconds: 900 },
      { status: 202 },
    );
  probes = [];
  calls = [];
  askedAtReload = [];
  reload = vi.fn(() => {
    askedAtReload.push(unloadAsked());
  });
  replaced = vi.fn<(...args: unknown[]) => void>();
  watchUpdate(null);
  tellUpdateNotStarted(null);
  setCsrfToken("csrf");
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal("fetch", vi.fn(serve));
  vi.stubGlobal("location", {
    href: window.location.href,
    origin: window.location.origin,
    protocol: window.location.protocol,
    host: window.location.host,
    pathname: "/settings/about",
    search: "",
    hash: "",
    assign: vi.fn(),
    reload,
  });
  vi.spyOn(window.history, "replaceState").mockImplementation((...args) => replaced(...args));
});

afterEach(() => {
  cleanup();
  watchUpdate(null);
  tellUpdateNotStarted(null);
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  resetUpdatingForTests();
  document.head.querySelector('meta[name="tierplan-base"]')?.remove();
  resetBasePathForTests();
  window.localStorage.clear();
  document.title = "";
});

async function open(path = "/settings/about") {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  await screen.findByRole("heading", { name: "TierPlan updates" });
  await screen.findByRole("button", { name: "Update to v0.5.1" });
  await act(() => settled(queryClient));
  return router;
}

const tick = (ms = 0) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });

// From here on time passes only when a test says so.
async function watch(watched: WatchedUpdate = WATCHED, first: Server = oldHeld) {
  server = first;
  vi.useFakeTimers();
  await act(async () => watchUpdate(watched));
  await tick();
}

// The server becomes next, and the screen asks once.
async function then(next: Server) {
  server = next;
  await tick(2000);
}

const card = () => document.querySelector<HTMLElement>("[data-updating-card]");
const drawn = () => card() as HTMLElement;
const title = () => drawn().querySelector("h2")?.textContent;
const lines = () =>
  Array.from(drawn().querySelectorAll('[data-slot="updating-lines"] > p'), (p) => p.textContent);
const notes = () =>
  Array.from(drawn().querySelectorAll('[data-slot="updating-note"]'), (p) => p.textContent);
const said = () => drawn().querySelector('[aria-live="polite"]')?.textContent;
const buttons = () => Array.from(drawn().querySelectorAll("button"), (b) => b.textContent);
const press = async (name: string) => {
  const button = Array.from(drawn().querySelectorAll("button")).find((b) => b.textContent === name);
  fireEvent.click(button as HTMLButtonElement);
  await tick();
};
const guide = () => drawn().querySelector("a");
// Everything on the page that is not the screen.
const behind = () =>
  Array.from(document.body.children).filter((el) => !el.querySelector("[data-updating-card]"));
const banner = () => screen.getByTestId("updating-banner").textContent;

// Every way the screen holds the page has been let go of.
async function released(router: Awaited<ReturnType<typeof open>>) {
  expect(card()).toBeNull();
  expect(document.querySelectorAll("[inert]")).toHaveLength(0);
  expect(unloadAsked()).toBe(false);
  // The banner is drawn again: a held answer shows it.
  server = { ...idle, held: true };
  await act(async () => {
    await api.GET("/api/version");
  });
  expect(banner()).toContain("TierPlan is being updated, changes are paused.");
  // A session that is gone moves the browser again.
  server = { ...idle, state: 401 };
  await act(async () => {
    await api.GET("/api/me");
  });
  await tick();
  expect(router.state.location.pathname).toBe("/login");
}

describe("the waiting screen", () => {
  it("is not there while no update is watched", async () => {
    await open();
    expect(card()).toBeNull();
  });

  it("covers the whole page: a modal dialog with the focus, and everything behind it inert", async () => {
    await open();
    await watch();
    expect(drawn().getAttribute("role")).toBe("dialog");
    expect(drawn().getAttribute("aria-modal")).toBe("true");
    const labelled = drawn().getAttribute("aria-labelledby") ?? "";
    expect(document.getElementById(labelled)?.textContent).toBe("Updating TierPlan to v0.5.1");
    const described = drawn().getAttribute("aria-describedby") ?? "";
    expect(document.getElementById(described)?.textContent).toBe(SAVING);
    expect(document.activeElement).toBe(drawn());
    expect(behind().length).toBeGreaterThan(0);
    for (const element of behind()) expect(element.hasAttribute("inert")).toBe(true);
    expect(unloadAsked()).toBe(true);
    expect(buttons()).toEqual([]);
    expect(notes()).toEqual([NOTE]);
  });

  it("stays over every page of the signed-in layout", async () => {
    const router = await open();
    await watch();
    const first = drawn();
    for (const to of ["/", "/settings/general", "/stacks"]) {
      await act(async () => {
        await router.navigate({ to });
      });
      await tick();
      expect(card()).toBe(first);
    }
  });

  it("makes inert what is added to the page later, and gives it back", async () => {
    const router = await open();
    await watch();
    const late = document.createElement("div");
    await act(async () => {
      document.body.append(late);
    });
    expect(late.hasAttribute("inert")).toBe(true);
    await then(oldWith(ROLLED_BACK));
    await press("See what happened");
    expect(late.hasAttribute("inert")).toBe(false);
    late.remove();
    await released(router);
  });

  it("keeps the banner away and holds the session reactions off", async () => {
    const router = await open();
    await watch();
    expect(banner()).toBe("");
    server = { ...idle, state: 401 };
    await act(async () => {
      await api.GET("/api/me");
    });
    await tick();
    expect(router.state.location.pathname).toBe("/settings/about");
  });

  it("follows an update that succeeds and reloads once, onto Last update", async () => {
    const meta = document.createElement("meta");
    meta.name = "tierplan-base";
    meta.content = "/tp";
    document.head.append(meta);
    resetBasePathForTests();
    const router = await open();
    await watch();
    const seen = [[lines(), said()]];
    for (const next of [oldHeld, down, down, newHeld, newHeld]) {
      await then(next);
      seen.push([lines(), said()]);
      expect(reload).not.toHaveBeenCalled();
    }
    expect(seen).toEqual(
      [SAVING, SAVING, RESTARTING, RESTARTING, PROVING, PROVING].map((s) => [[s], s]),
    );
    await then(updated);
    expect(reload).toHaveBeenCalledTimes(1);
    expect(replaced.mock.calls.at(-1)?.[2]).toBe("/tp/settings/about#last-update");
    expect(askedAtReload).toEqual([false]);
    expect(card()).toBeNull();
    // Nothing of the watch is left to do it again: no question and no second reload.
    const asked = probes.length;
    await tick(60 * 60_000);
    expect(probes).toHaveLength(asked);
    expect(reload).toHaveBeenCalledTimes(1);
    await released(router);
  });

  // What the state says of the proxies and agents that follow the server.
  const followed = (hasRows: boolean) => ({ state: "running", hasRows, to: "v0.5.1" });
  const withProgress = (last: object, hasRows: boolean, of: typeof OLD = NEW): Server => ({
    version: of,
    held: false,
    state: { ...stateOf(null, last), progress: followed(hasRows) },
  });

  it.each([
    [
      "to the progress page when there are proxies or agents to follow",
      true,
      "/tp/settings/about/update-progress#update-progress",
    ],
    ["to Last update when there is nothing to follow", false, "/tp/settings/about#last-update"],
  ])("reloads once after an update, %s", async (_name, hasRows, target) => {
    const meta = document.createElement("meta");
    meta.name = "tierplan-base";
    meta.content = "/tp";
    document.head.append(meta);
    resetBasePathForTests();
    await open();
    await watch();
    await then(withProgress(result(), hasRows));
    expect(reload).toHaveBeenCalledTimes(1);
    expect(replaced.mock.calls.at(-1)?.[2]).toBe(target);
    expect(askedAtReload).toEqual([false]);
    expect(card()).toBeNull();
  });

  it("tells a rollback as before, whatever there would be to follow", async () => {
    const router = await open();
    await watch();
    await then(withProgress(ROLLED_BACK, true, OLD));
    expect(title()).toBe("TierPlan went back to v0.5.0");
    await press("See what happened");
    expect(reload).not.toHaveBeenCalled();
    expect(router.state.location.pathname).toBe("/settings/about");
    expect(router.state.location.hash).toBe("last-update");
  });

  it("follows a rollback to its end, tells it, and leaves when it has been read", async () => {
    const router = await open();
    await watch();
    for (const next of [down, newHeld, down]) await then(next);
    await then(oldHeld);
    expect(lines()).toEqual([BACK]);
    await then(oldWith(ROLLED_BACK));
    const sentences = [
      "The update to v0.5.1 didn't work. The new version restarted while it was being checked.",
      "Your data is as it was before the update.",
    ];
    expect(title()).toBe("TierPlan went back to v0.5.0");
    expect(lines()).toEqual(sentences);
    expect(notes()).toEqual([]);
    expect(buttons()).toEqual(["See what happened"]);
    expect(document.activeElement?.textContent).toBe("See what happened");
    // A dialog that closes only now does not take the focus back to the card.
    expect(focusUpdatingCard()).toBe(true);
    expect(document.activeElement?.textContent).toBe("See what happened");
    expect(said()).toBe(["TierPlan went back to v0.5.0", ...sentences].join(" "));
    expect(guide()).toBeNull();
    expect(unloadAsked()).toBe(false);
    // It stays until the person has read it, and asks no more.
    const asked = probes.length;
    await tick(60_000);
    expect(probes).toHaveLength(asked);
    expect(card()).not.toBeNull();

    calls = [];
    // Whether what took the focus was still behind the screen then: a browser focuses nothing there.
    const focused: [string, boolean][] = [];
    const note = (event: Event) => {
      const target = event.target as HTMLElement;
      focused.push([target.id, target.closest("[inert]") !== null]);
    };
    document.addEventListener("focusin", note);
    await press("See what happened");
    document.removeEventListener("focusin", note);
    expect(router.state.location.pathname).toBe("/settings/about");
    expect(router.state.location.hash).toBe("last-update");
    // The arrival puts the person on the record of the update.
    expect(document.activeElement?.id).toBe("last-update-heading");
    expect(focused.at(-1)).toEqual(["last-update-heading", false]);
    // Everything is read again.
    expect(calls).toContain("GET /api/settings/releases");
    expect(calls).toContain("GET /api/settings/self-update");
    expect(reload).not.toHaveBeenCalled();
    await released(router);
  });

  it("tells an update that changed nothing", async () => {
    await open();
    await watch();
    await then(
      oldWith(result({ outcome: "failed", nothingChanged: true, reason: "snapshot_failed" })),
    );
    expect(title()).toBe("TierPlan wasn't updated");
    expect(lines()).toEqual([
      "TierPlan couldn't save a copy of its database before the update.",
      "Nothing was changed.",
    ]);
    expect(guide()).toBeNull();
    expect(document.activeElement?.textContent).toBe("See what happened");
    expect(said()).toBe(
      "TierPlan wasn't updated TierPlan couldn't save a copy of its database before the update. Nothing was changed.",
    );
  });

  it("words the reason of a swarm service as a swarm's", async () => {
    await open();
    await watch();
    await then(oldWith(result({ outcome: "failed", reason: "stop_failed", service: true })));
    expect(lines()).toEqual([
      "Swarm couldn't stop the running TierPlan.",
      "TierPlan can't say that everything is as it was. Check your environments and stacks.",
    ]);
  });

  it("tells an update that failed, with the way to the manual steps", async () => {
    await open();
    await watch();
    await then(oldWith(result({ outcome: "failed", reason: "restore_failed" })));
    expect(title()).toBe("The update to v0.5.1 failed");
    expect(lines()).toEqual([
      "TierPlan couldn't put the database back the way it was.",
      "TierPlan can't say that everything is as it was. Check your environments and stacks.",
    ]);
    expect(guide()?.textContent).toBe("What to do if an update doesn't finish");
    expect(guide()?.getAttribute("href")).toBe(GUIDE);
    expect(guide()?.getAttribute("target")).toBe("_blank");
    expect(guide()?.getAttribute("rel")).toBe("noopener noreferrer");
    expect(document.activeElement?.textContent).toBe("See what happened");
    expect(said()).toContain("The update to v0.5.1 failed");
  });

  it("reloads on See what happened when another version runs than the page's", async () => {
    await open();
    await watch();
    await then({ ...updated, state: stateOf(null, result({ outcome: "failed" })) });
    expect(reload).not.toHaveBeenCalled();
    await press("See what happened");
    expect(reload).toHaveBeenCalledTimes(1);
    expect(replaced.mock.calls.at(-1)?.[2]).toBe("/settings/about#last-update");
    expect(askedAtReload).toEqual([false]);
    expect(card()).toBeNull();
  });

  it("says that the result isn't known when there is no record of it", async () => {
    const router = await open();
    await watch();
    server = oldWith(EARLIER);
    await tick(30_000);
    expect(title()).toBe("Updating TierPlan to v0.5.1");
    await tick(2000);
    expect(title()).toBe("The update's result isn't known");
    const body = "TierPlan is running v0.5.0, but it has no record of how this update ended.";
    expect(lines()).toEqual([body]);
    expect(document.activeElement?.textContent).toBe("See what happened");
    expect(said()).toBe(`The update's result isn't known ${body}`);
    await press("See what happened");
    expect(router.state.location.hash).toBe("last-update");
    await released(router);
  });

  it("asks a person whose session is gone to sign in", async () => {
    const router = await open();
    await watch();
    await then({ ...idle, state: 401 });
    expect(title()).toBe("Sign in to see how the update ended.");
    expect(drawn().getAttribute("aria-describedby")).toBeNull();
    expect(buttons()).toEqual(["Sign in"]);
    expect(document.activeElement?.textContent).toBe("Sign in");
    expect(said()).toBe("Sign in to see how the update ended.");
    expect(unloadAsked()).toBe(false);
    await press("Sign in");
    expect(card()).toBeNull();
    expect(document.querySelectorAll("[inert]")).toHaveLength(0);
    expect(router.state.location.pathname).toBe("/login");
    expect(router.state.location.search).toEqual({
      next: "/settings/about#last-update",
      expired: true,
    });
    expect(reload).not.toHaveBeenCalled();
  });

  it("reloads once when the session is gone and another version runs", async () => {
    const router = await open();
    await watch();
    await then({ version: NEW, held: false, state: 401 });
    expect(reload).toHaveBeenCalledTimes(1);
    expect(card()).toBeNull();
    await tick(60_000);
    expect(reload).toHaveBeenCalledTimes(1);
    await released(router);
  });

  it("reloads when this person may not read the state any more", async () => {
    const router = await open();
    await watch();
    await then({ version: OLD, held: false, state: 403 });
    expect(reload).toHaveBeenCalledTimes(1);
    expect(replaced.mock.calls.at(-1)?.[2]).toBe("/settings/about#last-update");
    await released(router);
  });

  it("says after 2 minutes that this takes longer than usual", async () => {
    await open();
    await watch();
    server = down;
    await tick(118_000);
    expect(notes()).toEqual([NOTE]);
    await tick(2000);
    expect(notes()).toEqual([NOTE, SLOW]);
    expect(said()).toBe(RESTARTING);
  });

  it("is late after the server's limit, keeps asking, and still tells the end", async () => {
    await open();
    await watch();
    server = down;
    await tick(898_000);
    expect(title()).toBe("Updating TierPlan to v0.5.1");
    const focused = document.activeElement;
    await tick(2000);
    expect(title()).toBe("TierPlan hasn't come back");
    expect(lines()).toEqual([LATE]);
    expect(notes()).toEqual([NOTE]);
    expect(guide()?.textContent).toBe("What to do if an update doesn't finish");
    expect(guide()?.getAttribute("href")).toBe(GUIDE);
    expect(guide()?.getAttribute("target")).toBe("_blank");
    expect(said()).toBe(LATE);
    // No end: nothing takes the focus, and the page may be left.
    expect(document.activeElement).toBe(focused);
    expect(buttons()).toEqual([]);
    expect(unloadAsked()).toBe(false);

    const asked = probes.length;
    await then(oldHeld);
    expect(probes.length).toBeGreaterThan(asked);
    expect(title()).toBe("The update is taking too long");
    expect(said()).toBe(LATE);
    await then(oldWith(ROLLED_BACK));
    expect(title()).toBe("TierPlan went back to v0.5.0");
    expect(document.activeElement?.textContent).toBe("See what happened");
  });

  // The late words of each install (the UI spec's "Waiting screen").
  const lateBody = (first: string) =>
    `This is longer than an update should take. Check the host where TierPlan runs, using the upgrade guide. ${first} This page keeps checking.`;
  const LATE_BY_SHAPE: Record<string, string> = {
    compose: lateBody("Don't remove any containers or run docker compose for this project first."),
    swarm_stack: lateBody(
      "Don't remove any containers, deploy the stack or change TierPlan's service first.",
    ),
    swarm_service: lateBody("Don't remove any containers or change TierPlan's service first."),
  };

  it.each([
    ...Object.entries(LATE_BY_SHAPE),
    ["docker_run", LATE],
    ["unmanaged", LATE],
    ["unreadable", LATE],
    ["a word the page does not have", LATE],
    ["toString", LATE],
    ["", LATE],
  ])("says when it is late what not to do on %s, and nothing else before", async (shape, body) => {
    await open();
    await watch({ ...WATCHED, shape });
    server = down;
    // No answer is a stage of an update like any other, in the same words for every install.
    await tick(898_000);
    expect(title()).toBe("Updating TierPlan to v0.5.1");
    expect(lines()).toEqual([RESTARTING]);
    expect(notes()).toEqual([NOTE, SLOW]);
    expect(guide()).toBeNull();
    await tick(2000);
    expect(title()).toBe("TierPlan hasn't come back");
    expect(lines()).toEqual([body]);
    expect(said()).toBe(body);
    const asked = probes.length;
    await then(oldHeld);
    expect(probes.length).toBeGreaterThan(asked);
    expect(title()).toBe("The update is taking too long");
    expect(lines()).toEqual([body]);
  });

  it("scrolls with the longest words and keeps what can be pressed in reach", async () => {
    await open();
    await watch({ ...WATCHED, shape: "swarm_stack" });
    server = down;
    await tick(900_000);
    expect(lines()).toEqual([LATE_BY_SHAPE.swarm_stack]);
    // The page's width cannot be tried here: what scrolls and what wraps can.
    const host = drawn().parentElement?.parentElement as HTMLElement;
    for (const name of ["fixed", "inset-0", "overflow-y-auto"]) {
      expect(host.className.split(" ")).toContain(name);
    }
    expect(drawn().parentElement?.className.split(" ")).toContain("min-h-full");
    // Without a height of its own the card grows with its words, and the screen scrolls to all of it.
    expect(drawn().className).not.toMatch(/(^| )(max-)?h-/);
    const line = drawn().querySelector('[data-slot="updating-lines"] > p') as HTMLElement;
    expect(line.className.split(" ")).toContain("wrap-anywhere");
    // A link with an address and no tabindex is reached by the keyboard, and it is not inert.
    const link = guide() as HTMLAnchorElement;
    expect(link.getAttribute("href")).toBe(GUIDE);
    expect(link.hasAttribute("tabindex")).toBe(false);
    expect(link.closest("[inert]")).toBeNull();
    act(() => link.focus());
    expect(document.activeElement).toBe(link);
    // The end brings the button, which takes the focus.
    await then(oldWith(ROLLED_BACK));
    expect(document.activeElement?.textContent).toBe("See what happened");
  });

  it("draws the screen anew for a second update", async () => {
    await open();
    await watch();
    server = down;
    await tick(130_000);
    await then(oldWith(ROLLED_BACK));
    await press("See what happened");
    expect(card()).toBeNull();

    server = { ...oldHeld, state: stateOf({ ...RUNNING, updateId: "up-2" }, null) };
    await act(async () => watchUpdate({ ...WATCHED, updateId: "up-2" }));
    await tick();
    expect(title()).toBe("Updating TierPlan to v0.5.1");
    expect(lines()).toEqual([SAVING]);
    expect(notes()).toEqual([NOTE]);
    expect(document.activeElement).toBe(drawn());
    for (const element of behind()) expect(element.hasAttribute("inert")).toBe(true);
  });

  it("goes with a sign-out, so that the next person does not get it", async () => {
    const router = await open();
    await watch();
    // jsdom lets a click through what is inert: the menu stands for a sign-out from anywhere.
    const trigger = screen.getByRole("button", { name: "User menu", hidden: true });
    fireEvent.keyDown(trigger, { key: "Enter" });
    await tick();
    fireEvent.click(screen.getByRole("menuitem", { name: "Log out", hidden: true }));
    await tick();
    expect(router.state.location.pathname).toBe("/login");
    expect(card()).toBeNull();
    expect(document.querySelectorAll("[inert]")).toHaveLength(0);
    await act(async () => {
      await router.navigate({ to: "/settings/about" });
    });
    await tick();
    expect(card()).toBeNull();
  });
});

describe("the waiting screen, from the dialog", () => {
  async function start() {
    server = { ...idle, state: stateOf(null, EARLIER) };
    const router = await open();
    fireEvent.click(screen.getByRole("button", { name: "Update to v0.5.1" }));
    await screen.findByLabelText("Your password");
    await act(() => settled(queryClient));
    fireEvent.change(screen.getByLabelText("Your password"), {
      target: { value: "not-a-real-one" },
    });
    vi.useFakeTimers();
    fireEvent.click(screen.getByRole("button", { name: "Update now" }));
    await tick();
    await tick();
    return router;
  }

  it("speaks when late of the install the dialog was about", async () => {
    ready = { ...READY, shape: "compose" };
    await start();
    server = down;
    await tick(900_000);
    expect(lines()).toEqual([
      "This is longer than an update should take. Check the host where TierPlan runs, using the upgrade guide. Don't remove any containers or run docker compose for this project first. This page keeps checking.",
    ]);
  });

  it("takes the focus from the dialog that closes", async () => {
    await start();
    await tick(10);
    expect(screen.queryByLabelText("Your password")).toBeNull();
    expect(drawn().getAttribute("role")).toBe("dialog");
    expect(document.activeElement).toBe(drawn());
  });

  it("checks a start that got no answer, and says that nothing was changed only then", async () => {
    startAnswer = () => {
      throw new TypeError("Failed to fetch");
    };
    await start();
    expect(title()).toBe("Updating TierPlan to v0.5.1");
    expect(lines()).toEqual([CHECKING]);
    // TierPlan answers, holds nothing and shows the earlier update only.
    await tick(178_000);
    expect(card()).not.toBeNull();
    await tick(4000);
    await tick(10);
    expect(card()).toBeNull();
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain("Update TierPlan to v0.5.1");
    const alerts = Array.from(dialog.querySelectorAll('[data-slot="alert"]'), (a) => a.textContent);
    expect(alerts).toEqual([NOT_STARTED]);
    expect(document.activeElement).toBe(dialog);
    expect(dialog.closest("[inert]")).toBeNull();
    expect(reload).not.toHaveBeenCalled();

    // Another press takes the sentence away.
    startAnswer = () => new Promise<Response>(() => {});
    fireEvent.change(screen.getByLabelText("Your password"), { target: { value: "another-one" } });
    fireEvent.click(screen.getByRole("button", { name: "Update now" }));
    await tick();
    expect(dialog.textContent).not.toContain(NOT_STARTED);
  });

  it("follows an update that began although no answer came", async () => {
    startAnswer = () => {
      throw new TypeError("Failed to fetch");
    };
    await start();
    await then(oldHeld);
    expect(lines()).toEqual([SAVING]);
    await then(down);
    await then(updated);
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("shows About with the dialog when the person has gone elsewhere meanwhile", async () => {
    startAnswer = () => {
      throw new TypeError("Failed to fetch");
    };
    const router = await start();
    await act(async () => {
      await router.navigate({ to: "/settings/general" });
    });
    server = { ...idle, state: stateOf(null, EARLIER) };
    await tick(184_000);
    await tick(10);
    expect(router.state.location.pathname).toBe("/settings/about");
    expect(screen.getByRole("dialog").textContent).toContain(NOT_STARTED);
    await released(router);
  });
});
