// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The update of the proxies, virtual IPs and agents in a real browser (FLEET-02, FLEET-03; D-15, D-32, D-33): the
// progress page in each of its states, what the update dialog says it will cover, the confirmations of a stopped
// update, the bell, the jobs row, About's line and the refused update of agents, each at the width of a phone and of a
// desktop, with names of 255 characters, none of them with a place to break. Then three walks: a server that goes away
// and comes back as another version, the reload that another page is offered, and a stopped update that is tried again.
//
// The browser is given every answer of self-update-answers.ts, so that any state can be shown at will and nothing on
// the server is changed. No test waits for a time to pass: the spec moves the server's state, and page.clock runs the
// page's own waits.
//
// TIERPLAN_E2E_SCREENS names a folder for a picture of every screen at both widths; without it none is taken.

import type { BrowserContext, Locator, Page } from "@playwright/test";

import type { components } from "../../web/src/api/schema";
import { AUTH_STATE, at, BASE_PATH } from "./env";
import { expect, type PageTracker, PHONE, test, trackPage } from "./helpers";
import {
  LONG,
  PASSWORD,
  type Plan,
  plannedEnvironment,
  type Row,
  readiness,
  rolloutWarning,
  rowOf,
  UpdateServer,
} from "./self-update-answers";
import {
  atBothWidths,
  bell,
  button,
  card,
  confirm,
  expectFrame,
  lastUpdate,
  lines,
  open,
  PROBE_EVERY_MS,
  popover,
  pressUpdate,
  screens,
  updateDialog,
  ZOOMED,
} from "./self-update-screens";

type S = components["schemas"];

test.use({ storageState: AUTH_STATE, viewport: PHONE });
// Each test here loads pages many times over and checks two screens after each.
test.describe.configure({ timeout: 180_000 });

const PROGRESS = "/settings/about/update-progress";
// How long without an answer before the line under the status sentence says more (updating-banner.tsx).
const SILENT_AFTER_MS = 5 * 60_000;

const page_ = (page: Page) => page.locator('section[aria-labelledby="update-progress-heading"]');
const heading = (page: Page) =>
  page.getByRole("heading", { level: 2, name: "TierPlan update progress", exact: true });
const box = (page: Page) => page.getByRole("region", { name: "The update stopped", exact: true });
const lostLine = (page: Page) => page.locator('[data-slot="update-lost"]');
const banner = (page: Page) => page.getByTestId("updating-banner");

// Nodes and environments of one name each, as long as the cast's.
const node = (i: number) => `${LONG.node.slice(0, 253)}-${i}`;
const env = (i: number) => ({
  environmentId: `01950000-0000-7000-8000-0000000000f${i}`,
  environment: `${LONG.environment.slice(0, 253)}-${i}`,
});
// The commands the server sends: ready and quoted, long as it writes them.
const rollbackCommand = `docker service update --image ghcr.io/ianglennon/tierplan-ingress:${LONG.from.slice(1)}@sha256:${"0123456789abcdef".repeat(4)} ${LONG.service}`;
const agentCommand = `docker service update --image ghcr.io/ianglennon/tierplan-agent:${LONG.to.slice(1)} ${LONG.service}`;

const proxy = (e: number, more: Partial<Row> = {}) =>
  rowOf(LONG, { kind: "proxy", ...env(e), node: node(1), ...more });
const vip = (e: number, more: Partial<Row> = {}) =>
  rowOf(LONG, { kind: "keepalived", ...env(e), node: node(2), ...more });
const agent = (e: number, n: number, more: Partial<Row> = {}) =>
  rowOf(LONG, { kind: "agent", ...env(e), node: node(n), ...more });

// Every state a row can have but failed, with each note, over three environments of each step.
function underWay(): Row[] {
  return [
    proxy(1, { state: "done" }),
    vip(1, { state: "queued", note: "waiting_standby" }),
    proxy(2, { state: "updating" }),
    proxy(2, { state: "verifying", node: node(3) }),
    proxy(3, { state: "queued", servesTierplan: true }),
    agent(1, 1, { state: "done", scanner: "0.76.2-3" }),
    agent(1, 2, { state: "done" }),
    agent(1, 3, { state: "updating", note: "waiting_reconnect" }),
    agent(2, 1, { state: "updating", note: "rolling_back" }),
    agent(2, 2, { state: "skipped", reason: "offline" }),
    agent(2, 3, { state: "skipped", reason: "auto_off" }),
    agent(3, 1, { state: "manual", reason: "version_window", command: agentCommand }),
    agent(3, 2, { state: "manual", reason: "self_update_off", fromVersion: "" }),
    // A neighbouring version may send words this page lacks (D-47).
    agent(3, 3, { state: "sleeping" }),
    rowOf(LONG, { kind: "tunnel", ...env(3), node: node(4), state: "queued" }),
  ];
}

const onePart = (): Row[] => [
  proxy(1, { state: "failed", reason: "not_ready", rollback: "done" }),
  proxy(2, { state: "queued" }),
  agent(1, 1, { state: "queued" }),
];

const threeParts = (): Row[] => [
  proxy(1, { state: "failed", reason: "not_ready", rollback: "done" }),
  proxy(1, { state: "failed", reason: "not_started", rollback: "unchanged", node: node(3) }),
  vip(2, { state: "failed", reason: "no_standby", rollback: "not_done", command: rollbackCommand }),
  proxy(3, { state: "queued", servesTierplan: true }),
  agent(3, 1, { state: "failed", reason: "a_reason_of_another_version", rollback: "unknown" }),
  agent(2, 1, { state: "done" }),
  agent(1, 1, { state: "skipped", reason: "unreachable" }),
];

const allDone = (): Row[] =>
  [1, 2, 3, 4].flatMap((e) => [
    proxy(e, { state: "done" }),
    agent(e, 1, { state: "done", scanner: "0.76.2-3" }),
  ]);

const someLeft = (): Row[] => [
  proxy(1, { state: "done" }),
  proxy(2, { state: "skipped", reason: "after_failure" }),
  vip(2, { state: "skipped", reason: "removed" }),
  agent(1, 1, { state: "done" }),
  agent(1, 2, { state: "skipped", reason: "busy" }),
  agent(2, 1, { state: "manual", reason: "too_old", command: agentCommand }),
  agent(2, 2, { state: "manual", reason: "not_allowed" }),
];

// The looks of a test at its screens, each at both widths, and with zoomed also on a phone at 200 % zoom.
function looker(page: Page, tracker: PageTracker, server: UpdateServer) {
  const { looked, expectScreen } = screens(server);
  async function both(
    name: string,
    on: Locator[],
    more: {
      buttons?: Locator[];
      code?: boolean;
      of?: Locator;
      zoomed?: boolean;
      arrange?: () => Promise<void>;
    } = {},
  ): Promise<void> {
    const { buttons = [], code = false, of, zoomed, arrange } = more;
    await atBothWidths(
      page,
      name,
      async (at_) => {
        // At 200 % zoom the buttons of the app's top bar are wider than the window on every page, so only what is
        // looked at is held to it there.
        const covering = page.viewportSize()?.width === ZOOMED.width;
        await expectScreen(at_, { page, tracker, on, buttons, code, covering });
        await arrange?.();
      },
      of,
      zoomed,
    );
  }
  return { looked, both };
}

// Time passes on the page until it shows what is waited for.
async function until(page: Page, shown: () => Promise<void>): Promise<void> {
  await expect(async () => {
    await page.clock.runFor(PROBE_EVERY_MS);
    await shown();
  }).toPass();
}

test("the progress page in each state fits a phone and a desktop", async ({ page, tracker }) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  const { looked, both } = looker(page, tracker, server);
  const section = page_(page);

  async function state(
    name: string,
    arrange: () => void,
    says: string[],
    // still holds the page's clock while it is looked at, for a state that a limit of time would end.
    more: {
      buttons?: () => Locator[];
      code?: boolean;
      still?: boolean;
      zoomed?: boolean;
      never?: string;
    } = {},
  ): Promise<void> {
    server.as("swarm_stack");
    server.version = LONG.to;
    arrange();
    await open(page, PROGRESS);
    for (const words of says) await expect(section, name).toContainText(words);
    if (more.never) await expect(section, name).not.toContainText(more.never);
    if (more.still) await page.clock.pauseAt((await page.evaluate(() => Date.now())) + 100);
    await both(name, [section], {
      buttons: more.buttons?.(),
      code: more.code,
      zoomed: more.zoomed,
    });
    if (more.still) await page.clock.resume();
  }

  await state("page-none", () => {}, ["No update progress yet"], {
    buttons: () => [section.getByRole("link", { name: "Go to About" })],
  });
  await state(
    "page-loading",
    () => {
      server.rollout = "never";
    },
    ["Loading the update progress…"],
    // The read gives up after 3 s, and then the page says that it failed.
    { still: true },
  );
  await state(
    "page-first-read-failed",
    () => {
      server.rollout = "fault";
    },
    ["Couldn't load the update progress."],
    { buttons: () => [button(section, "Try again")] },
  );
  await state("page-server-step", () => {
    server.roll("server", [proxy(1), agent(1, 1)]);
    // The old version still answers, and holds every change.
    server.held = true;
    server.version = LONG.from;
  }, [`Updating TierPlan to ${LONG.to}.`, "Proxies and agents wait until this is checked."]);
  await state("page-getting-ready", () => server.roll("running", [proxy(1), vip(1), agent(1, 1)]), [
    `Getting ready to update the rest to ${LONG.to}.`,
  ]);
  await state(
    "page-running",
    // TierPlan's own environment has agents too, which go by name.
    () => server.roll("running", [...underWay(), agent(3, 4, { servesTierplan: true })]),
    [
      `Updating your proxies and agents to ${LONG.to}.`,
      "Waiting for another node to be ready to take the address.",
      "Waiting for it to connect again.",
      `Rolling back to ${LONG.from}.`,
      "Scanner version pinned.",
      "Unknown",
      "other part",
    ],
    { code: true },
  );
  await expect(section.getByText("Serves TierPlan, so it goes last.", { exact: true })).toHaveCount(
    1,
  );
  await state(
    "page-failing",
    () =>
      server.roll("running", [
        proxy(1, { state: "failed", reason: "not_ready", rollback: "done" }),
        ...underWay().slice(2),
      ]),
    ["Something failed. The update stops when the work already under way has finished."],
    { code: true },
  );
  await state(
    "page-stopped-one",
    () => server.roll("halted", onePart()),
    [`The update to ${LONG.to} stopped and is waiting for you.`, "It was rolled back and runs"],
    {
      buttons: () => ["Try again", "Skip and continue", "End the update"].map((n) => stopAction(n)),
    },
  );
  await state(
    "page-stopped-three",
    () => server.roll("halted", threeParts()),
    [
      "The update continues when each failed part has been tried again or skipped.",
      "It wasn't rolled back.",
      "TierPlan has no description for what went wrong.",
    ],
    { code: true, buttons: () => [box(page).getByRole("button", { name: "End the update" })] },
  );
  await state("page-done", () => server.roll("done", allDone(), { endedAt: ENDED }), [
    `Everything was updated to ${LONG.to}.`,
  ]);
  await state(
    "page-done-some-left",
    () => server.roll("done", someLeft(), { endedAt: ENDED }),
    [
      `The update to ${LONG.to} finished. Some parts weren't updated.`,
      "What was skipped after a failure stays on its old version until the next update.",
    ],
    { code: true },
  );
  await state(
    "page-ended",
    () =>
      server.roll("ended", [proxy(1, { state: "skipped", reason: "after_failure" }), proxy(2)], {
        endedAt: ENDED,
        endedBy: LONG.startedBy,
      }),
    [
      `The update to ${LONG.to} was ended before it finished.`,
      `Ended by ${LONG.startedBy}.`,
      "Done, with parts not updated",
      "Not updated",
    ],
    { never: "Queued", zoomed: true },
  );
  await state(
    "page-superseded",
    () => server.roll("superseded", [proxy(1), agent(1, 1)], { endedAt: ENDED }),
    ["was closed because TierPlan moved to another version.", "Not updated"],
    { never: "Queued", zoomed: true },
  );
  await state(
    "page-failed-at-the-server",
    () => server.end("rolledBack"),
    [`The update to ${LONG.to} didn't work.`, "No proxy or agent was changed.", "Not updated"],
    {
      buttons: () => [section.getByRole("link", { name: "View in About" })],
      never: "Queued",
      zoomed: true,
    },
  );

  expect(looked.filter((name) => name.endsWith("-375"))).toHaveLength(14);
  expect(looked).toHaveLength(31);

  function stopAction(name: string): Locator {
    return box(page).getByRole("button", { name: new RegExp(`^${name}`) });
  }
});

const ENDED = new Date(Date.now() - 60_000).toISOString();

test("what gets updated fits the dialog at both widths", async ({ page, tracker }) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  // A dialog that asks before the page is left is answered, so that the next state can be opened.
  page.on("dialog", (dialog) => void dialog.accept());
  const { looked, both } = looker(page, tracker, server);
  const dialog = updateDialog(page, LONG.to);
  const rest = dialog.locator('[data-slot="update-rest"]');
  const keep = `Keep ${LONG.from}`;

  // Proxies in the first environments, agents in the others, so that the count of items is the sum.
  const plan = (proxies: number, agents: number): Plan => ({
    environments: [
      ...Array.from({ length: proxies }, (_, i) =>
        plannedEnvironment(LONG, i, {
          proxyNodes: i + 1,
          agentNodes: 0,
          vip: i < 2,
          vipSingleNode: i === 0,
          servesTierplan: i === proxies - 1,
        }),
      ),
      ...Array.from({ length: agents }, (_, i) =>
        plannedEnvironment(LONG, proxies + i, { proxyNodes: 0, agentNodes: i + 1 }),
      ),
    ],
    skipped: [],
    manual: [],
  });

  async function stage(
    name: string,
    arrange: () => void,
    shows: () => Promise<void>,
    footer: string[],
    more: { code?: boolean; press?: () => Promise<void> } = {},
  ): Promise<void> {
    server.as("swarm_stack");
    arrange();
    await open(page, "/settings/about");
    await pressUpdate(page, LONG.to);
    await more.press?.();
    await shows();
    await expect(dialog.locator("[data-slot=dialog-footer] button"), name).toHaveCount(
      footer.length,
    );
    await expectFrame(dialog, name);
    // The list stands in the middle of the dialog, which scrolls to it for the picture. A refusal
    // has no list.
    const toList = async () => {
      if ((await rest.count()) > 0) await rest.evaluate((el) => el.scrollIntoView());
    };
    await toList();
    await both(name, [dialog], {
      buttons: footer.map((label) => button(dialog, label)),
      code: more.code,
      arrange: toList,
      of: dialog,
    });
  }
  const password = [keep, "Update now"];

  await stage(
    "dialog-list-loading",
    () => {
      server.plan = "never";
    },
    async () => {
      await expect(rest.locator('[aria-busy="true"]')).toBeVisible();
      await expect(
        rest.getByText("Working out what else gets updated… This can take up to 30 seconds."),
      ).toBeVisible();
    },
    [keep],
  );
  await stage(
    "dialog-list-failed",
    () => {
      server.plan = "fault";
    },
    () => expect(rest).toContainText("Couldn't work out what else gets updated."),
    [keep],
  );
  await stage(
    "dialog-6-environments",
    () => {
      server.plan = plan(3, 3);
    },
    async () => {
      await expect(rest).toContainText("Proxies and virtual IPs, one environment at a time");
      await expect(rest).toContainText("Only one node can hold this virtual IP.");
      await expect(rest.getByRole("button", { name: "Show what gets updated" })).toHaveCount(0);
    },
    password,
  );
  await stage(
    "dialog-7-environments",
    () => {
      server.plan = plan(4, 3);
    },
    async () => {
      await expect(rest).toContainText("Proxies and virtual IPs in 4 environments.");
      await expect(rest).toContainText("Agents in 3 environments.");
      await expect(rest.getByRole("button", { name: "Show what gets updated" })).toBeVisible();
    },
    password,
  );
  // And open.
  await rest.getByRole("button", { name: "Show what gets updated" }).click();
  await expect(rest).toContainText("Agents and scanner, up to two environments at a time");
  await expectFrame(dialog, "dialog-7-environments-open");
  await both("dialog-7-environments-open", [dialog], {
    of: dialog,
    buttons: password.map((label) => button(dialog, label)),
    arrange: async () => {
      await rest.evaluate((el) => el.scrollIntoView({ block: "start" }));
    },
  });

  await stage(
    "dialog-nothing-to-update",
    () => {
      server.plan = { environments: [], skipped: [], manual: [] };
    },
    () =>
      expect(rest).toContainText(
        "There are no proxies or agents to update. Only TierPlan itself changes.",
      ),
    password,
  );
  await stage(
    "dialog-skipped-and-manual",
    () => {
      server.plan = {
        environments: plan(1, 0).environments,
        skipped: [
          { environment: env(1).environment, node: node(1), reason: "offline" },
          { environment: env(2).environment, reason: "unreachable" },
          { environment: env(3).environment, reason: "auto_off" },
        ],
        manual: [
          {
            environment: env(1).environment,
            node: node(1),
            reason: "too_old",
            command: agentCommand,
          },
          {
            environment: env(2).environment,
            node: "",
            reason: "version_window",
            command: agentCommand,
          },
          { environment: env(3).environment, node: node(3), reason: "not_allowed" },
        ],
      };
    },
    async () => {
      await expect(rest).toContainText("Skipped");
      await expect(rest).toContainText("Needs a command from you");
      await expect(rest).toContainText(
        "Run each command yourself, after TierPlan itself has been updated.",
      );
    },
    password,
    { code: true },
  );
  await stage(
    "dialog-stopped-warning",
    () => {
      server.roll("halted", onePart(), { from: "v0.4.0", to: LONG.from });
    },
    () =>
      expect(dialog).toContainText(`The update to ${LONG.from} stopped and is waiting for you.`),
    password,
  );
  // The warning is the first thing of the dialog.
  await dialog.getByText("Starting this one closes it.").scrollIntoViewIfNeeded();
  await both("dialog-stopped-warning-box", [dialog], {
    of: dialog,
    arrange: async () => {
      await dialog.locator('[data-slot="update-body"]').evaluate((el) => {
        el.scrollTop = 0;
      });
    },
  });
  await stage(
    "dialog-refusal",
    () => {
      server.start = "refused";
    },
    async () => {
      const alert = dialog.getByRole("alert").filter({ hasText: "The last update is still" });
      await expect(alert).toBeVisible();
      await expect(dialog.getByRole("link", { name: "View update progress" })).toBeVisible();
    },
    ["Close"],
    {
      press: async () => {
        await expect(rest).toContainText("After TierPlan itself");
        await confirm(dialog);
      },
    },
  );

  expect(looked).toHaveLength(20);
});

test("the confirmations of a stopped update and their refusals fit both widths", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  const { looked, both } = looker(page, tracker, server);
  const dialog = page.getByRole("dialog");
  const named = (action: string) =>
    box(page).getByRole("button", { name: new RegExp(`^${action}`) });

  async function confirmation(
    name: string,
    action: string,
    title: string | RegExp,
    main: string,
    refusal?: { decide: UpdateServer["decide"]; says: string; footer: string[] },
  ): Promise<void> {
    server.as("swarm_stack");
    server.version = LONG.to;
    server.roll("halted", onePart());
    await open(page, PROGRESS);
    await named(action).first().click();
    await expect(dialog.getByRole("heading", { level: 2 })).toContainText(title);
    let footer = ["Keep it stopped", main];
    if (refusal) {
      server.decide = refusal.decide;
      await dialog.getByLabel("Your password", { exact: true }).fill(PASSWORD);
      await button(dialog, main).click();
      await expect(dialog, name).toContainText(refusal.says);
      footer = refusal.footer;
    }
    await expect(dialog.locator("[data-slot=dialog-footer] button"), name).toHaveCount(
      footer.length,
    );
    const buttons = footer.map((label) => button(dialog, label));
    await both(name, [dialog], { buttons, of: dialog, zoomed: true });
  }

  await confirmation(
    "confirm-try-again",
    "Try again",
    `Try the proxy in ${env(1).environment} again?`,
    "Try again",
  );
  await confirmation(
    "confirm-skip",
    "Skip and continue",
    "Skip this and continue?",
    "Skip and continue",
  );
  await confirmation(
    "confirm-end",
    "End the update",
    `End the update to ${LONG.to}?`,
    "End the update",
  );
  await confirmation("confirm-wrong-password", "Try again", "Try the proxy", "Try again", {
    decide: "wrong_password",
    says: "That password isn't right.",
    footer: ["Keep it stopped", "Try again"],
  });
  await confirmation("confirm-moved-on", "Skip and continue", "Skip this", "Skip and continue", {
    decide: "moved_on",
    says: "This update has moved on. Nothing was changed.",
    footer: ["Close"],
  });
  await confirmation("confirm-no-answer", "End the update", "End the update", "End the update", {
    decide: "drop",
    says: "TierPlan didn't answer.",
    footer: ["Keep it stopped", "End the update"],
  });

  // The first try may have worked, so the refusal of a second does not say that nothing was changed.
  server.decide = "moved_on";
  await dialog.getByLabel("Your password", { exact: true }).fill(PASSWORD);
  await button(dialog, "End the update").click();
  await expect(dialog).toContainText(
    "This update has moved on. Your earlier try may have worked. Close this and check the page.",
  );
  await both("confirm-moved-on-after-no-answer", [dialog], {
    buttons: [button(dialog, "Close")],
    of: dialog,
    zoomed: true,
  });

  // On a phone at 200 % zoom the title is longer than its part of the window. The keyboard scrolls it to its end, and
  // the buttons keep their place.
  server.roll("halted", onePart());
  await open(page, PROGRESS);
  await page.setViewportSize(ZOOMED);
  await named("Try again").first().click();
  const title = dialog.getByRole("heading", { level: 2 });
  const header = title.locator("..");
  expect(await header.evaluate((el) => el.scrollHeight - el.clientHeight)).toBeGreaterThan(20);
  await page.keyboard.press("Tab");
  await expect(header).toBeFocused();
  await page.keyboard.press("End");
  await expect
    .poll(() => header.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop))
    .toBeLessThanOrEqual(1);
  for (const label of ["Keep it stopped", "Try again"]) {
    await expect(button(dialog, label)).toBeInViewport({ ratio: 0.99 });
  }

  expect(looked).toHaveLength(21);
  expect(server.changes).toEqual([
    "POST /api/settings/self-update/rollout/retry",
    "POST /api/settings/self-update/rollout/skip",
    "POST /api/settings/self-update/rollout/end",
    "POST /api/settings/self-update/rollout/end",
  ]);
});

test("the bell, the jobs row and About's lines fit both widths", async ({ page, tracker }) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  const { looked, both } = looker(page, tracker, server);
  const jobs = page.getByRole("button", { name: /^Jobs/ });
  const stopped = () => {
    server.as("swarm_stack");
    server.version = LONG.to;
    server.roll("halted", threeParts());
  };

  const entries: {
    name: string;
    id: "rollout_stopped" | "rollout_finished" | "rollout_ended";
    facts: Partial<S["WarningRollout"]>;
    says: string;
  }[] = [
    {
      name: "bell-stopped",
      id: "rollout_stopped",
      facts: { count: 1, environments: [env(1).environment] },
      says: `failed in ${env(1).environment} and is waiting for you.`,
    },
    {
      name: "bell-stopped-several",
      id: "rollout_stopped",
      facts: { count: 3, environments: [1, 2, 3].map((e) => env(e).environment) },
      says: "failed in 3 environments and is waiting for you.",
    },
    {
      name: "bell-ended",
      id: "rollout_ended",
      facts: { endedBy: LONG.startedBy },
      says: `Ended by ${LONG.startedBy}.`,
    },
    {
      name: "bell-finished",
      id: "rollout_finished",
      facts: { notUpdated: 0, needsAttention: false },
      says: "TierPlan, its proxies and its agents are up to date.",
    },
    {
      name: "bell-finished-attention",
      id: "rollout_finished",
      facts: { notUpdated: 2, needsAttention: true },
      says: "2 parts weren't updated.",
    },
  ];
  for (const { name, id, facts, says } of entries) {
    stopped();
    server.warnings = [rolloutWarning(LONG, id, facts)];
    await open(page, "/settings/access/teams");
    await bell(page).click();
    const entry = popover(page).locator(`[data-warning="${id}"]`);
    await expect(entry, name).toContainText(says);
    const dismiss = button(entry, "Dismiss the update progress notice");
    await expect(dismiss, name).toHaveCount(id === "rollout_stopped" ? 0 : 1);
    await both(name, [popover(page)], {
      buttons: [
        entry.getByRole("link", { name: "View progress" }),
        ...(id === "rollout_stopped" ? [] : [dismiss]),
      ],
      of: popover(page),
    });
    if (name === "bell-ended") {
      await dismiss.click();
      await expect(entry).toHaveCount(0);
      expect(server.changes.at(-1)).toBe("POST /api/settings/self-update/rollout/dismiss");
    }
  }

  const states: { name: string; says: string; idle: boolean; roll: () => void }[] = [
    {
      name: "jobs-stopped",
      says: "Stopped, waiting for you",
      idle: false,
      roll: () => server.roll("halted", threeParts()),
    },
    {
      name: "jobs-running",
      says: "Updating, 1 of 7 done",
      idle: false,
      roll: () => server.roll("running", threeParts()),
    },
    {
      // Five rows, of which two are the agents of one environment.
      name: "jobs-done-some-left",
      says: "Done, 4 parts not updated",
      idle: true,
      roll: () => server.roll("done", someLeft(), { endedAt: ENDED }),
    },
  ];
  for (const { name, says, idle, roll } of states) {
    server.as("swarm_stack");
    server.version = LONG.to;
    roll();
    await open(page, "/settings/access/teams");
    await jobs.click();
    const row = popover(page)
      .getByRole("listitem")
      .filter({ hasText: `TierPlan update to ${LONG.to}` });
    await expect(row, name).toContainText(says);
    await expect(row, name).toContainText(`by ${LONG.startedBy}`);
    await expect(popover(page).getByText("No jobs running."), name).toHaveCount(idle ? 1 : 0);
    await both(name, [popover(page)], {
      buttons: [row.getByRole("link", { name: "Open the TierPlan update progress" })],
      of: popover(page),
    });
  }

  // About: the line of Last update in two states, and what stands where the button was.
  const link = (scope: Locator) => scope.getByRole("link", { name: "View update progress" });
  server.as("swarm_stack");
  server.end("updated");
  server.roll("halted", threeParts());
  await open(page, "/settings/about#last-update");
  await expect(lastUpdate(page)).toContainText(
    "The update stopped on a proxy or agent. It's waiting for you.",
  );
  await both("about-last-update-stopped", [lastUpdate(page)], {
    buttons: [link(lastUpdate(page))],
    of: lastUpdate(page),
  });
  server.roll("running", underWay());
  server.releases = { ...server.releases, offer: { version: `${LONG.to}.2` } };
  server.readiness = readiness(LONG);
  await open(page, "/settings/about");
  const updates = page.locator("#tierplan-updates");
  await expect(updates).toContainText("TierPlan is still updating proxies and agents.");
  await expect(updates.getByRole("button", { name: /^Update to/ })).toHaveCount(0);
  await expect(lastUpdate(page)).toContainText("Proxies and agents are still updating.");
  await both("about-still-updating", [updates, lastUpdate(page)], {
    buttons: [link(updates), link(lastUpdate(page))],
  });

  expect(looked).toHaveLength(20);
});

test("About and the bell follow an update that ends or stops while About is open", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  const { looked, both } = looker(page, tracker, server);
  const updates = page.locator("#tierplan-updates");
  const update = updates.getByRole("button", { name: /^Update to/ });

  const ends: {
    name: string;
    id: "rollout_stopped" | "rollout_finished";
    title: string;
    line: string;
    roll: () => void;
  }[] = [
    {
      name: "about-over",
      id: "rollout_finished",
      title: `Everything was updated to ${LONG.to}`,
      line: "Proxies and agents were updated too.",
      roll: () => server.roll("done", allDone(), { endedAt: ENDED }),
    },
    {
      name: "about-stopped",
      id: "rollout_stopped",
      title: "The TierPlan update stopped",
      line: "The update stopped on a proxy or agent. It's waiting for you.",
      roll: () => server.roll("halted", onePart()),
    },
  ];
  for (const { name, id, title, line, roll } of ends) {
    server.as("swarm_stack");
    server.end("updated");
    server.warnings = [];
    server.roll("running", underWay());
    server.releases = { ...server.releases, offer: { version: `${LONG.to}.2` } };
    server.readiness = readiness(LONG);
    server.state = { ...server.state, button: "show" };
    await open(page, "/settings/about");
    await expect(updates, name).toContainText("TierPlan is still updating proxies and agents.");
    await expect(update, name).toHaveCount(0);

    roll();
    server.warnings = [rolloutWarning(LONG, id, { count: 1, environments: [env(1).environment] })];
    await until(page, async () => {
      await expect(lastUpdate(page)).toContainText(line, { timeout: 1000 });
      await expect(update).toBeVisible({ timeout: 1000 });
    });
    await expect(updates, name).not.toContainText("TierPlan is still updating");
    await bell(page).click();
    await expect(popover(page).locator(`[data-warning="${id}"]`), name).toContainText(title);
    await page.keyboard.press("Escape");
    await expect(popover(page)).toHaveCount(0);
    await both(name, [updates, lastUpdate(page)], { buttons: [update] });
  }
  expect(looked).toHaveLength(4);
});

// An environment with agents that are behind, which the server under test has none of.
async function withAgents(context: BrowserContext, envId: string): Promise<void> {
  const at_ = "2026-12-20T10:00:00Z";
  const environment: S["EnvironmentBody"] = {
    id: envId,
    name: LONG.environment.slice(0, 64),
    kind: "agent",
    envType: "swarm",
    type: "swarm-manager",
    createdAt: at_,
    enabled: true,
    autoUpdate: false,
    engine: {},
    engineVersion: "29.0.0",
    agentVersion: LONG.from,
    isLocalSocket: false,
    isSelfHost: false,
    lastSeen: at_,
    status: { state: "online" },
    updateAvailable: true,
    addressSpace: null,
    agents: null,
    failingServices: null,
    nodes: null,
  };
  const list: S["EnvironmentListBody"] = { items: [environment] };
  const agents: S["AgentListBody"] = {
    items: [
      {
        id: "01950000-0000-7000-8000-0000000000d1",
        node: LONG.node,
        nodeRole: "manager",
        role: "leader",
        agentVersion: LONG.from,
        status: "active",
        connected: true,
        selfUpdate: true,
        updateAvailable: true,
        blocked: false,
        readOnly: false,
        renewalFailing: false,
        standby: false,
        clockOffsetSeconds: 0,
        updateState: { state: "idle" },
      },
    ],
    manualCleanup: { swarm: "", standalone: "" },
  };
  const api = `${BASE_PATH}/api`;
  // Asked before the answers of UpdateServer, which takes what this leaves.
  await context.route(new RegExp(`^https://[^/]+${api}/`), async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.slice(BASE_PATH.length);
    switch (`${request.method()} ${path}`) {
      // The real server's stream would put its own environments over the one answered here.
      case "GET /api/environments/stream":
        return route.fulfill({
          contentType: "text/event-stream",
          body: `event: snapshot\nretry: 3600000\ndata: ${JSON.stringify(list)}\n\n`,
        });
      case "GET /api/environments":
        return route.fulfill({ json: list });
      case `GET /api/env/${envId}/agents`:
        return route.fulfill({ json: agents });
      case `POST /api/env/${envId}/update-agents`:
        return route.fulfill({
          status: 409,
          json: { status: 409, title: "Conflict", type: "agent_update_waits" },
        });
    }
    return route.fallback();
  });
}

test("a refused update of agents says why, with the way to the progress, at both widths", async ({
  page,
  tracker,
}) => {
  const ENV = "01950000-0000-7000-8000-0000000000e9";
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await withAgents(page.context(), ENV);
  const { looked, both } = looker(page, tracker, server);
  const waits = page.locator('[data-slot="update-waits"]');
  const toast = page.locator("[data-sonner-toast]");
  const sentence = "Agents can't be updated by hand until the TierPlan update reaches them.";

  server.as("swarm_stack");
  server.version = LONG.to;
  server.roll("running", underWay());
  await open(page, `/settings/environments/${ENV}`);
  const cardOf = page.getByRole("region", { name: "Agent updates", exact: true });
  await button(cardOf, "Update all agents (1)").click();
  await expect(waits).toContainText(sentence);
  await expect(toast).toContainText(sentence);
  const view = button(toast, "View progress");
  await both("agent-update-refused", [cardOf, toast], {
    buttons: [waits.getByRole("link", { name: "View progress" })],
  });
  // The toast's text is all of it, on three lines at most.
  expect(
    await toast.locator("[data-title]").evaluate((el) => {
      return el.scrollHeight <= el.clientHeight + 1;
    }),
  ).toBe(true);
  await view.click();
  await expect(page).toHaveURL(new RegExp(`${PROGRESS}#update-progress$`));
  await expect(heading(page)).toBeFocused();

  expect(looked).toHaveLength(2);
});

// The page's own words about the update, kept as they are said.
async function listen(page: Page): Promise<() => Promise<string[]>> {
  await page.locator('[data-slot="update-announcer"]').evaluate((el) => {
    const said: string[] = [];
    (window as unknown as { said: string[] }).said = said;
    new MutationObserver(() => {
      const words = el.textContent?.trim();
      if (words) said.push(words);
    }).observe(el, { childList: true, characterData: true, subtree: true });
  });
  return () => page.evaluate(() => (window as unknown as { said: string[] }).said);
}

test("the server goes away and comes back: the line, what stays, the reload offered", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  page.on("dialog", (dialog) => void dialog.accept());
  const { looked, expectScreen } = screens(server);
  const seen = (name: string, of: Page, its: PageTracker, on: Locator[]) =>
    atBothWidths(of, name, (at_) => expectScreen(at_, { page: of, tracker: its, on }));

  server.as("swarm_stack");
  await open(page, "/settings/about");
  await confirm(await pressUpdate(page, LONG.to));
  await expect(card(page)).toBeVisible();

  // The server's step: the old version answers and holds every change.
  server.hold();
  const other = await page.context().newPage();
  const otherTracker = await trackPage(other);
  await other.goto(at(PROGRESS));
  const content = page_(other);
  await expect(content).toContainText(`Updating TierPlan to ${LONG.to}.`);
  await expect(banner(other)).toBeVisible();
  // Gone when the document is replaced.
  for (const each of [page, other]) {
    await each.evaluate(() => {
      (window as unknown as { stayed: boolean }).stayed = true;
    });
  }
  const stayed = (of: Page) =>
    of.evaluate(() => (window as unknown as { stayed?: boolean }).stayed === true);

  server.away = true;
  await until(page, async () => {
    await expect(lostLine(other)).toHaveText(
      "TierPlan is restarting. That's expected. This page keeps checking.",
      { timeout: 1000 },
    );
    await expect(lines(page)).toContainText("TierPlan is restarting.", { timeout: 1000 });
  });
  // What was last seen stays, and nothing of it is called an error.
  await expect(content).toContainText(`Updating TierPlan to ${LONG.to}.`);
  await expect(content.getByRole("alert")).toHaveCount(0);
  await seen("walk-restarting", other, otherTracker, [content]);

  // After five minutes without an answer the banner says so and links the guide, and the line does not repeat it.
  await page.clock.fastForward(SILENT_AFTER_MS);
  await expect(lostLine(other)).toHaveText("The steps below are as last seen.");
  await expect(banner(other)).toContainText("TierPlan isn't answering.");
  await expect(
    other.getByRole("link", { name: "What to do if an update doesn't finish" }),
  ).toHaveCount(1);
  await seen("walk-no-answer-long", other, otherTracker, [banner(other), content]);

  // It comes back as the new version, which goes on with the proxies and agents.
  server.end("updated");
  await until(page, async () => {
    await expect(page).toHaveURL(new RegExp(`${PROGRESS}#update-progress$`), { timeout: 1000 });
  });
  await expect(heading(page)).toBeFocused();
  await expect(card(page)).toHaveCount(0);
  await expect(page_(page)).toContainText(`Getting ready to update the rest to ${LONG.to}.`);
  expect(await stayed(page), "the page that started it is a new document").toBe(false);
  await seen("walk-arrived", page, tracker, [page_(page)]);

  await until(page, async () => {
    await expect(lostLine(other)).toHaveCount(0, { timeout: 1000 });
    await expect(banner(other)).toContainText(
      `TierPlan is now running ${LONG.to}. Reload this page to match it.`,
      { timeout: 1000 },
    );
  });
  const reload = button(banner(other), "Reload page");
  await expect(reload).toBeVisible();
  await expect(content).toContainText(`Getting ready to update the rest to ${LONG.to}.`);
  await seen("walk-reload-offered", other, otherTracker, [banner(other), content]);
  // One offer, and none of its own on the page.
  await expect(other.getByRole("button", { name: "Reload page" })).toHaveCount(1);
  expect(await stayed(other), "the other page is not reloaded by itself").toBe(true);

  await reload.click();
  await expect(banner(other)).toHaveCount(0);
  expect(await stayed(other), "the offer reloads it").toBe(false);
  expect(server.changes).toEqual(["POST /api/settings/self-update/start"]);
  expect(looked).toHaveLength(8);
});

test("a stopped update is tried again and goes on to done, told once at each turn", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  const { looked, expectScreen } = screens(server);
  const section = page_(page);
  const seen = (name: string) =>
    atBothWidths(page, name, (at_) =>
      expectScreen(at_, { page, tracker, on: [section], code: true }),
    );

  server.as("swarm_stack");
  server.version = LONG.to;
  server.roll("halted", onePart());
  await open(page, PROGRESS);
  await expect(box(page)).toBeVisible();
  const said = await listen(page);

  const again = box(page).getByRole("button", {
    name: `Try again: The proxy update in ${env(1).environment} failed`,
    exact: true,
  });
  await again.click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Your password", { exact: true }).fill(PASSWORD);
  await button(dialog, "Try again").click();
  await expect(dialog).toHaveCount(0);
  await expect(box(page)).toHaveCount(0);
  await expect(section).toContainText(`Updating your proxies and agents to ${LONG.to}.`);
  await expect(heading(page)).toBeFocused();
  await expect.poll(said).toEqual([`Updating your proxies and agents to ${LONG.to}.`]);
  await seen("walk-tried-again");

  server.roll(
    "done",
    onePart().map((row) => ({ ...row, state: "done", reason: "", rollback: "" })),
    { endedAt: ENDED },
  );
  await until(page, async () => {
    await expect(section).toContainText(`Everything was updated to ${LONG.to}.`, { timeout: 1000 });
  });
  await expect
    .poll(said)
    .toEqual([
      `Updating your proxies and agents to ${LONG.to}.`,
      `Everything was updated to ${LONG.to}.`,
    ]);
  await expect(heading(page)).toBeFocused();
  await seen("walk-done");

  expect(server.changes).toEqual(["POST /api/settings/self-update/rollout/retry"]);
  expect(looked).toHaveLength(4);
});
