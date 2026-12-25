// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { ReleaseNotesMarkdown } from "@/features/settings/release-notes-markdown";
import "@/i18n";

// The renderer of release notes (REL-04; D-26, D-42; the UI spec's "Markdown element styles").
// The text is written on GitHub and shown to an instance admin, so it is data from outside.

// The real notes of v0.4.0, the one copy the Go tests use. jsdom replaces the URL class, so the path
// comes from the directory of this file; import.meta.dirname is vitest's, and not in the type.
const here = (import.meta as unknown as { dirname: string }).dirname;
const { readFileSync } = await vi.importActual<{
  readFileSync(path: string, encoding: "utf8"): string;
}>("node:fs");
const REAL_NOTES = readFileSync(
  `${here}/../../../../internal/release/releasetest/testdata/v0.4.0/notes.md`,
  "utf8",
);

afterEach(cleanup);

// jsdom has no layout, so it joins the words for a screen reader to the link's own with no space; a
// browser, where those words are a box of their own, puts one (e2e/tests/release-notices.spec.ts).
const newTab = (words: string) =>
  new RegExp(`^${words.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")} ?\\(opens in a new tab\\)$`);

const draw = (text: string) =>
  render(<ReleaseNotesMarkdown text={text} />).container.firstElementChild as HTMLElement;

const hasClasses = (el: Element | null, classes: string) => {
  expect(el).not.toBeNull();
  expect((el?.getAttribute("class") ?? "").split(" ")).toEqual(
    expect.arrayContaining(classes.split(" ")),
  );
};

describe("the elements of release notes", () => {
  it.each([
    ["# Words", "h4", "mt-4 border-b pb-1 text-sm font-semibold"],
    ["## Words", "h4", "mt-4 border-b pb-1 text-sm font-semibold"],
    ["### Words", "h5", "mt-4 text-sm font-semibold"],
    ["#### Words", "h6", "mt-2 text-xs font-semibold"],
    ["##### Words", "h6", "mt-2 text-xs font-semibold"],
    ["###### Words", "h6", "mt-2 text-xs font-semibold"],
    ["Words", "p", "mt-2"],
    ["- Words", "ul", "mt-2 list-disc pl-5"],
    ["- Words", "li", "mt-1"],
    ["1. Words", "ol", "mt-2 list-decimal pl-5"],
    ["`Words`", "code", "rounded bg-muted px-1 font-mono text-xs wrap-anywhere"],
    ["```\nWords\n```", "pre", "mt-2 overflow-x-auto rounded-md bg-muted p-2 text-xs"],
    ["> Words", "blockquote", "mt-2 border-l-2 pl-3 text-muted-foreground"],
    ["**Words**", "strong", "font-semibold"],
    ["*Words*", "em", "italic"],
    ["~~Words~~", "del", "line-through"],
  ])("draws %j as <%s>", (markdown, tag, classes) => {
    const root = draw(markdown);
    const el = root.querySelector(tag);
    hasClasses(el, classes);
    expect(el?.textContent?.trim()).toBe("Words");
  });

  it("draws a rule", () => {
    hasClasses(draw("a\n\n---\n\nb").querySelector("hr"), "my-4");
  });

  it("wraps long words, at the body size, with no space above the first block", () => {
    hasClasses(draw("Words"), "min-w-0 wrap-anywhere text-sm [&>*:first-child]:mt-0");
  });

  it("starts headings at h4, the level under a release, and gives none an id", () => {
    const root = draw("# a\n\n## b\n\n### c\n\nd[^1]\n\n[^1]: e");
    expect(root.querySelector("h1, h2, h3")).toBeNull();
    expect(root.querySelector("[id]")).toBeNull();
    // A footnote's link is inside the page, so it is plain text like any other such link.
    expect(root.querySelector("a")).toBeNull();
  });

  it("puts a table in a named region that scrolls and takes the focus", () => {
    draw("| Setting | Unset |\n|---|---|\n| one | two |");
    const region = screen.getByRole("region", { name: "Table in the release notes" });
    hasClasses(region, "mt-2 overflow-x-auto rounded-md border");
    expect(region.getAttribute("tabindex")).toBe("0");
    hasClasses(region.querySelector(":scope > table"), "w-full text-xs");
    hasClasses(region.querySelector("thead"), "bg-muted font-semibold");
    for (const cell of region.querySelectorAll("th, td")) {
      hasClasses(cell, "min-w-32 border-b px-2 py-1 text-left align-top wrap-break-word");
    }
    expect(Array.from(region.querySelectorAll("th"), (th) => th.getAttribute("scope"))).toEqual([
      "col",
      "col",
    ]);
    expect(region.querySelector("td")?.hasAttribute("scope")).toBe(false);
  });

  it("keeps the lines of a code block, which takes the focus and has a name", () => {
    draw("```sh\nmake one\nmake two\n```");
    const code = screen.getByRole("region", { name: "Code" });
    expect(code.tagName).toBe("PRE");
    expect(code.getAttribute("tabindex")).toBe("0");
    expect(code.textContent).toBe("make one\nmake two\n");
    expect(code.getAttribute("class")).not.toMatch(/whitespace-pre-wrap|wrap-anywhere/);
    // The look of inline code is taken back off the code inside the block.
    hasClasses(code, "[&>code]:bg-transparent [&>code]:p-0");
  });

  it("draws a task list without its boxes", () => {
    const root = draw("- [x] done\n- [ ] open");
    expect(root.querySelector("input")).toBeNull();
    expect(Array.from(root.querySelectorAll("li"), (li) => li.textContent?.trim())).toEqual([
      "done",
      "open",
    ]);
  });
});

describe("links in release notes", () => {
  it.each([
    ["[the docs](https://example.com/a#b)", "https://example.com/a#b", "the docs"],
    ["[the docs](http://example.com/)", "http://example.com/", "the docs"],
    ["[the docs](HTTPS://example.com/)", "HTTPS://example.com/", "the docs"],
    ["<https://example.com/x>", "https://example.com/x", "https://example.com/x"],
    ["www.example.com", "http://www.example.com", "www.example.com"],
  ])("opens %j in a new tab and says so", (markdown, href, words) => {
    draw(markdown);
    const link = screen.getByRole("link", { name: newTab(words) });
    expect(link.getAttribute("href")).toBe(href);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    expect(link.querySelector("span")?.getAttribute("class")).toBe("sr-only");
    hasClasses(link, "text-accent-ink focus-visible:ring-2");
  });

  // The words for a screen reader are not on the screen, so the space before them must not be
  // either: it would stand between the link and a full stop after it.
  it("leaves no space between a link and what follows it", () => {
    draw("see [the docs](https://example.com/).");
    const link = screen.getByRole("link", { name: newTab("the docs") });
    expect(link.querySelector("span")?.previousSibling?.textContent).toBe("the docs");
    expect(link.closest("p")?.textContent).toBe("see the docs (opens in a new tab).");
  });
});

// Nothing in a text from outside becomes an element that runs or loads, or a link of another scheme.
const harmless = (root: HTMLElement) => {
  expect(
    root.querySelector("script, img, iframe, input, style, object, embed, form, svg, video, a"),
  ).toBeNull();
  for (const el of root.querySelectorAll("*")) {
    for (const name of el.getAttributeNames()) {
      expect(name).not.toMatch(/^on|^(src|srcset|href|action|formaction|style)$/);
    }
  }
};

describe("hostile release notes", () => {
  it.each([
    ["a script block", "before\n\n<script>window.pwned = 1</script>\n\nafter"],
    ["a script in a line", "before <script>window.pwned = 1</script> after"],
    ["an image in Markdown", "before ![alt](https://evil.example/p.png) after"],
    ["an image by reference", "before ![alt][i] after\n\n[i]: https://evil.example/p.png"],
    ["an image in HTML", 'before <img src="https://evil.example/p.png" onerror="x()"> after'],
    ["an iframe", 'before\n\n<iframe src="https://evil.example"></iframe>\n\nafter'],
    ["an iframe in a line", 'before <iframe srcdoc="<script>x()</script>"></iframe> after'],
    ["an onclick in a line", 'before <span onclick="x()">mid</span> after'],
    ["an onclick block", 'before\n\n<div onclick="x()">mid</div>\n\nafter'],
    ["a style element", "before\n\n<style>body { display: none }</style>\n\nafter"],
    ["a javascript: link", "before [mid](javascript:x()) after"],
    ["an encoded javascript: link", "before [mid](javascript&#58;x()) after"],
    ["an upper-case javascript: link", "before [mid](JavaScript:x()) after"],
    ["a javascript: link by reference", "before [mid][l] after\n\n[l]: javascript:x()"],
    ["a data: link", "before [mid](data:text/html;base64,PHNjcmlwdD4=) after"],
    ["a protocol-relative link", "before [mid](//evil.example/x) after"],
    ["a relative link", "before [mid](/api/auth/logout) after"],
    ["a scheme with no slashes", "before [mid](https:evil.example) after"],
    ["an ftp autolink", "before <ftp://evil.example/x> after"],
    ["an e-mail autolink", "before mid@evil.example after"],
    ["a linked image of a dropped link", "before [![b](x.png)](javascript:x()) after"],
    ["an HTML comment", "before <!-- hidden --> after"],
  ])("renders %s as nothing but words", (_name, markdown) => {
    const root = draw(markdown);
    harmless(root);
    expect(root.textContent).toContain("before");
    expect(root.textContent).toContain("after");
    // Raw HTML is left out whole: it is not shown as text either.
    expect(root.textContent).not.toContain("<");
    expect(root.textContent).not.toContain("(opens in a new tab)");
  });

  it("keeps the words of a link whose address was dropped, as plain text", () => {
    const root = draw("see [the **bold** words](javascript:x()) here");
    harmless(root);
    expect(root.textContent).toBe("see the bold words here");
  });

  it("draws no link around an image it does not load, since it would be empty", () => {
    harmless(draw("[![badge](https://evil.example/b.png)](https://example.com/)"));
  });
});

describe("the real notes of v0.4.0", () => {
  it("renders them with their tables, whole, with no image and nothing from raw HTML", () => {
    const root = draw(REAL_NOTES);
    expect(root.querySelectorAll("table")).toHaveLength(3);
    expect(screen.getAllByRole("region", { name: "Table in the release notes" })).toHaveLength(3);
    expect(root.querySelector("img, input, script, iframe, h1, h2, h3")).toBeNull();
    expect(Array.from(root.querySelectorAll("h4"), (h) => h.textContent)).toContain("Upgrading");
    for (const link of root.querySelectorAll("a")) {
      expect(link.getAttribute("href")).toMatch(/^https?:\/\//);
    }
    const last = REAL_NOTES.trimEnd().split("\n").at(-1)?.replace(/^\* /, "") ?? "";
    expect(last).not.toBe("");
    expect(Array.from(root.querySelectorAll("li")).at(-1)?.textContent).toContain(last);
  });
});
