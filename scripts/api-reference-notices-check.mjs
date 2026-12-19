// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//
// Fails when code inside the API reference page has no notice (plan 45-06, D-13,
// AM-05, T-45-16). Called by scripts/api-reference.sh after it has assembled
// tierplan-api-reference-licences.txt, on the page as the renderer made it, before those
// notices are embedded in the page (AM-10).
//
// It reads the licence banners the page carries: comments that start with an
// exclamation mark (the styled-components "/*!sc*/" markers are not banners) and
// comments with an @license, a Copyright or a Licence line. For each banner it takes
// the name of the library, when the banner gives one, and the copyright holder, when
// it gives one, and requires each to appear in the notices file. A banner that gives
// neither is an error too. DOMPurify and FlexSearch must also appear with the very
// version the page carries, so a tool update that brings a newer one fails until
// tools/api-reference/extra-notices.txt is updated.
//
// The match is deliberately a plain substring: a person reads what it prints, which
// is the banner with no notice, and decides what to add.
//
// Usage: node scripts/api-reference-notices-check.mjs PAGE NOTICES
import { readFileSync } from "node:fs";

const [pagePath, noticesPath] = process.argv.slice(2);
if (!pagePath || !noticesPath) {
  console.error("usage: api-reference-notices-check.mjs PAGE NOTICES");
  process.exit(2);
}
const page = readFileSync(pagePath, "utf8");
const notices = readFileSync(noticesPath, "utf8");
// The notices quote the banners, so a page that already holds them would find a copy of
// every banner in itself. The check judges the page's own code: give it the page as the
// renderer made it, before scripts/api-reference-notices-embed.mjs embed (AM-10).
if (/tierplan-licence-notices:(begin|end)/.test(page)) {
  console.error(
    "api-reference: the page already holds the licence notices section; this check must run on the page before they are embedded",
  );
  process.exit(1);
}

const LICENCE_WORDS = new Set(["MIT", "Apache", "Apache-2.0", "ISC", "BSD", "BSD-3-Clause", "MPL-2.0"]);
const MUST_HAVE_VERSION = ["DOMPurify", "FlexSearch"];

const seen = new Set();
const banners = [];
for (const match of page.matchAll(/\/\*[!*][\s\S]*?\*\//g)) {
  const raw = match[0];
  if (raw === "/*!sc*/") continue;
  const isBang = raw.startsWith("/*!");
  if (!isBang && !/@license|\bCopyright\b|\bLicence:/.test(raw)) continue;
  const lines = raw
    .replace(/^\/\*[!*]?/, "")
    .replace(/\*\/$/, "")
    // FlexSearch's banner sits inside a JavaScript string, so its line ends are the
    // two characters \r and \n as well as real ones.
    .split(/(?:\\r|\\n|\r|\n)+/)
    .map((l) => l.replace(/^\s*\*\s?/, "").trim())
    .filter((l) => l !== "");
  const key = lines.join("\n");
  if (key === "" || seen.has(key)) continue;
  seen.add(key);
  banners.push(lines);
}

function holderOf(lines) {
  for (const line of lines) {
    const m = line.match(
      /(?:Copyright:?|\(c\))\s*(?:\(c\)\s*)?(?:Copyright\s*)?(?:\d{4}(?:\s*-\s*(?:\d{4}|present))?,?\s*)?(.+)/i,
    );
    if (!m) continue;
    const holder = m[1]
      .split(/\s+(?:--|\|)\s|,\s*all rights reserved|\s+Date:/i)[0]
      .replace(/[\s.*]+$/, "")
      .trim();
    if (holder !== "") return holder;
  }
  return "";
}

function subjectOf(lines) {
  const text = lines.join(" ");
  const named = text.match(/(?:@license\s+)?([A-Za-z@][\w./@-]*?)(?:\.js)?\s+v?(\d+\.\d+\.\d+)/);
  if (named && !LICENCE_WORDS.has(named[1])) return { name: named[1], version: named[2] };
  const lic = text.match(/@license\s+([A-Za-z][\w.-]*)/);
  if (lic && !LICENCE_WORDS.has(lic[1])) return { name: lic[1], version: "" };
  const first = text.match(/^([A-Za-z][\w./-]*)\s+--/);
  if (first) return { name: first[1], version: "" };
  return { name: "", version: "" };
}

const problems = [];
const found = new Set();
for (const lines of banners) {
  const { name, version } = subjectOf(lines);
  const holder = holderOf(lines);
  const shown = lines.slice(0, 3).join(" | ").slice(0, 160);
  if (name === "" && holder === "") {
    problems.push(`a licence banner names neither a library nor a holder: ${shown}`);
    continue;
  }
  if (name !== "") found.add(name);
  if (name !== "" && !notices.includes(name)) {
    problems.push(`no notice for ${name}${version ? " " + version : ""}: ${shown}`);
  }
  if (holder !== "" && !notices.includes(holder)) {
    problems.push(`no notice names the holder "${holder}": ${shown}`);
  }
  if (MUST_HAVE_VERSION.includes(name)) {
    if (version === "") {
      problems.push(`the banner of ${name} gives no version to check: ${shown}`);
    } else if (!notices.includes(`${name} ${version}`)) {
      problems.push(`no notice for ${name} ${version} (the notices name another version or none): ${shown}`);
    }
  }
}
// A page whose banners moved out of reach of the patterns above must not pass quietly.
for (const need of MUST_HAVE_VERSION) {
  if (!found.has(need)) {
    problems.push(`the banner of ${need} was not found in the page; the patterns of this check need a look`);
  }
}

if (problems.length > 0) {
  for (const p of problems) console.error(`api-reference: ${p}`);
  process.exit(1);
}
console.log(`api-reference: ${banners.length} licence banners in the page, each with a notice`);
