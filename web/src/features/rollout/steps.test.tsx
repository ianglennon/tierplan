// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { type RolloutRow, type RolloutRun, rolloutQuery } from "@/api/rollout";
import { renderPage, rolloutOf, rowOf, type Server, server, TO } from "@/features/rollout/fixtures";
import { currentStep } from "@/features/rollout/steps";
import i18n from "@/i18n";
import { reportAnswer, resetUpdatingForTests } from "@/lib/updating";
import { settled } from "@/test-settle";

// The three steps of the progress page, their environments and rows (FLEET-02; D-21, D-31; the UI spec's "The three
// steps", "Environments", "Rows" and "Row notes"). The sentences are the UI spec's, written out in full.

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
  setCsrfToken(null);
});

async function shows(run: object, ...rows: RolloutRow[]) {
  s.rollout = rolloutOf(run, ...rows);
  const view = renderPage();
  await waitFor(() => expect(document.querySelector("[aria-busy=true]")).toBeNull());
  await act(() => settled(view.client));
  const again = async (nextRun: object, ...nextRows: RolloutRow[]) => {
    s.rollout = rolloutOf(nextRun, ...nextRows);
    await act(() => view.client.refetchQueries({ queryKey: rolloutQuery.queryKey }));
    await act(() => settled(view.client));
  };
  return { ...view, again };
}

const step = (title: string) =>
  screen.getByRole("heading", { level: 3, name: title }).closest("section") as HTMLElement;
const STEP1 = "1. TierPlan";
const STEP2 = "2. Proxies and virtual IPs";
const STEP3 = "3. Agents and scanner";
const statusOf = (title: string) =>
  screen.getByRole("heading", { level: 3, name: title }).nextElementSibling?.textContent;

// A row as it is read: its first line's parts, its note and its command.
function told(li: Element) {
  const [first, ...rest] = Array.from(li.querySelectorAll("p"));
  const parts = Array.from(first?.querySelectorAll("span") ?? [], (span) => span.textContent);
  const note = rest[0]?.textContent;
  const command = li.querySelector("pre")?.textContent;
  return [...parts, ...(note ? [`(${note})`] : []), ...(command ? [`$ ${command}`] : [])];
}
const rowsOf = (title: string) => Array.from(step(title).querySelectorAll("li"), told);

const triggers = (title: string) =>
  within(step(title)).queryAllByRole("button", { expanded: true });
const trigger = (name: string | RegExp) =>
  screen.getByRole("button", { name: typeof name === "string" ? new RegExp(name) : name });
const open = (name: string) => trigger(name).getAttribute("aria-expanded");

const agent = (over: Partial<RolloutRow>) => rowOf({ kind: "agent", ...over });

describe("the rows", () => {
  it("shows each of the seven states with its word, its icon and its version", async () => {
    await shows(
      { state: "halted" },
      agent({ node: "a", state: "queued" }),
      agent({ node: "b", state: "updating" }),
      agent({ node: "c", state: "verifying" }),
      agent({ node: "d", state: "done", scanner: "0.76.2" }),
      agent({ node: "e", state: "failed", reason: "not_connected", rollback: "done" }),
      agent({ node: "f", state: "skipped", reason: "offline" }),
      agent({ node: "g", state: "manual", reason: "too_old" }),
      agent({ node: "h", state: "new_word" }),
    );
    expect(rowsOf(STEP3).map((row) => row.slice(0, row[1]?.startsWith("v") ? 3 : 2))).toEqual([
      ["a", "v0.5.0", "Queued"],
      ["b", "v0.5.0 to v0.5.1", "Updating"],
      ["c", "v0.5.0 to v0.5.1", "Verifying"],
      ["d", "v0.5.1", "Done"],
      ["e", "v0.5.0", "Failed"],
      ["f", "v0.5.0", "Skipped"],
      ["g", "v0.5.0", "Manual"],
      ["h", "Unknown"],
    ]);
    const rows = Array.from(step(STEP3).querySelectorAll("li"));
    const icons = rows.map((li) => li.querySelector("svg")?.getAttribute("class") ?? "");
    const shapes = [
      "lucide-clock",
      "animate-spin",
      "lucide-search-check",
      "lucide-circle-check",
      "lucide-circle-x",
      "lucide-circle-minus",
      "lucide-wrench",
      "lucide-triangle-alert",
    ];
    for (const [i, shape] of shapes.entries()) expect(icons[i]).toContain(shape);
    for (const li of rows) {
      const svg = li.querySelector("svg");
      expect(svg?.getAttribute("aria-hidden")).toBe("true");
      expect(svg?.getAttribute("role")).not.toBe("status");
    }
  });

  it("shows no version where the row recorded none, and no old version that may not run", async () => {
    await shows(
      { state: "halted" },
      agent({ node: "a", state: "queued", fromVersion: "" }),
      agent({ node: "b", state: "updating", fromVersion: "" }),
      agent({ node: "c", state: "failed", reason: "timeout", rollback: "unchanged" }),
      agent({ node: "d", state: "failed", reason: "timeout", rollback: "not_done" }),
      agent({ node: "e", state: "failed", reason: "timeout", rollback: "unknown" }),
    );
    expect(rowsOf(STEP3).map((row) => row.filter((part) => part.startsWith("v0")))).toEqual([
      [],
      [],
      ["v0.5.0"],
      [],
      [],
    ]);
  });

  it("says what the server said of a row, whatever its reason suggests", async () => {
    const command = "docker service update --image 'repo/agent:v0.5.0' tierplan_agent";
    await shows(
      { state: "halted" },
      // A reason of a new version that did not start, and the server says nothing was changed.
      agent({ node: "a", state: "failed", reason: "not_started", rollback: "unchanged" }),
      // A refused write, and yet the server has a command to put the old image back.
      agent({ node: "b", state: "failed", reason: "write_failed", rollback: "not_done", command }),
    );
    expect(rowsOf(STEP3)).toEqual([
      ["a", "v0.5.0", "Failed", "(The new version didn't start.)"],
      ["b", "Failed", "(Docker refused the change.)", `$ ${command}`],
    ]);
    expect(
      screen.getByRole("button", { name: "Copy the rollback command for b in Alpha" }),
    ).toBeTruthy();
  });

  it.each(["ended", "superseded", "failed"])(
    "says Not updated of a row that a run which is %s left queued",
    async (state) => {
      const rows = [
        rowOf({ kind: "keepalived", node: "a", note: "waiting_standby" }),
        agent({ node: "b" }),
        agent({ node: "c", environmentId: "env-2", environment: "Beta", state: "done" }),
      ];
      const { again } = await shows({ state: "halted" }, ...rows);
      expect(rowsOf(STEP3)[0]).toEqual(["b", "v0.5.0", "Queued"]);
      await again({ state }, ...rows);
      // It waits for nothing any more, so its note is gone too.
      expect(rowsOf(STEP2)).toEqual([["a, virtual IP", "v0.5.0", "Not updated"]]);
      expect(rowsOf(STEP3)[0]).toEqual(["b", "v0.5.0", "Not updated"]);
      const icon = step(STEP3).querySelector("li svg")?.getAttribute("class");
      expect(icon).toContain("lucide-circle-minus");
      expect(icon).toContain("text-muted-foreground");
      expect(within(step(STEP3)).getByRole("button", { name: /^Alpha/ }).textContent).toBe(
        "AlphaNot updated · 0 of 1 done",
      );
      expect(document.body.textContent).not.toContain("Queued");
      expect([statusOf(STEP2), statusOf(STEP3)]).toEqual([
        "Not started",
        "Done, with parts not updated",
      ]);
    },
  );

  it("notes what a row under way waits for", async () => {
    await shows(
      { state: "running" },
      agent({ node: "a", state: "updating", note: "waiting_reconnect" }),
      agent({ node: "b", state: "verifying", note: "rolling_back" }),
      agent({ node: "c", state: "updating", note: "waiting_standby" }),
      agent({ node: "d", state: "queued", note: "waiting_standby" }),
      agent({ node: "e", state: "updating", note: "new_word" }),
    );
    expect(rowsOf(STEP3).map((row) => row[3])).toEqual([
      "(Waiting for it to connect again.)",
      "(Rolling back to v0.5.0.)",
      "(Waiting for another node to be ready to take the address.)",
      "(Waiting for another node to be ready to take the address.)",
      undefined,
    ]);
  });

  it("says why a row was skipped, and less of one whose hold is gone", async () => {
    const rows = [
      "offline",
      "unreachable",
      "auto_off",
      "after_failure",
      "busy",
      "removed",
      "x",
    ].map((reason) => agent({ node: reason, state: "skipped", reason }));
    const { again } = await shows({ state: "running" }, ...rows);
    const notes = () => rowsOf(STEP3).map((row) => row[3]);
    expect(notes()).toEqual([
      "(It was offline. It updates by itself after it's back and this update has finished.)",
      "(TierPlan couldn't reach it.)",
      "(Automatic agent updates are off for this environment.)",
      "(Skipped after it failed. It stays on v0.5.0 until the next update. To update it sooner, turn off automatic agent updates in the environment's settings, then choose Update agent there.)",
      "(Something else was changing this environment for too long.)",
      "(It isn't there any more.)",
      "(It was skipped.)",
    ]);
    await again({ state: "ended" }, ...rows);
    expect(notes()[3]).toBe("(Skipped after it failed.)");
    // A proxy has no such button.
    await again(
      { state: "running" },
      rowOf({ kind: "proxy", state: "skipped", reason: "after_failure" }),
    );
    expect(rowsOf(STEP2)[0]?.[3]).toBe(
      "(Skipped after it failed. It stays on v0.5.0 until the next update.)",
    );
  });

  it("gives a manual row its reason, and a command block exactly when the server sent one", async () => {
    const command = "docker service update --image 'repo/agent:v0.5.1' tierplan_agent";
    await shows(
      { state: "running" },
      agent({ node: "a", state: "manual", reason: "version_window", command }),
      agent({ node: "b", state: "manual", reason: "too_old" }),
      agent({ node: "c", state: "manual", reason: "self_update_off" }),
      agent({ node: "d", state: "manual", reason: "not_allowed" }),
      agent({ node: "e", state: "manual", reason: "x" }),
    );
    expect(rowsOf(STEP3).map((row) => row.slice(3))).toEqual([
      ["(Its agent is too many versions away for TierPlan to update it.)", `$ ${command}`],
      ["(Its agent is too old to update itself.)"],
      ["(Self-update is turned off on this host.)"],
      ["(TierPlan isn't allowed to change it on this host.)"],
      ["(TierPlan can't update it. Update it by hand.)"],
    ]);
    expect(
      screen.getByRole("button", { name: "Copy the update command for a in Alpha" }),
    ).toBeTruthy();
    expect(step(STEP3).querySelectorAll("pre")).toHaveLength(1);
  });

  it("says of an updated agent whether its host reported a scanner version", async () => {
    await shows(
      { state: "done" },
      agent({ node: "a", state: "done", scanner: "0.76.2" }),
      agent({ node: "b", state: "done" }),
      rowOf({ kind: "proxy", node: "c", state: "done", scanner: "" }),
    );
    // With one environment in each step both are open.
    expect(triggers(STEP3)).toHaveLength(1);
    expect(rowsOf(STEP3).map((row) => row[3])).toEqual([
      "(Scanner version pinned.)",
      "(This host didn't report a scanner version.)",
    ]);
    expect(rowsOf(STEP2)).toEqual([["c, proxy", "v0.5.1", "Done"]]);
  });

  it("names the rows by their kind, proxies before virtual IPs, and an unknown kind in step 3", async () => {
    await shows(
      { state: "running" },
      rowOf({ kind: "keepalived", node: "n1" }),
      rowOf({ kind: "proxy", node: "n1" }),
      rowOf({ kind: "proxy", node: "pi.lan", environmentId: "env-2", environment: "Shed" }),
      rowOf({ kind: "sidecar", node: "n1" }),
      agent({ node: "" }),
    );
    expect(rowsOf(STEP2).map((row) => row[0])).toEqual([
      "n1, proxy",
      "n1, virtual IP",
      "pi.lan, proxy",
    ]);
    // A row of a whole environment names no node, and takes the environment's name.
    expect(rowsOf(STEP3).map((row) => row[0])).toEqual(["n1, other part", "Alpha"]);
  });

  it("wraps names of 255 characters", async () => {
    const long = "x".repeat(255);
    await shows({ state: "running" }, agent({ node: long, environment: long }));
    const name = within(step(STEP3)).getByText(long, { selector: "li span" });
    expect(name.className).toContain("wrap-anywhere");
    expect(within(trigger(long)).getByText(long).className).toContain("wrap-anywhere");
  });
});

const many = (environments: string[], state: string, over: Partial<RolloutRow> = {}) =>
  environments.map((name) =>
    agent({ environmentId: name, environment: name, node: `${name}-node`, state, ...over }),
  );

describe("the environments", () => {
  it("say the first word by precedence that any row has, with the counts", async () => {
    const rows = (...states: string[]) => states.map((state) => agent({ state }));
    const { again } = await shows(
      { state: "running" },
      ...rows("done", "done", "queued", "queued"),
    );
    const said = () => trigger("Alpha").textContent;
    expect(said()).toBe("AlphaQueued · 2 of 4 done");
    await again({ state: "running" }, ...rows("done", "queued", "skipped", "skipped"));
    expect(said()).toBe("AlphaQueued · 1 of 4 done, 2 skipped");
    await again({ state: "running" }, ...rows("done", "skipped"));
    expect(said()).toBe("AlphaSkipped · 1 of 2 done, 1 skipped");
    await again({ state: "running" }, ...rows("queued", "manual", "skipped"));
    expect(said()).toBe("AlphaManual · 0 of 3 done, 1 skipped, 1 manual");
    await again({ state: "running" }, ...rows("manual", "verifying"));
    expect(said()).toBe("AlphaVerifying · 0 of 2 done, 1 manual");
    await again({ state: "running" }, ...rows("verifying", "updating"));
    expect(said()).toBe("AlphaUpdating · 0 of 2 done");
    await again({ state: "running" }, ...rows("updating", "failed", "failed", "done"));
    expect(said()).toBe("AlphaFailed · 1 of 4 done, 2 failed");
    await again({ state: "done" }, ...rows("done"));
    expect(said()).toBe("AlphaDone · 1 of 1 done");
  });

  it("are all open with 3, and with 4 only those that need a look", async () => {
    await shows({ state: "running" }, ...many(["a", "b", "c"], "done"));
    expect(triggers(STEP3)).toHaveLength(3);
    cleanup();
    await shows(
      { state: "running" },
      ...many(["failed", "updating", "verifying", "manual"], "queued").map((row) => ({
        ...row,
        state: row.environment,
      })),
      ...many(["queued"], "queued"),
      ...many(["skipped"], "skipped"),
      ...many(["done"], "done"),
    );
    const states = ["failed", "updating", "verifying", "manual", "queued", "skipped", "done"];
    expect(states.map((name) => open(`^${name}`))).toEqual([
      "true",
      "true",
      "true",
      "true",
      "false",
      "false",
      "false",
    ]);
  });

  it("keep a person's choice over a new answer", async () => {
    const at = (b: string, d: string) => [
      ...many(["a", "c"], "done"),
      ...many(["b"], b),
      ...many(["d"], d),
    ];
    const { again } = await shows({ state: "running" }, ...at("updating", "queued"));
    expect([open("^b"), open("^d")]).toEqual(["true", "false"]);
    fireEvent.click(trigger("^b"));
    fireEvent.click(trigger("^d"));
    await again({ state: "running" }, ...at("updating", "queued"));
    expect([open("^b"), open("^d")]).toEqual(["false", "true"]);
    await again({ state: "running" }, ...at("done", "done"));
    expect([open("^b"), open("^d")]).toEqual(["false", "true"]);
  });

  it("keep the server's order", async () => {
    await shows(
      { state: "running" },
      agent({ environmentId: "z", environment: "Zulu" }),
      agent({ environmentId: "a", environment: "Alpha" }),
      agent({ environmentId: "z", environment: "Zulu", node: "node-2" }),
      agent({ environmentId: "m", environment: "Mike" }),
    );
    expect(
      Array.from(step(STEP3).querySelectorAll("h4"), (h4) => h4.textContent?.split("Queued")[0]),
    ).toEqual(["Zulu", "Alpha", "Mike"]);
  });

  it("say that the one that serves TierPlan goes last of the proxies, and nothing of its agents", async () => {
    const serves = { environmentId: "a", environment: "Alpha", servesTierplan: true };
    const other = { environmentId: "z", environment: "Zulu" };
    await shows(
      { state: "running" },
      rowOf({ kind: "proxy", ...other }),
      rowOf({ kind: "proxy", ...serves }),
      rowOf({ kind: "keepalived", ...serves }),
      // The agents are updated by name alone.
      agent(serves),
      agent(other),
    );
    const note = screen.getByText("Serves TierPlan, so it goes last.");
    expect(step(STEP2).contains(note)).toBe(true);
    expect(note.previousElementSibling?.textContent).toContain("Alpha");
  });
});

const proxies = (...states: string[]) => states.map((state) => rowOf({ kind: "proxy", state }));

describe("the steps", () => {
  it.each([
    ["Nothing to update", "running", []],
    ["Not started", "running", ["queued", "queued"]],
    ["Not started", "running", ["queued", "skipped", "manual"]],
    ["In progress", "running", ["updating", "queued"]],
    ["In progress", "running", ["done", "queued"]],
    ["In progress", "running", ["failed", "done"]],
    ["Stopped", "halted", ["failed", "queued"]],
    ["Done", "running", ["done", "done"]],
    ["Done, with parts not updated", "done", ["done", "skipped"]],
    ["Done, with parts not updated", "done", ["manual"]],
    ["Done, with parts not updated", "ended", ["failed", "queued"]],
    ["Not started", "ended", ["queued"]],
  ])("say %s in a run that is %s with rows %j", async (status, state, states) => {
    await shows({ state }, ...proxies(...states));
    expect(statusOf(STEP2)).toBe(status);
    expect(statusOf(STEP3)).toBe("Nothing to update");
  });

  it.each([
    ["In progress", "running", "after_failure"],
    ["Done, with parts not updated", "ended", "after_failure"],
    ["Done, with parts not updated", "superseded", "after_failure"],
    // Left alone from the start, so nothing was worked on.
    ["Not started", "running", "offline"],
    ["Not started", "ended", "unreachable"],
  ])(
    "say %s in a run that is %s once a part was skipped as %s and the others wait",
    async (status, state, reason) => {
      const rows = [
        rowOf({ kind: "proxy", state: "skipped", reason }),
        rowOf({ kind: "proxy", environmentId: "env-2", environment: "Beta" }),
      ];
      await shows({ state }, ...rows);
      expect(statusOf(STEP2)).toBe(status);
      // What is spoken of the step says the same.
      const { run, rows: read } = rolloutOf({ state }, ...rows);
      expect(i18n.t(currentStep(run as RolloutRun, read).status, { ns: "updateprogress" })).toBe(
        status,
      );
    },
  );

  it.each([
    ["server", ["TierPlan server", "v0.5.0 to v0.5.1", "Updating"], "In progress"],
    ["running", ["TierPlan server", "v0.5.1", "Done"], "Done"],
    ["halted", ["TierPlan server", "v0.5.1", "Done"], "Done"],
    ["ended", ["TierPlan server", "v0.5.1", "Done"], "Done"],
    ["superseded", ["TierPlan server", "v0.5.1", "Done"], "Done"],
    ["failed", ["TierPlan server", "Failed"], "Stopped"],
    ["paused", ["TierPlan server", "Unknown"], "In progress"],
  ])("draw TierPlan's own step of a run that is %s", async (state, row, status) => {
    await shows({ state });
    expect(rowsOf(STEP1)).toEqual([row]);
    expect(statusOf(STEP1)).toBe(status);
  });

  it("show the old version of a failed server step that was rolled back", async () => {
    s.last = { updateId: "up-1", outcome: "rolled_back", reason: "unhealthy", service: false };
    await shows({ state: "failed" });
    await waitFor(() => expect(rowsOf(STEP1)).toEqual([["TierPlan server", "v0.5.0", "Failed"]]));
  });

  it("say Verifying while the new version answers and changes are paused", async () => {
    await shows({ state: "server" });
    const version = (v: string, held: boolean) =>
      reportAnswer(
        { method: "GET", url: "/api/version" },
        Response.json(
          { version: v, display: `${v} (abc)` },
          { headers: held ? { "X-TierPlan-Updating": "true" } : {} },
        ),
      );
    await act(() => version("v0.5.0", true));
    expect(rowsOf(STEP1)[0]?.[2]).toBe("Updating");
    await act(() => version(TO, true));
    expect(rowsOf(STEP1)).toEqual([["TierPlan server", "v0.5.0 to v0.5.1", "Verifying"]]);
  });
});
