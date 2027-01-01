// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { type ComponentProps, createElement } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { RolloutRow } from "@/api/rollout";
import {
  FROM,
  renderPage,
  rolloutOf,
  rowOf,
  runOf,
  type Server,
  server,
} from "@/features/rollout/fixtures";
import { StoppedBox } from "@/features/rollout/stopped-box";
import { resetUpdatingForTests } from "@/lib/updating";
import "@/i18n";

declare const __TIERPLAN_SOURCE_URL__: string;

// The box of a stopped update: what failed and why, what became of it and what comes next (FLEET-03; D-15, D-33, D-49;
// the UI spec's "The box"). The sentences are the UI spec's, written out in full.

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  resetUpdatingForTests();
});

// A failed row: an agent of Alpha that was put back, unless the test says otherwise.
function failed(over: Partial<RolloutRow> = {}): RolloutRow {
  return rowOf({ state: "failed", reason: "not_started", rollback: "done", ...over });
}

function show(rows: RolloutRow[], { state = "halted", lost = false } = {}) {
  const props: ComponentProps<typeof StoppedBox> = {
    run: runOf({ state }),
    rows,
    lost,
    heading: { current: null },
    announce: () => {},
  };
  return render(
    createElement(
      QueryClientProvider,
      { client: new QueryClient() },
      createElement(StoppedBox, props),
    ),
  );
}

const box = () => screen.getByRole("region", { name: "The update stopped" });
const blocks = () => Array.from(box().querySelectorAll<HTMLElement>("[data-slot=update-failed]"));
const block = () => blocks()[0] as HTMLElement;
const headings = () =>
  within(box())
    .queryAllByRole("heading", { level: 4 })
    .map((h) => h.textContent);
const said = (node: HTMLElement) => Array.from(node.querySelectorAll("p"), (p) => p.textContent);
const actions = () =>
  within(box())
    .queryAllByRole("button")
    .filter((b) => !b.getAttribute("aria-label")?.startsWith("Copy"));
const names = () => actions().map((b) => b.getAttribute("aria-label") ?? b.textContent);

const HELD =
  "Nothing new starts. Everything not updated yet stays on its old version. The steps below show which version each part is on.";
const MORE = "The update continues when each failed part has been tried again or skipped.";

describe("one block for each failed part", () => {
  it("groups the failed rows by environment and kind, and leaves the others out", () => {
    show([
      failed({ node: "node-1" }),
      rowOf({ state: "done", environment: "Beta", environmentId: "env-2" }),
      rowOf({ state: "skipped", reason: "after_failure", kind: "proxy" }),
      failed({ node: "node-2" }),
    ]);
    expect(headings()).toEqual(["The agent update in Alpha failed"]);
    expect(blocks()).toHaveLength(1);
    expect(box().querySelectorAll("[data-slot=separator]")).toHaveLength(0);
    expect(screen.queryByText(MORE)).toBeNull();
  });

  it("says which kind failed where, in the rows' order, two parts", () => {
    show([failed({ kind: "proxy" }), failed({ kind: "keepalived" })]);
    expect(headings()).toEqual([
      "The proxy update in Alpha failed",
      "The virtual IP update in Alpha failed",
    ]);
    expect(box().querySelectorAll("[data-slot=separator]")).toHaveLength(1);
    expect(screen.getByText(MORE)).toBeTruthy();
  });

  it("has three blocks for three parts, one of a kind it does not know", () => {
    show([
      failed(),
      failed({ environment: "Beta", environmentId: "env-2" }),
      failed({ kind: "dns", environment: "Gamma", environmentId: "env-3" }),
    ]);
    expect(headings()).toEqual([
      "The agent update in Alpha failed",
      "The agent update in Beta failed",
      "Part of the update in Gamma failed",
    ]);
    expect(screen.getAllByText(MORE)).toHaveLength(1);
    expect(screen.getAllByText(HELD)).toHaveLength(1);
  });

  it("fills only the first Try again, and has End once", () => {
    show([failed(), failed({ kind: "proxy" }), failed({ kind: "keepalived" })]);
    const variants = (name: string) =>
      within(box())
        .getAllByRole("button", { name: new RegExp(`^${name}`) })
        .map((b) => b.getAttribute("data-variant"));
    expect(variants("Try again")).toEqual(["default", "outline", "outline"]);
    expect(variants("Skip and continue")).toEqual(["outline", "outline", "outline"]);
    expect(variants("End the update")).toEqual(["outline"]);
  });

  it("gives every button a name of its own", () => {
    show([failed(), failed({ kind: "proxy" })]);
    expect(names()).toEqual([
      "Try again: The agent update in Alpha failed",
      "Skip and continue: The agent update in Alpha failed",
      "Try again: The proxy update in Alpha failed",
      "Skip and continue: The proxy update in Alpha failed",
      "End the update",
    ]);
    expect(actions().map((b) => b.textContent)).toEqual([
      "Try again",
      "Skip and continue",
      "Try again",
      "Skip and continue",
      "End the update",
    ]);
  });
});

describe("why a part failed", () => {
  it.each([
    ["not_started", "The new version didn't start."],
    ["not_connected", "It didn't connect to TierPlan again."],
    ["wrong_version", "It came back on another version than expected."],
    ["not_ready", "The proxy didn't become ready."],
    ["not_finished", "Swarm didn't finish updating it."],
    ["no_standby", "No other node was ready to take the virtual IP."],
    ["holder_unsettled", "The virtual IP didn't settle on one node afterwards."],
    ["scanner_differs", "The agent reports another scanner version than this release uses."],
    ["image_unavailable", "The new image couldn't be downloaded."],
    ["write_failed", "Docker refused the change."],
    ["timeout", "It didn't finish in time."],
    ["a_later_code", "TierPlan has no description for what went wrong. The server log has more."],
  ])("says the sentence of %s", (reason, sentence) => {
    show([failed({ reason })]);
    expect(said(block())).toContain(sentence);
    expect(box().textContent).not.toContain(reason);
  });

  it("names the nodes that the server names", () => {
    show([failed({ node: "node-1" }), failed({ node: "node-2" })]);
    expect(said(block())).toEqual([
      "The new version didn't start.",
      "Failed on node-1, node-2.",
      `It was rolled back and runs ${FROM} again.`,
    ]);
  });

  it("leaves the line out where no node is named", () => {
    show([failed({ node: "" })]);
    expect(box().textContent).not.toContain("Failed on");
  });

  it("says each reason of a part with its own nodes", () => {
    show([
      failed({ node: "node-1" }),
      failed({ node: "node-2", reason: "timeout" }),
      failed({ node: "node-3" }),
    ]);
    expect(said(block())).toEqual([
      "The new version didn't start.",
      "Failed on node-1, node-3.",
      "It didn't finish in time.",
      "Failed on node-2.",
      `It was rolled back and runs ${FROM} again.`,
    ]);
  });
});

describe("what became of it", () => {
  const COMMAND = "docker service update --image 'repo:0.5.0' tierplan-agent";

  it.each([
    ["done", `It was rolled back and runs ${FROM} again.`],
    ["unchanged", "Nothing was changed."],
    ["not_done", "It wasn't rolled back."],
    ["unknown", "TierPlan can't tell whether it was rolled back. Check it on the host."],
    ["a_later_word", "TierPlan can't tell whether it was rolled back. Check it on the host."],
  ])("says the way back %s from the server's word", (rollback, sentence) => {
    show([failed({ node: "", rollback })]);
    expect(said(block())).toEqual(["The new version didn't start.", sentence]);
    expect(within(box()).queryByRole("button", { name: /^Copy/ })).toBeNull();
  });

  it("names no version that was not recorded", () => {
    show([failed({ node: "", fromVersion: "" })]);
    expect(said(block())).toContain("It was rolled back.");
  });

  it("gives the command once where it was not put back, with the version it goes back to", () => {
    const row = { rollback: "not_done", command: COMMAND };
    show([failed({ ...row, node: "node-1" }), failed({ ...row, node: "node-2" })]);
    expect(said(block())).toContain("It wasn't rolled back.");
    expect(said(block())).toContain(`Run this to put ${FROM} back:`);
    expect(block().querySelectorAll("code")).toHaveLength(1);
    expect(block().querySelector("code")?.textContent).toBe(COMMAND);
    expect(
      screen.getByRole("button", { name: "Copy the rollback command for Alpha" }),
    ).toBeTruthy();
  });

  it("says it without a version where none was recorded", () => {
    show([failed({ rollback: "not_done", command: COMMAND, fromVersion: "" })]);
    expect(said(block())).toContain("Run this to put the old version back:");
  });

  it("names the copy buttons of two parts of one environment apart", () => {
    const row = { rollback: "not_done", command: COMMAND };
    show([failed({ ...row, kind: "proxy" }), failed(row)]);
    expect(
      within(box())
        .getAllByRole("button", { name: /^Copy/ })
        .map((b) => b.getAttribute("aria-label")),
    ).toEqual([
      "Copy the rollback command for the proxy in Alpha",
      "Copy the rollback command for the agents in Alpha",
    ]);
  });
});

describe("what comes next", () => {
  it("wraps a long name and stacks the buttons on a narrow screen", () => {
    show([failed({ environment: "e".repeat(255) })]);
    expect(within(box()).getByRole("heading", { level: 4 }).className).toContain("wrap-anywhere");
    const row = within(box()).getByRole("button", { name: /^Try again/ }).parentElement;
    expect(row?.className.split(" ")).toEqual(expect.arrayContaining(["flex-col", "md:flex-row"]));
    for (const button of actions()) expect(button.className).toContain("max-md:h-11");
  });

  it("links to the guide, in a new tab, and says so in its name", () => {
    show([failed()]);
    const link = screen.getByRole("link", {
      name: /^What to do when an update stops ?\(opens in a new tab\)$/,
    });
    expect(link.getAttribute("href")).toBe(
      `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md#when-an-update-stops`,
    );
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it("marks every button disabled while there is no answer, and does nothing on a press", () => {
    const fetched = vi.fn();
    vi.stubGlobal("fetch", fetched);
    show([failed(), failed({ kind: "proxy" })], { lost: true });
    expect(actions().map((b) => b.getAttribute("aria-disabled"))).toEqual(Array(5).fill("true"));
    for (const button of actions()) fireEvent.click(button);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(fetched).not.toHaveBeenCalled();
  });

  it("leaves them as they are with an answer", () => {
    show([failed()]);
    expect(actions().map((b) => b.getAttribute("aria-disabled"))).toEqual([null, null, null]);
  });

  it.each(["server", "running", "done", "ended", "failed", "superseded", "a_later_state"])(
    "is not drawn while the update is %s, also with a failed part",
    (state) => {
      const view = show([failed(), rowOf({ state: "updating" })], { state });
      expect(view.container.textContent).toBe("");
    },
  );
});

describe("on the progress page", () => {
  let s: Server;
  beforeEach(() => {
    s = server(rolloutOf({ state: "halted" }, failed()));
    vi.stubGlobal(
      "fetch",
      vi.fn((input: Request | string) => s.fetch(input)),
    );
  });

  it("stands between the summary and the steps", async () => {
    renderPage();
    const stopped = await screen.findByRole("region", { name: "The update stopped" });
    const summary = document.querySelector("[data-slot=update-summary]") as HTMLElement;
    const step = screen.getByRole("heading", { level: 3, name: "1. TierPlan" });
    expect(summary.compareDocumentPosition(stopped)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(stopped.compareDocumentPosition(step)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it("marks its buttons disabled once the page has no answer", async () => {
    renderPage();
    const stopped = await screen.findByRole("region", { name: "The update stopped" });
    s.down = "network";
    await act(async () => {
      window.dispatchEvent(new Event("visibilitychange"));
    });
    await waitFor(() =>
      expect(
        within(stopped)
          .getByRole("button", { name: "End the update" })
          .getAttribute("aria-disabled"),
      ).toBe("true"),
    );
  });
});
