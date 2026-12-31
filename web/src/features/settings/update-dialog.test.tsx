// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { releasesQuery } from "@/api/releases";
import type { RolloutPlan } from "@/api/rollout";
import {
  type ReadinessInfo,
  readinessQuery,
  type SelfUpdateInfo,
  selfUpdateQuery,
} from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import { stageOf } from "@/features/settings/update-dialog";
import { UpdateReadiness } from "@/features/settings/update-readiness";
import "@/i18n";
import { formatAbsolute } from "@/lib/format";
import { resetUpdatingForTests } from "@/lib/updating";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { settled } from "@/test-settle";

// The update dialog: what will happen, what is lost if it goes wrong and the checks (SELF-03,
// SELF-09; D-09, D-42, D-46; the UI spec's screen 2). Its sentences are written out in full.

const ADMIN = makeMe({ instanceAdmin: true });
const CHECKED_AT = "2026-12-27T08:00:00Z";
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
  lastCheckAt: CHECKED_AT,
  lastOkAt: CHECKED_AT,
};
const IDLE: SelfUpdateInfo = { button: "show", inProgress: null, download: null, last: null };
const UPDATING: SelfUpdateInfo = {
  ...IDLE,
  button: "hidden",
  inProgress: {
    updateId: "up-1",
    from: "v0.5.0",
    to: "v0.5.1",
    startedAt: CHECKED_AT,
    startedBy: "ian",
  },
};

type Check = ReadinessInfo["checks"][number];
type Id = "socket" | "space" | "idle" | "verified" | "pulled";

const passed = (id: Id): Check => ({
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
});
const IMAGE = `ghcr.io/ianglennon/tierplan:0.5.1@sha256:${"a1".repeat(32)}`;
const PULL = `docker pull ${IMAGE}`;
const CHECKS: Record<Id, Partial<Check>> = {
  socket: { state: "failed", reason: "socket_denied" },
  space: { state: "failed", reason: "not_enough_space", free: 1, needed: 4096, dir: "/data" },
  idle: { state: "failed", reason: "busy", busy: [{ kind: "job", count: 2 }] },
  verified: { state: "failed", reason: "not_verified" },
  pulled: { state: "failed", reason: "not_pulled", command: PULL },
};
const failed = (id: Id): Check => ({ ...passed(id), ...CHECKS[id] });
const unknown = (id: Id): Check => ({ ...passed(id), state: "unknown", reason: "unreadable" });
const IDS: Id[] = ["socket", "space", "idle", "verified", "pulled"];
const checks = (...other: Check[]) => IDS.map((id) => other.find((c) => c.id === id) ?? passed(id));

const READY: ReadinessInfo = {
  capability: "yes",
  target: { version: "v0.5.1", skipped: false, image: IMAGE, rolledBack: null },
  noTarget: "",
  checks: checks(),
  confirmation: "confirm-v0.5.1",
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
};
const NEWER: ReadinessInfo = {
  ...READY,
  target: {
    version: "v0.5.2",
    skipped: false,
    image: IMAGE.replace("0.5.1", "0.5.2"),
    rolledBack: null,
  },
  confirmation: "confirm-v0.5.2",
};
const NOTHING: ReadinessInfo = {
  ...READY,
  target: null,
  noTarget: "up_to_date",
  confirmation: "",
};

const PLAN: RolloutPlan = {
  environments: [
    {
      id: "env-1",
      name: "Alpha",
      servesTierplan: false,
      proxyNodes: 1,
      vip: false,
      vipSingleNode: false,
      agentNodes: 1,
    },
  ],
  skipped: [],
  manual: [],
};
const PLAN_PATH = "/api/settings/self-update/rollout/plan";

const note = (version: string) => ({
  version,
  body: `Words of ${version}.`,
  truncated: false,
  missing: false,
});

let releases: typeof RELEASES;
let stateAnswer: () => Response | Promise<Response>;
let readinessAnswer: () => Response | Promise<Response>;
let planAnswer: () => Response | Promise<Response>;
let calls: { method: string; path: string }[];

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });
const held = () =>
  Response.json(
    { status: 503, type: "updating" },
    {
      status: 503,
      headers: { "Content-Type": "application/problem+json", "X-TierPlan-Updating": "1" },
    },
  );

beforeEach(() => {
  releases = RELEASES;
  stateAnswer = answer(IDLE);
  readinessAnswer = answer(READY);
  planAnswer = answer(PLAN);
  calls = [];
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path });
      if (path === "/api/me") return Response.json(ADMIN);
      if (path === "/api/settings/releases") return Response.json(releases);
      if (path === "/api/settings/releases/notes") {
        return Response.json({
          releases: [note(releases.offer.version)],
          olderOmitted: false,
        });
      }
      if (path === "/api/settings/self-update") return stateAnswer();
      if (path === "/api/settings/update-readiness") return readinessAnswer();
      if (path === PLAN_PATH) return planAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  resetUpdatingForTests();
});

function renderPage(section?: React.ReactNode) {
  return render(
    <QueryClientProvider client={queryClient}>
      <TestRouter>
        <TooltipProvider>
          <TierPlanUpdates />
          {section}
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const updateButton = () => screen.findByRole("button", { name: "Update to v0.5.1" });
const dialog = () => screen.getByRole("dialog");
const closed = () => waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
const heading = () => screen.getByRole("heading", { name: "TierPlan updates" });
const readinessReads = () =>
  calls.filter((c) => c.path === "/api/settings/update-readiness").length;
const idle = () => act(() => settled(queryClient));

async function press() {
  const button = await updateButton();
  act(() => button.focus());
  fireEvent.click(button);
  await screen.findByRole("dialog");
}

async function open(section?: React.ReactNode) {
  renderPage(section);
  await press();
  await idle();
}

const reread = () => act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));

const footer = () =>
  Array.from(dialog().querySelectorAll('[data-slot="dialog-footer"] button'), (b) => b.textContent);
const title = () => dialog().querySelector('[data-slot="dialog-title"]')?.textContent;
const subheadings = () =>
  within(dialog())
    .queryAllByRole("heading", { level: 3 })
    .map((h) => h.textContent);
const facts = () =>
  Array.from(dialog().querySelectorAll("dt"), (dt) => [
    dt.textContent,
    dt.nextElementSibling?.textContent,
  ]);
// The list of the checks that did not pass, by the sentence of each.
const listed = () =>
  Array.from(
    dialog().querySelectorAll('[data-slot="update-checks"] > ul > li'),
    (li) => li.querySelector("p")?.textContent,
  );
const alerts = () =>
  within(dialog())
    .queryAllByRole("alert")
    .map((a) => a.textContent);
const passwordField = () => dialog().querySelector('input[autocomplete="current-password"]');
const inDialog = (text: string) => within(dialog()).queryByText(text);
const planReads = () => calls.filter((c) => c.path === PLAN_PATH).length;
const restBlock = () => dialog().querySelector<HTMLElement>('[data-slot="update-rest"]');

const NOTHING_TO = "There's nothing to update to now.";
const UNREAD =
  "Docker didn't answer, so TierPlan couldn't read how it's installed. Choose Check again.";
const RUNNING = "An update is already running.";
const NOT_CHECKED = "Couldn't check whether TierPlan is ready.";
const NOT_ONE_CLICK = "This install can't be updated in one click. See How TierPlan was installed.";
const CHANGED =
  "The release on offer changed while this window was open. Nothing was started. Check the new version, then try again.";
const BULLETS = [
  "TierPlan saves a copy of its database, then restarts on v0.5.1. It's away for about a minute.",
  "Your stacks and containers keep running.",
  "Open shells and log views end. Agents reconnect by themselves, which can take another minute.",
  "Changes are paused until TierPlan itself is updated. That includes signing in, scripts, webhooks and scheduled work.",
];
const IF_WRONG = [
  "If v0.5.1 doesn't start and pass its checks, TierPlan goes back to v0.5.0, with your data as it was just before the update.",
  "No change is accepted meanwhile, so going back loses none. It can lose the record of something you only viewed meanwhile, such as the audit entry of an opened log. Refused requests aren't kept: send a webhook or script again if you need it. A scheduled task that falls due meanwhile may wait until its next time.",
];
const ONE_WAY = [
  "Once v0.5.1 has passed its checks, there's no one-click way back.",
  "Don't remove or prune containers on this host until the update is done. The old TierPlan container is the way back.",
];

describe("the body of the dialog", () => {
  it("has versions, notes, what else is updated, what happens, the warnings and the checks", async () => {
    await open();
    await within(dialog()).findByText("Words of v0.5.1.");
    expect(title()).toBe("Update TierPlan to v0.5.1");
    expect(facts()).toEqual([
      ["Running now", "v0.5.0"],
      ["New version", "v0.5.1"],
      ["Image", IMAGE],
    ]);
    expect(subheadings()).toEqual([
      "Release notes for v0.5.1",
      "What else gets updated",
      "What happens",
      "If it goes wrong",
      "Before it starts",
    ]);
    const body = dialog().textContent ?? "";
    const order = [
      "Running now",
      "Words of v0.5.1.",
      "Agents on 1 node",
      BULLETS[0],
      IF_WRONG[0],
      ONE_WAY[0],
      "All checks passed.",
    ].map((text) => body.indexOf(text as string));
    expect(order.every((at) => at >= 0)).toBe(true);
    expect(order).toEqual([...order].sort((a, b) => a - b));
  });

  it("says what happens, what if it goes wrong and that there is no way back", async () => {
    await open();
    const list = within(dialog()).getByText(BULLETS[0] as string).parentElement as HTMLElement;
    expect(Array.from(list.children, (li) => li.textContent)).toEqual(BULLETS);
    expect(list.tagName).toBe("UL");
    for (const text of IF_WRONG) expect(within(dialog()).getByText(text).tagName).toBe("P");
    const box = within(dialog()).getByText(ONE_WAY[0] as string).parentElement as HTMLElement;
    expect(Array.from(box.children, (p) => p.textContent)).toEqual(ONE_WAY);
    // A warning that is always there, not an alert.
    expect(box.closest('[role="alert"]')).toBeNull();
  });

  it("wraps the image reference, scrolls in its middle and keeps header and footer", async () => {
    await open();
    const image = within(dialog()).getByText(IMAGE);
    for (const name of ["break-all", "font-mono"]) {
      expect(image.className.split(" ")).toContain(name);
    }
    const middle = image.closest('[data-slot="update-body"]') as HTMLElement;
    for (const name of ["min-h-0", "overflow-y-auto"]) {
      expect(middle.className.split(" ")).toContain(name);
    }
    expect(middle.querySelector('[data-slot="dialog-footer"]')).toBeNull();
    for (const name of ["flex", "flex-col", "max-h-[calc(100svh-2rem)]", "sm:max-w-lg"]) {
      expect(dialog().className.split(" ")).toContain(name);
    }
    expect(within(dialog()).queryByRole("button", { name: "Close" })).toBeNull();
  });

  it("gives the notes a lower region and no separator", async () => {
    await open();
    const notes = await within(dialog()).findByRole("region", {
      name: "Release notes for v0.5.1",
    });
    expect(notes.className.split(" ")).toContain("max-h-48");
    expect(notes.className.split(" ")).not.toContain("max-h-96");
    expect(
      dialog().querySelector('[data-slot="release-notes"] [data-slot="separator"]'),
    ).toBeNull();
  });

  it("says when and why the offered version was rolled back before", async () => {
    const at = "2026-12-20T10:00:00Z";
    readinessAnswer = answer({
      ...READY,
      target: { ...READY.target, rolledBack: { at, reason: "unhealthy" } },
    });
    await open();
    const box = within(dialog()).getByText(/was tried before/);
    expect(box.textContent).toBe(
      `v0.5.1 was tried before, on ${formatAbsolute(at)}, and TierPlan went back. ` +
        "The new version didn't pass its health check. You can try again. " +
        "If it fails again, TierPlan goes back in the same way.",
    );
    // It stands first.
    const body = dialog().textContent ?? "";
    expect(body.indexOf("was tried before")).toBeLessThan(body.indexOf("Running now"));
  });

  it.each([
    { shape: "swarm_stack", sentence: "Swarm couldn't start a task with the new version." },
    { shape: "swarm_service", sentence: "Swarm couldn't start a task with the new version." },
    { shape: "compose", sentence: "Docker couldn't start the new container." },
    { shape: "docker_run", sentence: "Docker couldn't start the new container." },
  ])("words the reason of that rollback for $shape", async ({ shape, sentence }) => {
    const at = "2026-12-20T10:00:00Z";
    readinessAnswer = answer({
      ...READY,
      shape,
      target: { ...READY.target, rolledBack: { at, reason: "start_failed" } },
    });
    await open();
    expect(within(dialog()).getByText(/was tried before/).textContent).toContain(` ${sentence} `);
  });

  it("has no such box for a version that was never rolled back", async () => {
    await open();
    expect(within(dialog()).queryByText(/was tried before/)).toBeNull();
  });
});

describe("the stages", () => {
  it("1: skeletons stand for the checks while readiness loads, with no main button", async () => {
    readinessAnswer = () => new Promise<Response>(() => {});
    renderPage();
    await press();
    expect(inDialog("Checking readiness…")).not.toBeNull();
    const busy = dialog().querySelector(
      '[data-slot="update-checks"] [aria-busy="true"]',
    ) as HTMLElement;
    expect(busy.querySelectorAll('[data-slot="skeleton"].h-5')).toHaveLength(3);
    expect(footer()).toEqual(["Close"]);
    expect(passwordField()).toBeNull();
    expect(subheadings()).toContain("Before it starts");
  });

  it("1: does not draw an answer read before the dialog was opened", async () => {
    renderPage(<UpdateReadiness />);
    await screen.findByText("Ready to update to v0.5.1.");
    readinessAnswer = () => new Promise<Response>(() => {});
    await press();
    expect(inDialog("Checking readiness…")).not.toBeNull();
    expect(inDialog("All checks passed.")).toBeNull();
    expect(footer()).toEqual(["Close"]);
  });

  it("2: a failed read shows its alert and Check again, and no password", async () => {
    readinessAnswer = answer({ status: 500 }, 500);
    await open();
    expect(alerts()).toEqual([NOT_CHECKED]);
    expect(footer()).toEqual(["Close", "Check again"]);
    expect(passwordField()).toBeNull();
    expect(inDialog("All checks passed.")).toBeNull();
  });

  it("2: Check again reads again and keeps the focus while it does", async () => {
    readinessAnswer = answer({ status: 500 }, 500);
    await open();
    const again = within(dialog()).getByRole("button", { name: "Check again" });
    act(() => again.focus());
    let release = (_: Response) => {};
    readinessAnswer = () =>
      new Promise<Response>((resolve) => {
        release = resolve;
      });
    const before = readinessReads();
    fireEvent.click(again);
    fireEvent.click(again);
    await waitFor(() => expect(again.getAttribute("aria-disabled")).toBe("true"));
    expect(readinessReads()).toBe(before + 1);
    expect(alerts()).toEqual([NOT_CHECKED]);
    expect(document.activeElement).toBe(again);
    await act(async () => release(Response.json({ status: 500 }, { status: 500 })));
    await idle();
    expect(document.activeElement).toBe(again);
  });

  it("3: with nothing offered any more it says so and offers only Close", async () => {
    readinessAnswer = answer(NOTHING);
    await open();
    expect(inDialog(NOTHING_TO)).not.toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(subheadings()).toEqual([]);
    expect(facts()).toEqual([]);
  });

  it("4: an update that runs by now is told", async () => {
    await open();
    stateAnswer = answer(UPDATING);
    await act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
    await screen.findByText(RUNNING);
    expect(footer()).toEqual(["Close"]);
    expect(passwordField()).toBeNull();
  });

  it("4: a readiness read refused for an update is the paused state, not a failed read", async () => {
    readinessAnswer = held;
    await open(<UpdateReadiness />);
    expect(inDialog(RUNNING)).not.toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(screen.queryByText(NOT_CHECKED)).toBeNull();
    expect(
      screen.queryByText("Couldn't load the readiness checks. Choose Check again."),
    ).toBeNull();
  });

  it.each([
    ["the socket check failed", { checks: checks(failed("socket")) }, false],
    ["the socket check could not be made", { checks: checks(unknown("socket")) }, false],
    ["the release is not verified", { checks: checks(failed("verified")) }, false],
    ["the capability is no", { capability: "no" }, true],
    [
      "the capability is no and the release is not on the host",
      { capability: "no", checks: checks(failed("pulled")) },
      true,
    ],
  ] as const)("7: %s", async (_name, over, sentence) => {
    readinessAnswer = answer({ ...READY, ...over });
    await open();
    expect(inDialog(NOT_ONE_CLICK) !== null).toBe(sentence);
    expect(footer()).toEqual(["Close"]);
    expect(passwordField()).toBeNull();
  });

  // C-WR-03: what is not known of the install is not told as what the install cannot do.
  it.each([
    ["the socket check could not be made", checks(unknown("socket"))],
    ["every check passed", checks()],
  ])("7: says that Docker didn't answer when %s", async (_name, made) => {
    readinessAnswer = answer({ ...READY, capability: "unknown", checks: made });
    await open();
    expect(inDialog(NOT_ONE_CLICK)).toBeNull();
    expect(inDialog(UNREAD)).not.toBeNull();
    expect(passwordField()).toBeNull();
    // There is one way to ask again, in the list of the checks or else in the footer.
    const again = within(dialog()).getAllByRole("button", { name: "Check again" });
    expect(again).toHaveLength(1);
    readinessAnswer = answer(READY);
    fireEvent.click(again[0] as HTMLElement);
    await idle();
    expect(inDialog(UNREAD)).toBeNull();
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
  });

  it("7: leaves a socket that is refused to its own check", async () => {
    readinessAnswer = answer({ ...READY, capability: "unknown", checks: checks(failed("socket")) });
    await open();
    expect(inDialog(NOT_ONE_CLICK)).toBeNull();
    expect(inDialog(UNREAD)).toBeNull();
    expect(footer()).toEqual(["Close"]);
  });

  it("9: another check that did not pass leaves only Close", async () => {
    readinessAnswer = answer({ ...READY, checks: checks(failed("idle")) });
    await open();
    expect(footer()).toEqual(["Close"]);
    expect(passwordField()).toBeNull();
  });

  it("8: a missing image is offered for download, and is not listed as a check", async () => {
    readinessAnswer = answer({ ...READY, checks: checks(failed("pulled")) });
    await open();
    expect(listed()).toEqual([]);
    expect(inDialog("All checks passed.")).toBeNull();
    expect(inDialog(PULL)).toBeNull();
    expect(dialog().textContent).not.toContain("Choose Update to");
    expect(footer()).toEqual(["Keep v0.5.0", "Download v0.5.1"]);
    expect(passwordField()).toBeNull();
  });

  it("6: a download that runs has its own row", async () => {
    stateAnswer = answer({
      ...IDLE,
      download: { jobId: "job-1", version: "v0.5.1", state: "running" },
    });
    readinessAnswer = answer({ ...READY, checks: checks(failed("pulled")) });
    await open();
    expect(listed()).toEqual([]);
    expect(footer()).toEqual(["Close", "Cancel download"]);
    expect(passwordField()).toBeNull();
  });
});

const LIST_LOADING = "Working out what else gets updated… This can take up to 30 seconds.";
const LIST_FAILED = "Couldn't work out what else gets updated. Choose Check again.";

describe("the list of what else gets updated", () => {
  const never = () => new Promise<Response>(() => {});

  it("9a: while it loads there is no password and no Update now", async () => {
    planAnswer = never;
    renderPage();
    await press();
    await within(dialog()).findByText("All checks passed.");
    expect(within(restBlock() as HTMLElement).getByText(LIST_LOADING)).toBeTruthy();
    expect(footer()).toEqual(["Keep v0.5.0"]);
    expect(passwordField()).toBeNull();
  });

  it("9b: when it failed there is its alert, and no password and no Update now", async () => {
    planAnswer = answer({ status: 500 }, 500);
    await open();
    expect(alerts()).toEqual([LIST_FAILED]);
    expect(restBlock()?.contains(within(dialog()).getByRole("alert"))).toBe(true);
    expect(inDialog("All checks passed.")).not.toBeNull();
    expect(footer()).toEqual(["Keep v0.5.0"]);
    expect(passwordField()).toBeNull();
  });

  it("9b: a later read that succeeds brings Update now", async () => {
    planAnswer = answer({ status: 500 }, 500);
    await open();
    planAnswer = answer(PLAN);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Check again" }));
    await idle();
    expect(alerts()).toEqual([]);
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
  });

  it("is read once when the dialog opens, and not again when another read of the dialog's is", async () => {
    await open();
    expect(planReads()).toBe(1);
    await reread();
    await act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
    expect(planReads()).toBe(1);
  });

  it.each([
    ["another version", NEWER],
    ["the same version under another digest", { ...READY, confirmation: "confirm-other" }],
  ])("is read again for %s, and nothing is offered until it is there", async (_name, next) => {
    await open();
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    let release = (_: Response) => {};
    planAnswer = () =>
      new Promise<Response>((resolve) => {
        release = resolve;
      });
    readinessAnswer = answer(next);
    await reread();
    await waitFor(() => expect(planReads()).toBe(2));
    expect(within(restBlock() as HTMLElement).getByText(LIST_LOADING)).toBeTruthy();
    expect(passwordField()).toBeNull();
    expect(footer()).not.toContain("Update now");
    await act(async () => release(Response.json(PLAN)));
    await idle();
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    expect(planReads()).toBe(2);
  });

  it.each([
    ["while readiness loads", () => (readinessAnswer = never), true],
    [
      "while a download is offered",
      () => (readinessAnswer = answer({ ...READY, checks: checks(failed("pulled")) })),
      true,
    ],
    [
      "while a check blocks",
      () => (readinessAnswer = answer({ ...READY, checks: checks(failed("idle")) })),
      true,
    ],
    ["not when readiness failed", () => (readinessAnswer = answer({}, 500)), false],
    ["not when nothing is offered", () => (readinessAnswer = answer(NOTHING)), false],
    ["not while an update runs", () => (readinessAnswer = held), false],
    [
      "not where one click can't update",
      () => (readinessAnswer = answer({ ...READY, capability: "no" })),
      false,
    ],
  ])("is drawn %s", async (_name, given, drawn) => {
    given();
    renderPage();
    await press();
    await within(dialog()).findByRole("heading", { name: /^Update TierPlan to/ });
    await waitFor(() => expect(restBlock() !== null).toBe(drawn));
  });
});

describe("while an update is stopped", () => {
  const stopped = (over: object = {}): SelfUpdateInfo => ({
    ...IDLE,
    progress: { state: "halted", hasRows: true, to: "v0.5.0", ...over },
  });
  const SAYS = [
    "The update to v0.5.0 stopped and is waiting for you.",
    "Starting this one closes it. What it didn't update is listed below.",
    "If v0.5.1 doesn't work, the stopped update is back and waits for you again.",
  ];

  it("says that starting closes it, first in the body, and still offers the start", async () => {
    stateAnswer = answer(stopped());
    await open();
    const box = within(dialog()).getByText(SAYS[0] as string).parentElement as HTMLElement;
    expect(Array.from(box.querySelectorAll("p"), (p) => p.textContent)).toEqual(SAYS);
    expect(box.closest('[role="alert"]')).toBeNull();
    const body = dialog().querySelector('[data-slot="update-body"]')?.textContent ?? "";
    expect(body.startsWith(SAYS[0] as string)).toBe(true);
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
  });

  it("links to the progress page, and the link closes the dialog", async () => {
    stateAnswer = answer(stopped());
    await open();
    const link = within(dialog()).getByRole("link", { name: "View the stopped update" });
    expect(link.getAttribute("href")).toBe("/settings/about/update-progress#update-progress");
    fireEvent.click(link);
    await closed();
  });

  it.each([
    ["without a rollout on record", IDLE],
    ["after one that is done", stopped({ state: "done" })],
    ["after one that was ended", stopped({ state: "ended" })],
    ["with a word the page lacks", stopped({ state: "a_new_state" })],
  ])("is not said %s", async (_name, state) => {
    stateAnswer = answer(state);
    await open();
    expect(within(dialog()).queryByText(/stopped and is waiting/)).toBeNull();
  });
});

describe("the checks", () => {
  it("are one line when all five passed", async () => {
    await open();
    expect(inDialog("All checks passed.")).not.toBeNull();
    expect(listed()).toEqual([]);
    expect(within(dialog()).queryByRole("button", { name: "Check again" })).toBeNull();
  });

  it("are otherwise the ones that did not pass, failed first", async () => {
    readinessAnswer = answer({ ...READY, checks: checks(unknown("socket"), failed("idle")) });
    await open();
    expect(listed()).toEqual([
      "Failed: Something is in progress.",
      "Not checked: TierPlan couldn't check the Docker socket.",
    ]);
    expect(inDialog("All checks passed.")).toBeNull();
    expect(within(dialog()).getByRole("button", { name: "Check again" }).dataset.variant).toBe(
      "ghost",
    );
  });

  it("Check again reads them again, says so and keeps the dialog's focus", async () => {
    readinessAnswer = answer({ ...READY, checks: checks(failed("idle")) });
    await open();
    const again = within(dialog()).getByRole("button", { name: "Check again" });
    act(() => again.focus());
    const before = readinessReads();
    readinessAnswer = answer({ ...READY, checks: checks(failed("space")) });
    fireEvent.click(again);
    await idle();
    expect(readinessReads()).toBe(before + 1);
    expect(listed()).toEqual(["Failed: There isn't enough free space for a snapshot."]);
    expect(document.activeElement).toBe(again);
    expect(dialog().querySelector('[role="status"][aria-live="polite"]')?.textContent).toContain(
      "Readiness checked.",
    );
  });
});

describe("the offer under the person's hands", () => {
  it("opening reads readiness again and sends nothing but GETs", async () => {
    renderPage(<UpdateReadiness />);
    await screen.findByText("Ready to update to v0.5.1.");
    await idle();
    const before = readinessReads();
    await press();
    await idle();
    expect(readinessReads()).toBe(before + 1);
    expect(calls.filter((c) => c.method !== "GET")).toEqual([]);
  });

  it("swaps title, facts and notes and says so when another version is offered", async () => {
    await open();
    expect(alerts()).toEqual([]);
    readinessAnswer = answer(NEWER);
    releases = { ...RELEASES, offer: { version: "v0.5.2" } };
    await reread();
    await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
    await within(dialog()).findByText("Words of v0.5.2.");
    expect(alerts()).toEqual([CHANGED]);
    expect(title()).toBe("Update TierPlan to v0.5.2");
    expect(facts()[1]).toEqual(["New version", "v0.5.2"]);
    expect(within(dialog()).getByText(/goes back to v0\.5\.0/).textContent).toContain("If v0.5.2");
    expect(calls.filter((c) => c.method !== "GET")).toEqual([]);
  });

  it("says so when the first read names another version than the button did", async () => {
    readinessAnswer = answer(NEWER);
    await open();
    expect(alerts()).toEqual([CHANGED]);
    expect(title()).toBe("Update TierPlan to v0.5.2");
  });
});

// What differs by how TierPlan was installed. Each pair of words has its own test beside the component.
describe("the install the dialog is about", () => {
  const GENERAL = "Don't remove or prune anything on this host until the update is done.";
  const MEANWHILE = {
    docker_run: ONE_WAY[1] as string,
    compose:
      "Don't run docker compose for this project until the update is done. docker compose up can delete the old TierPlan container, and then there's no way back. Don't remove or prune containers either.",
    swarm_stack:
      "Until the update is done, don't deploy this stack, change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
    swarm_service:
      "Until the update is done, don't change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
  };
  const OLDER_STACK =
    "Your file, as last applied, will then name an older TierPlan, and your next stack deploy could start it. After the update, change the tag on its image line to 0.5, remove any digest after it, and deploy. About shows the line and the command.";
  const STAYS_COMPOSE =
    "Your file named 0.5 when it was last applied, so it stays right. The next docker compose up -d restarts TierPlan once more, on v0.5.1.";
  const older = { state: "older", tag: "0.5" };

  const box = () =>
    Array.from(
      within(dialog()).getByText(ONE_WAY[0] as string).parentElement?.children ?? [],
      (p) => p.textContent,
    );
  const fileHeading = () => within(dialog()).queryByRole("heading", { name: /^Afterwards/ });
  const fileText = () => fileHeading()?.nextElementSibling?.textContent ?? null;
  const status = () => dialog().querySelector('[role="status"][aria-live="polite"]')?.textContent;

  it.each(Object.entries(MEANWHILE))("says what not to run of %s", async (shape, text) => {
    readinessAnswer = answer({ ...READY, shape });
    await open();
    expect(box()).toEqual([ONE_WAY[0], text]);
  });

  it("says the general thing of a shape the page does not have", async () => {
    readinessAnswer = answer({ ...READY, shape: "podman_quadlet", fileAfter: older });
    await open();
    expect(box()).toEqual([ONE_WAY[0], GENERAL]);
    expect(fileHeading()).toBeNull();
  });

  it("says the general thing and nothing of a file while readiness loads", async () => {
    readinessAnswer = () => new Promise<Response>(() => {});
    renderPage();
    await press();
    await within(dialog()).findByText("Words of v0.5.1.");
    expect(box()).toEqual([ONE_WAY[0], GENERAL]);
    expect(fileHeading()).toBeNull();
  });

  it("says the general thing and nothing of a file when readiness failed", async () => {
    await open();
    readinessAnswer = answer({ ...READY, shape: "compose", fileAfter: older });
    await reread();
    await within(dialog()).findByRole("heading", { name: "Afterwards: your compose file" });
    readinessAnswer = answer({}, 500);
    await reread();
    await within(dialog()).findByText("Couldn't check whether TierPlan is ready.");
    expect(box()).toEqual([ONE_WAY[0], GENERAL]);
    expect(fileHeading()).toBeNull();
  });

  it("stands the file between what goes wrong and the checks", async () => {
    readinessAnswer = answer({ ...READY, shape: "swarm_stack", fileAfter: older });
    await open();
    expect(subheadings()).toEqual([
      "Release notes for v0.5.1",
      "What else gets updated",
      "What happens",
      "If it goes wrong",
      "Afterwards: your stack file",
      "Before it starts",
    ]);
    expect(fileText()).toBe(OLDER_STACK);
  });

  it("follows a new answer without moving the focus or telling anything", async () => {
    readinessAnswer = answer({ ...READY, shape: "swarm_stack", fileAfter: older });
    await open();
    const field = passwordField() as HTMLInputElement;
    act(() => field.focus());
    const said = status();
    readinessAnswer = answer({
      ...READY,
      shape: "compose",
      fileAfter: { state: "stays", tag: "0.5" },
    });
    await reread();
    await within(dialog()).findByText(STAYS_COMPOSE);
    expect(box()).toEqual([ONE_WAY[0], MEANWHILE.compose]);
    expect(document.activeElement).toBe(field);
    expect(status()).toBe(said);
    expect(alerts()).toEqual([]);
  });

  it("scrolls in its middle with the longest words, and keeps header and footer", async () => {
    readinessAnswer = answer({ ...READY, shape: "swarm_stack", fileAfter: older });
    await open();
    const middle = within(dialog())
      .getByText(OLDER_STACK)
      .closest('[data-slot="update-body"]') as HTMLElement;
    for (const name of ["min-h-0", "overflow-y-auto", "wrap-anywhere"]) {
      expect(middle.className.split(" ")).toContain(name);
    }
    expect(middle.contains(passwordField())).toBe(true);
    for (const slot of ["dialog-header", "dialog-footer"]) {
      const part = dialog().querySelector(`[data-slot="${slot}"]`) as HTMLElement;
      expect(part.parentElement).toBe(dialog());
    }
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
  });
});

describe("closing and the focus", () => {
  it("puts the focus on the dialog, so that its title is read", async () => {
    await open();
    expect(document.activeElement).toBe(dialog());
    expect(dialog().getAttribute("aria-labelledby")).toBe(
      dialog().querySelector('[data-slot="dialog-title"]')?.id,
    );
    expect(dialog().textContent).toContain("Read what happens, then start the update.");
  });

  it("goes back to the button", async () => {
    await open();
    fireEvent.click(within(dialog()).getByRole("button", { name: /^(Close|Keep v0\.5\.0)$/ }));
    await closed();
    const button = await updateButton();
    await waitFor(() => expect(document.activeElement).toBe(button));
  });

  it("goes to the heading when the button is gone", async () => {
    await open();
    stateAnswer = answer(UPDATING);
    await act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
    await screen.findByText(RUNNING);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    await closed();
    await waitFor(() => expect(document.activeElement).toBe(heading()));
  });

  it("closes on Escape", async () => {
    await open();
    fireEvent.keyDown(dialog(), { key: "Escape" });
    await closed();
  });

  it("closes on a click outside", async () => {
    await open();
    const overlay = document.querySelector('[data-slot="dialog-overlay"]') as HTMLElement;
    // Radix listens for the pointer from a timer on: ask until it does.
    await waitFor(() => {
      fireEvent.pointerDown(overlay, { button: 0 });
      fireEvent.click(overlay);
      expect(screen.queryByRole("dialog")).toBeNull();
    });
  });
});

describe("stageOf", () => {
  const given = {
    readiness: READY as ReadinessInfo | undefined,
    failed: false,
    held: false,
    state: IDLE as SelfUpdateInfo | undefined,
    list: "ready" as "loading" | "failed" | "ready",
  };
  const downloading: SelfUpdateInfo = {
    ...IDLE,
    download: { jobId: "job-1", version: "v0.5.1", state: "running" },
  };
  const with_ = (...other: Check[]) => ({ ...READY, checks: checks(...other) });

  it.each([
    ["nothing read", { readiness: undefined }, "loading"],
    ["a failed read", { failed: true }, "failed"],
    ["a failed read over an old answer", { failed: true, readiness: NOTHING }, "failed"],
    ["nothing offered", { readiness: NOTHING }, "noTarget"],
    ["nothing offered while an update runs", { readiness: NOTHING, state: UPDATING }, "noTarget"],
    ["an update", { state: UPDATING }, "running"],
    ["a refused read for an update", { readiness: undefined, held: true }, "running"],
    ["a start refused for an update", { refused: "running" }, "running"],
    [
      "a start that is out, whatever the reads say",
      { starting: true, held: true, state: UPDATING },
      "starting",
    ],
    [
      "an update over a download",
      { state: { ...UPDATING, download: downloading.download } },
      "running",
    ],
    ["a download", { state: downloading }, "downloading"],
    [
      "a download over failed checks",
      { state: downloading, readiness: with_(failed("socket")) },
      "downloading",
    ],
    ["the socket", { readiness: with_(failed("socket"), failed("pulled")) }, "unavailable"],
    ["not verified", { readiness: with_(unknown("verified")) }, "unavailable"],
    ["no capability", { readiness: { ...READY, capability: "no" } }, "unavailable"],
    ["a start that closed the way", { refused: "closed" }, "unavailable"],
    ["a missing image", { readiness: with_(failed("pulled")) }, "download"],
    [
      "a missing image and other work",
      { readiness: with_(failed("pulled"), failed("idle")) },
      "download",
    ],
    ["an image that could not be looked for", { readiness: with_(unknown("pulled")) }, "blocked"],
    ["work in progress", { readiness: with_(failed("idle")) }, "blocked"],
    [
      "a check that is missing",
      { readiness: { ...READY, checks: checks().slice(1, 5) } },
      "unavailable",
    ],
    [
      "a check that is missing",
      { readiness: { ...READY, checks: checks().slice(0, 4) } },
      "blocked",
    ],
    ["all passed", {}, "password"],
    ["all passed while the list loads", { list: "loading" }, "listLoading"],
    ["all passed with a list that failed", { list: "failed" }, "listFailed"],
    [
      "work in progress while the list loads",
      { list: "loading", readiness: with_(failed("idle")) },
      "blocked",
    ],
    [
      "a missing image and a list that failed",
      { list: "failed", readiness: with_(failed("pulled")) },
      "download",
    ],
  ] as const)("says of %s", (_name, over, stage) => {
    expect(stageOf({ ...given, ...over } as Parameters<typeof stageOf>[0])).toBe(stage);
  });
});
