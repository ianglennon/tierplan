// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { describe, expect, it } from "vitest";

import {
  applyFindingsPatch,
  findingsSearchSchema,
  findingsSearchToUrl,
} from "@/features/vulns/findings-search";

describe("findingsSearchSchema", () => {
  it("gives the image grouping and nothing else for an empty search", () => {
    expect(findingsSearchSchema.parse({})).toEqual({ group: "image" });
  });

  it("round-trips every filter", () => {
    const parsed = findingsSearchSchema.parse({
      group: "cve",
      severity: "high",
      fixable: "nofix",
      showIgnored: "true",
      q: "openssl",
      env: "e1,e2",
    });
    expect(parsed).toEqual({
      group: "cve",
      severity: "high",
      fixable: "nofix",
      showIgnored: true,
      q: "openssl",
      env: "e1,e2",
    });
    expect(findingsSearchSchema.parse(findingsSearchToUrl(parsed))).toEqual(parsed);
  });

  it("reads showIgnored=true from the router as the boolean", () => {
    expect(findingsSearchSchema.parse({ showIgnored: true }).showIgnored).toBe(true);
    expect(findingsSearchSchema.parse({ showIgnored: false }).showIgnored).toBeUndefined();
  });

  it("drops a value it does not know instead of failing the page", () => {
    const parsed = findingsSearchSchema.parse({
      severity: "bogus",
      group: "x",
      fixable: "maybe",
      q: "a".repeat(201),
    });
    expect(parsed).toEqual({ group: "image" });
  });

  it("keeps a search of exactly 200 characters", () => {
    expect(findingsSearchSchema.parse({ q: "a".repeat(200) }).q).toHaveLength(200);
  });

  it("reads a number-like search as text", () => {
    expect(findingsSearchSchema.parse({ q: 2024 }).q).toBe("2024");
  });

  it("reads severity low as All", () => {
    expect(findingsSearchSchema.parse({ severity: "low" })).toEqual({ group: "image" });
  });

  it("lists each environment once and drops empty entries", () => {
    expect(findingsSearchSchema.parse({ env: "e1, e2,,e1" }).env).toBe("e1,e2");
    expect(findingsSearchSchema.parse({ env: ",," }).env).toBeUndefined();
  });
});

describe("findingsSearchToUrl", () => {
  it("leaves every default out of the URL", () => {
    expect(findingsSearchToUrl({ group: "image" })).toEqual({});
    expect(findingsSearchToUrl(findingsSearchSchema.parse({}))).toEqual({});
  });

  it("writes only what differs from the default", () => {
    expect(findingsSearchToUrl({ group: "cve", showIgnored: true, q: "x" })).toEqual({
      group: "cve",
      showIgnored: true,
      q: "x",
    });
  });
});

describe("applyFindingsPatch", () => {
  it("lays a patch over the current search and takes undefined out", () => {
    const prev = findingsSearchSchema.parse({ severity: "high", q: "ssl" });
    expect(applyFindingsPatch(prev, { severity: undefined, fixable: "fixable" })).toEqual({
      fixable: "fixable",
      q: "ssl",
    });
    expect(applyFindingsPatch(prev, { group: "image" })).toEqual({ severity: "high", q: "ssl" });
  });
});
