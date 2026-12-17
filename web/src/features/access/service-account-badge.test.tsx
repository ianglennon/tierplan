// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import "@/i18n";
import serviceAccountsCopy from "@/i18n/en/serviceaccounts.json";
import teamsCopy from "@/i18n/en/teams.json";

afterEach(() => cleanup());

describe("ServiceAccountBadge", () => {
  it("renders the text, hides the icon from assistive technology and never shrinks", () => {
    const { container } = render(<ServiceAccountBadge />);
    const root = screen.getByText("Service account");
    expect(root.className).toContain("shrink-0");
    const svg = container.querySelector("svg");
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute("aria-hidden")).toBe("true");
  });
});

// leaves lists every string of a copy tree with its dotted path.
function leaves(node: unknown, path: string): Array<[string, unknown]> {
  if (node !== null && typeof node === "object") {
    return Object.entries(node).flatMap(([k, v]) => leaves(v, `${path}.${k}`));
  }
  return [[path, node]];
}

const EMOJI = /\p{Extended_Pictographic}/u;

describe("serviceAccounts copy contract", () => {
  const all = leaves(serviceAccountsCopy.serviceAccounts, "serviceAccounts");

  it("holds only non-empty strings with no emoji", () => {
    expect(all.length).toBeGreaterThan(80);
    for (const [path, value] of all) {
      expect(typeof value, path).toBe("string");
      expect((value as string).trim().length, path).toBeGreaterThan(0);
      expect(EMOJI.test(value as string), path).toBe(false);
    }
  });

  it("puts typographic quotes, never straight ones, around {{query}} and {{name}}", () => {
    for (const [path, value] of all) {
      expect(/"[^"]*\{\{(query|name)\}\}/.test(value as string), path).toBe(false);
    }
    expect(serviceAccountsCopy.serviceAccounts.list.noMatch).toContain("“{{query}}”");
    expect(serviceAccountsCopy.serviceAccounts.delete.body).toContain("“{{name}} (deleted)”");
  });

  it("gives the three counted lines their _one and _other forms", () => {
    const sa = serviceAccountsCopy.serviceAccounts;
    expect(sa.list.caption_one).toContain("{{count}}");
    expect(sa.list.caption_other).toContain("{{count}}");
    expect(sa.disable.liveTokens_one).toContain("{{count}}");
    expect(sa.disable.liveTokens_other).toContain("{{count}}");
    expect(sa.delete.liveTokens_one).toContain("{{count}}");
    expect(sa.delete.liveTokens_other).toContain("{{count}}");
  });

  it("does not copy a reused key", () => {
    const paths = all.map(([p]) => p);
    for (const reused of ["mutationFailed", "unreachable", "rateLimited", "stale", "gone"]) {
      expect(
        paths.filter((p) => p.endsWith(`.${reused}`)),
        reused,
      ).toEqual([]);
    }
  });

  it("adds the three impact keys to teams.json", () => {
    const impact = teamsCopy.teams.impact;
    expect(impact.liveTokens_one).toBe("{{count}} live token");
    expect(impact.liveTokens_other).toBe("{{count}} live tokens");
    expect(impact.noLiveTokens).toBe("No live tokens");
  });
});
