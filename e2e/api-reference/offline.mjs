// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//
// Browser check of the built API reference (plan 45-03, DOC-07, AM-03): the page
// is opened from disk in a real Chromium, used the way a reader uses it (wait for
// the first operation, search for a word of the API, open the operation that the
// search finds, scroll to the end), closed, and every request that was attempted
// to anything but file, blob, data or about is printed. Any such request fails the
// check, and so does a page error. It also checks the licence notices that the page
// carries inside itself (AM-10): the section is there, closed, opens, shows its text
// (DOMPurify among it) at the reader's side of the sidebar and not under it, holds no
// element of its own, and the page can still be scrolled to its end. Run by
// `make api-reference-browser`:
//
//   node e2e/api-reference/offline.mjs build/api/tierplan-api-reference.html
//
// The one exception is the sidebar badge of Redoc, which asks for a remote logo.
// The page's content security policy (tools/api-reference/csp.hbs) blocks it before
// it leaves the browser: Chromium reports that request as failed with the reason
// "csp", and one console error names the policy. Exactly that pair is allowed,
// by URL and by reason. The same request with no policy in the page (a page built
// with the CLI's own template) was not blocked, and fails here by name.
//
// Every wait is a Playwright condition with a deadline: no fixed pause anywhere.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { chromium } from "@playwright/test";

const LOCAL_SCHEMES = new Set(["file:", "blob:", "data:", "about:"]);
const LOGO_URL = "https://cdn.redoc.ly/redoc/logo-mini-full.svg";
const TOKEN_LABEL = /tierplan-token:\s*(read|write|never|session-only|public)/;
const DEADLINE_MS = 30_000;

const target = process.argv[2];
if (!target || process.argv.length !== 3) {
  console.error("usage: node e2e/api-reference/offline.mjs <page.html>");
  process.exit(2);
}
const file = resolve(target);
let html;
try {
  html = readFileSync(file, "utf8");
} catch (err) {
  console.error(`offline: cannot read ${file}: ${err.message}`);
  process.exit(2);
}
// The page carries the extension when the spec it was built from does: the key with
// its value appears once per operation. The option that names it appears without one.
const carriesToken = html.includes('"x-tierplan-token":"');

const isLocal = (url) => LOCAL_SCHEMES.has(new URL(url).protocol);

const attempted = []; // every request to a non-local scheme: { method, url, request }
const routed = []; // the ones that reached the network layer and were aborted here
const failures = new Map(); // request -> the failure's errorText
const pageErrors = [];
const problems = [];
let word = "";

const browser = await chromium.launch();
try {
  const context = await browser.newContext({ viewport: { width: 1400, height: 900 } });
  await context.route(
    (url) => !LOCAL_SCHEMES.has(url.protocol),
    (route) => {
      routed.push(route.request().url());
      return route.abort();
    },
  );
  context.on("request", (request) => {
    if (!isLocal(request.url())) {
      attempted.push({ method: request.method(), url: request.url(), request });
    }
  });
  context.on("requestfailed", (request) => {
    failures.set(request, request.failure()?.errorText ?? "");
  });

  const page = await context.newPage();
  page.on("pageerror", (err) => pageErrors.push(`page error: ${err.message}`));
  page.on("console", (msg) => {
    if (msg.type() !== "error") return;
    const text = msg.text();
    // The policy's own report about the blocked logo.
    if (text.includes(LOGO_URL) && text.includes("Content Security Policy")) return;
    pageErrors.push(`console error: ${text}`);
  });

  await page.goto(pathToFileURL(file).href, { waitUntil: "load" });

  // 1. The introduction is the first thing on the page (D-12): its headings are in the
  // sidebar and its first section is in view. The operations sit behind the tag groups
  // under it, so the first group is opened, and then the first operation is on the page:
  // the first path that starts with /api/.
  await page.getByRole("heading", { name: "Sending a token" }).waitFor({ state: "visible", timeout: DEADLINE_MS });
  await page.locator('a[href="#/section/what-is-not-here"]').first().waitFor({ state: "visible", timeout: DEADLINE_MS });
  await page
    .locator('a[href^="#/"]:not([href="#/"]):not([href^="#/section/"])')
    .first()
    .click();
  const firstPath = page.getByText(/^\/api\//).first();
  await firstPath.waitFor({ state: "visible", timeout: DEADLINE_MS });
  const firstText = (await firstPath.innerText()).trim();
  // A word of the API: the segment after /api/ of that first operation.
  word = firstText.split("/").filter(Boolean)[1];
  if (!word) throw new Error(`no word to search for in the first operation path "${firstText}"`);

  // 2. Search for it and wait for a result: the dialog that holds the input lists
  // operations (their paths start with /api/) once the search has answered.
  // Inside Redoc's own root: the licence notices below it (AM-10) mention "search" too.
  await page.locator("#redoc").getByText("Search", { exact: false }).first().click();
  const input = page.getByPlaceholder("Search docs...");
  await input.waitFor({ state: "visible", timeout: DEADLINE_MS });
  await input.fill(word);
  const dialog = input.locator('xpath=ancestor::*[contains(., "to navigate")][1]');
  const result = dialog.getByText(/^\/api\//).first();
  await result.waitFor({ state: "visible", timeout: DEADLINE_MS });

  // 3. Open that operation's details: the dialog closes and the address moves to it.
  await result.click();
  await input.waitFor({ state: "detached", timeout: DEADLINE_MS });
  await page.waitForURL(/#\/.+\/.+/, { timeout: DEADLINE_MS });

  // 4. The token class the page was built with is shown on the operation (D-12).
  if (!carriesToken) {
    problems.push("the page has no x-tierplan-token in it: the spec it was built from lost the token class");
  } else {
    await page.getByText(TOKEN_LABEL).first().waitFor({ state: "visible", timeout: DEADLINE_MS });
  }

  // 5. Scroll to the end: every scrollable element, until each is at its bottom.
  const scrollToEnd = () =>
    page.waitForFunction(
      () => {
        // Elements that can scroll: the document, and boxes whose overflow lets them.
        const canScroll = (el) =>
          el === document.scrollingElement || ["auto", "scroll"].includes(getComputedStyle(el).overflowY);
        const scrollers = [document.scrollingElement, ...document.querySelectorAll("*")].filter(
          (el) => el && el.scrollHeight > el.clientHeight + 1 && canScroll(el),
        );
        let atBottom = true;
        for (const el of scrollers) {
          el.scrollTop = el.scrollHeight;
          if (el.scrollTop + el.clientHeight < el.scrollHeight - 2) atBottom = false;
        }
        return atBottom;
      },
      undefined,
      { timeout: DEADLINE_MS, polling: 250 },
    );
  await scrollToEnd();

  // 5b. The licence notices inside the page (AM-10): one section, collapsed, text that is
  // plain (no element inside it), and, once opened, visible in the part of the page that
  // is the reader's and not under Redoc's fixed sidebar.
  const section = page.locator("details#licence-notices");
  await section.waitFor({ state: "attached", timeout: DEADLINE_MS });
  const sections = await section.count();
  if (sections !== 1) problems.push(`the page has ${sections} licence notices sections, not 1`);
  const notices = page.locator("#licence-notices-text");
  if (await section.evaluate((el) => el.open)) problems.push("the licence notices section is open before anyone opened it");
  if (await notices.isVisible()) problems.push("the licence notices text is visible while its section is closed");
  await section.locator("summary").scrollIntoViewIfNeeded();
  await section.locator("summary").click();
  await notices.waitFor({ state: "visible", timeout: DEADLINE_MS });
  if (!(await section.evaluate((el) => el.open))) problems.push("clicking the summary did not open the licence notices");
  const shown = await notices.innerText();
  if (!shown.includes("DOMPurify")) problems.push("the opened licence notices do not mention DOMPurify");
  const elementsInside = await notices.locator("*").count();
  if (elementsInside !== 0) problems.push(`the licence notices text holds ${elementsInside} element(s); it must be plain text`);
  // Not under the sidebar: the element found at the text's first character and at the
  // summary is the section's own, and the text is wide enough to read.
  await notices.scrollIntoViewIfNeeded();
  const placement = await page.evaluate(() => {
    const own = document.querySelector("#licence-notices");
    const probe = (el) => {
      const r = el.getBoundingClientRect();
      const x = Math.min(Math.max(r.left + 8, 0), innerWidth - 1);
      const y = Math.min(Math.max(r.top + 8, 0), innerHeight - 1);
      const hit = document.elementFromPoint(x, y);
      return { covered: !hit || !own.contains(hit), width: r.width };
    };
    return { summary: probe(own.querySelector("summary")), text: probe(own.querySelector("pre")) };
  });
  if (placement.summary.covered) problems.push("the licence notices summary is covered by another element");
  if (placement.text.covered) problems.push("the licence notices text is covered by another element (the sidebar?)");
  if (placement.text.width < 400) problems.push(`the licence notices text is only ${Math.round(placement.text.width)}px wide`);
  // Opened, the page still scrolls to its end.
  await scrollToEnd();

  // 6. Close the page the way a reader leaves it. Redoc's telemetry (when a page was
  // built with it on) is sent from the page's pagehide and visibilitychange handlers, and
  // a request that an unloading document starts is not reported to Playwright. So fire
  // the events a browser fires on close while the page is still alive, let the network
  // go idle, and only then navigate away and close, so that what is sent on close is
  // recorded.
  await page.evaluate(() => {
    window.dispatchEvent(new Event("pagehide"));
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await page.waitForLoadState("networkidle", { timeout: DEADLINE_MS });
  await page.goto("about:blank", { waitUntil: "load" });
  await page.close();
  await context.close();
} catch (err) {
  problems.push(`the page could not be used: ${err.message.split("\n")[0]}`);
} finally {
  await browser.close();
}

// A request is fine only when it is the logo, and the policy stopped it.
const bad = attempted.filter((a) => !(a.url === LOGO_URL && failures.get(a.request) === "csp"));
for (const a of bad) {
  const how = routed.includes(a.url) ? "aborted here, it would have gone out" : `failed: ${failures.get(a.request) ?? "not reported"}`;
  console.error(`request to another host: ${a.method} ${a.url} (${how})`);
}
for (const e of pageErrors) console.error(e);
for (const p of problems) console.error(`offline: ${p}`);

if (bad.length > 0 || pageErrors.length > 0 || problems.length > 0) {
  console.error(
    `offline: FAIL ${file}: ${bad.length} outside request(s), ${pageErrors.length} page error(s), ${problems.length} other problem(s)`,
  );
  process.exit(1);
}
const blockedLogo = attempted.length - bad.length;
console.log(
  `offline: PASS ${file}: opened, searched "${word}", opened an operation, scrolled, opened the licence notices, closed; no request to another host` +
    (blockedLogo > 0 ? ` (${blockedLogo} blocked by the policy: the sidebar logo)` : ""),
);
