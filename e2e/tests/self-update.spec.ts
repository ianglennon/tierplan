// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The pages of a one-click update in a real browser (SELF-03, SELF-09): the button, the dialog, the
// waiting screen, the banner, the bell's entry and Last update, mostly at the width of a phone. The
// browser is given every answer of self-update-answers.ts, so that any stage can be shown at will
// and nothing on the server is changed. No test waits for a time to pass: the spec moves the
// server's state, and page.clock runs the page's own waits.
//
// The whole way from the button to the end is driven for two ends only, updated and rolled back.
// Failed with nothing changed, failed otherwise, no record, session gone, didn't start and late,
// with and without an answer, are shown from drawn answers alone. What leads to them is proven in
// the unit tests of the waiting screen and of the server.
//
// Every screen is looked at with expectScreen, which also holds the Content-Security-Policy and the
// rule of no foreign request while that screen is shown. TIERPLAN_E2E_SCREENS names a folder for
// pictures of the main screens; without it none is taken.

import type { Locator, Page } from "@playwright/test";

import { AUTH_STATE, at } from "./env";
import { expect, PHONE, test, trackPage } from "./helpers";
import {
  check,
  type Ending,
  IMAGE_HOST,
  idle,
  LINK_HOST,
  LOG_LINES,
  LONG,
  PLAIN,
  readiness,
  UpdateServer,
} from "./self-update-answers";
import {
  bell,
  button,
  card,
  confirm,
  expectFrame,
  lastUpdate,
  later,
  lines,
  open,
  overlay,
  PROBE_EVERY_MS,
  picture,
  popover,
  pressUpdate,
  type Seen,
  screens,
  see,
  settle,
  updateDialog,
  ZOOMED,
} from "./self-update-screens";

test.use({ storageState: AUTH_STATE, viewport: PHONE });
// Each test here loads pages many times over and checks a screen after each, 14 to 22 s apiece on the
// dev host: more than Playwright's default of 30 s leaves on a busy runner.
test.describe.configure({ timeout: 90_000 });

const DESKTOP = { width: 1280, height: 860 } as const;
// What the page asks on its own, and how often (update-watch.ts, updating-banner.tsx,
// api/selfupdate.ts).
const BANNER_ASKS_MS = 5000;
const JOB_READ_MS = 1000;
const CALM_MS = 30_000;
const LOST_CALM_MS = 3 * 60_000;
// How often the bell asks (components/warnings.tsx).
const WARNINGS_ASKED_MS = 60_000;

const PAUSED = "TierPlan is being updated, changes are paused.";
const REFUSED = "Changes are paused while TierPlan is updated. This change was refused.";
// What a form says of a failed change meanwhile.
const HELD = "TierPlan is being updated, so changes are paused.";
// And of the same one once the update is over.
const HELD_BEFORE = "Changes were paused while TierPlan was updated. Try again.";
const GUIDE = /\/blob\/main\/docs\/upgrade\.md#if-a-one-click-update-does-not-finish$/;

const banner = (page: Page) => page.getByTestId("updating-banner");
const toasts = (page: Page) => page.locator("[data-sonner-toast]");

test("the button, its lines and the dialog in each stage fit a 375px screen", async ({
  page,
  tracker,
}) => {
  // Ten stages of the dialog, each from a new load of the page.
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  // A dialog that asks before the page is left is answered, so that the next state can be opened.
  page.on("dialog", (dialog) => void dialog.accept());
  const { looked, expectScreen } = screens(server);
  const seen = (on: Locator[], buttons: Locator[] = []): Seen => ({
    page,
    tracker,
    on,
    buttons,
  });
  const section = page.locator("#tierplan-updates");

  await open(page, "/settings/about");
  await expectScreen("the button", seen([section], [button(section, `Update to ${LONG.to}`)]));

  server.hold();
  await open(page, "/settings/about");
  await expect(section).toContainText(`An update to ${LONG.to} is in progress.`);
  await expect(lastUpdate(page)).toContainText(`An update to ${LONG.to} is in progress.`);
  await expectScreen("an update in progress", seen([section, lastUpdate(page)]));

  // One stage of the dialog: what the server answers at the press, what says that the stage is
  // there, and the buttons of its footer.
  async function stage(
    name: string,
    arrange: () => void,
    shows: (dialog: Locator) => Locator,
    footer: string[],
    pressed?: (dialog: Locator) => Promise<void>,
  ): Promise<void> {
    server.held = false;
    server.version = LONG.from;
    server.state = idle();
    server.start = "accept";
    server.readiness = readiness(LONG);
    await open(page, "/settings/about");
    await expect(button(page, `Update to ${LONG.to}`)).toBeVisible();
    arrange();
    const dialog = await pressUpdate(page, LONG.to);
    await pressed?.(dialog);
    await expect(shows(dialog), name).toBeVisible();
    const buttons = footer.map((label) => button(dialog, label));
    for (const each of buttons) await expect(each, name).toBeVisible();
    await expect(dialog.locator("[data-slot=dialog-footer] button"), name).toHaveCount(
      footer.length,
    );
    await expectFrame(dialog, name);
    await expectScreen(name, seen([dialog], buttons));
  }
  const says = (text: string) => (dialog: Locator) => dialog.getByText(text);
  const keep = `Keep ${LONG.from}`;

  await stage(
    "stage 1, loading",
    () => {
      server.readiness = "never";
    },
    (dialog) => dialog.locator('[aria-busy="true"]').first(),
    ["Close"],
  );
  await stage(
    "stage 2, readiness not read",
    () => {
      server.readiness = "fault";
    },
    says("Couldn't check whether TierPlan is ready."),
    ["Close", "Check again"],
  );
  await stage(
    "stage 3, nothing to update to",
    () => {
      server.readiness = readiness(LONG, [], {
        noTarget: "up_to_date",
        target: null,
        confirmation: "",
      });
    },
    says("There's nothing to update to now."),
    ["Close"],
  );
  await stage(
    "stage 4, an update runs",
    () => server.hold(),
    says("An update is already running."),
    ["Close"],
  );
  await stage(
    "stage 5, starting",
    () => {
      server.start = "never";
    },
    says("Waiting for running requests to finish, then checking once more."),
    [keep, "Starting…"],
    confirm,
  );
  await stage(
    "stage 6, downloading",
    () => server.downloading(),
    (dialog) => dialog.locator("[data-slot=update-download] p").first(),
    ["Close", "Cancel download"],
  );
  await stage(
    "stage 7, not a one-click install",
    () => {
      server.readiness = readiness(
        LONG,
        [check("socket", "failed", { reason: "socket_missing", path: LONG.dir })],
        { capability: "no" },
      );
    },
    says("This install can't be updated in one click. See How TierPlan was installed."),
    ["Close"],
  );
  await stage(
    "stage 8, the image to download",
    () => server.imageMissing(),
    says("TierPlan needs to download the image first. Nothing changes until you start the update."),
    [keep, `Download ${LONG.to}`],
  );
  await stage(
    "stage 9, checks that block",
    () => {
      const answer = readiness(LONG, [
        check("space", "failed", {
          reason: "not_enough_space",
          free: 1_048_576,
          needed: 3_221_225_472,
          dir: LONG.dir,
        }),
        check("idle", "failed", {
          reason: "busy",
          busy: [
            { kind: "job", count: 12 },
            { kind: "operation_lock", count: 3 },
          ],
        }),
      ]);
      if (answer.target) {
        answer.target.rolledBack = { at: "2026-12-20T09:00:00Z", reason: "restarted" };
      }
      server.readiness = answer;
    },
    says("was tried before"),
    ["Close"],
  );
  await stage("stage 10, the password", () => {}, says("All checks passed."), [keep, "Update now"]);

  // The release notes of the dialog that is still open hold a link and a picture of other hosts.
  const notes = updateDialog(page, LONG.to).getByRole("region", {
    name: `Release notes for ${LONG.to}`,
    exact: true,
  });
  const link = notes.getByRole("link", { name: /^The plan of the release/ });
  await expect(link).toHaveAttribute("href", LINK_HOST);
  await expect(link).toHaveAttribute("rel", "noopener noreferrer");
  await expect(link).toHaveAttribute("target", "_blank");
  await expect(notes.locator("img")).toHaveCount(0);
  const host = new URL(IMAGE_HOST).host;
  expect(tracker.requests.filter((url) => url.includes(host))).toEqual([]);

  expect(looked).toEqual([
    "the button",
    "an update in progress",
    "stage 1, loading",
    "stage 2, readiness not read",
    "stage 3, nothing to update to",
    "stage 4, an update runs",
    "stage 5, starting",
    "stage 6, downloading",
    "stage 7, not a one-click install",
    "stage 8, the image to download",
    "stage 9, checks that block",
    "stage 10, the password",
  ]);
});

test("each end in Last update, its log and the bell fit a 375px screen", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  const { looked, expectScreen } = screens(server);
  const seen = (on: Locator[], buttons: Locator[] = []): Seen => ({
    page,
    tracker,
    on,
    buttons,
  });
  const section = lastUpdate(page);

  await open(page, "/settings/about#last-update");
  await expect(section).toContainText("No one-click update has run on this server yet.");
  await expectScreen("never updated", seen([section]));

  const ends: { ending: Ending; says: string; log: boolean }[] = [
    { ending: "updated", says: `TierPlan was updated to ${LONG.to}.`, log: false },
    {
      ending: "rolledBack",
      says: `The update to ${LONG.to} didn't work, so TierPlan went back to ${LONG.from}.`,
      log: true,
    },
    { ending: "unchanged", says: `The update to ${LONG.to} didn't start.`, log: false },
    { ending: "failed", says: `The update to ${LONG.to} failed.`, log: true },
  ];
  for (const { ending, says, log } of ends) {
    server.end(ending);
    await open(page, "/settings/about#last-update");
    await expect(section).toContainText(says);
    await expect(section).toContainText(LONG.startedBy);
    const show = button(section, "Show the log");
    await expectScreen(`${ending}: last update`, seen([section], log ? [show] : []));
    const guide = section.getByRole("link", { name: "What to do if an update doesn't finish" });
    if (ending === "failed") await expect(guide).toHaveAttribute("href", GUIDE);
    else await expect(guide).toHaveCount(0);

    if (log) {
      await show.click();
      const region = section.getByRole("region", { name: `Log of ${LONG.to}`, exact: true });
      await expect(region.locator("div")).toHaveCount(LOG_LINES);
      await expectScreen(
        `${ending}: the log open`,
        seen([section], [button(section, "Hide the log"), button(section, "Copy log")]),
      );
    }

    await bell(page).click();
    const entry = popover(page).locator('[data-warning="update_outcome"]');
    await expect(entry).toBeVisible();
    await expectScreen(
      `${ending}: the bell`,
      seen(
        [popover(page)],
        [
          entry.getByRole("link", { name: "View in About" }),
          button(entry, "Dismiss the TierPlan update notice"),
        ],
      ),
    );
    await page.keyboard.press("Escape");
  }

  expect(looked).toEqual([
    "never updated",
    "updated: last update",
    "updated: the bell",
    "rolledBack: last update",
    "rolledBack: the log open",
    "rolledBack: the bell",
    "unchanged: last update",
    "unchanged: the bell",
    "failed: last update",
    "failed: the log open",
    "failed: the bell",
  ]);
});

test("the waiting screen in each stage and at each end fits, at 200 % zoom too", async ({
  page,
  tracker,
}) => {
  const server = new UpdateServer(LONG);
  await server.serve(page.context());
  await page.clock.install();
  page.on("dialog", (dialog) => void dialog.accept());
  const { looked, expectScreen } = screens(server);
  async function bothZooms(name: string, buttons: Locator[] = []): Promise<void> {
    const on = [overlay(page)];
    await expectScreen(name, { page, tracker, on, buttons });
    await page.setViewportSize(ZOOMED);
    await expectScreen(`${name}, 200 % zoom`, { page, tracker, on, buttons, covering: true });
    await page.setViewportSize(PHONE);
  }
  // From About to the waiting screen, on a server as it was before any update.
  async function start(answer: "accept" | "drop" = "accept"): Promise<void> {
    server.signedOut = false;
    server.held = false;
    server.away = false;
    server.version = LONG.from;
    server.state = idle();
    server.releases.offer = { version: LONG.to };
    server.readiness = readiness(LONG);
    server.start = answer;
    await open(page, "/settings/about");
    await confirm(await pressUpdate(page, LONG.to));
    await expect(card(page)).toBeVisible();
  }
  const tick = () => page.clock.runFor(PROBE_EVERY_MS);
  async function stage(name: string, sentence: string): Promise<void> {
    await tick();
    await expect(lines(page)).toHaveText(sentence);
    await expect(card(page).getByRole("heading")).toHaveText(`Updating TierPlan to ${LONG.to}`);
    await bothZooms(name);
  }
  const title = (text: string) => expect(card(page).getByRole("heading")).toHaveText(text);

  await start();
  await stage("starting", "Saving a copy of the database and starting the update.");
  server.away = true;
  await stage("restarting", "TierPlan is restarting. That's expected. This page keeps checking.");
  server.holdNew();
  await stage(
    "proving",
    `${LONG.to} is running. TierPlan is checking that it stays healthy. Changes are still paused.`,
  );
  server.hold();
  await stage("back", "TierPlan is answering again. Waiting to hear how the update ended.");

  await later(page, 3 * 60_000);
  await tick();
  await expect(card(page)).toContainText("This is taking longer than usual.");
  await bothZooms("slow");

  server.away = true;
  await later(page, 10 * 60_000);
  await tick();
  await title("TierPlan hasn't come back");
  const guide = card(page).getByRole("link", { name: "What to do if an update doesn't finish" });
  await expect(guide).toHaveAttribute("href", GUIDE);
  await expect(guide).toHaveAttribute("target", "_blank");
  await bothZooms("late, no answer");
  server.hold();
  await tick();
  await title("The update is taking too long");
  await bothZooms("late, answering");

  // A result that comes late ends the waiting all the same.
  server.end("rolledBack");
  await tick();
  await title(`TierPlan went back to ${LONG.from}`);
  await expect(see(page)).toBeFocused();
  await bothZooms("rolled back", [see(page)]);
  // At 200 % the card is higher than the window: the layer scrolls and the button is pressed.
  await page.setViewportSize(ZOOMED);
  const room = await overlay(page).evaluate((el) => el.scrollHeight - el.clientHeight);
  expect(room, "the waiting screen scrolls at 200 % zoom").toBeGreaterThan(0);
  await see(page).click();
  await expect(card(page)).toHaveCount(0);
  await page.setViewportSize(PHONE);

  for (const { ending, name, says } of [
    { ending: "unchanged", name: "failed, nothing changed", says: "TierPlan wasn't updated" },
    { ending: "failed", name: "failed", says: `The update to ${LONG.to} failed` },
  ] as const) {
    await start();
    server.end(ending);
    await tick();
    await title(says);
    if (ending === "failed") await expect(guide).toHaveAttribute("href", GUIDE);
    else await expect(guide).toHaveCount(0);
    await bothZooms(name, [see(page)]);
  }

  // TierPlan answers and holds nothing, but has no result of this update.
  await start();
  const read = server.stateReads;
  // The second read is asked only once the first has been taken in.
  await expect
    .poll(async () => {
      await tick();
      return server.stateReads;
    })
    .toBeGreaterThan(read + 1);
  await later(page, CALM_MS + 1000);
  await tick();
  await title("The update's result isn't known");
  await bothZooms("no record", [see(page)]);

  await start();
  server.signedOut = true;
  await tick();
  await title("Sign in to see how the update ended.");
  await bothZooms("session gone", [button(card(page), "Sign in")]);

  // The start gets no answer, and TierPlan shows no sign that anything began.
  await start("drop");
  await stage("checking", "TierPlan didn't answer. Checking whether the update started…");
  await later(page, LOST_CALM_MS + 1000);
  await tick();
  await expect(card(page)).toHaveCount(0);
  const dialog = updateDialog(page, LONG.to);
  await expect(dialog.getByRole("alert")).toHaveText(
    "The update didn't start. Nothing was changed.",
  );
  await expectFrame(dialog, "didn't start");
  await expectScreen("didn't start", {
    page,
    tracker,
    on: [dialog],
    buttons: [button(dialog, `Keep ${LONG.from}`), button(dialog, "Update now")],
  });

  const waiting = [
    "starting",
    "restarting",
    "proving",
    "back",
    "slow",
    "late, no answer",
    "late, answering",
    "rolled back",
    "failed, nothing changed",
    "failed",
    "no record",
    "session gone",
    "checking",
  ];
  expect(looked).toEqual([
    ...waiting.flatMap((name) => [name, `${name}, 200 % zoom`]),
    "didn't start",
  ]);
});

for (const { width, viewport } of [
  { width: "375px", viewport: PHONE },
  { width: "desktop width", viewport: DESKTOP },
]) {
  test.describe(`the whole way at ${width}`, () => {
    test.use({ viewport });

    // The section a person lands on stands at the top of the window, with the focus on its heading,
    // once everything above it has been read.
    async function expectArrived(page: Page, running: string): Promise<void> {
      await expect(page).toHaveURL(/\/settings\/about#last-update$/);
      const section = lastUpdate(page);
      const heading = section.getByRole("heading", { name: "Last update", exact: true });
      await expect(heading).toBeFocused();
      await expect(page.locator("#tierplan-updates dd").first()).toHaveText(running);
      await expect(page.getByRole("main")).not.toHaveAttribute("aria-busy", "true");
      await expect(page.getByRole("main").locator('[aria-busy="true"]')).toHaveCount(0);
      await settle(page);
      await expect(heading).toBeInViewport({ ratio: 0.99 });
      const top = await section.evaluate((el) => el.getBoundingClientRect().top);
      expect(Math.abs(top - 16), `Last update is ${top}px from the top`).toBeLessThanOrEqual(8);
    }

    // The first page on About, a second one of the same browser with a dialog of Teams open, and
    // the update started on the first.
    async function both(page: Page, ready: (server: UpdateServer) => void) {
      const server = new UpdateServer(PLAIN);
      ready(server);
      await server.serve(page.context());
      await page.clock.install();
      const asked: string[] = [];
      const other = await page.context().newPage();
      for (const each of [page, other]) {
        each.on("dialog", (dialog) => {
          asked.push(dialog.type());
          void dialog.dismiss();
        });
      }
      const otherTracker = await trackPage(other);
      const look = screens(server);
      await open(page, "/settings/about");
      await expect(button(page, `Update to ${PLAIN.to}`)).toBeVisible();
      await other.goto(at("/settings/access/teams"));
      await other.getByRole("main").getByRole("button", { name: "Create team" }).first().click();
      const team = other.getByRole("dialog", { name: "Create team" });
      await team.getByLabel("Team name").fill("Night shift");
      // Gone when the document is replaced.
      for (const each of [page, other]) {
        await each.evaluate(() => {
          (window as unknown as { stayed: boolean }).stayed = true;
        });
      }
      return { server, other, otherTracker, team, asked, ...look };
    }
    const stayed = (page: Page) =>
      page.evaluate(() => (window as unknown as { stayed?: boolean }).stayed === true);

    // A change on the second page while the update runs: the banner once, one toast, the dialog
    // kept with what was typed, and no other error.
    async function refused(other: Page, team: Locator): Promise<void> {
      await button(team, "Create team").click();
      await expect(banner(other)).toHaveText(PAUSED);
      await expect(toasts(other)).toHaveText(REFUSED);
      await expect(team.getByRole("alert")).toHaveText(HELD);
      await button(team, "Create team").click();
      await expect(toasts(other)).toHaveCount(1);
      await expect(other.getByText(PAUSED, { exact: true })).toHaveCount(1);
      await expect(team).toBeVisible();
      await expect(team.getByLabel("Team name")).toHaveValue("Night shift");
    }

    async function signOutRefused(other: Page): Promise<void> {
      await button(other, "User menu").click();
      await other.getByRole("menuitem", { name: "Log out" }).click();
      await expect(toasts(other)).toHaveText(
        "You're still signed in. TierPlan is being updated, so signing out didn't happen. Try again when it's done.",
      );
      await expect(other).toHaveURL(/\/settings\/access\/teams$/);
    }

    test("updated: one reload onto the progress, and the second page offers one", async ({
      page,
      tracker,
    }) => {
      const run = await both(page, (server) => server.imageMissing());
      const { server, other, otherTracker, team, asked, looked, expectScreen } = run;
      const first = (on: Locator[], buttons: Locator[] = []): Seen => ({
        page,
        tracker,
        on,
        buttons,
      });
      const second = (on: Locator[], buttons: Locator[] = []): Seen => ({
        page: other,
        tracker: otherTracker,
        on,
        buttons,
      });
      // The first page at each stage of the server, and the second beside it.
      async function look(name: string, one: Seen, two: Seen): Promise<void> {
        await expectScreen(`${name}: first page`, one);
        await expectScreen(`${name}: second page`, two);
      }

      let loads = 0;
      page.on("load", () => {
        loads += 1;
      });
      const dialog = await pressUpdate(page, PLAIN.to);
      const download = button(dialog, `Download ${PLAIN.to}`);
      await expect(download).toBeVisible();
      await look("image to download", first([dialog], [download]), second([team]));

      await download.click();
      await expect(dialog.locator("[data-slot=update-download] p").first()).toHaveText(
        `Downloading ${PLAIN.to}…`,
      );
      await expect(dialog.getByText("13.4 MiB of 53.4 MiB")).toBeVisible();
      await look(
        "downloading",
        first([dialog], [button(dialog, "Cancel download")]),
        second([team]),
      );

      server.downloaded();
      await page.clock.runFor(JOB_READ_MS);
      const password = dialog.getByLabel("Your password", { exact: true });
      await expect(password).toBeFocused();
      const now = button(dialog, "Update now");
      await look("ready", first([dialog], [now]), second([team]));
      await picture(page, "1-dialog-ready");

      await confirm(dialog);
      await expect(card(page)).toBeVisible();
      await expect(lines(page)).toHaveText(
        "Saving a copy of the database and starting the update.",
      );
      await look("starting", first([overlay(page)]), second([team]));

      server.hold();
      await refused(other, team);
      await page.clock.runFor(PROBE_EVERY_MS);
      await look("held", first([overlay(page)]), second([team, banner(other), toasts(other)]));
      await button(team, "Cancel").click();
      await expect(team).toHaveCount(0);
      await signOutRefused(other);
      await expectScreen(
        "held: the second page's sign-out",
        second([banner(other), toasts(other)]),
      );

      server.away = true;
      await page.clock.runFor(BANNER_ASKS_MS);
      await expect(lines(page)).toContainText("TierPlan is restarting.");
      await expect(banner(other)).toHaveText(PAUSED);
      await look("away", first([overlay(page)]), second([banner(other)]));
      await picture(page, "2-waiting-screen");

      server.holdNew();
      await page.clock.runFor(BANNER_ASKS_MS);
      await expect(lines(page)).toContainText(`${PLAIN.to} is running.`);
      await expect(banner(other)).toHaveText(PAUSED);
      await look("new version", first([overlay(page)]), second([banner(other)]));
      // By now the toasts, which lie over the banner on a phone, have gone.
      await expect(toasts(other)).toHaveCount(0);
      await picture(other, "3-banner");

      expect(loads, "no reload before the end").toBe(0);
      server.end("updated");
      await page.clock.runFor(PROBE_EVERY_MS);
      // There are proxies and agents to follow, so the one reload is onto their progress.
      await expect(page).toHaveURL(/\/settings\/about\/update-progress#update-progress$/);
      await expect(
        page.getByRole("heading", { level: 2, name: "TierPlan update progress", exact: true }),
      ).toBeFocused();
      await expect(card(page)).toHaveCount(0);
      const crumbs = page.getByRole("navigation", { name: "Breadcrumb" });
      await crumbs.getByRole("link", { name: "About", exact: true }).click();
      await expect(lastUpdate(page)).toContainText(`TierPlan was updated to ${PLAIN.to}.`);
      await expect(lastUpdate(page)).toContainText("Proxies and agents are still updating.");
      await page.clock.runFor(BANNER_ASKS_MS);
      const reload = button(banner(other), "Reload page");
      await expect(banner(other)).toContainText(
        `TierPlan is now running ${PLAIN.to}. Reload this page to match it.`,
      );
      await look("updated", first([lastUpdate(page)]), second([banner(other)], [reload]));
      await picture(page, "4-last-update-updated", lastUpdate(page));
      await picture(page, "4-last-update-updated-in-window");

      await bell(page).click();
      const entry = popover(page).locator('[data-warning="update_outcome"]');
      await expect(entry).toContainText(`TierPlan was updated to ${PLAIN.to}`);
      await expectScreen("updated: the bell", first([popover(page)]));
      await picture(page, "6-bell-updated");

      // Once the proxies and agents have followed, that entry takes the outcome's place.
      server.finish();
      await page.clock.fastForward(WARNINGS_ASKED_MS);
      await expect(popover(page).locator('[data-warning="rollout_finished"]')).toContainText(
        `Everything was updated to ${PLAIN.to}`,
      );
      await expect(entry).toHaveCount(0);

      await page.clock.runFor(2 * BANNER_ASKS_MS);
      expect(loads, "the first page reloads once").toBe(1);
      expect(await stayed(other), "the second page is not reloaded by itself").toBe(true);
      expect(asked, "no question before a page is left").toEqual([]);
      expect(server.changes).toEqual([
        "POST /api/settings/self-update/download",
        "POST /api/settings/self-update/start",
        "POST /api/teams",
        "POST /api/teams",
        "POST /api/auth/logout",
      ]);
      expect(looked).toEqual([
        "image to download: first page",
        "image to download: second page",
        "downloading: first page",
        "downloading: second page",
        "ready: first page",
        "ready: second page",
        "starting: first page",
        "starting: second page",
        "held: first page",
        "held: second page",
        "held: the second page's sign-out",
        "away: first page",
        "away: second page",
        "new version: first page",
        "new version: second page",
        "updated: first page",
        "updated: second page",
        "updated: the bell",
      ]);
    });

    test("rolled back: no reload, the reason, the log, the bell and its dismissal", async ({
      page,
      tracker,
    }) => {
      const run = await both(page, () => {});
      const { server, other, otherTracker, team, asked, looked, expectScreen } = run;
      const first = (on: Locator[], buttons: Locator[] = []): Seen => ({
        page,
        tracker,
        on,
        buttons,
      });
      const second = (on: Locator[], buttons: Locator[] = []): Seen => ({
        page: other,
        tracker: otherTracker,
        on,
        buttons,
      });
      async function look(name: string, one: Seen, two: Seen): Promise<void> {
        await expectScreen(`${name}: first page`, one);
        await expectScreen(`${name}: second page`, two);
      }

      const dialog = await pressUpdate(page, PLAIN.to);
      await look("ready", first([dialog], [button(dialog, "Update now")]), second([team]));
      await confirm(dialog);
      await expect(card(page)).toBeVisible();

      server.hold();
      await refused(other, team);
      await page.clock.runFor(PROBE_EVERY_MS);
      await look("held", first([overlay(page)]), second([team, banner(other), toasts(other)]));

      server.away = true;
      await page.clock.runFor(PROBE_EVERY_MS);
      await expect(lines(page)).toContainText("TierPlan is restarting.");
      await look("away", first([overlay(page)]), second([team, banner(other)]));

      server.hold();
      await page.clock.runFor(PROBE_EVERY_MS);
      await expect(lines(page)).toContainText("TierPlan is answering again.");
      await look("back", first([overlay(page)]), second([team, banner(other)]));

      server.end("rolledBack");
      await page.clock.runFor(PROBE_EVERY_MS);
      await expect(card(page).getByRole("heading")).toHaveText(
        `TierPlan went back to ${PLAIN.from}`,
      );
      await expect(lines(page)).toContainText(
        `The update to ${PLAIN.to} didn't work. The new version restarted while it was being checked.`,
      );
      await expect(lines(page)).toContainText("Your data is as it was before the update.");
      await page.clock.runFor(BANNER_ASKS_MS);
      await expect(banner(other)).toHaveText("Changes are no longer paused.");
      // The form that was refused is still open and does not blame the server.
      await expect(team.getByRole("alert")).toHaveText(HELD_BEFORE);
      await button(team, "Cancel").click();
      await expect(team).toHaveCount(0);
      await look(
        "rolled back",
        first([overlay(page)], [see(page)]),
        second([other.getByRole("tabpanel").last()]),
      );

      await see(page).click();
      await expect(card(page)).toHaveCount(0);
      await expectArrived(page, PLAIN.from);
      expect(await stayed(page), "the first page is not reloaded").toBe(true);
      const section = lastUpdate(page);
      await expect(section).toContainText(
        `The update to ${PLAIN.to} didn't work, so TierPlan went back to ${PLAIN.from}.`,
      );
      await button(section, "Show the log").click();
      const region = section.getByRole("region", { name: `Log of ${PLAIN.to}`, exact: true });
      await expect(region.locator("div")).toHaveCount(LOG_LINES);
      await look(
        "the log",
        first([section], [button(section, "Hide the log"), button(section, "Copy log")]),
        second([other.getByRole("tabpanel").last()]),
      );
      await picture(page, "5-last-update-rolled-back", section);

      await bell(page).click();
      const entry = popover(page).locator('[data-warning="update_outcome"]');
      await expect(entry).toContainText(`TierPlan went back to ${PLAIN.from}`);
      const dismiss = button(entry, "Dismiss the TierPlan update notice");
      await expectScreen(
        "the bell",
        first([popover(page)], [entry.getByRole("link", { name: "View in About" }), dismiss]),
      );
      await picture(page, "6-bell-rolled-back");
      await dismiss.click();
      await expect(entry).toHaveCount(0);
      await expect(popover(page)).toContainText("No warnings");
      await expectScreen("the bell, dismissed", first([popover(page)]));

      expect(await stayed(page), "the first page is not reloaded").toBe(true);
      expect(await stayed(other), "the second page is not reloaded").toBe(true);
      expect(asked, "no question before a page is left").toEqual([]);
      expect(server.changes).toEqual([
        "POST /api/settings/self-update/start",
        "POST /api/teams",
        "POST /api/teams",
        "POST /api/settings/self-update/dismiss",
      ]);
      expect(looked).toEqual([
        "ready: first page",
        "ready: second page",
        "held: first page",
        "held: second page",
        "away: first page",
        "away: second page",
        "back: first page",
        "back: second page",
        "rolled back: first page",
        "rolled back: second page",
        "the log: first page",
        "the log: second page",
        "the bell",
        "the bell, dismissed",
      ]);
    });
  });
}
