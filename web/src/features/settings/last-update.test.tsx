// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { LastUpdate } from "@/features/settings/last-update";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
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
        <LastUpdate />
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
