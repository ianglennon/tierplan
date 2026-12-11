// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it, vi } from "vitest";

import { CREDITS, CREDITS_DOCS_HASH, type Credit, creditsDocsUrl, NVD_NOTICE } from "./credits";

// The credits are one list (credits.ts) drawn on Settings > About and written out in
// docs/vulnerabilities.md (FIND-05, D-03, D-04). This test is what stops the two drifting: it fails
// when a source name or the NVD sentence is missing from the docs section.

// The file lives at the repository root. jsdom replaces the URL class, so the path comes from the
// directory of this file; import.meta.dirname is vitest's, and not in the type.
const here = (import.meta as unknown as { dirname: string }).dirname;
const { readFileSync } = await vi.importActual<{
  readFileSync(path: string, encoding: "utf8"): string;
}>("node:fs");
const docs = readFileSync(`${here}/../../../../docs/vulnerabilities.md`, "utf8");

const HEADING = "## Data sources and credits";

// sectionOf cuts the section from its heading to the next level-2 heading (or the end of the file).
function sectionOf(text: string): string {
  const start = text.split("\n").indexOf(HEADING);
  if (start < 0) return "";
  const lines = text.split("\n").slice(start);
  const end = lines.findIndex((l, i) => i > 0 && l.startsWith("## "));
  return (end < 0 ? lines : lines.slice(0, end)).join("\n");
}

// missingFromDocs returns every source name, and the NVD sentence, that the docs section lacks.
function missingFromDocs(
  section: string,
  credits: readonly Pick<Credit, "name">[],
  nvd: string,
): string[] {
  const missing = credits.filter((c) => !section.includes(c.name)).map((c) => c.name);
  if (!section.includes(nvd)) missing.push(nvd);
  return missing;
}

const section = sectionOf(docs);
const count = (text: string, needle: string) => text.split(needle).length - 1;

describe("the credits list and docs/vulnerabilities.md", () => {
  it("holds at least the 15 sources of the contract, each with a name, a licence and a notice", () => {
    expect(CREDITS.length).toBeGreaterThanOrEqual(15);
    for (const c of CREDITS) {
      expect(c.name).not.toBe("");
      expect(c.licence).not.toBe("");
      expect(c.notice).not.toBe("");
      expect(c.url).toMatch(/^https:\/\//);
      expect(c.licenceUrl).toMatch(/^https:\/\//);
    }
    expect(new Set(CREDITS.map((c) => c.name)).size).toBe(CREDITS.length);
  });

  it("lists neither the feeds that ask for nothing nor a copyright line for Chainguard", () => {
    const text = JSON.stringify(CREDITS);
    expect(text).not.toMatch(/OSV|Unlicense|CC0/);
    const wolfi = CREDITS.find((c) => c.name.startsWith("Wolfi"));
    expect(wolfi?.notice).toContain("created by Chainguard");
    expect(wolfi?.notice).not.toMatch(/\(c\)|copyright/i);
  });

  it("finds the section in the docs, in the table of contents and under its own anchor", () => {
    expect(section.startsWith(HEADING)).toBe(true);
    expect(docs).toContain(`(#${CREDITS_DOCS_HASH})`);
    expect(creditsDocsUrl()).toBe(
      `https://github.com/ianglennon/tierplan/blob/main/docs/vulnerabilities.md#${CREDITS_DOCS_HASH}`,
    );
    // The folded Java todo is untouched by this section.
    expect(docs).toContain("## What the offline scanner misses: Java");
  });

  it("finds every source name and the NVD sentence in the real docs section", () => {
    expect(missingFromDocs(section, CREDITS, NVD_NOTICE)).toEqual([]);
  });

  it("finds every source link, licence link and notice in the real docs section", () => {
    for (const c of CREDITS) {
      expect(section, c.name).toContain(c.url);
      expect(section, c.name).toContain(c.licenceUrl);
      expect(section, c.name).toContain(c.notice);
    }
  });

  it("names the source that was cut when one row's name is removed from a copy (seeded failure)", () => {
    for (const c of CREDITS) {
      const cut = section.split(c.name).join("");
      expect(missingFromDocs(cut, CREDITS, NVD_NOTICE), c.name).toContain(c.name);
    }
    const one = CREDITS[0] as Credit;
    expect(missingFromDocs(section.split(one.name).join(""), CREDITS, NVD_NOTICE)).toEqual([
      one.name,
    ]);
  });

  it("names the NVD sentence when it is cut from a copy (seeded failure)", () => {
    const cut = section.split(NVD_NOTICE).join("");
    expect(missingFromDocs(cut, CREDITS, NVD_NOTICE)).toEqual([NVD_NOTICE]);
  });

  it("finds nothing at all in an empty section, so a missing heading cannot pass", () => {
    expect(sectionOf("# Title\n\nNo credits here.\n")).toBe("");
    expect(missingFromDocs("", CREDITS, NVD_NOTICE)).toHaveLength(CREDITS.length + 1);
  });

  it("holds the MIT text once and the Apache-2.0 text once", () => {
    expect(count(section, "Permission is hereby granted, free of charge")).toBe(1);
    expect(count(section, "TERMS AND CONDITIONS FOR USE, REPRODUCTION, AND DISTRIBUTION")).toBe(1);
    expect(section).toContain("### MIT licence text");
    expect(section).toContain("### Apache License 2.0 text");
  });
});
