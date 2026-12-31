// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// How the specs of the self-update project look at a screen: the one way to hold a screen to the
// width it is shown in, the pictures of it, the page's own waits and the parts they look for.

import type { Locator, Page } from "@playwright/test";

import { at, ORIGIN } from "./env";
import { expect, type PageTracker, PHONE, TOUCH } from "./helpers";
import { PASSWORD, type UpdateServer } from "./self-update-answers";

// What a page of a 375 px phone has at 200 % zoom.
export const ZOOMED = { width: 188, height: 406 } as const;

export const DESKTOP = { width: 1280, height: 860 } as const;

// How often the screen that waits asks (update-watch.ts).
export const PROBE_EVERY_MS = 2000;

export const card = (page: Page) => page.locator("[data-updating-card]");
// The layer the card lies on, which scrolls when the card is higher than the window.
export const overlay = (page: Page) => page.locator("body > div").filter({ has: card(page) });
export const lines = (page: Page) => card(page).locator('[data-slot="updating-lines"]');
export const lastUpdate = (page: Page) => page.locator("#last-update");
export const bell = (page: Page) => page.getByRole("button", { name: /^(Warnings|Notices)/ });
export const popover = (page: Page) => page.locator('[data-slot="popover-content"]');
export const see = (page: Page) => card(page).getByRole("button", { name: "See what happened" });
export const updateDialog = (page: Page, version: string) =>
  page.getByRole("dialog", { name: `Update TierPlan to ${version}`, exact: true });
export const button = (scope: Page | Locator, name: string) =>
  scope.getByRole("button", { name, exact: true });

// layoutFaults names whatever inside an element scrolls sideways, is cut off, runs out of its own
// box or out of the element. With code, a code block may scroll sideways inside itself, and what it
// holds is not looked at: codeFaults does that.
function layoutFaults(root: Element, code: boolean): string[] {
  const faults: string[] = [];
  const outer = root.getBoundingClientRect();
  if (outer.left < -1 || outer.right > window.innerWidth + 1) {
    faults.push(`the screen itself is not inside the window: ${outer.left} to ${outer.right}`);
  }
  for (const el of [root, ...root.querySelectorAll("*")]) {
    if (!(el instanceof HTMLElement) || el.closest(".sr-only")) continue;
    const block = code ? el.closest("pre") : null;
    if (block && block !== el) continue;
    const style = getComputedStyle(el);
    const box = el.getBoundingClientRect();
    if (style.visibility === "hidden" || box.width <= 1 || box.height <= 1) continue;
    const text = (el.textContent ?? "").trim();
    const name = `${el.tagName.toLowerCase()} "${text.slice(0, 50)}"`;
    // A code block that scrolls inside itself is as wide as it may be.
    const wider = !block && el.clientWidth > 0 && el.scrollWidth > el.clientWidth + 1;
    const own =
      el.matches("button, a, input") ||
      [...el.childNodes].some((n) => n.nodeType === Node.TEXT_NODE && n.textContent?.trim());
    if (wider && (style.overflowX === "auto" || style.overflowX === "scroll")) {
      faults.push(`scrolls sideways: ${name}`);
    } else if (wider && style.textOverflow === "ellipsis") {
      faults.push(`ends in an ellipsis: ${name}`);
    } else if (wider && text !== "" && (own || style.overflowX !== "visible")) {
      faults.push(`is cut off or runs out of its box: ${name}`);
    }
    if (style.webkitLineClamp !== "none" && el.scrollHeight > el.clientHeight + 1) {
      faults.push(`has lines cut off: ${name}`);
    }
    if (!own) continue;
    if (box.right > outer.right + 1 || box.left < outer.left - 1) {
      faults.push(`sticks out of the screen: ${name}`);
      continue;
    }
    // What a box around it hides from side to side. A box that starts before its parent is not
    // seen in any scroll width.
    for (let up = el.parentElement; up && up !== root; up = up.parentElement) {
      if (getComputedStyle(up).overflowX === "visible") continue;
      const clip = up.getBoundingClientRect();
      if (box.right > clip.right + 1 || box.left < clip.left - 1) {
        faults.push(`is hidden in part by the box around it: ${name}`);
      }
      break;
    }
  }
  return faults;
}

// codeFaults names the code blocks of an element that stick out of the window, that have a scroll of
// their own up and down or whose longest line cannot be reached to its end.
function codeFaults(root: Element): string[] {
  return [...root.querySelectorAll("pre")].flatMap((pre, i) => {
    const faults: string[] = [];
    const name = `code block ${i + 1}`;
    pre.scrollLeft = pre.scrollWidth;
    const box = pre.getBoundingClientRect();
    const text = pre.querySelector("code")?.getBoundingClientRect();
    if (box.right > window.innerWidth + 1 || box.left < -1) faults.push(`${name} sticks out`);
    if (!text || text.right > box.right + 1) faults.push(`${name}: its end is not reached`);
    if (pre.scrollHeight > pre.clientHeight + 1) faults.push(`${name} scrolls up and down`);
    pre.scrollLeft = 0;
    return faults;
  });
}

// Waits for the fonts and the finite animations: a box measured before them is not the box a person
// sees.
export async function settle(page: Page): Promise<void> {
  await page.evaluate(async () => {
    await document.fonts.ready;
    const finite = document
      .getAnimations()
      .filter((a) => Number.isFinite(a.effect?.getComputedTiming().endTime as number));
    await Promise.allSettled(finite.map((a) => a.finished));
  });
}

export interface Seen {
  page: Page;
  tracker: PageTracker;
  // What of the page is looked at.
  on: Locator[];
  // Its main buttons: whole, and 44 px high on a phone.
  buttons?: Locator[];
  // The page behind is not looked at, only what covers it.
  covering?: boolean;
  // What is looked at has commands, whose blocks scroll inside themselves.
  code?: boolean;
}

// A test's screens, in the order they were looked at, and the one way to look at one.
export function screens(server: Pick<UpdateServer, "unexpected">) {
  const looked: string[] = [];
  async function expectScreen(name: string, seen: Seen): Promise<void> {
    const { page, tracker, on, buttons = [], covering, code = false } = seen;
    for (const part of on) await expect(part, name).toBeVisible();
    await settle(page);
    const width = page.viewportSize()?.width ?? 0;
    if (!covering) {
      const scrolls = await page.evaluate(() => document.scrollingElement?.scrollWidth ?? 0);
      expect(scrolls, `${name}: the page scrolls sideways`).toBeLessThanOrEqual(width);
    }
    for (const part of on) {
      expect(await part.evaluate(layoutFaults, code), `${name}: layout`).toEqual([]);
      if (code) expect(await part.evaluate(codeFaults), `${name}: commands`).toEqual([]);
    }
    for (const target of buttons) {
      await target.scrollIntoViewIfNeeded();
      await expect(target, `${name}: a main button`).toBeInViewport({ ratio: 0.99 });
      const box = await target.boundingBox();
      if (width < 768) {
        expect(box?.height ?? 0, `${name}: a main button's height`).toBeGreaterThanOrEqual(TOUCH);
      }
    }
    tracker.assertNoCspViolations();
    tracker.assertSameOrigin(ORIGIN);
    expect(server.unexpected, `${name}: requests nothing answers`).toEqual([]);
    looked.push(name);
  }
  return { looked, expectScreen };
}

export async function picture(page: Page, name: string, of: Page | Locator = page): Promise<void> {
  const folder = process.env.TIERPLAN_E2E_SCREENS;
  if (!folder || page.viewportSize()?.width !== PHONE.width) return;
  await settle(page);
  await of.screenshot({ path: `${folder}/${name}.png`, animations: "disabled" });
}

// Looks at a screen at the width of a phone and of a desktop, and with zoomed also on a phone at
// 200 % zoom, and pictures it at each, the width in the name. Without a part to picture it is the whole page, from its top to its end. The page is left
// at the width of the phone.
export async function atBothWidths(
  page: Page,
  name: string,
  look: (name: string) => Promise<void>,
  of?: Locator,
  zoomed = false,
): Promise<void> {
  const folder = process.env.TIERPLAN_E2E_SCREENS;
  for (const viewport of [PHONE, DESKTOP, ...(zoomed ? [ZOOMED] : [])]) {
    await page.setViewportSize(viewport);
    const each = `${name}-${viewport.width}`;
    await look(each);
    if (!folder) continue;
    await settle(page);
    const options = { path: `${folder}/${each}.png`, animations: "disabled" } as const;
    if (of) await of.screenshot(options);
    else await page.screenshot({ ...options, fullPage: true });
  }
  await page.setViewportSize(PHONE);
}

// A new document on a page of the app. An address that differs from the current one by its anchor
// only would keep the document, so a blank one comes between.
export async function open(page: Page, path: string): Promise<void> {
  if (path.includes("#")) await page.goto("about:blank");
  await page.goto(at(path));
}

// The page's clock jumps, without running anything that waits: the next question it asks finds that
// this much time has passed.
export async function later(page: Page, ms: number): Promise<void> {
  const now = await page.evaluate(() => Date.now());
  await page.clock.setSystemTime(now + ms);
}

export async function pressUpdate(page: Page, version: string): Promise<Locator> {
  await button(page, `Update to ${version}`).click();
  const dialog = updateDialog(page, version);
  await expect(dialog).toBeVisible();
  return dialog;
}

export async function confirm(dialog: Locator): Promise<void> {
  await dialog.getByLabel("Your password", { exact: true }).fill(PASSWORD);
  await button(dialog, "Update now").click();
}

// The dialog's header and footer are in view with its middle at either end.
export async function expectFrame(dialog: Locator, what: string): Promise<void> {
  const body = dialog.locator('[data-slot="update-body"]');
  for (const end of [true, false]) {
    await body.evaluate((el, toEnd) => {
      el.scrollTop = toEnd ? el.scrollHeight : 0;
    }, end);
    for (const part of [
      dialog.getByRole("heading", { level: 2 }),
      dialog.locator("footer, [data-slot=dialog-footer]"),
    ]) {
      await expect(part, `${what}: header and footer`).toBeInViewport({ ratio: 0.99 });
    }
  }
}
