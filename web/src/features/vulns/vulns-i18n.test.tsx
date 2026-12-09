// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import "@/i18n";
import { useT } from "@/i18n/use-t";

afterEach(cleanup);

// Probe renders one key through useT, the way every screen of this phase will.
function Probe({ k, options }: { k: string; options?: Record<string, unknown> }) {
  const t = useT();
  return <p data-testid="out">{t(k, options)}</p>;
}

function words(k: string, options?: Record<string, unknown>): string {
  render(<Probe k={k} options={options} />);
  const text = screen.getByTestId("out").textContent ?? "";
  cleanup();
  return text;
}

describe("vulns core copy", () => {
  it("says None found and Critical through the vulns namespace", () => {
    expect(words("vulns.badge.clean.label")).toBe("None found");
    expect(words("vulns.severity.critical")).toBe("Critical");
  });

  it("interpolates the vulnerable tooltip with the exact words", () => {
    expect(
      words("vulns.badge.vulnerable.tooltip", {
        count: 7,
        threshold: "Medium (4.0)",
        breakdown: "2 Critical · 5 High",
        when: "2 hours ago",
      }),
    ).toBe("7 findings at or above Medium (4.0): 2 Critical · 5 High. Scanned 2 hours ago.");
    expect(
      words("vulns.badge.vulnerable.tooltip", {
        count: 1,
        threshold: "5.5",
        breakdown: "1 High",
        when: "now",
      }),
    ).toBe("1 finding at or above 5.5: 1 High. Scanned now.");
  });

  it("keeps clean wording to the clean state", () => {
    // T-34-04: no other badge state may read as clean.
    const others = [
      "not_scanned",
      "queued",
      "scanning",
      "failed",
      "stale_db",
      "unscannable",
      "agent_needed",
      "unavailable",
    ];
    for (const state of others) {
      expect(words(`vulns.badge.${state}.label`)).not.toBe("None found");
    }
    expect(words("vulns.tile.noneFound")).toBe("None found");
  });

  it("words the score line and an estimated score", () => {
    expect(words("vulns.score.line", { score: "9.8", version: "3.1", source: "nvd" })).toBe(
      "9.8 · v3.1 · nvd",
    );
    expect(words("vulns.score.estimated", { score: "7.0" })).toBe("7.0 est.");
  });

  it("has a plain reason for a code and for an unknown one", () => {
    expect(words("vulns.failReason.too_large")).toBe("the image is too large to scan");
    expect(words("vulns.failReason.unknown")).not.toContain("vulns.");
  });
});

describe("vulns area copy", () => {
  it("words the truncation footer", () => {
    expect(words("vulns.page.truncated", { shown: 500, total: 501 })).toBe(
      "Showing the first 500 of 501. Narrow the filters to see the rest.",
    );
  });

  it("pluralises the agent page title", () => {
    expect(words("vulns.agent.pageTitle", { count: 1 })).toBe(
      "Scanning needs an agent on 1 environment",
    );
    expect(words("vulns.agent.pageTitle", { count: 3 })).toBe(
      "Scanning needs an agent on 3 environments",
    );
  });

  it("words the scan progress with or without a plural count", () => {
    expect(words("vulns.scan.progress", { done: 3, total: 7 })).toBe("Scanning 3 of 7 images…");
    expect(words("vulns.scan.progress", { done: 0, total: 1, count: 1 })).toBe(
      "Scanning 0 of 1 image…",
    );
  });

  it("words the mute, ignore and settings actions", () => {
    expect(words("vulns.mute.undo")).toBe("Undo mute");
    expect(words("vulns.ignore.submit")).toBe("Ignore finding");
    expect(words("vulns.settings.tab")).toBe("Vulnerabilities");
    expect(words("vulns.ignore.title", { id: "CVE-2026-1" })).toBe("Ignore CVE-2026-1");
  });

  it("has its own copy for partial coverage with no rows", () => {
    expect(words("vulns.page.empty.partialNoRows.title")).toBe("Nothing found so far");
    expect(words("vulns.page.empty.partialNoRows.body", { count: 2 })).toBe(
      "2 images have not finished a scan yet, so this list may grow. The images scanned so far have nothing at or above these filters.",
    );
    // T-34-04: the clean copies are not the partial copy.
    expect(words("vulns.page.empty.clean.title")).not.toBe("Nothing found so far");
  });

  it("merges every area file into the one namespace", () => {
    expect(words("vulns.page.title")).toBe("Vulnerabilities");
    expect(words("vulns.envCard.originInherited")).toBe("Inherited from global");
    expect(words("vulns.db.refresh")).toBe("Refresh now");
    expect(words("vulns.settings.conflict.reload")).toBe("Reload settings");
    expect(words("vulns.about.title")).toBe("About the scanner");
  });
});
