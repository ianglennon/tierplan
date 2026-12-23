// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The 375px check the Phase 3 UI-SPEC flagged as needing a visual test (UI
// Considerations, "User detail, Backup and Access pages at 375px"): the page
// does not scroll sideways, the buttons a person taps are at least 44px high, and
// the grant dialog fits the screen with 16px to spare on each side. It is an
// automated guard that complements, and does not replace, a person looking at
// the pages on a phone-sized browser (docs/release-checklist.md).

import type { BrowserContext, Locator, Page } from "@playwright/test";

import { AUTH_STATE, at, ORIGIN, VIEWER_PASSWORD } from "./env";
import {
  apiAs,
  createCredentialAs,
  deleteCredentialAs,
  dind,
  environmentsOf,
  expect,
  expectChipsInsideScreen,
  importShellImage,
  openReview,
  removeStackIfPresent,
  retryName,
  SHELL_IMAGE,
  test,
  trackPage,
  typeInEditor,
} from "./helpers";

const WIDTH = 375;
const HEIGHT = 812;

test.use({ storageState: AUTH_STATE, viewport: { width: WIDTH, height: HEIGHT } });

// The 44px touch target of P1 D-64.
const TOUCH = 44;

// expectNoSidewaysScroll asserts the page itself is no wider than the screen:
// tables are meant to scroll inside their cards instead.
async function expectNoSidewaysScroll(page: Page, what: string): Promise<void> {
  const { scroll, inner } = await page.evaluate(() => ({
    scroll: document.scrollingElement?.scrollWidth ?? 0,
    inner: window.innerWidth,
  }));
  expect(scroll, `${what}: the page scrolls sideways`).toBeLessThanOrEqual(inner);
}

// expectTouchHeight asserts that a named button, as the page shows it, is at
// least 44px high.
async function expectTouchHeight(scope: Page | Locator, name: string, what: string): Promise<void> {
  const button = scope.getByRole("button", { name, exact: true }).first();
  await expect(button, `${what}: "${name}"`).toBeVisible();
  const box = await button.boundingBox();
  expect(box?.height ?? 0, `${what}: "${name}" is ${box?.height}px high`).toBeGreaterThanOrEqual(
    TOUCH,
  );
}

test("the user page stacks its cards, keeps tables inside them and has 44px buttons", async ({
  page,
}) => {
  const res = await page.request.get(at("/api/users"));
  expect(res.ok()).toBe(true);
  const users = (await res.json()) as { id: string; username: string }[];
  const user = users.find((u) => u.username.startsWith("viewer1"));
  expect(user, "the user the access spec created").toBeDefined();
  if (!user) return;

  await page.goto(at(`/settings/access/users/${user.id}`));
  await expect(page.getByRole("heading", { name: user.username, level: 2 })).toBeVisible();
  // The cards below the header: the access card is the one with a table.
  await expect(page.getByRole("heading", { name: "Access", level: 3, exact: true })).toBeVisible();
  await expect(
    page.getByRole("heading", { name: "Sessions", level: 3, exact: true }),
  ).toBeVisible();
  await expectNoSidewaysScroll(page, "user page");
  await expectTouchHeight(page, "Add access", "user page");
  await expectTouchHeight(page, "Add to team", "user page");

  // The users list is the page people reach it from.
  await page.goto(at("/settings/access/users"));
  await expect(page.getByRole("table", { name: "Users" })).toBeVisible();
  await expectNoSidewaysScroll(page, "users list");
  await expectTouchHeight(page, "Create user", "users list");
});

test("the Backup page stacks its cards and has 44px buttons", async ({ page }) => {
  await page.goto(at("/settings/backup"));
  await expect(page.getByRole("heading", { name: "Back up and restore TierPlan" })).toBeVisible();
  for (const title of ["Download a backup", "Scheduled backups", "Restore from a backup"]) {
    await expect(page.getByRole("heading", { name: title, level: 3 })).toBeVisible();
  }
  await expectNoSidewaysScroll(page, "Backup page");
  await expectTouchHeight(page, "Download backup", "Backup page");
  await expectTouchHeight(page, "Check backup", "Backup page");
  await expectTouchHeight(page, "Save schedule", "Backup page");
});

test("the environment Access tab fits, and its grant dialog fits the screen", async ({ page }) => {
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  await page.goto(at(`/settings/environments/${env.id}/access`));
  await expect(page.getByRole("heading", { name: `Access to ${env.name}` })).toBeVisible();
  await expect(
    page.getByRole("table", { name: `People with access to ${env.name}` }),
  ).toBeVisible();
  await expectNoSidewaysScroll(page, "environment Access tab");
  await expectTouchHeight(page, "Add access", "environment Access tab");

  await page.getByRole("button", { name: "Add access", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Add access" });
  await expect(dialog).toBeVisible();
  // The three roles are listed in full inside it.
  await expect(dialog.getByRole("radio", { name: "Viewer" })).toBeVisible();
  // The dialog zooms in over 100ms, and a box measured meanwhile is scaled down
  // by a few percent: wait for it to settle before measuring anything.
  await dialog.evaluate(async (el) => {
    await Promise.all(el.getAnimations().map((a) => a.finished));
  });

  const box = await dialog.boundingBox();
  expect(box, "the dialog has a box").not.toBeNull();
  expect(
    box?.width ?? Number.POSITIVE_INFINITY,
    "the dialog is no wider than the screen minus 32px",
  ).toBeLessThanOrEqual(WIDTH - 32 + 0.5);
  expect(box?.x ?? -1, "the dialog starts inside the screen").toBeGreaterThanOrEqual(0);
  expect(
    (box?.x ?? 0) + (box?.width ?? 0),
    "the dialog ends inside the screen",
  ).toBeLessThanOrEqual(WIDTH);
  // Its own buttons are touch sized.
  await expectTouchHeight(dialog, "Cancel", "grant dialog");
  await expectNoSidewaysScroll(page, "grant dialog");
});

// expectPhoneWidth asserts the page is exactly as wide as the phone. On a phone a
// document that is too wide grows window.innerWidth itself (the layout viewport
// expands to fit it), so expectNoSidewaysScroll, which compares the two, cannot
// catch it: the width has to be compared with the screen's own 375.
async function expectPhoneWidth(page: Page, what: string): Promise<void> {
  const { scroll, inner } = await page.evaluate(() => ({
    scroll: document.scrollingElement?.scrollWidth ?? 0,
    inner: window.innerWidth,
  }));
  expect(inner, `${what}: the layout viewport grew to ${inner}px`).toBe(WIDTH);
  expect(scroll, `${what}: the document is ${scroll}px wide`).toBeLessThanOrEqual(WIDTH);
}

// expectInsideScreen asserts a box lies wholly inside the 375x812 window.
async function expectInsideScreen(target: Locator, what: string): Promise<void> {
  const box = await target.boundingBox();
  expect(box, `${what} has a box`).not.toBeNull();
  if (!box) return;
  expect(box.x, `${what} starts at x ${box.x}`).toBeGreaterThanOrEqual(0);
  expect(box.y, `${what} starts at y ${box.y}`).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width, `${what} ends at x ${box.x + box.width}`).toBeLessThanOrEqual(WIDTH);
  expect(box.y + box.height, `${what} ends at y ${box.y + box.height}`).toBeLessThanOrEqual(HEIGHT);
}

// A real phone is what UAT 7 used. A desktop browser resized to 375px does not grow
// its layout viewport for a too-wide page, so this needs mobile emulation (isMobile),
// and a Viewer: the instance admin can manage every credential and so never sees the
// visually hidden reason that makes the page too wide (G-05-7a, G-05-7b).
test("a Viewer on a phone sees Registries, Volumes and Networks at the width of the screen, and View details fits it", async ({
  browser,
  page,
}, info) => {
  test.setTimeout(180_000);
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  const name = retryName("e2e-mobile", info);
  const volume = "e2e-mobile-vol";
  const credential = await createCredentialAs(page.context(), {
    name,
    type: "generic",
    host: "registry.e2e.invalid:5000",
    username: "bot",
    secret: "e2e-throwaway-secret-1",
  });
  let context: BrowserContext | undefined;
  try {
    dind(`docker volume create ${volume}`);

    // The Viewer the access spec made: a retried spec makes viewer1-r1 as well, and
    // only the last one is the user of the attempt that passed.
    const res = await page.request.get(at("/api/users"));
    expect(res.ok()).toBe(true);
    const users = (await res.json()) as { username: string }[];
    const viewerName = users
      .map((u) => u.username)
      .filter((u) => u.startsWith("viewer1"))
      .sort()
      .at(-1);
    expect(viewerName, "the user the access spec created").toBeDefined();
    if (!viewerName) throw new Error("the access spec made no Viewer");

    context = await browser.newContext({
      baseURL: ORIGIN,
      storageState: { cookies: [], origins: [] },
      locale: "en-GB",
      timezoneId: "UTC",
      viewport: { width: WIDTH, height: HEIGHT },
      isMobile: true,
      hasTouch: true,
      deviceScaleFactor: 2,
    });
    const phone = await context.newPage();
    await trackPage(phone);
    await phone.goto(at("/login"));
    await phone.getByLabel("Username").fill(viewerName);
    await phone.getByLabel("Password", { exact: true }).fill(VIEWER_PASSWORD);
    await phone.getByRole("button", { name: "Sign in" }).click();
    await expect(phone.getByRole("button", { name: "User menu" })).toBeVisible();

    // The main menu: 18rem wide with the page visible beside it, a Close menu
    // button, closing when a page is chosen, and closing on a tap beside it
    // (G-05-7a, D-09).
    const toggle = phone.getByRole("button", { name: "Toggle sidebar" });
    const menu = phone.getByRole("dialog", { name: "Navigation" });
    const openMenu = async (what: string): Promise<void> => {
      await toggle.click();
      await expect(menu, what).toBeVisible();
      // The drawer slides in; a box measured meanwhile is off to one side.
      await menu.evaluate(async (el) => {
        await Promise.all(el.getAnimations().map((a) => a.finished));
      });
    };
    const expectNarrowMenu = async (what: string): Promise<void> => {
      const box = await menu.boundingBox();
      expect(box, `${what}: the menu has a box`).not.toBeNull();
      expect(box?.width ?? 0, `${what}: the menu is 18rem wide at most`).toBeLessThanOrEqual(288.5);
      expect((box?.x ?? 0) + (box?.width ?? 0), `${what}: the page shows beside it`).toBeLessThan(
        WIDTH,
      );
    };

    await openMenu("the menu opens");
    await expectNarrowMenu("before Registries");
    await menu.getByRole("button", { name: "Close menu" }).click();
    await expect(menu).toBeHidden();

    await openMenu("the menu opens again");
    await menu.getByRole("link", { name: "Registries", exact: true }).click();
    await expect(phone).toHaveURL(/\/tierplan\/registries/);
    await expect(menu).toBeHidden();
    await expect(phone.getByRole("button", { name: `Actions for ${name}` })).toBeVisible();
    await expectPhoneWidth(phone, "Registries");

    await openMenu("the menu opens on Registries");
    await expectNarrowMenu("on Registries");
    await phone.touchscreen.tap(360, 400);
    await expect(menu).toBeHidden();

    await phone.getByRole("button", { name: `Actions for ${name}` }).click();
    await phone.getByRole("menuitem", { name: "View details" }).click();
    const sheet = phone.getByRole("dialog");
    await expect(sheet).toBeVisible();
    // The sheet slides in; a box measured meanwhile is off to one side.
    await sheet.evaluate(async (el) => {
      await Promise.all(el.getAnimations().map((a) => a.finished));
    });
    await expectInsideScreen(sheet, "the View details sheet");
    const closes = sheet.getByRole("button", { name: "Close", exact: true });
    await expect(closes).toHaveCount(2);
    for (const close of await closes.all()) {
      await expectInsideScreen(close, "a Close button of View details");
    }
    await phone.keyboard.press("Escape");
    await expect(sheet).toBeHidden();

    for (const list of ["volumes", "networks"]) {
      await phone.goto(at(`/env/${env.id}/${list}`));
      await expect(phone.getByRole("table").first()).toBeVisible();
      await expectPhoneWidth(phone, `${list} list`);
    }
  } finally {
    await context?.close();
    await deleteCredentialAs(page.context(), credential.id);
    try {
      dind(`docker volume rm ${volume}`);
    } catch {
      // Already gone.
    }
  }
});

// The Containers, Volumes and Images lists keep every filter chip on the screen (G-06-2). They are
// covered here, on the standalone host TierPlan manages, and services.spec.ts covers Services and
// Nodes, because those two lists need the swarm that only the services story creates. The chips'
// counts arrive with each list's data and widen the chips, so a row is measured only once its last
// chip reads its final text.
test("the Containers, Volumes and Images lists keep every filter chip on a 375px screen", async ({
  page,
}) => {
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  await page.goto(at(`/env/${env.id}/containers`));
  const status = page.getByRole("group", { name: "Filter by status" });
  await expect(status.locator('[data-slot="toggle-group-item"]').last()).toHaveText(
    /^Unhealthy [\d,]+$/,
  );
  await expectChipsInsideScreen(page, status, "Containers list");
  await expectNoSidewaysScroll(page, "Containers list");

  // The Volumes chips carry no counts, so the row is measured once the list has loaded: its table,
  // or its empty state when no earlier test left a volume on the host.
  await page.goto(at(`/env/${env.id}/volumes`));
  await expect(
    page
      .getByRole("table")
      .or(page.getByRole("heading", { name: "No volumes" }))
      .first(),
  ).toBeVisible();
  const usage = page.getByRole("group", { name: "Filter by usage" });
  await expect(usage.locator('[data-slot="toggle-group-item"]').last()).toHaveText("Unused");
  await expectChipsInsideScreen(page, usage, "Volumes list");
  await expectNoSidewaysScroll(page, "Volumes list");

  await page.goto(at(`/env/${env.id}/images`));
  const images = page.getByRole("group", { name: "Filter images" });
  await expect(images.locator('[data-slot="toggle-group-item"]').last()).toHaveText(
    /^Unused [\d,]+$/,
  );
  await expectChipsInsideScreen(page, images, "Images list");
  await expectNoSidewaysScroll(page, "Images list");
});

// Phase 12 UAT: the Overview's Updates tab (Updates, Problems, Skipped and ignored, All) and the search
// page (All, Stacks, Services, Containers, Images, Networks) held their chips in a row that did not
// wrap, so the page was 436px and 584px wide at 390px. The rows wrap now, like the lists' above.
test("the Overview's Updates tab and the search page keep every filter chip on a 375px screen", async ({
  page,
}) => {
  await page.goto(at("/environments?tab=updates"));
  const show = page.getByRole("radiogroup", { name: "Show" });
  // The counts arrive with the data and widen the chips, so the row is measured once the first has its.
  await expect(show.locator('[data-slot="toggle-group-item"]').first()).toHaveText(
    /^Updates \([\d,]+\)$/,
  );
  await expectChipsInsideScreen(page, show, "Overview Updates tab");
  await expectNoSidewaysScroll(page, "Overview Updates tab");

  await page.goto(at("/search?q=web"));
  const type = page.getByRole("radiogroup", { name: "Type" });
  await expect(type.locator('[data-slot="toggle-group-item"]').last()).toHaveText(
    /^Networks \([\d,]+\)$/,
  );
  await expectChipsInsideScreen(page, type, "Search page");
  await expectNoSidewaysScroll(page, "Search page");
});

// G-09-10 (.planning/debug/stack-editor-footer-overlap-375.md): the editor's footer bar was one
// non-wrapping row of a fixed height, with the save status and three buttons that cannot shrink in
// it. At 375px the buttons alone needed 368px of a 343px bar, so the status box collapsed to 0px,
// "Unsaved changes" spilled out under the ghost Discard draft button and Discard draft sat 9px past
// the left edge. The decision (option a) is that the bar wraps at every width: what does not fit
// beside the buttons takes its own row, and what does not fit in a row goes to the next.

const FOOTER_STACK = "e2e-footer";
// A compose file whose image line is indented with a tab does not parse, so the review of it is
// answered at once with its problems and no registry lookups ("Fix 1 error first.").
const FOOTER_COMPOSE = "services:\n  web:\n\timage: busybox:1.36\n";

// expectFooterClear asserts that a footer's text lies inside the screen and inside the bar, that
// every control in the bar is inside the screen and the bar and (on a phone) 44px high, and that
// the text overlaps no control and no control overlaps another. It measures the text with a Range
// and not the element's box, because the defect is text spilling out of a 0px box.
async function expectFooterClear(
  page: Page,
  text: Locator,
  width: number,
  what: string,
): Promise<void> {
  const { scroll, inner, wide } = await page.evaluate(() => ({
    scroll: document.scrollingElement?.scrollWidth ?? 0,
    inner: window.innerWidth,
    // The elements whose right edge passes the window: what makes a page too wide.
    wide: [...document.querySelectorAll("body *")]
      .filter((el) => el.getBoundingClientRect().right > window.innerWidth + 0.5)
      .slice(0, 8)
      .map((el) => `${el.tagName.toLowerCase()}.${String(el.className).slice(0, 80)}`),
  }));
  expect(inner, `${what} at ${width}px: the layout viewport is ${inner}px`).toBe(width);
  // The page-wide check holds from 375px. At 320px the stack page's own tab strip (Overview,
  // Editor, History, Resources, in stack-detail-layout.tsx, outside the footer) is 369px wide and
  // makes the document scroll sideways: a separate gap, recorded as G-09-10b in the 09-38 SUMMARY.
  // There the check narrows to the bar, which is what this test is about.
  if (width >= 375) {
    expect(
      scroll,
      `${what} at ${width}px: the document is ${scroll}px wide (past the window: ${wide.join(" | ")})`,
    ).toBeLessThanOrEqual(width);
  }
  const barScroll = await page
    .locator('[data-slot="editor-footer"]')
    .evaluate((el) => ({ scroll: el.scrollWidth, client: el.clientWidth }));
  expect(
    barScroll.scroll,
    `${what} at ${width}px: the bar's content is ${barScroll.scroll}px in a ${barScroll.client}px bar`,
  ).toBeLessThanOrEqual(barScroll.client);

  const bar = page.locator('[data-slot="editor-footer"]');
  const barBox = await bar.boundingBox();
  expect(barBox, `${what} at ${width}px: the bar has a box`).not.toBeNull();
  if (!barBox) return;
  const barLine = `bar x ${barBox.x}..${barBox.x + barBox.width}, y ${barBox.y}..${barBox.y + barBox.height}`;

  const tolerance = 0.5;
  const textBox = await text.evaluate((el) => {
    const range = document.createRange();
    range.selectNodeContents(el);
    const r = range.getBoundingClientRect();
    return { x: r.x, y: r.y, width: r.width, height: r.height };
  });
  const textLine = `text x ${textBox.x}..${textBox.x + textBox.width}, y ${textBox.y}..${textBox.y + textBox.height}`;
  expect(textBox.width, `${what} at ${width}px: the text has width (${textLine})`).toBeGreaterThan(
    0,
  );
  expect(
    textBox.x,
    `${what} at ${width}px: the text starts on the screen (${textLine})`,
  ).toBeGreaterThanOrEqual(0);
  expect(
    textBox.x + textBox.width,
    `${what} at ${width}px: the text ends on the screen (${textLine})`,
  ).toBeLessThanOrEqual(width);
  expect(
    textBox.y,
    `${what} at ${width}px: the text starts inside the bar (${textLine}; ${barLine})`,
  ).toBeGreaterThanOrEqual(barBox.y - tolerance);
  expect(
    textBox.y + textBox.height,
    `${what} at ${width}px: the text ends inside the bar (${textLine}; ${barLine})`,
  ).toBeLessThanOrEqual(barBox.y + barBox.height + tolerance);

  const boxes: { name: string; x: number; y: number; width: number; height: number }[] = [];
  for (const control of await bar.locator("button, a").all()) {
    if (!(await control.isVisible())) continue;
    const box = await control.boundingBox();
    const name =
      (await control.innerText()).trim() ||
      (await control.getAttribute("aria-label")) ||
      "a control";
    expect(box, `${what} at ${width}px: "${name}" has a box`).not.toBeNull();
    if (!box) continue;
    const line = `"${name}" x ${box.x}..${box.x + box.width}, y ${box.y}..${box.y + box.height}; ${barLine}`;
    expect(box.x, `${what} at ${width}px: ${line} starts on the screen`).toBeGreaterThanOrEqual(0);
    expect(
      box.x + box.width,
      `${what} at ${width}px: ${line} ends on the screen`,
    ).toBeLessThanOrEqual(width);
    expect(box.y, `${what} at ${width}px: ${line} starts inside the bar`).toBeGreaterThanOrEqual(
      barBox.y - tolerance,
    );
    expect(
      box.y + box.height,
      `${what} at ${width}px: ${line} ends inside the bar`,
    ).toBeLessThanOrEqual(barBox.y + barBox.height + tolerance);
    if (width < 768) {
      expect(box.height, `${what} at ${width}px: ${line} is touch sized`).toBeGreaterThanOrEqual(
        TOUCH,
      );
    }
    const overX =
      Math.min(box.x + box.width, textBox.x + textBox.width) - Math.max(box.x, textBox.x);
    const overY =
      Math.min(box.y + box.height, textBox.y + textBox.height) - Math.max(box.y, textBox.y);
    expect(
      overX > tolerance && overY > tolerance,
      `${what} at ${width}px: the text (${textLine}) is drawn over ${line}`,
    ).toBe(false);
    boxes.push({ name, ...box });
  }
  for (const [i, a] of boxes.entries()) {
    for (const b of boxes.slice(i + 1)) {
      const overX = Math.min(a.x + a.width, b.x + b.width) - Math.max(a.x, b.x);
      const overY = Math.min(a.y + a.height, b.y + b.height) - Math.max(a.y, b.y);
      expect(
        overX > tolerance && overY > tolerance,
        `${what} at ${width}px: "${a.name}" overlaps "${b.name}"`,
      ).toBe(false);
    }
  }
}

// What the planning probe measured on the code before the wrap: the status 0px wide, Discard draft
// at x=-9, the saved text a 19-line column, the review reason bleeding outside the 56px bar at
// 320px, and text drawn over a button beside the expanded 256px sidebar at 768px. The test exists
// to catch that class of defect.
test("the stack editor and review footers keep their text off their buttons at 375px and 320px and beside the expanded sidebar at 768px (G-09-10)", async ({
  page,
}) => {
  test.setTimeout(180_000);
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  await removeStackIfPresent(page.context(), env.id, FOOTER_STACK);
  const created = await apiAs(page.context(), "POST", `/api/env/${env.id}/stacks`, {
    name: FOOTER_STACK,
    start: "upload",
    compose: FOOTER_COMPOSE,
  });
  expect(created.status(), `create ${FOOTER_STACK}: ${await created.text()}`).toBe(201);
  const { id } = (await created.json()) as { id: string };

  // At 768px the 256px sidebar is expanded, so the bar is squeezed as it is on a tablet.
  const phoneHeight = 812;
  const sizes = [
    { width: 375, height: phoneHeight },
    { width: 320, height: phoneHeight },
    { width: 768, height: 1024 },
  ];
  const checkAll = async (text: Locator, what: string): Promise<void> => {
    for (const { width, height } of sizes) {
      await page.setViewportSize({ width, height });
      if (width === 768) {
        await expect(page.locator('[data-slot="sidebar"]')).toHaveAttribute(
          "data-state",
          "expanded",
        );
      }
      await expectFooterClear(page, text, width, what);
    }
  };

  try {
    await page.goto(at(`/env/${env.id}/stacks/${id}/editor`));
    const footer = page.locator('[data-slot="editor-footer"]');
    const status = footer.getByRole("status");
    // Nothing is saved yet: one row, so the bar keeps the 56px it had before the wrap.
    await expect(status).toHaveText("No draft yet");
    await expect(footer.getByRole("button", { name: "Discard draft" })).toHaveCount(0);
    const oneRow = await footer.boundingBox();
    expect(oneRow?.height ?? 0, "the bar of an empty draft is one 56px row").toBeCloseTo(56, 0);

    await typeInEditor(page, "compose.yaml, YAML", `${FOOTER_COMPOSE}# saved\n`);
    await footer.getByRole("button", { name: "Save draft" }).click();
    await expect(status).toHaveText(/^Saved .+ by /);
    await checkAll(status, "editor, saved");

    // On a desktop beside the expanded sidebar the saved footer is still one 48px row.
    await page.setViewportSize({ width: 1024, height: 768 });
    await expect(page.locator('[data-slot="sidebar"]')).toHaveAttribute("data-state", "expanded");
    const desktop = await footer.boundingBox();
    expect(desktop?.height ?? 0, "the saved footer at 1024px is one 48px row").toBeCloseTo(48, 0);

    await page.setViewportSize({ width: 375, height: phoneHeight });
    await typeInEditor(page, "compose.yaml, YAML", `${FOOTER_COMPOSE}# edited\n`);
    await expect(status).toHaveText("Unsaved changes");
    await expect(footer.getByRole("button", { name: "Discard draft" })).toBeVisible();
    await checkAll(status, "editor, unsaved");

    // The review of a compose file that does not parse answers at once with its problems.
    await page.setViewportSize({ width: 375, height: phoneHeight });
    await openReview(page, FOOTER_STACK);
    const reason = footer.locator("p");
    await expect(reason).toHaveText(/^Fix \d+ errors? first\.$/);
    for (const { width, height } of sizes.slice(0, 2)) {
      await page.setViewportSize({ width, height });
      await expectFooterClear(page, reason, width, "review, reason");
    }
  } finally {
    await removeStackIfPresent(page.context(), env.id, FOOTER_STACK);
  }
});

// expectNoSidewaysDialog asserts that neither a dialog nor anything that scrolls inside it
// scrolls sideways.
async function expectNoSidewaysDialog(dialog: Locator, what: string): Promise<void> {
  const wide = await dialog.evaluate((root) =>
    [root, ...root.querySelectorAll("*")]
      .filter((el) => {
        const scrolls = el === root || ["auto", "scroll"].includes(getComputedStyle(el).overflowX);
        return scrolls && el.scrollWidth > el.clientWidth;
      })
      .map((el) => `${el.tagName} ${el.scrollWidth}>${el.clientWidth}`),
  );
  expect(wide, `${what}: scrolls sideways`).toEqual([]);
}

// expectDialogFits asserts that a dialog lies on the phone's screen and does not scroll sideways.
async function expectDialogFits(dialog: Locator, what: string): Promise<void> {
  await expectInsideScreen(dialog, what);
  await expectNoSidewaysDialog(dialog, what);
}

// expectReachable scrolls to a button and asserts that all of it is on the screen and that it
// is at least 44px high.
async function expectReachable(scope: Locator, name: string, what: string): Promise<void> {
  const button = scope.getByRole("button", { name, exact: true });
  await button.scrollIntoViewIfNeeded();
  await expect(button, `${what}: "${name}"`).toBeInViewport({ ratio: 1 });
  await expectTouchHeight(scope, name, what);
}

// The bulk dialogs of Phase 48 list many long names, which is what pushes a confirm button or a
// column off a phone. Each list is made long on purpose.
test("the bulk Remove dialog of 30 stopped containers and its results fit a 375px screen", async ({
  page,
}) => {
  test.setTimeout(180_000);
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  // The search keeps the selection to these, whatever earlier specs left stopped on the host.
  const prefix = "e2e-bulk375";
  const remove = `docker ps -aq --filter name=${prefix} | xargs -r docker rm -f >/dev/null`;
  const nameOf = (n: number) =>
    `${prefix}-${String(n).padStart(2, "0")}-a-stopped-container-with-a-very-long-name-indeed`;
  // One of them stays up when it is started again.
  const again = nameOf(1);
  importShellImage();
  dind(remove);
  dind(
    [
      `docker run -d --name ${again} ${SHELL_IMAGE} sleep 3600 >/dev/null && docker kill ${again} >/dev/null`,
      `for n in $(seq -w 2 30); do docker run -d --name ${prefix}-$n-a-stopped-container-with-a-very-long-name-indeed ${SHELL_IMAGE} sh -c 'exit 0' >/dev/null; done`,
      `docker wait $(docker ps -aq --filter name=${prefix}) >/dev/null`,
    ].join(" && "),
  );

  try {
    await page.goto(at(`/env/${env.id}/containers`));
    await page.getByRole("searchbox", { name: "Search containers" }).fill(prefix);
    // The search applies a moment after it is typed, and a selection asked for before that
    // belongs to the list without it, so it is dropped.
    await expect(page).toHaveURL(new RegExp(`[?&]q=${prefix}`));
    await page.getByRole("button", { name: "Select all stopped (30)" }).click();
    const bar = page.getByRole("toolbar", { name: "Bulk actions" });
    await expect(bar).toContainText("30 selected");
    await expectNoSidewaysScroll(page, "Containers list with 30 selected");

    // A phone's bar has room for two actions; Remove is under More.
    await bar.getByRole("button", { name: "More" }).click();
    await page.getByRole("menuitem", { name: "Remove…" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Remove 30 containers?" });
    await expect(dialog).toContainText(nameOf(30));
    await expectDialogFits(dialog, "Remove dialog");
    await expectNoSidewaysScroll(page, "Remove dialog");
    await expectReachable(dialog, "Remove 30 containers", "Remove dialog");

    // It starts after the page has decided what to send and before TierPlan hears of it, so
    // the dialog showed it stopped and the engine has it running.
    let started = false;
    await page.route("**/api/env/*/containers/remove", async (route) => {
      if (!started) {
        started = true;
        dind(`docker start ${again} >/dev/null`);
      }
      await route.continue();
    });
    await dialog.getByRole("button", { name: "Remove 30 containers" }).click();

    const toast = page.locator("[data-sonner-toast]").filter({ hasText: /^Removed/ });
    await expect(toast).toContainText("Removed 29 containers. 1 skipped", { timeout: 60_000 });
    // Something was left behind, so the results open by themselves.
    const results = page.getByRole("dialog", { name: "Remove results" });
    await expect(results).toContainText("It's running now, so it was left alone.");
    await expectDialogFits(results, "Remove results");
    await expectNoSidewaysScroll(page, "Remove results");
    await expectReachable(results, "Close results", "Remove results");
    expect(dind(`docker ps -a --filter name=${prefix} --format '{{.Names}} {{.State}}'`)).toBe(
      `${again} running`,
    );
  } finally {
    await page.unrouteAll({ behavior: "wait" });
    dind(remove);
  }
});

// The images of the test engine are all under an hour old, so TierPlan holds every one of them.
// The real list answer is taken and the hold taken off it, with the names a registry gives, and
// the delete is answered here: what is looked at is the page, and the engine is left alone.
test("the bulk delete dialog of images with long names and its results fit a 375px screen", async ({
  page,
}) => {
  const envs = await environmentsOf(page.context());
  const env = envs.find((e) => e.isLocalSocket);
  expect(env, "the managed Docker host").toBeDefined();
  if (!env) return;

  const prefix = "e2e-delete375";
  const remove = `docker image rm -f ${prefix}-a:1 ${prefix}-b:1 >/dev/null 2>&1 || true`;
  dind(remove);
  dind(
    `for n in a b; do root=$(mktemp -d); echo $n > "$root/$n"; tar -C "$root" -c . | docker import - ${prefix}-$n:1 >/dev/null; rm -rf "$root"; done`,
  );
  const long = "registry.example.test/platform/observability/metrics-collector-sidecar";
  const names: Record<string, string[]> = {
    [`${prefix}-a:1`]: [
      `${long}:2026.12.22-release-candidate`,
      `${long}:stable`,
      `${prefix}-a:1`,
      `${long}-with-debug-symbols:2026.12.22-release-candidate`,
    ],
    [`${prefix}-b:1`]: [`${long}@sha256:${"4f9a2c71".repeat(8)}`],
  };
  interface Listed {
    items: { id: string; repoTags: string[]; nodes: { nodeId: string; blocked?: unknown }[] }[];
  }
  const sent: { nodeId: string; imageId: string }[] = [];

  try {
    await page.route("**/api/env/*/images?*", async (route) => {
      const response = await route.fetch();
      const body = (await response.json()) as Listed;
      for (const item of body.items) {
        const given = names[item.repoTags[0] ?? ""];
        if (!given) continue;
        item.repoTags = given;
        for (const node of item.nodes) delete node.blocked;
      }
      await route.fulfill({ response, json: body });
    });
    await page.route("**/api/env/*/images/remove", async (route) => {
      const { targets } = route.request().postDataJSON() as { targets: typeof sent };
      sent.push(...targets);
      await route.fulfill({
        json: {
          bulkId: "00000000-0000-4000-8000-000000000375",
          results: targets.map((t, i) =>
            i === 0
              ? { ...t, result: "done" }
              : { ...t, result: "skipped", code: "kept", source: "label" },
          ),
        },
      });
    });

    await page.goto(at(`/env/${env.id}/images`));
    await page.getByRole("searchbox", { name: "Search images" }).fill(prefix);
    await expect(page.getByRole("table").first()).toContainText(long);
    await page.getByRole("checkbox", { name: "Select all unused images" }).check();
    const bar = page.getByRole("toolbar", { name: "Bulk actions" });
    await expect(bar).toContainText("2 selected");
    await expectNoSidewaysScroll(page, "Images list with 2 selected");

    await bar.getByRole("button", { name: "Remove…" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Delete 2 images?" });
    await expect(dialog).toContainText(`${long}-with-debug-symbols`);
    await dialog.getByRole("textbox").fill("delete 2 images");
    await expectDialogFits(dialog, "delete dialog");
    await expectNoSidewaysScroll(page, "delete dialog");
    await expectReachable(dialog, "Delete 2 images", "delete dialog");

    // On a desktop the list has a column for the node, which a dialog at the narrow width of a
    // plain confirmation cuts off. The width itself is asserted: here, on a standalone host, the
    // list has no such column, and it would not scroll sideways at the narrow width either.
    await page.setViewportSize({ width: 1280, height: 900 });
    const width = async () => (await dialog.boundingBox())?.width;
    await expect.poll(width, { message: "delete dialog on a desktop" }).toBe(560);
    await expectNoSidewaysDialog(dialog, "delete dialog on a desktop");
    // The classes it had before the fix (41c079db) leave the component's own width in charge, so
    // the assertion above tells the two apart.
    const swap = (from: string[], to: string[]) =>
      dialog.evaluate(
        (el, [out, into]) => {
          el.classList.remove(...out);
          el.classList.add(...into);
        },
        [from, to] as const,
      );
    const fixed = ["data-[size=default]:sm:max-w-140"];
    const before = ["sm:max-w-140", "data-[size=default]:sm:max-w-sm"];
    await swap(fixed, before);
    await expect.poll(width, { message: "delete dialog with the old classes" }).toBe(384);
    await swap(before, fixed);
    await page.setViewportSize({ width: WIDTH, height: HEIGHT });

    await dialog.getByRole("button", { name: "Delete 2 images" }).click();
    const results = page.getByRole("dialog", { name: "Delete results" });
    await expect(results).toContainText("Kept by the label tierplan.keep=true.");
    await expectDialogFits(results, "Delete results");
    await expectNoSidewaysScroll(page, "Delete results");
    await expectReachable(results, "Close results", "Delete results");
    expect(sent).toHaveLength(2);
  } finally {
    await page.unrouteAll({ behavior: "ignoreErrors" });
    dind(remove);
  }
});
