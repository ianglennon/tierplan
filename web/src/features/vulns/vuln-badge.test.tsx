// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import { VulnBadge, type VulnBadgeProps } from "@/features/vulns/vuln-badge";
import "@/i18n";
import { TestRouter } from "@/test-router";
import { vulnCoverage, vulnVerdict } from "@/test-vulns";

afterEach(cleanup);

const HOUR = 3_600_000;
const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
const ahead = (ms: number) => new Date(Date.now() + ms).toISOString();

function draw(props: VulnBadgeProps) {
  return render(
    <TestRouter>
      <TooltipProvider>
        <VulnBadge {...props} />
      </TooltipProvider>
    </TestRouter>,
  );
}

const badge = () => screen.getByTestId("vuln-badge");

// The words a badge reads out as its description: the same text as its tooltip.
function described(el: HTMLElement): string {
  const id = el.getAttribute("aria-describedby");
  expect(id).toBeTruthy();
  return document.getElementById(id ?? "")?.textContent ?? "";
}

interface Row {
  name: string;
  props: VulnBadgeProps;
  icon: string;
  tone: string;
  words: string;
}

const ROWS: Row[] = [
  {
    name: "vulnerable",
    props: { state: "vulnerable", verdict: vulnVerdict({ notifyCritical: 1 }) },
    icon: "ShieldAlert",
    tone: "text-status-offline-text",
    words: "1 Critical",
  },
  {
    name: "clean",
    props: { state: "clean", verdict: vulnVerdict(), scannedAt: ago(HOUR) },
    icon: "ShieldCheck",
    tone: "text-muted-foreground",
    words: "None found",
  },
  {
    name: "not_scanned",
    props: { state: "not_scanned" },
    icon: "CircleDashed",
    tone: "text-muted-foreground",
    words: "Not scanned",
  },
  {
    name: "queued",
    props: { state: "queued" },
    icon: "Clock",
    tone: "text-muted-foreground",
    words: "Queued",
  },
  {
    name: "scanning",
    props: { state: "scanning" },
    icon: "Loader2Icon",
    tone: "motion-safe:animate-spin",
    words: "Scanning…",
  },
  {
    name: "failed",
    props: { state: "failed", failCode: "timeout" },
    icon: "TriangleAlert",
    tone: "text-status-warning-text",
    words: "Scan failed",
  },
  {
    name: "stale_db stale",
    props: { state: "stale_db", dbLevel: "stale", dbAgeDays: 4 },
    icon: "History",
    tone: "text-status-warning-text",
    words: "DB out of date",
  },
  {
    name: "stale_db escalated",
    props: { state: "stale_db", dbLevel: "escalated", dbAgeDays: 8 },
    icon: "History",
    tone: "text-status-offline-text",
    words: "DB out of date",
  },
  {
    name: "unscannable",
    props: { state: "unscannable", reason: "agent_needs_update" },
    icon: "ShieldOff",
    tone: "text-muted-foreground",
    words: "Can't scan",
  },
  {
    name: "agent_needed",
    props: { state: "agent_needed" },
    icon: "Unplug",
    tone: "text-muted-foreground",
    words: "Agent needed",
  },
  {
    name: "unavailable",
    props: { state: "unavailable" },
    icon: "Info",
    tone: "text-muted-foreground",
    words: "Unavailable",
  },
  {
    name: "no_images",
    props: { state: "no_images" },
    icon: "CircleOff",
    tone: "text-muted-foreground",
    words: "No running images",
  },
];

describe("VulnBadge states", () => {
  for (const row of ROWS) {
    it(`draws ${row.name} with its own icon, its tone on the icon only and its words`, () => {
      draw(row.props);
      const icon = screen.getByTestId(`vuln-icon-${row.icon}`);
      expect(icon.getAttribute("class")).toContain(row.tone);
      expect(icon.getAttribute("aria-hidden")).toBe("true");
      // The tone is on the icon alone: the words keep the foreground or muted text colour.
      for (const token of row.tone.split(" "))
        expect(badge().classList.contains(token)).toBe(false);
      expect(badge().textContent).toBe(row.words);
      // Only clean has ShieldCheck and "None found".
      if (row.name !== "clean") {
        expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
        expect(badge().textContent).not.toBe("None found");
      }
    });
  }

  it("never puts a link around a state that is not vulnerable", () => {
    for (const row of ROWS.filter((r) => r.name !== "vulnerable")) {
      draw(row.props);
      expect(screen.queryByRole("link")).toBeNull();
      cleanup();
    }
  });

  it("makes each non-vulnerable state a focusable span described by its tooltip text", () => {
    for (const row of ROWS.filter((r) => r.name !== "vulnerable")) {
      draw(row.props);
      expect(badge().tagName).toBe("SPAN");
      expect(badge().getAttribute("tabindex")).toBe("0");
      expect(described(badge())).not.toBe("");
      cleanup();
    }
  });

  it("reads a vulnerable state with no counts as unavailable, never as clean", () => {
    draw({ state: "vulnerable" });
    expect(badge().textContent).toBe("Unavailable");
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
  });
});

describe("VulnBadge vulnerable", () => {
  const counts = vulnVerdict({ notifyCritical: 2, notifyHigh: 5, notifyMedium: 1, notifyMin: 4 });

  it("words the two highest bands and the rest, and links to the page filtered to the environment", () => {
    draw({ state: "vulnerable", verdict: counts, envId: "e1", scannedAt: ago(3 * HOUR) });
    const link = screen.getByRole("link", { name: "2 Critical · 5 High · +1" });
    expect(link.getAttribute("href")).toBe("/vulnerabilities?env=e1");
    expect(link.getAttribute("href")).not.toContain("q=");
    expect(screen.getByTestId("vuln-icon-ShieldAlert").getAttribute("class")).toContain(
      "text-status-offline-text",
    );
  });

  it("adds the search text to the link when one is given", () => {
    draw({ state: "vulnerable", verdict: counts, envId: "e1", q: "nginx", scannedAt: ago(HOUR) });
    const href = screen.getByRole("link").getAttribute("href") ?? "";
    expect(href).toContain("env=e1");
    expect(href).toContain("q=nginx");
  });

  it("collapses to the sum in the short form and keeps the long text as its name", () => {
    draw({ state: "vulnerable", verdict: counts, form: "short", scannedAt: ago(HOUR) });
    const link = screen.getByRole("link", { name: "2 Critical · 5 High · +1" });
    expect(link.textContent).toBe("8");
    expect(screen.getByTestId("vuln-icon-ShieldAlert").getAttribute("class")).toContain(
      "text-status-offline-text",
    );
  });

  it("takes the icon colour of the worst band that has a finding", () => {
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyHigh: 1, notifyLow: 3 }),
      scannedAt: ago(HOUR),
    });
    expect(screen.getByTestId("vuln-icon-ShieldAlert").getAttribute("class")).toContain(
      "text-status-warning-text",
    );
    cleanup();
    draw({ state: "vulnerable", verdict: vulnVerdict({ notifyMedium: 1 }), scannedAt: ago(HOUR) });
    expect(screen.getByTestId("vuln-icon-ShieldAlert").getAttribute("class")).toContain(
      "text-foreground",
    );
  });

  it("reads 1 Medium for a finding on the notify threshold of 5.5 and None found for one just under it", () => {
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyMedium: 1, notifyMin: 5.5 }),
      scannedAt: ago(HOUR),
    });
    expect(screen.getByRole("link").textContent).toBe("1 Medium");
    expect(described(screen.getByRole("link"))).toContain("1 finding at or above 5.5: 1 Medium.");
    cleanup();
    // The server counted nothing for a 5.4: the state it sends is clean.
    draw({
      state: "clean",
      verdict: vulnVerdict({ notifyMin: 5.5, worstScore: 5.4 }),
      scannedAt: ago(HOUR),
    });
    expect(badge().textContent).toBe("None found");
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("words the threshold as a band on a floor and as the score off one", () => {
    draw({ state: "vulnerable", verdict: counts, scannedAt: ago(3 * HOUR) });
    expect(described(screen.getByRole("link"))).toContain(
      "8 findings at or above Medium (4.0): 2 Critical · 5 High · 1 Medium. Scanned 3 h ago.",
    );
    cleanup();
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyHigh: 2, notifyMin: 5.5 }),
      scannedAt: ago(3 * HOUR),
    });
    expect(described(screen.getByRole("link"))).toContain("2 findings at or above 5.5: 2 High.");
  });

  it("adds the block line only when something is at or above the blocking threshold", () => {
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyCritical: 3, block: 3 }),
      scannedAt: ago(HOUR),
    });
    expect(described(screen.getByRole("link"))).toContain("3 at or above the blocking threshold.");
    cleanup();
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyCritical: 3, block: 0 }),
      scannedAt: ago(HOUR),
    });
    expect(described(screen.getByRole("link"))).not.toContain("blocking threshold");
  });

  it("adds the unscored line, the coverage lines and Across n images", () => {
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyHigh: 2, unscored: 4 }),
      coverage: vulnCoverage({ scanning: 2, failed: 1, notScanned: 1, revoked: 1 }),
      dbLevel: "stale",
      dbAgeDays: 4,
      images: 3,
      scannedAt: ago(2 * HOUR),
    });
    const text = described(screen.getByRole("link"));
    expect(text).toContain("4 unscored findings are not counted.");
    expect(text).toContain("2 images are still scanning.");
    expect(text).toContain("The last scan failed. These counts are from 2 h ago.");
    expect(text).toContain("Scanned with a database that is 4 days old.");
    expect(text).toContain("2 images have not been scanned yet.");
    expect(text).toContain("Across 3 images.");
    // The order of the spec: the total, the block and unscored lines, the coverage lines, then the group.
    expect(text.indexOf("4 unscored")).toBeLessThan(text.indexOf("still scanning"));
    expect(text.indexOf("not been scanned yet")).toBeLessThan(text.indexOf("Across 3 images."));
  });

  it("leaves the coverage lines out when every image is covered", () => {
    draw({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyHigh: 1 }),
      coverage: vulnCoverage(),
      dbLevel: "current",
      scannedAt: ago(HOUR),
    });
    const text = described(screen.getByRole("link"));
    expect(text).not.toContain("still scanning");
    expect(text).not.toContain("last scan failed");
    expect(text).not.toContain("database");
    expect(text).not.toContain("Across");
  });
});

describe("VulnBadge clean", () => {
  it("says None found with the unscored note and is never vulnerable", () => {
    draw({
      state: "clean",
      verdict: vulnVerdict({ unscored: 4, notifyMin: 5.5 }),
      scannedAt: ago(HOUR),
    });
    expect(badge().textContent).toBe("None found");
    expect(screen.queryByRole("link")).toBeNull();
    const text = described(badge());
    expect(text).toContain("Nothing at or above 5.5. Scanned 1 h ago.");
    expect(text).toContain("4 unscored findings are not counted.");
  });

  it("leaves the unscored line out when nothing is unscored", () => {
    draw({ state: "clean", verdict: vulnVerdict(), scannedAt: ago(HOUR) });
    expect(described(badge())).toBe("Nothing at or above Medium (4.0). Scanned 1 h ago.");
  });

  it("is a link to the same pre-filtered page when the header asks for it", () => {
    draw({
      state: "clean",
      verdict: vulnVerdict(),
      scannedAt: ago(HOUR),
      linkClean: true,
      envId: "e1",
    });
    const link = screen.getByRole("link", { name: "None found" });
    expect(link.getAttribute("href")).toBe("/vulnerabilities?env=e1");
  });
});

describe("VulnBadge tooltips of the other states", () => {
  it("says no scan has finished for an image, and counts the images of a group", () => {
    draw({ state: "not_scanned" });
    expect(described(badge())).toBe("No scan has finished for this image yet.");
    cleanup();
    draw({
      state: "not_scanned",
      coverage: vulnCoverage({ notScanned: 2, revoked: 1 }),
      images: 3,
    });
    expect(described(badge())).toBe("3 images have not been scanned yet.");
  });

  it("adds the scan hint for someone who may scan", () => {
    draw({ state: "not_scanned", canScan: true });
    expect(described(badge())).toBe(
      "No scan has finished for this image yet. Scan now from the actions menu.",
    );
  });

  it("words queued, scanning and agent needed", () => {
    draw({ state: "queued" });
    expect(described(badge())).toBe("A scan is waiting to start.");
    cleanup();
    draw({ state: "scanning" });
    expect(described(badge())).toBe("A scan is running.");
    cleanup();
    draw({ state: "agent_needed" });
    expect(described(badge())).toContain("Scanning needs an agent on this host.");
    cleanup();
    draw({ state: "unavailable" });
    expect(described(badge())).toBe(
      "TierPlan couldn't read vulnerability data just now. It tries again on its own.",
    );
  });

  it("maps a failure code to words, never the scanner's own text, and says when it tries again", () => {
    draw({ state: "failed", failCode: "timeout", nextRetry: ahead(10 * 60_000 + 30_000) });
    expect(described(badge())).toBe(
      "The last scan failed: the scan took too long. TierPlan tries again in 10 min.",
    );
  });

  it("falls back to a plain reason for a code the browser has no words for", () => {
    draw({ state: "failed", failCode: "registry_unreachable <b>raw</b>" });
    const text = described(badge());
    expect(text).toContain("the scanner gave no reason");
    expect(text).not.toContain("registry_unreachable");
    expect(text).not.toContain("raw");
  });

  it("says TierPlan tries again when something changes when no retry time is due", () => {
    draw({ state: "failed", failCode: "too_large" });
    expect(described(badge())).toBe(
      "The last scan failed: the image is too large to scan. TierPlan tries again when something changes, such as a newer vulnerability database or scanner.",
    );
  });

  it("words a retry that is due about now as soon", () => {
    draw({ state: "failed", failCode: "busy", nextRetry: ago(HOUR) });
    expect(described(badge())).toContain("TierPlan tries again soon.");
  });

  it("words a stale database by its age, with the Settings link only for someone who can read settings", () => {
    draw({ state: "stale_db", dbLevel: "stale", dbAgeDays: 4 });
    expect(described(badge())).toBe(
      "The vulnerability database is 4 days old, so new vulnerabilities may be missing. TierPlan will refresh it.",
    );
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("links an escalated stale database to Settings for someone who can read settings", async () => {
    draw({ state: "stale_db", dbLevel: "escalated", dbAgeDays: 8, canReadSettings: true });
    expect(described(badge())).toBe(
      "The vulnerability database is 8 days old. Results may miss recent vulnerabilities. Check the database status in Settings.",
    );
    fireEvent.focus(badge());
    // The tooltip repeats its content in a visually hidden copy, so more than one link may be found.
    const links = await screen.findAllByRole("link", {
      name: "Check the database status in Settings.",
    });
    for (const link of links) expect(link.getAttribute("href")).toBe("/settings/vulnerabilities");
  });

  it("keeps the Settings sentence as plain text without settings.read", async () => {
    draw({ state: "stale_db", dbLevel: "escalated", dbAgeDays: 8, canReadSettings: false });
    expect(described(badge())).toContain("Check the database status in Settings.");
    fireEvent.focus(badge());
    await waitFor(() => expect(screen.getAllByText(/Results may miss/).length).toBeGreaterThan(1));
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("words an unscannable state by its reason", () => {
    draw({ state: "unscannable", reason: "agent_needs_update" });
    expect(described(badge())).toBe(
      "This host's agent is too old to scan. Update the agent to scan it.",
    );
    cleanup();
    draw({ state: "unscannable", reason: "disabled_by_host" });
    expect(described(badge())).toBe("Scanning is turned off on this host.");
    cleanup();
    draw({ state: "unscannable", reason: "something_new" });
    expect(described(badge())).toBe("This image can't be scanned.");
  });
});

describe("VulnBadge on a touch screen", () => {
  it("repeats the tooltip text in a popover when a non-vulnerable badge is tapped", async () => {
    draw({ state: "queued" });
    fireEvent.click(badge());
    await waitFor(() =>
      expect(document.querySelector('[data-slot="popover-content"]')?.textContent).toBe(
        "A scan is waiting to start.",
      ),
    );
  });
});
