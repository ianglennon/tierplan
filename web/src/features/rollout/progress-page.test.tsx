// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  ADMIN,
  reads,
  renderPage,
  rolloutOf,
  rowOf,
  type Server,
  server,
  TO,
} from "@/features/rollout/fixtures";
import { resetUpdatingForTests } from "@/lib/updating";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The page "TierPlan update progress" (FLEET-02; D-31; the UI spec's "2. The progress page"): its four states and the
// summary. The sentences are the UI spec's, written out in full.

let s: Server;

beforeEach(() => {
  s = server(rolloutOf(null));
  setCsrfToken("csrf");
  resetUpdatingForTests();
  vi.stubGlobal(
    "fetch",
    vi.fn((input: Request | string) => s.fetch(input)),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  document.title = "";
});

const heading = () => screen.getByRole("heading", { level: 2, name: "TierPlan update progress" });
const summary = () => document.querySelector("[data-slot=update-summary]") as HTMLElement;
const lines = () => Array.from(summary().querySelectorAll("p"), (p) => p.textContent);
const icon = () => summary().querySelector("p svg")?.getAttribute("class") ?? "";
const facts = () =>
  Array.from(summary().querySelectorAll("dt"), (dt) => {
    const value = dt.nextElementSibling;
    const time = value?.querySelector("time");
    return [dt.textContent, time ? `<${time.getAttribute("dateTime")}>` : value?.textContent];
  });

async function shows(rollout = s.rollout) {
  s.rollout = rollout;
  const view = renderPage();
  await waitFor(() => expect(document.querySelector("[aria-busy=true]")).toBeNull());
  await act(() => settled(view.client));
  return view;
}

describe("the page's states", () => {
  it("shows skeletons while the first read is out, with its heading and breadcrumb", async () => {
    let give: (response: Response) => void = () => {};
    const held = new Promise<Response>((resolve) => {
      give = resolve;
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(() => held),
    );
    renderPage();
    expect(heading().tabIndex).toBe(-1);
    const nav = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(nav).getByRole("link", { name: "About" }).getAttribute("href")).toBe(
      "/settings/about",
    );
    expect(within(nav).getByText("Update progress").getAttribute("aria-current")).toBe("page");
    const busy = document.querySelector("[aria-busy=true]") as HTMLElement;
    expect(within(busy).getByRole("status").textContent).toBe("Loading the update progress…");
    expect(busy.querySelectorAll("[data-slot=skeleton]")).toHaveLength(3);
    await act(async () => give(Response.json(rolloutOf(null))));
    expect(await screen.findByText("No update progress yet")).toBeTruthy();
    expect(document.querySelector("[aria-busy=true]")).toBeNull();
  });

  it("says that the first read failed, and reads again on Try again", async () => {
    s.rolloutStatus = 500;
    renderPage();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("Couldn't load the update progress.");
    s.rolloutStatus = 200;
    const retry = within(alert).getByRole("button", { name: "Try again" });
    retry.focus();
    fireEvent.click(retry);
    expect(await screen.findByText("No update progress yet")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("says that there is nothing to show without a record, with a way to About", async () => {
    await shows(rolloutOf(null));
    expect(screen.getByText("No update progress yet")).toBeTruthy();
    expect(
      screen.getByText("When you choose Update now in About, each step shows here."),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Go to About" }).getAttribute("href")).toBe(
      "/settings/about",
    );
    expect(summary()).toBeNull();
  });

  it("asks nothing for a person who is no instance admin", async () => {
    renderPage({ me: makeMe({ envs: { "env-1": "admin" } }) });
    expect(screen.getByText("You don't have permission to view this page")).toBeTruthy();
    expect(
      screen.queryByRole("heading", { level: 2, name: "TierPlan update progress" }),
    ).toBeNull();
    await act(() => Promise.resolve());
    expect(s.calls.filter((path) => path.startsWith("/api/settings"))).toEqual([]);
  });

  it("writes a name with markup as text", async () => {
    const name = '<img src=x onerror="alert(1)">';
    await shows(rolloutOf({ startedBy: name }, rowOf({ node: name, environment: name })));
    expect(screen.getAllByText(name, { exact: false }).length).toBeGreaterThan(0);
    expect(document.querySelector("img")).toBeNull();
  });
});

const some = (state: string, n: number, over = {}) =>
  Array.from({ length: n }, (_, i) => rowOf({ state, node: `${state}-${i}`, ...over }));

interface Case {
  name: string;
  run: object;
  rows: ReturnType<typeof rowOf>[];
  icon: string;
  lines: string[];
}

const CASES: Case[] = [
  {
    name: "the server step",
    run: { state: "server" },
    rows: [],
    icon: "animate-spin",
    lines: ["Updating TierPlan to v0.5.1.", "Proxies and agents wait until this is checked."],
  },
  {
    name: "running with nothing started",
    run: { state: "running" },
    rows: [...some("queued", 2), ...some("skipped", 1), ...some("manual", 1)],
    icon: "animate-spin",
    lines: [
      "Getting ready to update the rest to v0.5.1.",
      "TierPlan waits for agents and proxies to reconnect. This can take a few minutes.",
    ],
  },
  {
    name: "running",
    run: { state: "running" },
    rows: [...some("done", 1), ...some("updating", 1), ...some("queued", 1)],
    icon: "animate-spin",
    lines: ["Updating your proxies and agents to v0.5.1.", "1 of 3 done."],
  },
  {
    name: "running with many done",
    run: { state: "running" },
    rows: [...some("done", 40), ...some("queued", 2)],
    icon: "animate-spin",
    lines: ["Updating your proxies and agents to v0.5.1.", "40 of 42 done."],
  },
  {
    name: "running after a failure",
    run: { state: "running" },
    rows: [...some("failed", 1), ...some("updating", 1)],
    icon: "lucide-triangle-alert",
    lines: [
      "Something failed. The update stops when the work already under way has finished.",
      "Nothing new starts.",
    ],
  },
  {
    name: "stopped",
    run: { state: "halted", stoppedAt: "2026-12-31T08:05:00Z" },
    rows: [
      ...some("done", 3),
      ...some("queued", 1),
      ...some("skipped", 2),
      ...some("failed", 1),
      ...some("manual", 1),
    ],
    icon: "lucide-triangle-alert",
    lines: [
      "The update to v0.5.1 stopped and is waiting for you.",
      "3 updated, 1 still on the old version, 2 skipped.",
    ],
  },
  {
    name: "done with everything updated",
    run: { state: "done", endedAt: "2026-12-31T08:09:00Z" },
    rows: some("done", 2),
    icon: "lucide-circle-check",
    lines: ["Everything was updated to v0.5.1."],
  },
  {
    name: "done with nothing to do beside the server",
    run: { state: "done" },
    rows: [],
    icon: "lucide-circle-check",
    lines: ["Everything was updated to v0.5.1."],
  },
  {
    name: "done with some not",
    run: { state: "done" },
    rows: [...some("done", 2), ...some("skipped", 1, { reason: "offline" }), ...some("manual", 2)],
    icon: "lucide-circle-check",
    lines: ["The update to v0.5.1 finished. Some parts weren't updated.", "1 skipped, 2 manual."],
  },
  {
    name: "done with some skipped after a failure",
    run: { state: "done" },
    rows: some("skipped", 2, { reason: "after_failure" }),
    icon: "lucide-circle-check",
    lines: [
      "The update to v0.5.1 finished. Some parts weren't updated.",
      "2 skipped, 0 manual.",
      "What was skipped after a failure stays on its old version until the next update.",
    ],
  },
  {
    name: "ended",
    run: { state: "ended", endedBy: "bob" },
    rows: some("queued", 1),
    icon: "lucide-circle-minus",
    lines: [
      "The update to v0.5.1 was ended before it finished.",
      "Ended by bob.",
      "What wasn't updated now updates by itself, in no set order.",
    ],
  },
  {
    name: "ended by nobody on record",
    run: { state: "ended" },
    rows: [],
    icon: "lucide-circle-minus",
    lines: [
      "The update to v0.5.1 was ended before it finished.",
      "What wasn't updated now updates by itself, in no set order.",
    ],
  },
  {
    name: "superseded",
    run: { state: "superseded" },
    rows: [],
    icon: "lucide-circle-minus",
    lines: [
      "The update to v0.5.1 was closed because TierPlan moved to another version.",
      "Nothing is waiting on it any more.",
    ],
  },
  {
    name: "a state the page does not know",
    run: { state: "paused" },
    rows: [],
    icon: "lucide-triangle-alert",
    lines: ["TierPlan can't describe where this update stands.", "Reload this page."],
  },
];

describe("the summary", () => {
  it.each(CASES)("shows $name", async ({ run, rows, icon: wanted, lines: said }) => {
    await shows(rolloutOf(run, ...rows));
    expect(lines()).toEqual(said);
    expect(icon()).toContain(wanted);
    expect(summary().querySelector("p")?.className).toContain("font-semibold");
  });

  it("says of a failed server step why, what became of the data and where to read more", async () => {
    s.last = {
      updateId: "up-1",
      outcome: "rolled_back",
      nothingChanged: false,
      dataRestored: true,
      reason: "unhealthy",
      from: "v0.5.0",
      to: TO,
      service: false,
    };
    await shows(rolloutOf({ state: "failed" }));
    await waitFor(() => expect(lines()).toHaveLength(4));
    expect(lines()).toEqual([
      "The update to v0.5.1 didn't work.",
      "The new version didn't pass its health check.",
      "Your data is as it was before the update.",
      "No proxy or agent was changed.",
    ]);
    expect(
      within(summary()).getByRole("link", { name: "View in About" }).getAttribute("href"),
    ).toBe("/settings/about#last-update");
    expect(icon()).toContain("lucide-triangle-alert");
  });

  it("says nothing of why when the last update is another one", async () => {
    s.last = { updateId: "up-9", outcome: "rolled_back", reason: "unhealthy" };
    await shows(rolloutOf({ state: "failed" }));
    expect(lines()).toEqual([
      "The update to v0.5.1 didn't work.",
      "No proxy or agent was changed.",
    ]);
  });

  it("lists the facts, and leaves out what the server lacks", async () => {
    await shows(rolloutOf({ state: "done", endedAt: "2026-12-31T08:09:00Z" }));
    expect(facts()).toEqual([
      ["From", "v0.5.0"],
      ["To", "v0.5.1"],
      ["Started by", "ian"],
      ["Started", "<2026-12-31T08:00:00Z>"],
      ["Finished", "<2026-12-31T08:09:00Z>"],
    ]);
    cleanup();
    await shows(rolloutOf({ state: "running", startedBy: null }));
    expect(facts().map(([name]) => name)).toEqual(["From", "To", "Started"]);
    expect(reads(s)).toBeGreaterThan(0);
  });
});

describe("the route", () => {
  async function arrive(path: string) {
    queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
    const app = s.fetch;
    s.fetch = async (input) => {
      const url = new URL(typeof input === "string" ? input : input.url, window.location.origin);
      if (url.pathname === "/api/me") return Response.json(ADMIN);
      if (url.pathname === "/api/environments") return Response.json({ items: [] });
      if (url.pathname === "/api/warnings") return Response.json({ items: [] });
      return app(input);
    };
    const router = createRouter({
      routeTree,
      history: createMemoryHistory({ initialEntries: [path] }),
    });
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <RouterProvider router={router} />
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await screen.findByText("No update progress yet");
    return router;
  }

  it("is the About tab's page with its own title", async () => {
    await arrive("/settings/about/update-progress");
    expect(heading()).toBeTruthy();
    await waitFor(() => expect(document.title).toBe("TierPlan update progress · Lab"));
    expect(screen.getByRole("tab", { name: "About" }).getAttribute("aria-selected")).toBe("true");
    expect(document.activeElement).not.toBe(heading());
  });

  it("puts the focus on the heading for someone who comes from the waiting screen", async () => {
    await arrive("/settings/about/update-progress#update-progress");
    await waitFor(() => expect(document.activeElement).toBe(heading()));
  });
});
