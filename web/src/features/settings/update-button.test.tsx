// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { releasesQuery } from "@/api/releases";
import { type SelfUpdateInfo, selfUpdateQuery } from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import { updateButtonView } from "@/features/settings/update-button";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { settled } from "@/test-settle";

// The button that updates TierPlan and the line under it (SELF-03, SELF-09; D-01, D-04, D-09;
// the two tables of the UI spec's screen 1).

const ADMIN = makeMe({ instanceAdmin: true });
// Only an instance admin holds either permission, so this set exists only as a mock.
const WRITER = {
  ...ADMIN,
  permissions: { global: ["settings.read", "settings.write"], environments: {} },
};

const CHECKED_AT = "2026-12-27T08:00:00Z";
const UP_TO_DATE = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.5.0",
  unavailableReason: "",
  offer: null,
  skip: null,
  blocked: null,
  lastErrorCode: "",
  checking: false,
  lastCheckAt: CHECKED_AT,
  lastOkAt: CHECKED_AT,
};
const OFFERED = { ...UP_TO_DATE, offer: { version: "v0.5.1" } };
const SKIPPED = { ...OFFERED, skip: { version: "v0.5.1", userName: "Ada", at: CHECKED_AT } };

const IDLE: SelfUpdateInfo = { button: "show", inProgress: null, download: null, last: null };
const RUNNING = {
  updateId: "up-1",
  from: "v0.5.0",
  to: "v0.5.1",
  startedAt: CHECKED_AT,
  startedBy: "ian",
};
const UPDATING: SelfUpdateInfo = { ...IDLE, button: "hidden", inProgress: RUNNING };

// An update of the proxies and agents in one of its states, with the server's own update over.
const rest = (state: string): SelfUpdateInfo => ({
  ...IDLE,
  progress: { state, hasRows: true, to: "v0.5.0" },
});

const BUTTON = "Update to v0.5.1";
const REST =
  "TierPlan is still updating proxies and agents. You can update again when that has finished.";
const IN_PROGRESS = "An update to v0.5.1 is in progress.";

let me: typeof ADMIN;
let releases: object;
let stateAnswer: () => Response | Promise<Response>;
let calls: { method: string; path: string }[];

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });

beforeEach(() => {
  me = ADMIN;
  releases = OFFERED;
  stateAnswer = answer(IDLE);
  calls = [];
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/settings/releases") return Response.json(releases);
      if (path === "/api/settings/releases/notes") {
        return Response.json({ releases: [], olderOmitted: false });
      }
      if (path === "/api/settings/self-update") return stateAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
});

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TestRouter>
        <TooltipProvider>
          <TierPlanUpdates />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const section = () => screen.getByRole("region", { name: "TierPlan updates" });
const heading = () => screen.getByRole("heading", { name: "TierPlan updates" });
const button = () => within(section()).queryByRole("button", { name: /^Update to / });
// Every line that this part of the UI spec can put under the action row.
const lines = () =>
  Array.from(section().querySelectorAll("p"))
    .map((p) => p.textContent ?? "")
    .filter(
      (text) =>
        text.startsWith("An update to ") ||
        text.startsWith("TierPlan is still updating") ||
        text.includes("in one click"),
    );

// What is on the page once every read that can put the button there has ended.
async function loaded() {
  await screen.findByText("Running version");
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(() => settled(queryClient));
}

describe("when the button is drawn", () => {
  it.each([
    { name: "all hold", releases: OFFERED, state: IDLE, me: ADMIN, button: true, lines: [] },
    {
      name: "the person can't update TierPlan",
      releases: OFFERED,
      state: IDLE,
      me: WRITER,
      button: false,
      lines: [],
    },
    {
      name: "the person can't update TierPlan and an update runs",
      releases: OFFERED,
      state: UPDATING,
      me: WRITER,
      button: false,
      lines: [],
    },
    { name: "nothing is offered", releases: UP_TO_DATE, state: IDLE, me: ADMIN, lines: [] },
    {
      name: "the offered version is skipped",
      releases: SKIPPED,
      state: IDLE,
      me: ADMIN,
      lines: [],
    },
    {
      name: "an update is in progress",
      releases: OFFERED,
      state: UPDATING,
      me: ADMIN,
      lines: [IN_PROGRESS],
    },
    {
      name: "proxies and agents are still updating",
      releases: OFFERED,
      state: rest("running"),
      me: ADMIN,
      lines: [`${REST} View update progress`],
    },
    {
      name: "the record still says that the server is updating",
      releases: OFFERED,
      state: rest("server"),
      me: ADMIN,
      lines: [`${REST} View update progress`],
    },
    {
      name: "proxies and agents are updating and nothing newer is offered",
      releases: UP_TO_DATE,
      state: rest("running"),
      me: ADMIN,
      lines: [],
    },
    {
      name: "the update is stopped",
      releases: OFFERED,
      state: rest("halted"),
      me: ADMIN,
      button: true,
      lines: [],
    },
    {
      name: "the last update is done",
      releases: OFFERED,
      state: rest("done"),
      me: ADMIN,
      button: true,
      lines: [],
    },
    {
      name: "the server says hidden",
      releases: OFFERED,
      state: { ...IDLE, button: "hidden" },
      me: ADMIN,
      lines: [],
    },
  ])("$name", async (row) => {
    me = row.me;
    releases = row.releases;
    stateAnswer = answer(row.state);
    renderSection();
    await loaded();
    expect(button() !== null).toBe(row.button === true);
    expect(lines()).toEqual(row.lines);
    // Never a disabled button: it is drawn or it is not.
    expect(button()?.hasAttribute("disabled") ?? false).toBe(false);
    expect(calls.filter((c) => c.method !== "GET")).toEqual([]);
  });

  it("links from that line to the progress page", async () => {
    stateAnswer = answer(rest("running"));
    renderSection();
    await loaded();
    const link = within(section()).getByRole("link", { name: "View update progress" });
    expect(link.getAttribute("href")).toBe("/settings/about/update-progress#update-progress");
  });

  it("is first in the action row, the only filled one, and names the offered version", async () => {
    renderSection();
    await loaded();
    const update = screen.getByRole("button", { name: BUTTON });
    const row = update.parentElement as HTMLElement;
    expect(row.firstElementChild).toBe(update);
    expect(within(row).getByRole("button", { name: "Check now" })).toBeTruthy();
    expect(update.getAttribute("data-variant")).toBe("default");
    // 44px under 768px, and a long version wraps in it instead of pushing the page sideways.
    for (const name of ["min-h-11", "md:min-h-8", "max-w-full", "whitespace-normal"]) {
      expect(update.className.split(" ")).toContain(name);
    }
    expect(row.className.split(" ")).toContain("flex-wrap");
  });

  it("draws neither a button nor a line while the state is loading", async () => {
    stateAnswer = () => new Promise<Response>(() => {});
    renderSection();
    await screen.findByText("Running version");
    await waitFor(() =>
      expect(calls.some((c) => c.path === "/api/settings/self-update")).toBe(true),
    );
    await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
    expect(button()).toBeNull();
    expect(lines()).toEqual([]);
  });

  it("draws neither after a read that failed", async () => {
    stateAnswer = answer({ status: 500 }, 500);
    renderSection();
    await loaded();
    expect(button()).toBeNull();
    expect(lines()).toEqual([]);
  });

  it("takes both away after a later read that failed", async () => {
    renderSection();
    await loaded();
    expect(button()).not.toBeNull();
    stateAnswer = answer({ status: 500 }, 500);
    await act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
    await waitFor(() => expect(button()).toBeNull());
    expect(lines()).toEqual([]);
  });
});

describe("a button that leaves the page with the focus on it", () => {
  it("hands it to the section's heading when an update runs", async () => {
    renderSection();
    await loaded();
    const update = screen.getByRole("button", { name: BUTTON });
    act(() => update.focus());
    stateAnswer = answer(UPDATING);
    await act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
    await screen.findByText(IN_PROGRESS);
    expect(document.activeElement).toBe(heading());
  });

  it("hands it to the section's heading when the version is skipped", async () => {
    renderSection();
    await loaded();
    act(() => screen.getByRole("button", { name: BUTTON }).focus());
    releases = SKIPPED;
    await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
    await waitFor(() => expect(button()).toBeNull());
    expect(document.activeElement).toBe(heading());
  });
});

describe("updateButtonView", () => {
  const offer = { version: "v0.5.1", skipped: false };

  it.each([
    ["no state", { state: undefined, offer, mayUpdate: true }, { kind: "none" }],
    ["no offer", { state: IDLE, offer: null, mayUpdate: true }, { kind: "none" }],
    ["no permission", { state: IDLE, offer, mayUpdate: false }, { kind: "none" }],
    [
      "a skipped version",
      { state: IDLE, offer: { ...offer, skipped: true }, mayUpdate: true },
      { kind: "none" },
    ],
    [
      "an update",
      { state: UPDATING, offer, mayUpdate: true },
      { kind: "inProgress", version: "v0.5.1" },
    ],
    ["show", { state: IDLE, offer, mayUpdate: true }, { kind: "button", version: "v0.5.1" }],
    [
      "a rollout that runs",
      { state: rest("running"), offer, mayUpdate: true },
      { kind: "restRunning" },
    ],
    [
      "a rollout that runs and a skipped version",
      { state: rest("running"), offer: { ...offer, skipped: true }, mayUpdate: true },
      { kind: "none" },
    ],
    [
      "a rollout that stopped",
      { state: rest("halted"), offer, mayUpdate: true },
      { kind: "button", version: "v0.5.1" },
    ],
    [
      "a rollout in a state the page lacks",
      { state: rest("a_new_state"), offer, mayUpdate: true },
      { kind: "button", version: "v0.5.1" },
    ],
    ["hidden", { state: { ...IDLE, button: "hidden" }, offer, mayUpdate: true }, { kind: "none" }],
  ] as const)("says of %s", (_name, given, view) => {
    expect(updateButtonView(given)).toEqual(view);
  });
});
