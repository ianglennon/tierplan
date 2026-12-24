// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// What TierPlan says about a newer release, at the width of a phone (REL-04, REL-05): the
// "TierPlan updates" section of Settings > About, the release notes in it and the bell's entry.
// The server here is a development build, which never checks for releases, so the browser is
// given the answers of the release routes and of the bell. The notes are the real ones of v0.4.0,
// which are long and hold wide tables. Nothing on the server is changed.
//
// The fixture behind `test` also fails the spec on any Content-Security-Policy violation or
// request to another origin (T-50-37).

import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import type { Locator, Page } from "@playwright/test";

import { AUTH_STATE, at } from "./env";
import { expect, test } from "./helpers";

const WIDTH = 375;
const HEIGHT = 812;
// A button or link a finger can hit.
const TOUCH = 44;

test.use({ storageState: AUTH_STATE, viewport: { width: 375, height: HEIGHT } });

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const NOTES = readFileSync(
  resolve(ROOT, "internal/release/releasetest/testdata/v0.4.0/notes.md"),
  "utf8",
);

const AT = "2026-12-24T09:30:00Z";
const OFFERED = "v0.4.0";
const ENABLED = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  lockVar: "",
  running: "v0.3.0",
  unavailableReason: "",
  offer: null as null | { version: string },
  skip: null as null | { version: string; userName: string; at: string },
  blocked: null as null | { version: string; reason: string },
  lastCheckAt: AT,
  lastOkAt: AT,
  lastErrorCode: "",
  checking: false,
};
type State = typeof ENABLED;
const AVAILABLE: State = { ...ENABLED, offer: { version: OFFERED } };

const NOTE = { version: OFFERED, body: NOTES, truncated: false, missing: false };
const NOTE_LIST = { releases: [NOTE], olderOmitted: false };
const ITEM = { id: "release_available", release: { version: OFFERED } };

// The bell's other lists, which are emptied where the release entry is to be alone in it.
const OTHER_FEEDS = ["environments/warnings", "registries/alerts", "me/warnings"];

// answerReleases gives the page one state of the release check. The notes are asked for only
// with an offer.
async function answerReleases(page: Page, state: () => State): Promise<void> {
  await page.route("**/api/settings/releases", (route) => route.fulfill({ json: state() }));
  await page.route("**/api/settings/releases/notes", (route) => route.fulfill({ json: NOTE_LIST }));
}

// answerBell adds the release entry to the real warnings. Alone, every other list of the bell is
// emptied; otherwise there is at least one warning beside it.
async function answerBell(page: Page, alone: boolean): Promise<void> {
  await page.route("**/api/warnings", async (route) => {
    const response = await route.fetch();
    const body = (await response.json()) as { items: { id: string }[] | null };
    const real = alone ? [] : (body.items ?? []);
    if (!alone && !real.some((w) => w.id === "key_backup")) real.push({ id: "key_backup" });
    await route.fulfill({ response, json: { ...body, items: [...real, ITEM] } });
  });
  if (!alone) return;
  for (const feed of OTHER_FEEDS) {
    await page.route(`**/api/${feed}`, async (route) => {
      const response = await route.fetch();
      const body = (await response.json()) as object;
      await route.fulfill({ response, json: { ...body, items: [] } });
    });
  }
}

async function expectNoSidewaysScroll(page: Page, what: string): Promise<void> {
  const { scroll, inner } = await page.evaluate(() => ({
    scroll: document.scrollingElement?.scrollWidth ?? 0,
    inner: window.innerWidth,
  }));
  expect(inner, `${what}: the viewport`).toBe(WIDTH);
  expect(scroll, `${what}: the page scrolls sideways`).toBeLessThanOrEqual(inner);
}

// expectWhole asserts that an element is on the screen from side to side and hides nothing of
// its own text.
async function expectWhole(target: Locator, what: string): Promise<void> {
  await target.scrollIntoViewIfNeeded();
  await expect(target, what).toBeVisible();
  const box = await target.boundingBox();
  expect(box?.x ?? -1, `${what}: starts inside the screen`).toBeGreaterThanOrEqual(0);
  expect((box?.x ?? 0) + (box?.width ?? 0), `${what}: ends inside the screen`).toBeLessThanOrEqual(
    WIDTH,
  );
  const hidden = await target.evaluate((el) =>
    el.clientWidth > 0 ? el.scrollWidth - el.clientWidth : 0,
  );
  expect(hidden, `${what}: is cut off`).toBeLessThanOrEqual(0);
}

async function expectTouchTarget(target: Locator, what: string): Promise<void> {
  await expectWhole(target, what);
  const box = await target.boundingBox();
  expect(box?.height ?? 0, `${what} is ${box?.height}px high`).toBeGreaterThanOrEqual(TOUCH);
}

// The names of whatever scrolls sideways inside an element.
async function sidewaysScrollers(scope: Locator): Promise<string[]> {
  return scope.evaluate((root) =>
    [root, ...root.querySelectorAll<HTMLElement>("*")]
      .filter((el) => {
        const { overflowX } = getComputedStyle(el);
        return (
          (overflowX === "auto" || overflowX === "scroll") && el.scrollWidth > el.clientWidth + 1
        );
      })
      .map((el) => el.getAttribute("aria-label") ?? `${el.tagName} ${el.className}`),
  );
}

const section = (page: Page) => page.locator("#tierplan-updates");
const heading = (page: Page) =>
  page.getByRole("heading", { name: "TierPlan updates", level: 2, exact: true });

test("the mocked answers have the fields of the API", () => {
  const api = JSON.parse(readFileSync(resolve(ROOT, "openapi.json"), "utf8")) as {
    components: { schemas: Record<string, { properties: Record<string, unknown> }> };
  };
  const fields = (name: string) =>
    Object.keys(api.components.schemas[name]?.properties ?? {})
      .filter((key) => key !== "$schema")
      .sort();
  const keys = (body: object) => Object.keys(body).sort();

  expect({
    ReleaseStateBody: keys(ENABLED),
    ReleaseOfferBody: keys({ version: OFFERED }),
    ReleaseSkipBody: keys({ version: OFFERED, userName: "admin", at: AT }),
    ReleaseBlockedBody: keys({ version: OFFERED, reason: "unverified" }),
    ReleaseNotesListBody: keys(NOTE_LIST),
    ReleaseNotesBody: keys(NOTE),
    WarningRelease: keys(ITEM.release),
    // A warning has a field for every kind; the release uses these two.
    WarningBody: keys(ITEM),
  }).toEqual({
    ReleaseStateBody: fields("ReleaseStateBody"),
    ReleaseOfferBody: fields("ReleaseOfferBody"),
    ReleaseSkipBody: fields("ReleaseSkipBody"),
    ReleaseBlockedBody: fields("ReleaseBlockedBody"),
    ReleaseNotesListBody: fields("ReleaseNotesListBody"),
    ReleaseNotesBody: fields("ReleaseNotesBody"),
    WarningRelease: fields("WarningRelease"),
    WarningBody: fields("WarningBody").filter((key) => key in ITEM),
  });
});

test("an offered release with the real notes fits a 375px screen", async ({ page }) => {
  await answerReleases(page, () => AVAILABLE);
  await page.goto(at("/settings/about"));
  const updates = section(page);
  await expect(updates).toContainText(`TierPlan ${OFFERED} is available.`);

  // The newest release is open on arrival, and the Markdown has arrived with its tables.
  const notes = updates.getByRole("region", { name: `Release notes for ${OFFERED}`, exact: true });
  const tables = notes.getByRole("region", { name: "Table in the release notes" });
  await expect(tables).toHaveCount(3);
  await expectNoSidewaysScroll(page, "About with the notes open");

  // A name in a table is not broken in two: the table widens and scrolls instead.
  const broken = await tables
    .locator("code")
    .evaluateAll((all) =>
      all
        .filter((el) => !/\s/.test(el.textContent ?? "") && el.getClientRects().length > 1)
        .map((el) => el.textContent),
    );
  expect(broken, "names split over two lines").toEqual([]);

  // The widest table is wider than the screen, and scrolls inside its own wrapper.
  const widths = await tables.evaluateAll((all) => all.map((el) => el.scrollWidth));
  const widest = tables.nth(widths.indexOf(Math.max(...widths)));
  await widest.scrollIntoViewIfNeeded();
  const scrolled = await widest.evaluate((el) => {
    el.scrollLeft = el.scrollWidth;
    return { by: el.scrollLeft, room: el.scrollWidth - el.clientWidth };
  });
  expect(scrolled.room, "the widest table is wider than its wrapper").toBeGreaterThan(0);
  expect(scrolled.by, "the widest table scrolls").toBeGreaterThan(0);
  const box = await widest.boundingBox();
  expect((box?.x ?? 0) + (box?.width ?? 0)).toBeLessThanOrEqual(WIDTH);
  // Nothing but tables and code blocks scrolls sideways: not the region around them either.
  const others = (await sidewaysScrollers(updates)).filter(
    (name) => name !== "Table in the release notes" && name !== "Code",
  );
  expect(others, "only tables and code blocks scroll sideways").toEqual([]);

  // The changelog comes last and is not cut: its last line is reached by scrolling the region.
  const room = await notes.evaluate((el) => el.scrollHeight - el.clientHeight);
  expect(room, "the notes are longer than their region").toBeGreaterThan(0);
  await expect(notes.getByRole("heading", { name: "Changelog", exact: true })).toBeAttached();
  const last = notes.locator("li").last();
  await expect(last).toContainText("what a person's and a service account's token list keep");
  await last.scrollIntoViewIfNeeded();
  await expect(last).toBeInViewport({ ratio: 1 });
  await expectNoSidewaysScroll(page, "About at the end of the notes");

  await expectTouchTarget(updates.getByRole("button", { name: "Check now" }), "Check now");
  await expectTouchTarget(
    updates.getByRole("button", { name: "Skip this version" }),
    "Skip this version",
  );
  await expectTouchTarget(
    updates.getByRole("link", { name: "How to upgrade (opens in a new tab)" }),
    "How to upgrade",
  );
  await expectTouchTarget(
    updates.getByRole("button", { name: `Release notes for ${OFFERED}`, exact: true }),
    "the notes' own button",
  );
});

test("a skip, a locked switch, a failed check and a held back release fit", async ({ page }) => {
  const userName = "Maximiliane-Theodora-von-und-zu-Hohenlohe-Langenburg-Schillingsf";
  expect(userName).toHaveLength(64);
  const none: State = { ...ENABLED };
  const states: { name: string; state: State; sentences: string[] }[] = [
    {
      name: "skipped",
      state: { ...AVAILABLE, skip: { version: OFFERED, userName, at: AT } },
      sentences: [`TierPlan ${OFFERED} is skipped.`, `Skipped by ${userName}`],
    },
    {
      name: "locked off",
      state: { ...none, enabled: false, locked: true, lockVar: "TIERPLAN_RELEASE_CHECK" },
      sentences: [
        "Checking for new TierPlan releases is off.",
        "The TIERPLAN_RELEASE_CHECK environment variable turns it off.",
        "Set by the TIERPLAN_RELEASE_CHECK environment variable.",
        "Stored value: on, used if TIERPLAN_RELEASE_CHECK is removed.",
      ],
    },
    {
      name: "a failed check",
      state: { ...none, lastErrorCode: "registry_unreachable" },
      sentences: [
        "TierPlan was up to date at the last successful check.",
        "Check that this server can connect to it, directly or through its proxy.",
      ],
    },
    {
      name: "a held back release",
      state: { ...none, blocked: { version: "v0.4.1", reason: "unverified" } },
      sentences: [
        "No newer release is offered.",
        "TierPlan v0.4.1 is published, but its signature couldn't be verified, so it isn't offered.",
      ],
    },
  ];
  let current = none;
  await answerReleases(page, () => current);

  for (const { name, state, sentences } of states) {
    current = state;
    await page.goto(at("/settings/about"));
    for (const sentence of sentences) {
      await expectWhole(section(page).locator("p").filter({ hasText: sentence }), sentence);
    }
    await expectNoSidewaysScroll(page, name);
  }
});

test("the bell's entry fits and leads to the section's heading", async ({ page }) => {
  await answerReleases(page, () => AVAILABLE);
  for (const { alone, from, button, title } of [
    {
      alone: true,
      from: "/environments",
      button: /^Notices, a new TierPlan release$/,
      title: "Notices",
    },
    {
      alone: false,
      from: "/settings/about",
      button: /^Warnings, \d+ items?, and a new TierPlan release$/,
      title: "Warnings",
    },
  ]) {
    await page.unrouteAll({ behavior: "wait" });
    await answerReleases(page, () => AVAILABLE);
    await answerBell(page, alone);
    await page.goto(at(from));
    await expect(page.getByRole("main")).toBeVisible();

    await page.getByRole("button", { name: button }).click();
    const popover = page.getByRole("dialog");
    await expect(popover.getByText(title, { exact: true })).toBeVisible();
    const entry = popover.locator('[data-warning="release_available"]');
    await expect(entry).toBeVisible();
    // The popover zooms in, and a box measured meanwhile is smaller than it will be.
    await popover.evaluate(async (el) => {
      await Promise.all(el.getAnimations().map((a) => a.finished));
    });
    await expectWhole(popover, `the popover, ${title}`);
    await expectNoSidewaysScroll(page, `the popover, ${title}`);
    // The title is whole, or says the whole of itself when pointed at.
    const name = entry.getByTitle(`TierPlan ${OFFERED} is available`, { exact: true });
    await expect(name).toHaveText(`TierPlan ${OFFERED} is available`);
    const view = entry.getByRole("link", { name: "View in About" });
    await expectTouchTarget(view, "View in About");

    await view.click();
    await expect(popover).toHaveCount(0);
    // The closing popover would hand the focus back to the bell as it goes: give it the chance.
    await page.evaluate(
      () => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))),
    );
    await expect(page).toHaveURL(/\/settings\/about#tierplan-updates$/);
    await expect(heading(page)).toBeFocused();
    await expect(heading(page)).toBeInViewport();
  }
});

test("a development build says that it does not check", async ({ page }) => {
  await page.goto(at("/settings/about"));
  const updates = section(page);
  await expect(updates).toContainText("This build doesn't check for new releases.");
  await expect(updates).toContainText("Development, snapshot and edge builds don't check.");
  await expect(updates.getByRole("button", { name: "Check now" })).toHaveCount(0);
  await expect(updates.getByRole("switch")).toHaveCount(0);
  await expectNoSidewaysScroll(page, "About of a development build");
});

test("the notes load their own script, under the policy and from this origin", async ({
  page,
  baseURL,
  tracker,
}) => {
  await answerReleases(page, () => AVAILABLE);
  const chunk = page.waitForResponse(/\/assets\/release-notes-markdown-[^/]+\.js$/);
  await page.goto(at("/settings/about"));
  expect((await chunk).ok()).toBe(true);
  // Real notes with links and tables are on the screen, and nothing was asked of anyone else.
  const notes = section(page).getByRole("region", { name: `Release notes for ${OFFERED}` });
  const link = notes.getByRole("link", {
    name: "Personal API tokens (opens in a new tab)",
    exact: true,
  });
  await expect(link).toHaveAttribute("href", /^https:\/\/github\.com\//);
  await expect(notes.getByRole("table").first()).toBeVisible();
  await expect(notes.locator("img")).toHaveCount(0);
  tracker.assertNoCspViolations();
  tracker.assertSameOrigin(baseURL ?? "");
});
