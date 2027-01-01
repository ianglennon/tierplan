// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { rowOf, runOf } from "@/features/rollout/fixtures";
import { LastUpdate } from "@/features/settings/last-update";
import { meQueryOptions } from "@/hooks/use-me";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The "Last update" section of Settings > About (SELF-09; D-41, D-43, D-72; the UI spec's screen 6).
// The sentences are the UI spec's, written out in full.

const ADMIN = makeMe({ instanceAdmin: true });
// May read the settings and may not update TierPlan. Only an instance admin holds either permission,
// so this set exists only as a mock.
const READER = makeMe({
  instanceAdmin: true,
  permissions: { global: ["settings.read"], environments: {} },
});

const STARTED = "2026-12-27T08:00:00Z";
const FINISHED = "2026-12-27T08:01:30Z";

const result = (over: object = {}) => ({
  updateId: "up-1",
  outcome: "updated",
  nothingChanged: false,
  dataRestored: false,
  reason: "",
  from: "v0.5.0",
  to: "v0.5.1",
  startedBy: "ian",
  startedAt: STARTED,
  finishedAt: FINISHED,
  exitCode: null,
  hasLog: false,
  service: false,
  snapshot: "",
  settingsNotRestored: false,
  ...over,
});
const RUNNING = {
  updateId: "up-2",
  from: "v0.5.0",
  to: "v0.5.1",
  startedAt: STARTED,
  startedBy: "ian",
};
const stateOf = (last: object | null, inProgress: object | null = null) => ({
  button: inProgress ? "hidden" : "show",
  inProgress,
  download: null,
  last,
});

const NEVER = "No one-click update has run on this server yet.";
const RESTORED = "Your data is as it was before the update.";
const UNCHANGED = "Nothing was changed.";
const UNSURE =
  "TierPlan can't say that everything is as it was. Check your environments and stacks.";
const GUIDE_TEXT = "What to do if an update doesn't finish";
const GUIDE =
  "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md#if-a-one-click-update-does-not-finish";
const LOAD_FAILED = "Couldn't load the last update.";
const SNAPSHOT = "TierPlan couldn't save a copy of its database before the update.";
const OTHER = "TierPlan has no description for what went wrong. The server log has more.";

let me: typeof ADMIN;
let calls: string[];
let stateAnswer: () => Response | Promise<Response>;
let warnings: unknown[];
// The answer about the install: none unless a test says how TierPlan was installed.
let installAnswer: () => Response | Promise<Response>;
// The update's progress on the proxies and agents: no record unless a test has one.
let rolloutAnswer: () => Response | Promise<Response>;

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });
const has = (last: object | null, inProgress: object | null = null) =>
  answer(stateOf(last, inProgress));

// An answer that a test gives when it chooses.
function later() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give };
}

const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.5.1",
  unavailableReason: "",
  offer: null,
  skip: null,
  blocked: null,
  lastErrorCode: "",
  checking: false,
  lastCheckAt: STARTED,
  lastOkAt: STARTED,
};

async function serve(input: Request | string): Promise<Response> {
  const url = new URL(typeof input === "string" ? input : input.url, window.location.origin);
  const path = url.pathname;
  calls.push(`${typeof input === "string" ? "GET" : input.method} ${path}`);
  if (path === "/api/me") return Response.json(me);
  if (path === "/api/settings/self-update") return stateAnswer();
  if (path === "/api/settings/self-update/rollout") return rolloutAnswer();
  if (path === "/api/settings/install") return installAnswer();
  if (path === "/api/version") {
    return Response.json({
      version: "v0.5.1",
      display: "v0.5.1 (bbbbbbb)",
      commit: "bbbbbbb",
      sourceUrl: "https://example.test",
      sourceTreeUrl: "https://example.test/tree",
    });
  }
  if (path === "/api/instance") {
    return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
  }
  if (path === "/api/settings/releases") return Response.json(RELEASES);
  if (path === "/api/environments") return Response.json({ items: [] });
  if (path === "/api/warnings") return Response.json({ items: warnings });
  if (path === "/third-party-notices.json") return Response.json([]);
  return Response.json({}, { status: 404 });
}

beforeEach(() => {
  me = ADMIN;
  calls = [];
  warnings = [];
  stateAnswer = has(null);
  installAnswer = answer({}, 404);
  rolloutAnswer = answer({ run: null, rows: [] });
  setCsrfToken("csrf");
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal("fetch", vi.fn(serve));
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  window.localStorage.clear();
  document.title = "";
});

const reads = () => calls.filter((c) => c === "GET /api/settings/self-update").length;

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TestRouter path="/settings/about">
          <LastUpdate />
        </TestRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const region = () => screen.getByRole("region", { name: "Last update" });
const section = () => within(region());
const heading = () => screen.getByRole("heading", { level: 2, name: "Last update" });
const facts = () =>
  Array.from(region().querySelectorAll("dt"), (dt) => {
    const value = dt.nextElementSibling;
    const time = value?.querySelector("time");
    return [dt.textContent, time ? `<${time.getAttribute("dateTime")}>` : value?.textContent];
  });
// The paragraphs, the lists of facts and the links under the heading, in the order they are read. A
// list of facts is "facts"; the block of the log has tests of its own.
const blocks = () =>
  Array.from(region().querySelectorAll("p, dl, a"))
    .filter((el) => el.closest('[data-slot="update-log"]') === null)
    .map((el) => (el.tagName === "DL" ? "facts" : el.textContent))
    .slice(1);

async function shows(state: ReturnType<typeof answer>) {
  stateAnswer = state;
  renderSection();
  await waitFor(() => expect(region().querySelector("[aria-busy]")).toBeNull());
  await act(() => settled(queryClient));
}

describe("LastUpdate", () => {
  it("has its heading and description while the state is read", async () => {
    const held = later();
    stateAnswer = held.answer;
    renderSection();
    expect(heading().tabIndex).toBe(-1);
    expect(section().getByText("How the most recent one-click update ended.")).toBeTruthy();
    expect(region().id).toBe("last-update");
    const busy = region().querySelector("[aria-busy='true']") as HTMLElement;
    expect(within(busy).getByRole("status").textContent).toBe("Loading the last update…");
    expect(busy.querySelectorAll("[data-slot=skeleton]")).toHaveLength(2);
    await act(async () => held.give(Response.json(stateOf(null))));
    expect(await section().findByText(NEVER)).toBeTruthy();
    expect(region().querySelector("[aria-busy]")).toBeNull();
  });

  it("says that no update ran on a server never updated this way", async () => {
    await shows(has(null));
    expect(blocks()).toEqual([NEVER]);
    expect(section().getByText(NEVER).className).toContain("text-muted-foreground");
    expect(section().queryByRole("heading", { level: 3 })).toBeNull();
  });

  it("shows a failed read with Try again, and keeps the focus through it", async () => {
    stateAnswer = answer({}, 500);
    renderSection();
    expect((await section().findByRole("alert")).textContent).toContain(LOAD_FAILED);
    expect(heading()).toBeTruthy();
    const held = later();
    stateAnswer = held.answer;
    const retry = section().getByRole("button", { name: "Try again" });
    retry.focus();
    fireEvent.click(retry);
    await waitFor(() => expect(retry.getAttribute("aria-disabled")).toBe("true"));
    expect(retry.hasAttribute("disabled")).toBe(false);
    expect(document.activeElement).toBe(retry);
    fireEvent.click(retry);
    expect(reads()).toBe(2);
    await act(async () => held.give(Response.json(stateOf(null))));
    expect(await section().findByText(NEVER)).toBeTruthy();
    expect(section().queryByRole("alert")).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("keeps the answer when a later read fails", async () => {
    await shows(has(result()));
    stateAnswer = answer({}, 500);
    await act(() => queryClient.invalidateQueries());
    await act(() => settled(queryClient));
    expect(section().getByText("TierPlan was updated to v0.5.1.")).toBeTruthy();
    expect(section().queryByRole("alert")).toBeNull();
  });

  const ALL = [
    ["From", "v0.5.0"],
    ["To", "v0.5.1"],
    ["Started by", "ian"],
    ["Started", `<${STARTED}>`],
    ["Finished", `<${FINISHED}>`],
  ];

  it.each([
    {
      name: "updated",
      last: result({ exitCode: 0 }),
      sentence: "TierPlan was updated to v0.5.1.",
      icon: "lucide-circle-check",
      facts: ALL,
      after: [],
    },
    {
      name: "rolled back",
      last: result({
        outcome: "rolled_back",
        reason: "unhealthy",
        dataRestored: true,
        exitCode: 2,
      }),
      sentence: "The update to v0.5.1 didn't work, so TierPlan went back to v0.5.0.",
      icon: "lucide-undo-2",
      facts: [...ALL, ["Exit code", "2"]],
      after: ["The new version didn't pass its health check.", RESTORED],
    },
    {
      name: "failed with nothing changed",
      last: result({ outcome: "failed", reason: "snapshot_failed", nothingChanged: true }),
      sentence: "The update to v0.5.1 didn't start.",
      icon: "lucide-triangle-alert",
      facts: ALL,
      after: [SNAPSHOT, UNCHANGED],
    },
    {
      name: "failed",
      last: result({ outcome: "failed", reason: "restore_failed", exitCode: 0 }),
      sentence: "The update to v0.5.1 failed.",
      icon: "lucide-triangle-alert",
      facts: [...ALL, ["Exit code", "0"]],
      after: ["TierPlan couldn't put the database back the way it was.", UNSURE, GUIDE_TEXT],
    },
  ])("tells an update that $name", async ({ last, sentence, icon, facts: rows, after }) => {
    await shows(has(last));
    expect(blocks()).toEqual([sentence, "facts", ...after]);
    expect(facts()).toEqual(rows);
    const said = section().getByText(sentence);
    expect(said.className).toContain("font-semibold");
    const drawn = region().querySelector("svg.lucide");
    expect(drawn?.classList.contains(icon)).toBe(true);
    expect(drawn?.getAttribute("aria-hidden")).toBe("true");
    if (after.includes(GUIDE_TEXT)) {
      const link = section().getByRole("link", { name: GUIDE_TEXT });
      expect(link.getAttribute("href")).toBe(GUIDE);
      expect(link.getAttribute("target")).toBe("_blank");
      expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    } else {
      expect(section().queryByRole("link")).toBeNull();
    }
  });

  // D-72: only the server's two statements say anything of the data.
  it.each([
    { outcome: "failed", reason: "snapshot_failed" },
    { outcome: "failed", reason: "helper_unclaimed" },
    { outcome: "rolled_back", reason: "snapshot_failed" },
    { outcome: "rolled_back", reason: "exited" },
  ])(
    "never says the data is as before without the server's word ($outcome, $reason)",
    async (over) => {
      await shows(has(result(over)));
      expect(section().getByText(UNSURE)).toBeTruthy();
      expect(region().textContent).not.toContain(UNCHANGED);
      expect(region().textContent).not.toContain(RESTORED);
    },
  );

  it("says that the data was put back when the server says so", async () => {
    await shows(has(result({ outcome: "failed", reason: "old_unhealthy", dataRestored: true })));
    expect(section().getByText(RESTORED)).toBeTruthy();
    expect(region().textContent).not.toContain(UNSURE);
  });

  it("leaves out the rows of facts that the server does not have", async () => {
    await shows(has(result({ outcome: "failed", reason: "server_stopped", startedBy: null })));
    expect(facts().map(([name]) => name)).toEqual(["From", "To", "Started", "Finished"]);
  });

  it("shows a person who may not update the outcome, the facts, the reason and the data", async () => {
    me = READER;
    await shows(
      has(result({ outcome: "rolled_back", reason: "exited", dataRestored: true, exitCode: 1 })),
    );
    expect(blocks()).toEqual([
      "The update to v0.5.1 didn't work, so TierPlan went back to v0.5.0.",
      "facts",
      "The new version stopped while starting.",
      RESTORED,
    ]);
    expect(facts()).toEqual([...ALL, ["Exit code", "1"]]);
  });

  it("tells a person who may not update that the log is for instance admins, and asks for none", async () => {
    me = READER;
    await shows(
      has(result({ outcome: "rolled_back", reason: "exited", dataRestored: true, hasLog: true })),
    );
    expect(section().getByText("Only instance admins can see the log.")).toBeTruthy();
    expect(section().queryByRole("button", { name: "Show the log" })).toBeNull();
    expect(section().getByText(RESTORED)).toBeTruthy();
    expect(calls.filter((c) => c.includes("/self-update/log"))).toEqual([]);
  });

  it("has no log for a good update, and the log under the rest for another end", async () => {
    await shows(has(result({ hasLog: true })));
    expect(section().queryByRole("heading", { level: 3 })).toBeNull();
    stateAnswer = has(result({ outcome: "failed", reason: "exited", hasLog: true }));
    await act(() => queryClient.invalidateQueries());
    const h3 = await section().findByRole("heading", { level: 3 });
    expect(h3.textContent).toBe("Log of the version that failed");
    const link = section().getByRole("link", { name: GUIDE_TEXT });
    expect(link.compareDocumentPosition(h3) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // Who the person is, is asked for by the log itself here; About knows it already.
    expect(await section().findByRole("button", { name: "Show the log" })).toBeTruthy();
    expect(calls.filter((c) => c.includes("/self-update/log"))).toEqual([]);
  });

  it("wraps a long name, and has a sentence for a reason it does not know", async () => {
    const name = "a".repeat(200);
    await shows(
      has(result({ outcome: "failed", reason: "toString", startedBy: name, from: "v0.5.0" })),
    );
    const value = section().getByText(name);
    expect(value.tagName).toBe("DD");
    expect(value.className).toContain("wrap-anywhere");
    expect(value.className).toContain("min-w-0");
    expect(section().getByText("The update to v0.5.1 failed.").className).toContain(
      "wrap-anywhere",
    );
    expect(section().getByText(OTHER)).toBeTruthy();
  });

  const SWARM_START = "Swarm couldn't start a task with the new version.";
  const START = "Docker couldn't start the new container.";

  it.each([
    { of: "a swarm service", service: true, sentence: SWARM_START },
    { of: "a plain container", service: false, sentence: START },
    { of: "an update whose files do not say", service: undefined, sentence: START },
  ])("words the reason of $of", async ({ service, sentence }) => {
    await shows(has(result({ outcome: "rolled_back", reason: "start_failed", service })));
    expect(section().getByText(sentence)).toBeTruthy();
  });

  const SNAPSHOT_NAME = "pre-update-v0.5.0-20261227T080000Z.db";
  const snapshotLine = (name: string) =>
    `The copy of the database from before the update is backups/${name}, in TierPlan's data directory. Read the upgrade guide before you use it.`;
  const failed = (over: object = {}) =>
    result({ outcome: "failed", reason: "restore_failed", snapshot: SNAPSHOT_NAME, ...over });
  const KEPT =
    "TierPlan couldn't put your service's update settings back. The service may still have the ones the update used: stop-first, parallelism 1, pause on failure.";
  const ROLLBACK =
    "Don't run docker service rollback on it: it can start the other version. Set your settings again on a manager, with docker service update";
  const OF_STACK = `${ROLLBACK} or your next stack deploy (check its image line first).`;
  const OF_SERVICE = `${ROLLBACK}.`;
  const installed = (shape: string) => answer({ shape });
  const installReads = () => calls.filter((c) => c === "GET /api/settings/install").length;

  it.each([false, true])(
    "names the snapshot of a failed update that left the data unsure, of a service: %s",
    async (service) => {
      await shows(has(failed({ service })));
      expect(blocks().slice(3)).toEqual([UNSURE, snapshotLine(SNAPSHOT_NAME), GUIDE_TEXT]);
      const name = section().getByText(`backups/${SNAPSHOT_NAME}`);
      expect(name.tagName).toBe("CODE");
      expect(name.className).toContain("font-mono");
      expect(name.className).toContain("text-xs");
    },
  );

  it("breaks a long snapshot name anywhere", async () => {
    const long = `${"s".repeat(97)}.db`;
    await shows(has(failed({ snapshot: long })));
    expect(section().getByText(`backups/${long}`).className).toContain("break-all");
  });

  it.each([
    ["an update that was rolled back", { outcome: "rolled_back" }],
    ["an update that changed nothing", { nothingChanged: true }],
    ["a failure that put the data back", { dataRestored: true }],
    ["a good update", { outcome: "updated" }],
    ["a failure without a name", { snapshot: "" }],
    ["an answer without the field", { snapshot: undefined }],
  ])("has no snapshot line for %s", async (_name, over) => {
    await shows(has(failed(over)));
    expect(region().textContent).not.toContain("The copy of the database");
  });

  it.each([
    { shape: "swarm_stack", second: OF_STACK },
    { shape: "swarm_service", second: OF_SERVICE },
    { shape: "docker_run", second: OF_SERVICE },
  ])("says that the settings were not put back, on $shape", async ({ shape, second }) => {
    installAnswer = installed(shape);
    await shows(has(result({ service: true, settingsNotRestored: true })));
    expect(blocks()).toEqual(["TierPlan was updated to v0.5.1.", "facts", KEPT, second]);
    const box = section().getByText(KEPT).parentElement?.parentElement as HTMLElement;
    expect(box.className).toContain("border");
    expect(box.querySelector("svg.lucide-triangle-alert")?.getAttribute("aria-hidden")).toBe(
      "true",
    );
    expect(installReads()).toBe(1);
  });

  it("speaks of a service while the install is not known", async () => {
    const held = later();
    installAnswer = held.answer;
    stateAnswer = has(result({ service: true, settingsNotRestored: true }));
    renderSection();
    expect(await section().findByText(OF_SERVICE)).toBeTruthy();
    await act(async () => held.give(Response.json({ shape: "swarm_stack" })));
    expect(await section().findByText(OF_STACK)).toBeTruthy();
    expect(section().queryByText(OF_SERVICE)).toBeNull();
  });

  it.each([
    { outcome: "rolled_back", reason: "exited", dataRestored: true },
    { outcome: "failed", reason: "old_unhealthy", dataRestored: true },
    { outcome: "failed", reason: "restore_failed" },
  ])("keeps the outcome sentence beside the settings box ($outcome, $reason)", async (over) => {
    installAnswer = installed("swarm_stack");
    await shows(has(result({ ...over, service: true })));
    const without = blocks();
    cleanup();
    queryClient.clear();
    await shows(has(result({ ...over, service: true, settingsNotRestored: true })));
    const withBox = blocks();
    expect(withBox.filter((block) => block !== KEPT && block !== OF_STACK)).toEqual(without);
    expect(withBox).toContain(OF_STACK);
  });

  it("asks for no install where the settings are as they were", async () => {
    await shows(has(failed({ service: true })));
    expect(section().queryByText(KEPT)).toBeNull();
    expect(installReads()).toBe(0);
  });

  it("stands in order: outcome, facts, reason, data, snapshot, settings, link, log", async () => {
    installAnswer = installed("swarm_stack");
    await shows(has(failed({ service: true, settingsNotRestored: true, hasLog: true })));
    expect(blocks()).toEqual([
      "The update to v0.5.1 failed.",
      "facts",
      "TierPlan couldn't put the database back the way it was.",
      UNSURE,
      snapshotLine(SNAPSHOT_NAME),
      KEPT,
      OF_STACK,
      GUIDE_TEXT,
    ]);
    const link = section().getByRole("link", { name: GUIDE_TEXT });
    const log = region().querySelector('[data-slot="update-log"]') as HTMLElement;
    expect(link.compareDocumentPosition(log) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("reads an update in progress every 5 seconds until it ends, and not after", async () => {
    vi.useFakeTimers();
    const tick = (ms = 0) =>
      act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
      });
    stateAnswer = has(result({ updateId: "up-0" }), RUNNING);
    renderSection();
    await tick();
    expect(blocks()).toEqual(["An update to v0.5.1 is in progress.", "facts"]);
    expect(facts()).toEqual([
      ["From", "v0.5.0"],
      ["To", "v0.5.1"],
      ["Started by", "ian"],
      ["Started", `<${STARTED}>`],
    ]);
    expect(reads()).toBe(1);
    await tick(4999);
    expect(reads()).toBe(1);
    await tick(1);
    expect(reads()).toBe(2);
    stateAnswer = has(result({ updateId: "up-2" }));
    await tick(5000);
    expect(reads()).toBe(3);
    await waitUnderFakeClock(() =>
      expect(section().getByText("TierPlan was updated to v0.5.1.")).toBeTruthy(),
    );
    await tick(60_000);
    expect(reads()).toBe(3);
  });

  it("does not read on a timer when no update runs", async () => {
    vi.useFakeTimers();
    renderSection();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    expect(reads()).toBe(1);
  });
});

// The four ways a person arrives at #last-update, on the whole app.
describe("Settings > About at #last-update", () => {
  async function open(path: string) {
    const router = createRouter({
      routeTree,
      history: createMemoryHistory({ initialEntries: [path] }),
    });
    render(
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    return router;
  }
  const watchScroll = () => vi.spyOn(Element.prototype, "scrollIntoView");
  const arrived = async (scrolled: ReturnType<typeof watchScroll>) => {
    await waitFor(() => expect(document.activeElement).toBe(heading()));
    expect(scrolled.mock.contexts).toContain(document.getElementById("last-update"));
    expect(scrolled.mock.calls).toContainEqual([{ block: "start" }]);
  };
  const updated = "TierPlan was updated to v0.5.1.";
  const wentBack = "The update to v0.5.1 didn't work, so TierPlan went back to v0.5.0.";
  const rolledBack = result({
    updateId: "up-2",
    outcome: "rolled_back",
    reason: "exited",
    dataRestored: true,
  });

  it("is under TierPlan updates and before How TierPlan was installed", async () => {
    await open("/settings/about");
    await screen.findByRole("heading", { name: "Last update" });
    const headings = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(headings.indexOf("Last update")).toBe(headings.indexOf("TierPlan updates") + 1);
    expect(headings.indexOf("Last update")).toBeLessThan(headings.length - 1);
  });

  // jsdom lays nothing out, so this holds the one style the arrival needs at desktop width: as the
  // sections above fill, the browser holds the page at the section and not at the sidebar.
  it("keeps the sidebar out of the browser's scroll anchoring", async () => {
    await open("/settings/about#last-update");
    await screen.findByRole("heading", { name: "Last update" });
    const sidebar = document.querySelector('[data-slot="sidebar"]');
    expect(sidebar?.classList.contains("[overflow-anchor:none]")).toBe(true);
  });

  it("takes the focus on a full load of the address, before the state is there", async () => {
    const scrolled = watchScroll();
    const held = later();
    stateAnswer = held.answer;
    await open("/settings/about#last-update");
    await screen.findByRole("heading", { name: "Last update" });
    await arrived(scrolled);
    await act(async () => held.give(Response.json(stateOf(result()))));
    expect(await screen.findByText(updated)).toBeTruthy();
    expect(document.activeElement).toBe(heading());
    await act(() => settled(queryClient));
    // The read that was out on arrival is not sent twice.
    expect(reads()).toBe(1);
  });

  it("takes the focus when the router brings a person to it from another page", async () => {
    const scrolled = watchScroll();
    stateAnswer = has(result());
    const router = await open("/settings/about");
    expect(await screen.findByText(updated)).toBeTruthy();
    await act(() => router.navigate({ to: "/settings/general" }));
    await waitFor(() => expect(screen.queryByRole("region", { name: "Last update" })).toBeNull());
    stateAnswer = has(rolledBack);
    const before = reads();
    await act(() => router.navigate({ to: "/settings/about", hash: "last-update" }));
    expect(await screen.findByText(wentBack)).toBeTruthy();
    await arrived(scrolled);
    await act(() => settled(queryClient));
    expect(reads()).toBe(before + 1);
  });

  it("reads again and takes the focus when About is open already", async () => {
    const scrolled = watchScroll();
    stateAnswer = has(result());
    const router = await open("/settings/about");
    expect(await screen.findByText(updated)).toBeTruthy();
    await act(() => settled(queryClient));
    expect(document.activeElement).not.toBe(heading());
    expect(reads()).toBe(1);
    stateAnswer = has(rolledBack);
    await act(() => router.navigate({ to: "/settings/about", hash: "last-update" }));
    expect(await screen.findByText(wentBack)).toBeTruthy();
    await arrived(scrolled);
    expect(reads()).toBe(2);
    // To the same address once more.
    stateAnswer = has(result({ updateId: "up-3" }));
    heading().blur();
    await act(() => router.navigate({ to: "/settings/about", hash: "last-update" }));
    expect(await screen.findByText(updated)).toBeTruthy();
    await arrived(scrolled);
    expect(reads()).toBe(3);
  });

  it("takes the focus by the bell's link, with the state read again", async () => {
    const scrolled = watchScroll();
    // What the page read before the bell knew better.
    stateAnswer = has(result({ updateId: "up-0" }));
    warnings = [
      {
        id: "update_outcome",
        update: {
          updateId: "up-2",
          outcome: "rolled_back",
          nothingChanged: false,
          dataRestored: true,
          from: "v0.5.0",
          to: "v0.5.1",
          startedBy: "ian",
          finishedAt: FINISHED,
        },
      },
    ];
    const router = await open("/settings/about");
    expect(await screen.findByText(updated)).toBeTruthy();
    stateAnswer = has(rolledBack);
    fireEvent.click(await screen.findByRole("button", { name: "Warnings, 1 item" }));
    fireEvent.click(await screen.findByRole("link", { name: "View in About" }));
    await waitFor(() => expect(router.state.location.hash).toBe("last-update"));
    expect(await screen.findByText(wentBack)).toBeTruthy();
    await arrived(scrolled);
    expect(reads()).toBe(2);
  });

  it("leaves the focus to TierPlan updates at its own address", async () => {
    await open("/settings/about#tierplan-updates");
    const updates = await screen.findByRole("heading", { name: "TierPlan updates" });
    await waitFor(() => expect(document.activeElement).toBe(updates));
    await act(() => settled(queryClient));
    expect(document.activeElement).toBe(updates);
  });
});

// How far the last update got on the proxies and agents (D-31; the UI spec's "Links from About").
describe("LastUpdate, the proxies and agents", () => {
  const VIEW = "View update progress";
  const STILL = "Proxies and agents are still updating.";
  const STOPPED = "The update stopped on a proxy or agent. It's waiting for you.";
  const TOO = "Proxies and agents were updated too.";
  const SOME = "Some proxies or agents weren't updated.";
  const ENDED = "The update of proxies and agents was ended before it finished.";
  const SUPERSEDED = "The last update was closed by a version change.";
  const LINES = [STILL, STOPPED, TOO, SOME, ENDED, SUPERSEDED];

  const rolloutOf = (state: string, ...rows: string[]) =>
    answer({
      run: runOf({ state }),
      rows: rows.map((row) => rowOf({ state: row })),
    });
  const rolloutReads = () =>
    calls.filter((c) => c === "GET /api/settings/self-update/rollout").length;
  const link = () => section().queryByRole("link", { name: VIEW });
  const lines = () => LINES.filter((line) => section().queryByText(line) !== null);

  // About is drawn with the person known, as in the app, so the progress is asked for when the record is drawn.
  async function drawn(state = has(result()), asked = 1) {
    queryClient.setQueryData(meQueryOptions.queryKey, me);
    await shows(state);
    await waitFor(() => expect(rolloutReads()).toBe(asked));
    await act(() => settled(queryClient));
  }

  it.each([
    { of: "a running one", run: "running", rows: ["done", "queued"], line: STILL },
    { of: "a stopped one", run: "halted", rows: ["failed", "queued"], line: STOPPED },
    { of: "a finished one", run: "done", rows: ["done", "done"], line: TOO },
    { of: "one with a part skipped", run: "done", rows: ["done", "skipped"], line: SOME },
    { of: "one with a part left to a command", run: "done", rows: ["manual"], line: SOME },
    { of: "an ended one", run: "ended", rows: ["done", "failed"], line: ENDED },
    { of: "a superseded one", run: "superseded", rows: ["queued"], line: SUPERSEDED },
  ])("says of $of how far it got, and leads to it", async ({ run, rows, line }) => {
    rolloutAnswer = rolloutOf(run, ...rows);
    await drawn();
    expect(blocks()).toEqual(["TierPlan was updated to v0.5.1.", "facts", line, VIEW]);
    expect(link()?.getAttribute("href")).toBe("/settings/about/update-progress#update-progress");
    expect(section().getByText(line).className).toContain("wrap-anywhere");
  });

  it("marks a stopped one with a warning sign", async () => {
    rolloutAnswer = rolloutOf("halted", "failed");
    await drawn();
    const said = section().getByText(STOPPED);
    const paragraph = said.closest("p");
    expect(paragraph?.className).toContain("font-semibold");
    const sign = paragraph?.querySelector("svg");
    expect(sign?.getAttribute("aria-hidden")).toBe("true");
    expect(sign?.getAttribute("class")).toContain("text-status-warning-text");
    expect(said.className).toContain("min-w-0");
  });

  it("stands after what became of the data", async () => {
    rolloutAnswer = rolloutOf("done", "done");
    await drawn(
      has(result({ outcome: "rolled_back", reason: "start_failed", dataRestored: true })),
    );
    expect(blocks().slice(3)).toEqual([RESTORED, TOO, VIEW]);
  });

  it.each([
    { of: "one that failed at the server's step", run: "failed", rows: ["queued"] },
    { of: "one still at the server's step", run: "server", rows: ["queued"] },
    { of: "one with nothing to follow", run: "done", rows: [] },
    { of: "a state this page does not know", run: "toString", rows: ["done"] },
  ])("has the link alone for $of", async ({ run, rows }) => {
    rolloutAnswer = rolloutOf(run, ...rows);
    await drawn();
    expect(link()).toBeTruthy();
    expect(lines()).toEqual([]);
    expect(blocks()).toEqual(["TierPlan was updated to v0.5.1.", "facts", VIEW]);
  });

  it.each([
    { of: "without a record", rollout: answer({ run: null, rows: [] }) },
    { of: "on a failed read", rollout: answer({ status: 500 }, 500) },
    { of: "on no answer", rollout: () => Promise.reject(new TypeError("offline")) },
  ])("has neither line nor link $of", async ({ rollout }) => {
    rolloutAnswer = rollout;
    await drawn();
    expect(link()).toBeNull();
    expect(blocks()).toEqual(["TierPlan was updated to v0.5.1.", "facts"]);
  });

  it("asks nothing and shows nothing to a person who may not update TierPlan", async () => {
    me = READER;
    rolloutAnswer = rolloutOf("halted", "failed");
    await drawn(has(result()), 0);
    expect(link()).toBeNull();
    expect(lines()).toEqual([]);
  });
});
