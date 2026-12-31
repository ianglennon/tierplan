// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, cleanup, screen } from "@testing-library/react";
import { createElement } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { RolloutRow } from "@/api/rollout";
import { SILENT_AFTER_MS, UpdatingBanner } from "@/components/updating-banner";
import {
  FROM,
  reads,
  renderPage,
  rolloutOf,
  rowOf,
  type Server,
  server,
  TO,
} from "@/features/rollout/fixtures";
import { reportAnswer, resetUpdatingForTests } from "@/lib/updating";
import "@/i18n";

// The progress page while TierPlan is away, and when another version is back (FLEET-03; D-32; the UI spec's
// "Restarting and reconnecting", "Reload offer" and "Announcements"). The clock is the test's own: only timeouts are
// faked, so that an answer still arrives by itself.

let s: Server;

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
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
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

// vi.waitFor moves the fake clock on by its interval at every look, so that is kept at 1 ms. The deadline is only how
// long a broken test takes to fail.
const until = (check: () => void) => vi.waitFor(check, { timeout: 30000, interval: 1 });
const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

const probes = () => s.calls.filter((path) => path === "/api/version").length;
const line = () => document.querySelector("[data-slot=update-lost]");
const lineText = () => line()?.querySelector("p")?.textContent;
const sentence = () => document.querySelector("[data-slot=update-summary] p")?.textContent;
const region = () => document.querySelector("[data-slot=update-announcer]") as HTMLElement;
const heading = () => screen.getByRole("heading", { level: 2, name: "TierPlan update progress" });

async function shows(run: object, ...rows: RolloutRow[]) {
  s.rollout = rolloutOf(run, ...rows);
  const view = renderPage();
  await until(() => expect(sentence()).toBeTruthy());
  return view;
}

// One question of the watch and what follows from its answer.
async function asked(after = 2000) {
  const before = probes();
  const read = reads(s);
  await pass(after);
  await until(() => expect(probes()).toBeGreaterThan(before));
  if (s.down === null) await until(() => expect(reads(s)).toBeGreaterThan(read));
  // Lets what the answers started be drawn.
  await pass(10);
}

const again = async (run: object, ...rows: RolloutRow[]) => {
  s.rollout = rolloutOf(run, ...rows);
  await asked();
};

describe("how often the page asks", () => {
  it.each(["server", "running"])("asks every 2 s in a run that is %s", async (state) => {
    await shows({ state });
    for (const n of [1, 2]) {
      await pass(1500);
      expect(probes()).toBe(n - 1);
      await asked(600);
      expect(probes()).toBe(n);
    }
  });

  it("asks every 10 s while the update is stopped", async () => {
    await shows({ state: "halted" });
    await pass(9000);
    expect(probes()).toBe(0);
    await asked(1500);
    expect(probes()).toBe(1);
    expect(reads(s)).toBe(2);
  });

  it.each(["done", "ended", "failed", "superseded"])(
    "asks no more once the run is %s, and reads again on window focus",
    async (state) => {
      await shows({ state });
      await pass(60_000);
      expect(probes()).toBe(0);
      expect(reads(s)).toBe(1);
      await act(async () => {
        window.dispatchEvent(new Event("visibilitychange"));
      });
      await until(() => expect(reads(s)).toBe(2));
    },
  );
});

const ownProxy = rowOf({ kind: "proxy", state: "updating", servesTierplan: true });
const RESTARTING = "TierPlan is restarting. That's expected. This page keeps checking.";
const OWN_PROXY =
  "TierPlan isn't answering while its own proxy restarts. That's expected. This page keeps checking.";
const LOST = "Lost touch with TierPlan. Trying again…";
const LONG = "TierPlan isn't answering. The steps below are as last seen.";

describe("while there is no answer", () => {
  it.each([
    ["the server step", "server", [], "network", RESTARTING],
    ["its own proxy", "running", [ownProxy], "proxy", OWN_PROXY],
    ["anything else", "running", [rowOf({ state: "updating" })], "page", LOST],
    ["a stopped update", "halted", [], "network", LOST],
  ] as const)(
    "says so for %s, keeps what it saw and takes it back at the first answer",
    async (_, state, rows, down, said) => {
      await shows({ state }, ...rows);
      const before = sentence();
      s.down = down;
      await asked(state === "halted" ? 10_000 : 2000);
      await until(() => expect(lineText()).toBe(said));
      expect(line()?.getAttribute("role")).toBe("status");
      expect(line()?.nextElementSibling?.getAttribute("data-slot")).toBe("update-summary");
      expect(sentence()).toBe(before);
      expect(screen.queryByRole("alert")).toBeNull();
      // It goes on asking, every 2 s.
      const n = probes();
      await asked();
      expect(probes()).toBeGreaterThan(n);
      s.down = null;
      await asked();
      await until(() => expect(line()).toBeNull());
    },
  );

  it("says after 5 minutes that TierPlan isn't answering, with the guide", async () => {
    await shows({ state: "server" });
    s.down = "network";
    await asked();
    await until(() => expect(lineText()).toBe(RESTARTING));
    await pass(SILENT_AFTER_MS - 2000);
    expect(lineText()).toBe(RESTARTING);
    await pass(3000);
    await until(() => expect(lineText()).toBe(LONG));
    const link = screen.getByRole("link", { name: "What to do if an update doesn't finish" });
    expect(link.getAttribute("href")).toContain("#if-a-one-click-update-does-not-finish");
    link.focus();
    s.down = null;
    await asked();
    await until(() => expect(line()).toBeNull());
    // The link that had the focus went with the line.
    expect(document.activeElement).toBe(heading());
  });

  it("leaves to the banner of the pause what that says already", async () => {
    s.rollout = rolloutOf({ state: "server" });
    renderPage({ beside: createElement(UpdatingBanner) });
    await until(() => expect(sentence()).toBeTruthy());
    // TierPlan's last answer before it went said that it holds changes.
    await act(() =>
      reportAnswer(
        { method: "GET", url: `${window.location.origin}/api/me` },
        Response.json({}, { headers: { "X-TierPlan-Updating": "1" } }),
      ),
    );
    s.down = "network";
    await asked();
    await until(() => expect(lineText()).toBe(RESTARTING));
    await pass(SILENT_AFTER_MS + 1000);
    await until(() => expect(lineText()).toBe("The steps below are as last seen."));
    expect(document.body.textContent?.split("TierPlan isn't answering.")).toHaveLength(2);
    expect(screen.getAllByRole("link", { name: /^What to do if an update/ })).toHaveLength(1);
  });

  it("does not take a session that is gone for no answer", async () => {
    await shows({ state: "running" });
    s.rolloutStatus = 401;
    await asked();
    await asked();
    expect(line()).toBeNull();
    expect(sentence()).toBeTruthy();
  });

  it("asks until there is an answer after a read on window focus failed", async () => {
    await shows({ state: "done" });
    s.down = "network";
    await act(async () => {
      window.dispatchEvent(new Event("visibilitychange"));
    });
    await until(() => expect(lineText()).toBe(LOST));
    s.down = null;
    await asked();
    await until(() => expect(line()).toBeNull());
    const n = probes();
    await pass(30_000);
    expect(probes()).toBe(n);
  });
});

const NEW_VERSION = `TierPlan is now running ${TO}. Reload this page to match it.`;

describe("another version than the page's", () => {
  it("is offered by the banner once, also when this page never saw the pause", async () => {
    s.version = FROM;
    s.rollout = rolloutOf({ state: "server" });
    renderPage({ beside: createElement(UpdatingBanner) });
    await until(() => expect(sentence()).toBeTruthy());
    await until(() => expect(probes()).toBe(1));
    await pass(10);
    expect(screen.queryByText(NEW_VERSION)).toBeNull();
    s.version = TO;
    await again({ state: "done" });
    await until(() => expect(screen.getAllByText(NEW_VERSION)).toHaveLength(1));
    expect(screen.getAllByRole("button", { name: "Reload page" })).toHaveLength(1);
    // Nothing reloads by itself, however long the page stays.
    await pass(60_000);
    expect(screen.getAllByText(NEW_VERSION)).toHaveLength(1);
  });

  it("is not offered while the page's own version answers", async () => {
    s.rollout = rolloutOf({ state: "running" });
    renderPage({ beside: createElement(UpdatingBanner) });
    await until(() => expect(sentence()).toBeTruthy());
    // The banner asked for the version as the page loaded; the next two questions are the watch's.
    await asked();
    await asked();
    expect(probes()).toBe(3);
    expect(screen.queryByRole("button", { name: "Reload page" })).toBeNull();
  });
});

describe("what is spoken", () => {
  const agent = (state: string, over: Partial<RolloutRow> = {}) =>
    rowOf({ id: "agent-1", state, ...over });
  const proxy = (state: string) => rowOf({ id: "proxy-1", kind: "proxy", state });

  it("is nothing on load, and nothing for a poll or a count", async () => {
    await shows({ state: "running" }, proxy("updating"), proxy("queued"), agent("queued"));
    expect(region().getAttribute("role")).toBe("status");
    expect(region().getAttribute("aria-live")).toBe("polite");
    expect(region().textContent).toBe("");
    await again({ state: "running" }, proxy("updating"), proxy("queued"), agent("queued"));
    await again({ state: "running" }, proxy("done"), proxy("updating"), agent("queued"));
    expect(region().textContent).toBe("");
  });

  it("is a change of step, a part that failed and a change of the update's state", async () => {
    await shows({ state: "running" }, proxy("updating"), agent("queued"));
    await again({ state: "running" }, proxy("done"), agent("updating"));
    expect(region().textContent).toBe("3. Agents and scanner: In progress");
    await again({ state: "running" }, proxy("done"), agent("failed"));
    expect(region().textContent).toBe("node-1 in Alpha: Failed");
    await again({ state: "halted" }, proxy("done"), agent("failed"));
    expect(region().textContent).toBe("The update to v0.5.1 stopped and is waiting for you.");
  });

  it("is the loss of the connection and its return", async () => {
    await shows({ state: "running" }, agent("updating"));
    s.down = "network";
    await asked();
    await until(() => expect(region().textContent).toBe(LOST));
    s.down = null;
    await asked();
    await until(() =>
      expect(region().textContent).toBe("Updating your proxies and agents to v0.5.1."),
    );
  });
});

describe("the focus", () => {
  const command = "docker service update --image 'repo/agent:v0.5.1' tierplan_agent";
  const manual = (over: Partial<RolloutRow> = {}) =>
    rowOf({ id: "manual-1", state: "manual", reason: "too_old", command, ...over });
  const copy = () => screen.getByRole("button", { name: /^Copy the update command/ });

  it("stays where it is over a new answer, and goes to the heading when its element does", async () => {
    await shows({ state: "running" }, manual(), rowOf({ state: "updating" }));
    copy().focus();
    await again({ state: "running" }, manual(), rowOf({ state: "done" }));
    expect(document.activeElement).toBe(copy());
    await again({ state: "running" }, manual({ command: "" }), rowOf({ state: "done" }));
    await until(() => expect(screen.queryByRole("button", { name: /^Copy/ })).toBeNull());
    expect(document.activeElement).toBe(heading());
  });

  it("goes to the heading when the environment that holds it closes by itself", async () => {
    const others = ["b", "c", "d"].map((id) =>
      rowOf({ environmentId: id, environment: id, state: "done" }),
    );
    await shows({ state: "running" }, manual(), ...others);
    copy().focus();
    await again({ state: "running" }, manual({ state: "done", command: "" }), ...others);
    await until(() => expect(screen.queryByRole("button", { name: /^Copy/ })).toBeNull());
    await until(() => expect(document.activeElement).toBe(heading()));
  });
});
