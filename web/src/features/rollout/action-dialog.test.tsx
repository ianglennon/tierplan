// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { QueryClient } from "@tanstack/react-query";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { Rollout, RolloutRow } from "@/api/rollout";
import { WARNINGS_KEY } from "@/api/warnings";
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
import { resetUpdatingForTests } from "@/lib/updating";
import { settled } from "@/test-settle";
import "@/i18n";

// The three confirmations about a stopped update: what each says, what it sends and how every answer is taken (FLEET-03;
// D-15, D-49, D-50; the UI spec's "Confirmation dialogs"). The sentences are the UI spec's, written out in full.

// A made-up password that would be noticed wherever it was kept. No assertion prints it.
const CANARY = "canary-4Hd9-never-kept";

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
  resetUpdatingForTests();
});

function failed(over: Partial<RolloutRow> = {}): RolloutRow {
  return rowOf({ state: "failed", reason: "not_started", rollback: "done", ...over });
}

const halted = (...rows: RolloutRow[]): Rollout => rolloutOf({ state: "halted" }, ...rows);

async function shows(rollout: Rollout) {
  s.rollout = rollout;
  const view = renderPage();
  await screen.findByRole("region", { name: "The update stopped" });
  await act(() => settled(view.client));
  return view;
}

const AGENTS = "The agent update in Alpha failed";
const RETRY = `Try again: ${AGENTS}`;
const SKIP = `Skip and continue: ${AGENTS}`;
const END = "End the update";

const opener = (name: string) => screen.getByRole("button", { name });
const dialog = () => screen.getByRole("dialog");
const heading = () => document.getElementById("update-progress-heading");
const closed = () => waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

function open(name: string) {
  const button = opener(name);
  button.focus();
  fireEvent.click(button);
}

const title = () => within(dialog()).getByRole("heading").textContent;
const consequences = () => {
  const id = dialog().getAttribute("aria-describedby") ?? "";
  return Array.from(document.getElementById(id)?.querySelectorAll("p") ?? [], (p) => p.textContent);
};
const field = () =>
  dialog().querySelector('input[autocomplete="current-password"]') as HTMLInputElement;
const type = (value = CANARY) => fireEvent.change(field(), { target: { value } });
const footerButtons = () =>
  Array.from(dialog().querySelectorAll<HTMLButtonElement>('[data-slot="dialog-footer"] button'));
const footer = () => footerButtons().map((button) => button.textContent);
const main = () => footerButtons()[1] as HTMLButtonElement;
const keep = () => footerButtons()[0] as HTMLButtonElement;
const alerts = () =>
  Array.from(dialog().querySelectorAll('[data-slot="alert"]'), (alert) => alert.textContent);
const fieldError = () => dialog().querySelector('[data-slot="field-error"]')?.textContent ?? null;

// Types the password and presses the main button.
function send() {
  type();
  fireEvent.click(main());
}

// Whether the password is anywhere in what the query client keeps, of its requests or of its answers.
function kept(client: QueryClient): boolean {
  const states = [...client.getMutationCache().getAll(), ...client.getQueryCache().getAll()].map(
    (entry) => entry.state,
  );
  return JSON.stringify(states).includes(CANARY);
}

// Everything that the page's live region is given to say.
function heard(): string[] {
  const region = document.querySelector("[data-slot=update-announcer]") as HTMLElement;
  const said: string[] = [];
  new MutationObserver(() => {
    if (region.textContent) said.push(region.textContent);
  }).observe(region, { childList: true, characterData: true, subtree: true });
  return said;
}

function held() {
  let release = (_: Response) => {};
  const answer = () =>
    new Promise<Response>((resolve) => {
      release = resolve;
    });
  return { answer, release: (response: Response) => act(async () => release(response)) };
}

const problem =
  (status: number, type?: string, more: object = {}) =>
  () =>
    Response.json(
      { status, title: "Refused", ...(type ? { type } : {}), ...more },
      { status, headers: { "Content-Type": "application/problem+json" } },
    );
const NO_CONTENT = () => new Response(null, { status: 204 });
const WRONG_PASSWORD = problem(422, "validation_failed", {
  errors: [{ location: "body.currentPassword", message: "current_password_incorrect" }],
});

const CARRIES_ON = "If it works, the update carries on with the rest. If it fails, it stops again.";
const OTHER_HOSTS = "TierPlan carries on with the rest, which starts updates on other hosts.";

describe("what each confirmation says", () => {
  it.each([
    [
      "agent",
      AGENTS,
      "Try the agents in Alpha again?",
      `TierPlan updates them to ${TO} again. Shells and log views on those nodes end.`,
    ],
    [
      "proxy",
      "The proxy update in Alpha failed",
      "Try the proxy in Alpha again?",
      `TierPlan updates it to ${TO} again. The proxy restarts, so sites behind it can be unreachable for a moment.`,
    ],
    [
      "keepalived",
      "The virtual IP update in Alpha failed",
      "Try the virtual IP in Alpha again?",
      `TierPlan updates it to ${TO} again. The address moves between nodes while it does.`,
    ],
    [
      "dns",
      "Part of the update in Alpha failed",
      "Try that part in Alpha again?",
      `TierPlan updates it to ${TO} again.`,
    ],
  ])("of trying a failed %s part again", async (kind, part, asked, first) => {
    await shows(halted(failed({ kind })));
    open(`Try again: ${part}`);
    expect(title()).toBe(asked);
    expect(consequences()).toEqual([first, CARRIES_ON]);
    expect(footer()).toEqual(["Keep it stopped", "Try again"]);
    expect(within(dialog()).getByText("Your password")).toBeTruthy();
    expect(within(dialog()).getByText("Enter your current password to continue.")).toBeTruthy();
    expect(field().type).toBe("password");
    expect(s.sent).toEqual([]);
  });

  const STAYS = `${AGENTS}. It stays on ${FROM} until the next TierPlan update. To update it sooner, turn off automatic agent updates in the environment's settings, then choose Update agent there.`;
  const LEFT = `${AGENTS}. TierPlan leaves it as it is now and doesn't try it again in this update.`;
  it.each([
    ["rolled back", [{}], STAYS],
    ["unchanged", [{ rollback: "unchanged" }], STAYS],
    ["not rolled back", [{ rollback: "not_done" }], LEFT],
    ["unknown", [{ rollback: "unknown" }], LEFT],
    ["rolled back on one node only", [{}, { rollback: "unknown" }], LEFT],
    ["rolled back with no version on record", [{ fromVersion: "" }], LEFT],
    ["rolled back to two versions", [{}, { fromVersion: "v0.4.1" }], LEFT],
  ])("of skipping a part that is %s", async (_, rows, first) => {
    await shows(halted(...rows.map((over) => failed(over))));
    open(SKIP);
    expect(title()).toBe("Skip this and continue?");
    expect(consequences()).toEqual([first, OTHER_HOSTS]);
    expect(footer()).toEqual(["Keep it stopped", "Skip and continue"]);
  });

  it.each([
    ["proxy", "The proxy update in Alpha failed"],
    ["keepalived", "The virtual IP update in Alpha failed"],
    ["dns", "Part of the update in Alpha failed"],
  ])("of skipping a %s part, for which TierPlan has no button", async (kind, part) => {
    await shows(halted(failed({ kind })));
    open(`Skip and continue: ${part}`);
    expect(consequences()).toEqual([
      `${part}. It stays on ${FROM} until the next TierPlan update.`,
      OTHER_HOSTS,
    ]);
  });

  it("of ending the update", async () => {
    await shows(halted(failed()));
    open(END);
    expect(title()).toBe(`End the update to ${TO}?`);
    expect(consequences()).toEqual([
      "Everything not updated yet then updates by itself, including what failed and what you skipped after a failure. There's no set order, and nothing stops if one fails. What failed can fail again.",
      "Agents in environments with automatic updates off stay as they are.",
      "You can't pick this update up again.",
    ]);
    expect(footer()).toEqual(["Keep it stopped", "End the update"]);
    expect(s.sent).toEqual([]);
  });

  it("scrolls in the middle and keeps its header and footer", async () => {
    await shows(halted(failed({ environment: "e".repeat(255) })));
    open(END);
    expect(dialog().className).toContain("max-h-[calc(100svh-2rem)]");
    const body = dialog().querySelector("[data-slot=action-body]") as HTMLElement;
    expect(body.className).toContain("overflow-y-auto");
    expect(body.className).toContain("min-h-0");
    expect(body.contains(field())).toBe(true);
    expect(body.contains(main())).toBe(false);
  });

  it("lets a long title scroll by itself, so that the buttons keep their place", async () => {
    await shows(halted(failed({ environment: "e".repeat(255) })));
    open(`Try again: The agent update in ${"e".repeat(255)} failed`);
    const header = within(dialog()).getByRole("heading").parentElement as HTMLElement;
    for (const name of ["max-h-[30svh]", "shrink-0", "overflow-y-auto"]) {
      expect(header.className.split(" ")).toContain(name);
    }
    const buttons = dialog().querySelector('[data-slot="dialog-footer"]') as HTMLElement;
    expect(buttons.className.split(" ")).toContain("shrink-0");
  });

  it("does not promise that the update goes on while another failed part waits", async () => {
    const MORE = "The update continues when each failed part has been tried again or skipped.";
    await shows(
      halted(failed(), failed({ id: "row-b", environmentId: "env-2", environment: "Beta" })),
    );
    for (const name of [RETRY, SKIP]) {
      open(name);
      expect(consequences()).toHaveLength(2);
      expect(consequences()[1]).toBe(MORE);
      fireEvent.click(keep());
      await closed();
    }
    open(END);
    expect(consequences()).not.toContain(MORE);
  });
});

describe("what each confirmation sends", () => {
  const rows = () => [failed({ id: "row-a", node: "node-1" }), failed({ id: "row-b" })];

  it.each([
    ["retry", RETRY],
    ["skip", SKIP],
  ])("sends the run, the part's first row and the password for %s", async (route, name) => {
    await shows(halted(...rows()));
    open(name);
    send();
    await closed();
    expect(s.sent.map((one) => one.path)).toEqual([`/api/settings/self-update/rollout/${route}`]);
    const body = s.sent[0]?.body ?? {};
    expect(Object.keys(body).sort()).toEqual(["currentPassword", "rowId", "runId"]);
    expect([body.runId, body.rowId]).toEqual(["run-1", "row-a"]);
    expect(body.currentPassword === CANARY).toBe(true);
  });

  it("sends the run and the password alone for End", async () => {
    await shows(halted(...rows()));
    open(END);
    send();
    await closed();
    expect(s.sent.map((one) => one.path)).toEqual(["/api/settings/self-update/rollout/end"]);
    const body = s.sent[0]?.body ?? {};
    expect(Object.keys(body).sort()).toEqual(["currentPassword", "runId"]);
    expect(body.runId).toBe("run-1");
  });

  it("says that the password is missing, and sends nothing", async () => {
    await shows(halted(failed()));
    open(RETRY);
    fireEvent.click(main());
    expect(fieldError()).toBe("Enter your password.");
    expect(field().getAttribute("aria-invalid")).toBe("true");
    expect(document.activeElement).toBe(field());
    expect(s.sent).toEqual([]);
  });

  it("sends one request for one press, and one for two presses", async () => {
    const out = held();
    s.decide = out.answer;
    await shows(halted(failed()));
    open(RETRY);
    send();
    fireEvent.click(main());
    fireEvent.submit(dialog().querySelector("form") as HTMLFormElement);
    await waitFor(() => expect(s.sent).toHaveLength(1));
    await out.release(NO_CONTENT());
    await closed();
    expect(s.sent).toHaveLength(1);
  });
});

describe("while the request is out", () => {
  it.each([
    [RETRY, "Starting…"],
    [SKIP, "Starting…"],
    [END, "Ending…"],
  ])("cannot be closed: %s", async (name, waiting) => {
    const out = held();
    s.decide = out.answer;
    const view = await shows(halted(failed()));
    open(name);
    send();
    await waitFor(() => expect(s.sent).toHaveLength(1));
    await waitFor(() => expect(main().textContent).toBe(waiting));
    expect(main().getAttribute("aria-disabled")).toBe("true");
    expect(main().querySelector("svg")).toBeTruthy();
    expect((field().closest("fieldset") as HTMLFieldSetElement).disabled).toBe(true);
    const leaving = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(leaving);
    expect(leaving.defaultPrevented).toBe(true);
    expect(kept(view.client)).toBe(false);

    const overlay = document.querySelector('[data-slot="dialog-overlay"]') as HTMLElement;
    fireEvent.keyDown(dialog(), { key: "Escape" });
    // Radix listens for the pointer from a timer on.
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
    fireEvent.pointerDown(overlay, { button: 0 });
    fireEvent.click(overlay);
    fireEvent.click(keep());
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(s.sent).toHaveLength(1);

    await out.release(problem(429, "rate_limited")());
    await waitFor(() => expect(alerts()).toHaveLength(1));
    fireEvent.keyDown(dialog(), { key: "Escape" });
    await closed();
  });

  it("stays when a read says meanwhile that the update has moved on", async () => {
    const out = held();
    s.decide = out.answer;
    const view = await shows(halted(failed()));
    open(RETRY);
    send();
    s.rollout = rolloutOf({ state: "running" }, rowOf({ state: "updating" }));
    await act(() => view.client.refetchQueries());
    await waitFor(() => expect(document.querySelector("#update-stopped-heading")).toBeNull());
    expect(screen.getByRole("dialog")).toBeTruthy();
    await out.release(problem(409, "rollout_moved_on")());
    await waitFor(() => expect(footer()).toEqual(["Close"]));
    fireEvent.click(keep());
    await closed();
    await waitFor(() => expect(document.activeElement).toBe(heading()));
  });
});

describe("after it was done", () => {
  it.each([
    [RETRY, `Updating your proxies and agents to ${TO}.`, "running"],
    [SKIP, `Updating your proxies and agents to ${TO}.`, "running"],
    [END, `The update to ${TO} was ended before it finished.`, "ended"],
  ])("closes, reads again and is announced once: %s", async (name, sentence, state) => {
    const done = rowOf({ state: "done", environment: "Beta", environmentId: "env-2" });
    s.decide = () => {
      s.rollout = rolloutOf({ state }, rowOf({ state: "queued" }), done);
      return NO_CONTENT();
    };
    const view = await shows(halted(failed(), done));
    const said = heard();
    open(name);
    const before = reads(s);
    send();
    await closed();
    await waitFor(() => expect(reads(s)).toBeGreaterThan(before));
    await act(() => settled(view.client));
    await waitFor(() => expect(said).toContain(sentence));
    expect(said).toEqual([sentence]);
    expect(document.activeElement).toBe(heading());
    expect(screen.queryByRole("region", { name: "The update stopped" })).toBeNull();
  });

  it("is announced once also where the update stays stopped", async () => {
    const proxy = failed({ kind: "proxy" });
    const MORE = "The update continues when each failed part has been tried again or skipped.";
    s.decide = () => {
      s.rollout = halted(rowOf({ state: "queued" }), proxy);
      return NO_CONTENT();
    };
    const view = await shows(halted(failed(), proxy));
    const said = heard();
    open(RETRY);
    const before = reads(s);
    send();
    await closed();
    await waitFor(() => expect(reads(s)).toBeGreaterThan(before));
    await act(() => settled(view.client));
    await waitFor(() => expect(said).toEqual([MORE]));
    expect(document.activeElement).toBe(heading());
    expect(screen.queryByRole("button", { name: RETRY })).toBeNull();
  });
});

describe("the bell, which tells of the stop too", () => {
  it.each([
    ["was done", NO_CONTENT],
    ["was refused because the update has moved on", problem(409, "rollout_moved_on")],
    ["got no answer", () => Promise.reject<Response>(new TypeError("Failed to fetch"))],
  ])("is read again at once after a decision that %s", async (_, answer) => {
    // The part has failed again by the time the page reads: nothing else says that anything happened.
    s.decide = answer;
    const { client } = await shows(halted(failed()));
    client.setQueryData(WARNINGS_KEY, []);
    open(RETRY);
    send();
    await waitFor(() => expect(client.getQueryState(WARNINGS_KEY)?.isInvalidated).toBe(true));
  });

  it("is not read again after a refusal that changed nothing", async () => {
    s.decide = WRONG_PASSWORD;
    const { client } = await shows(halted(failed()));
    client.setQueryData(WARNINGS_KEY, []);
    open(RETRY);
    send();
    await waitFor(() => expect(fieldError()).toBeTruthy());
    expect(client.getQueryState(WARNINGS_KEY)?.isInvalidated).toBe(false);
  });
});

describe("when it is refused", () => {
  const moved = "This update has moved on. Nothing was changed.";
  const unanswered =
    "TierPlan didn't answer. Close this and check the page to see whether it happened.";
  const BOTH = ["Keep it stopped", "Try again"];
  const dropped = () => Promise.reject<Response>(new TypeError("Failed to fetch"));

  it.each([
    ["a wrong password", WRONG_PASSWORD, "That password isn't right.", BOTH, "field"],
    [
      "too many tries",
      problem(429, "rate_limited"),
      "Too many password attempts. Wait a minute and try again.",
      BOTH,
      "field",
    ],
    ["an update that moved on", problem(409, "rollout_moved_on"), moved, ["Close"], "Close"],
    [
      "a held server",
      problem(503, "updating"),
      "TierPlan is being updated, so this can't be done now. Nothing was changed.",
      BOTH,
      "alert",
    ],
    [
      "a lost permission",
      problem(403),
      "You don't have permission to do this. Nothing was changed.",
      BOTH,
      "Keep it stopped",
    ],
    [
      "an error",
      problem(500),
      "TierPlan couldn't do that. Nothing was changed. The server log has the error.",
      BOTH,
      "alert",
    ],
    ["a dropped connection", dropped, unanswered, BOTH, "alert"],
    ["a proxy's timeout", () => new Response("", { status: 504 }), unanswered, BOTH, "alert"],
  ])("says %s, and keeps no password", async (_, answer, sentence, buttons, focus) => {
    s.decide = answer;
    const view = await shows(halted(failed()));
    open(RETRY);
    send();
    await waitFor(() => expect(dialog().textContent).toContain(sentence));
    const atField = sentence === "That password isn't right.";
    expect(fieldError()).toBe(atField ? sentence : null);
    expect(alerts()).toEqual(atField ? [] : [sentence]);
    await waitFor(() => expect(footer()).toEqual(buttons));
    await waitFor(() => {
      const target = {
        field,
        alert: () => dialog().querySelector('[data-slot="alert"]'),
        Close: keep,
        "Keep it stopped": keep,
      }[focus as "field"];
      expect(document.activeElement).toBe(target());
    });
    expect(field().value.length).toBe(0);
    expect(kept(view.client)).toBe(false);
    expect(s.sent).toHaveLength(1);

    fireEvent.click(keep());
    await closed();
    expect(kept(view.client)).toBe(false);
    await waitFor(() => expect(view.client.getMutationCache().getAll()).toHaveLength(0));
  });

  it("reads the page again where it has moved on", async () => {
    s.decide = problem(409, "rollout_moved_on");
    await shows(halted(failed()));
    open(RETRY);
    const before = reads(s);
    send();
    await waitFor(() => expect(reads(s)).toBeGreaterThan(before));
  });

  it("can be tried again after a wrong password", async () => {
    s.decide = WRONG_PASSWORD;
    await shows(halted(failed()));
    open(RETRY);
    send();
    await waitFor(() => expect(fieldError()).toBeTruthy());
    s.decide = NO_CONTENT;
    send();
    await closed();
    expect(s.sent).toHaveLength(2);
  });
});

describe("when it is refused after a try that got no answer", () => {
  const CHECK = "Your earlier try may have worked. Close this and check the page.";
  const dropped = () => Promise.reject<Response>(new TypeError("Failed to fetch"));
  const REFUSED: [string, () => Response, string][] = [
    [
      "an update that moved on",
      problem(409, "rollout_moved_on"),
      `This update has moved on. ${CHECK}`,
    ],
    [
      "a held server",
      problem(503, "updating"),
      `TierPlan is being updated, so this can't be done now. ${CHECK}`,
    ],
    ["a lost permission", problem(403), `You don't have permission to do this. ${CHECK}`],
    [
      "an error",
      problem(500),
      `TierPlan couldn't do that now. ${CHECK} The server log has the error.`,
    ],
  ];

  async function unanswered() {
    s.decide = dropped;
    await shows(halted(failed()));
    open(RETRY);
    send();
    await waitFor(() => expect(alerts()[0]).toContain("TierPlan didn't answer."));
  }

  it.each(REFUSED)("does not say of %s that nothing was changed", async (_, answer, sentence) => {
    await unanswered();
    s.decide = answer;
    send();
    await waitFor(() => expect(alerts()).toEqual([sentence]));
  });

  it.each(REFUSED)("nor of %s once the dialog was opened again", async (_, answer, sentence) => {
    await unanswered();
    fireEvent.click(keep());
    await closed();
    open(SKIP);
    // A wrong password on the way changes nothing about it.
    s.decide = WRONG_PASSWORD;
    send();
    await waitFor(() => expect(fieldError()).toBeTruthy());
    s.decide = answer;
    send();
    await waitFor(() => expect(alerts()).toEqual([sentence]));
  });

  it("says so again once a later try was done", async () => {
    await unanswered();
    s.decide = NO_CONTENT;
    send();
    await closed();
    s.decide = problem(500);
    open(RETRY);
    send();
    await waitFor(() =>
      expect(alerts()).toEqual([
        "TierPlan couldn't do that. Nothing was changed. The server log has the error.",
      ]),
    );
  });
});

describe("closing without sending", () => {
  it.each([
    ["Keep it stopped", () => fireEvent.click(keep())],
    ["Escape", () => fireEvent.keyDown(dialog(), { key: "Escape" })],
  ])("by %s puts the focus back and forgets the password", async (_, close) => {
    const view = await shows(halted(failed()));
    for (const name of [RETRY, SKIP, END]) {
      open(name);
      type();
      close();
      await closed();
      await waitFor(() => expect(document.activeElement).toBe(opener(name)));
      open(name);
      expect(field().value.length).toBe(0);
      close();
      await closed();
    }
    expect(kept(view.client)).toBe(false);
    expect(s.sent).toEqual([]);
  });
});
