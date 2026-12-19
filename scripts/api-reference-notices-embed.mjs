// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//
// Puts the licence notices inside the API reference page, and checks that they are
// there (plan 45-06, AM-10). A page that someone passes on alone then carries its
// notices. tierplan-api-reference-licences.txt stays a separate release asset.
//
// The page template (tools/api-reference/csp.hbs) holds one placeholder comment at the
// bottom of the body. `embed` replaces it with
//
//   <!-- tierplan-licence-notices:begin -->
//   <details id="licence-notices"><summary>Licence notices</summary>
//   <pre id="licence-notices-text">THE TEXT, HTML-ESCAPED</pre></details>
//   <!-- tierplan-licence-notices:end -->
//
// (on one line, no whitespace added). The section is closed until a reader opens it.
//
// Commands:
//   embed  PAGE NOTICES   rewrite PAGE in place; fails unless the placeholder is there
//                         exactly once and no section is
//   verify PAGE NOTICES   fails unless the section is there exactly once, has exactly the
//                         shape above (no tag, link or script in the text, every & an
//                         entity this script writes), the placeholder is gone, and the text
//                         unescaped equals NOTICES byte for byte
//   strip  PAGE OUT       write PAGE without the section to OUT (fails on a malformed
//                         section); this is what scripts/api-reference-check.sh examines,
//                         so the plain-text URLs of the notices never loosen its host check
//
// Exit 0 when fine, 1 with one "api-reference-notices:" line per problem, 2 on bad use.
import { readFileSync, writeFileSync } from "node:fs";

const PLACEHOLDER = "<!-- tierplan-licence-notices:here -->";
const BEGIN = "<!-- tierplan-licence-notices:begin -->";
const END = "<!-- tierplan-licence-notices:end -->";
const OPEN = '<details id="licence-notices"><summary>Licence notices</summary><pre id="licence-notices-text">';
const CLOSE = "</pre></details>";

const ESCAPES = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
const UNESCAPES = { "&amp;": "&", "&lt;": "<", "&gt;": ">", "&quot;": '"', "&#39;": "'" };

const escapeText = (text) => text.replace(/[&<>"']/g, (c) => ESCAPES[c]);
// One pass, so "&amp;lt;" becomes "&lt;" and not "<".
const unescapeText = (text) => text.replace(/&(?:amp|lt|gt|quot|#39);/g, (e) => UNESCAPES[e]);

function count(haystack, needle) {
  let n = 0;
  for (let i = haystack.indexOf(needle); i !== -1; i = haystack.indexOf(needle, i + needle.length)) n++;
  return n;
}

// Finds the section in a page. Returns { problems, text, start, end }: `text` is the
// unescaped notice text when the section is well formed, start..end the span to cut.
function findSection(page) {
  const problems = [];
  const begins = count(page, BEGIN);
  const ends = count(page, END);
  if (begins === 0 && ends === 0) {
    return { problems: ["the page has no licence notices section"] };
  }
  if (begins !== 1 || ends !== 1) {
    return {
      problems: [`the licence notices section must appear exactly once: ${begins} begin marker(s), ${ends} end marker(s)`],
    };
  }
  const start = page.indexOf(BEGIN);
  const end = page.indexOf(END);
  if (end < start) return { problems: ["the end marker of the licence notices section comes before its begin marker"] };
  const inner = page.slice(start + BEGIN.length, end);
  if (!inner.startsWith(OPEN) || !inner.endsWith(CLOSE)) {
    problems.push("the licence notices section is not the expected details and pre element and nothing else");
    return { problems };
  }
  const body = inner.slice(OPEN.length, inner.length - CLOSE.length);
  if (/[<>]/.test(body)) {
    problems.push("the licence notices section holds a tag or an unescaped < or >: it must be plain escaped text");
  }
  if (/&(?!(?:amp|lt|gt|quot|#39);)/.test(body)) {
    problems.push("the licence notices section holds an & that is not one of the escapes &amp; &lt; &gt; &quot; &#39;");
  }
  if (problems.length > 0) return { problems };
  return { problems, text: unescapeText(body), start, end: end + END.length };
}

function main() {
  const [command, pagePath, second] = process.argv.slice(2);
  if (!["embed", "verify", "strip"].includes(command) || !pagePath || !second || process.argv.length !== 5) {
    console.error("usage: api-reference-notices-embed.mjs embed|verify PAGE NOTICES | strip PAGE OUT");
    process.exit(2);
  }
  const page = readFileSync(pagePath, "utf8");
  const problems = [];

  if (command === "embed") {
    const notices = readFileSync(second, "utf8");
    if (notices === "") problems.push(`${second} is empty`);
    const holders = count(page, PLACEHOLDER);
    if (holders !== 1) {
      problems.push(`the page template must hold the placeholder ${PLACEHOLDER} exactly once, it holds it ${holders} time(s)`);
    }
    if (count(page, BEGIN) + count(page, END) !== 0) problems.push("the page already holds a licence notices section");
    if (problems.length === 0) {
      const section = BEGIN + OPEN + escapeText(notices) + CLOSE + END;
      // A function, so a "$" in the text is never read as a replacement pattern.
      writeFileSync(pagePath, page.replace(PLACEHOLDER, () => section));
    }
  } else if (command === "verify") {
    const notices = readFileSync(second, "utf8");
    const found = findSection(page);
    problems.push(...found.problems);
    if (found.problems.length === 0 && found.text !== notices) {
      problems.push(
        `the licence notices in the page differ from ${second}: ${found.text.length} characters in the page, ${notices.length} in the file`,
      );
    }
    if (count(page, PLACEHOLDER) !== 0) problems.push("the placeholder of the template is still in the page");
  } else {
    const found = findSection(page);
    problems.push(...found.problems);
    if (found.problems.length === 0) writeFileSync(second, page.slice(0, found.start) + page.slice(found.end));
  }

  if (problems.length > 0) {
    for (const p of problems) console.error(`api-reference-notices: ${p}`);
    process.exit(1);
  }
}

main();
