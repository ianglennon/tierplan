// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//
// The browser part of `make homepage-smoke` (plan 45-09, DOC-09, D-30, D-31): opens the
// Homepage dashboard in a real Chromium and reads what the TierPlan widget shows, because
// Homepage formats the numbers in the browser and only the rendered page can tell a dash
// from a NaN or an empty tile.
//
//   node e2e/homepage/render.mjs URL SERVICE LABELS_JSON [values|error]
//
// URL is Homepage's address as the browser reaches it. SERVICE is the name of the
// service's tile (the name in the page's YAML, `Fleet`). LABELS_JSON is the JSON array of
// the labels of the page's mappings, in order.
//
// values (the default): waits until Homepage's own proxy route has answered for SERVICE
// (without that, the tile's first state is a placeholder that looks like a dash), then until
// the tile shows exactly those labels, each with a value that is not empty, with a deadline
// and no fixed pause. Prints one JSON object of label and the text of its value, such as
// {"Need attention":"0","Failing":"0",...}. The text is exact: a dash, a zero and NaN are
// different answers.
//
// error: waits for the proxy route and then for the tile to say "API Error", opens its
// "Information" link and prints {"tile": the text of the tile, "blocks": how many values
// the tile shows, "info": what the link opened, one line per row}. What the link shows is
// the answer of TierPlan (a problem document), never the token. The caller keeps this
// output in its 0600 directory and prints only a verdict.
//
// A failure prints the labels and texts of the tile to stderr and exits 1. It prints no
// request, no header and no page source, and Playwright's own error text (which names
// selectors and addresses) is never passed on.
//
// DEADLINE_MS (default 45000) bounds every wait. The browser is closed on every path.
import { createRequire } from 'node:module';

// Resolves @playwright/test from e2e/node_modules, wherever the script is started from.
const require = createRequire(import.meta.url);
const { chromium } = require('@playwright/test');

const [url, service, labelsJson, mode = 'values'] = process.argv.slice(2);
if (!url || !service || !labelsJson || !['values', 'error'].includes(mode)) {
  console.error('usage: render.mjs URL SERVICE LABELS_JSON [values|error]');
  process.exit(2);
}
const labels = JSON.parse(labelsJson);
if (!Array.isArray(labels) || labels.length === 0) {
  console.error('LABELS_JSON must be a non-empty JSON array');
  process.exit(2);
}
const deadline = Number(process.env.DEADLINE_MS ?? 45000);

class Refusal extends Error {}

// Reads the tile of SERVICE: its text and the label and value of each block.
const readTile = (page) =>
  page.evaluate((name) => {
    const li = [...document.querySelectorAll('li.service')].find(
      (el) => el.querySelector('.service-name')?.textContent?.trim() === name,
    );
    if (!li) return null;
    return {
      text: li.innerText.replace(/\s+/g, ' ').trim(),
      blocks: [...li.querySelectorAll('.service-block')].map((b) => ({
        label: b.querySelector('.service-block-label')?.textContent?.trim() ?? '',
        text: b.querySelector('.service-block-value')?.textContent?.trim() ?? '',
      })),
    };
  }, service);

const frames = (page) =>
  page.evaluate(() => new Promise((res) => requestAnimationFrame(() => requestAnimationFrame(res))));

const browser = await chromium.launch();
let page;
let timer;
try {
  page = await (await browser.newContext()).newPage();

  // Homepage asks its own server for each widget; the answer of that route is what the tile
  // is drawn from, so the tile is read only after it has come.
  let answered;
  const proxyAnswer = new Promise((res) => (answered = res));
  page.on('response', (r) => {
    const u = new URL(r.url());
    if (u.pathname === '/api/services/proxy' && u.searchParams.get('service') === service) {
      answered(r);
    }
  });
  await page.goto(url, { waitUntil: 'domcontentloaded' });

  const late = new Promise((_, rej) => {
    timer = setTimeout(() => rej(new Refusal(`Homepage's proxy route did not answer for ${service} within ${deadline} ms`)), deadline);
  });
  const response = await Promise.race([proxyAnswer, late]);
  await response.body().catch(() => null);
  await frames(page);

  if (mode === 'values') {
    const want = JSON.stringify(labels);
    const ready = page.waitForFunction(
      ({ name, want }) => {
        const li = [...document.querySelectorAll('li.service')].find(
          (el) => el.querySelector('.service-name')?.textContent?.trim() === name,
        );
        if (!li) return false;
        const blocks = [...li.querySelectorAll('.service-block')];
        const got = blocks.map((b) => b.querySelector('.service-block-label')?.textContent?.trim() ?? '');
        if (JSON.stringify(got) !== want) return false;
        return blocks.every((b) => (b.querySelector('.service-block-value')?.textContent?.trim() ?? '') !== '');
      },
      { name: service, want },
      { timeout: deadline },
    );
    await Promise.race([ready, late]).catch(() => {
      throw new Refusal(`the tile of ${service} did not show the labels ${labels.join(', ')} with values within ${deadline} ms`);
    });
    clearTimeout(timer);
    const tile = await readTile(page);
    const out = {};
    for (const b of tile.blocks) out[b.label] = b.text;
    console.log(JSON.stringify(out));
  } else {
    const ready = page.waitForFunction(
      (name) => {
        const li = [...document.querySelectorAll('li.service')].find(
          (el) => el.querySelector('.service-name')?.textContent?.trim() === name,
        );
        return !!li && /API Error/.test(li.innerText);
      },
      service,
      { timeout: deadline },
    );
    await Promise.race([ready, late]).catch(() => {
      throw new Refusal(`the tile of ${service} did not show an error within ${deadline} ms`);
    });
    clearTimeout(timer);
    const tile = await readTile(page);
    // What the Information link shows is the lines that appear on the page when it opens.
    const lines = () =>
      page.evaluate(() =>
        document.body.innerText
          .split('\n')
          .map((x) => x.trim())
          .filter(Boolean),
      );
    const before = await lines();
    await page.locator('li.service', { hasText: service }).first().getByText('Information').first().click();
    await frames(page);
    const after = await lines();
    const left = new Map();
    for (const x of before) left.set(x, (left.get(x) ?? 0) + 1);
    const shown = after.filter((x) => {
      const n = left.get(x) ?? 0;
      if (n > 0) {
        left.set(x, n - 1);
        return false;
      }
      return true;
    });
    console.log(JSON.stringify({ tile: tile.text, blocks: tile.blocks.length, info: shown.join('\n') }));
  }
} catch (err) {
  const tile = page ? await readTile(page).catch(() => null) : null;
  console.error(`render: ${err instanceof Refusal ? err.message : 'the page could not be read'}`);
  if (tile) {
    for (const b of tile.blocks) console.error(`render: tile ${service}: ${b.label} = ${JSON.stringify(b.text)}`);
    console.error(`render: tile ${service}: text ${JSON.stringify(tile.text)}`);
  } else {
    console.error(`render: no tile named ${service} on the page`);
  }
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  await browser.close();
}
