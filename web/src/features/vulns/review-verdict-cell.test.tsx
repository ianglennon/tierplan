// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ReviewVerdictCell } from "@/features/vulns/review-verdict-cell";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { reviewVuln, vulnVerdict } from "@/test-vulns";

const ENV = "e1";

let client: QueryClient;

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(makeMe({ envs: { [ENV]: "admin" } }));
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mount(ui: React.ReactNode) {
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>{ui}</TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

describe("ReviewVerdictCell", () => {
  it("draws the long words of a vulnerable verdict from the server's counts", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "current", reason: "", state: "vulnerable" },
          verdict: vulnVerdict({ notifyHigh: 2 }),
        })}
      />,
    );
    expect(await screen.findByText("2 High")).toBeTruthy();
  });

  it("says a not-scanned image will be scanned before the switch", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state: "not_scanned" },
          state: "not_scanned",
          verdict: undefined,
          scannedAt: undefined,
        })}
      />,
    );
    expect(await screen.findByText("Not scanned")).toBeTruthy();
    expect(screen.getByText("Will be scanned before the switch.")).toBeTruthy();
  });

  it("reads No change, muted and with no badge, for a kept digest", () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state: "not_scanned" },
          state: "unchanged",
          verdict: undefined,
          scannedAt: undefined,
        })}
      />,
    );
    expect(screen.getByText("No change").className).toContain("text-muted-foreground");
    expect(screen.queryByTestId("vuln-badge")).toBeNull();
  });

  it("says scanning needs an agent, beside the agent-needed badge", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state: "agent_needed" },
          state: "agent_needed",
          verdict: undefined,
          scannedAt: undefined,
        })}
      />,
    );
    expect(await screen.findByTestId("vuln-icon-Unplug")).toBeTruthy();
    expect(
      screen.getByText(
        "Scanning needs an agent here, so this image is not checked before the switch.",
      ),
    ).toBeTruthy();
  });

  it.each(["failed", "unscannable"] as const)(
    "says a %s image is tried again before the switch",
    async (state) => {
      mount(
        <ReviewVerdictCell
          envId={ENV}
          vuln={reviewVuln({
            badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state },
            state,
            verdict: undefined,
            scannedAt: undefined,
          })}
        />,
      );
      expect(
        await screen.findByText("Couldn't be scanned. TierPlan tries again before the switch."),
      ).toBeTruthy();
    },
  );

  it("draws Unavailable for an unreadable state, never None found, with no caption", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          // The server's badge for an unreadable state is whatever it had; the cell never draws it as clean.
          badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state: "clean" },
          state: "unavailable",
          verdict: undefined,
          scannedAt: undefined,
        })}
      />,
    );
    expect(await screen.findByText("Unavailable")).toBeTruthy();
    expect(screen.queryByText("None found")).toBeNull();
    expect(screen.queryByText(/before the switch/)).toBeNull();
  });

  it("adds no caption of its own to a stale-database badge", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 9, dbLevel: "stale", reason: "", state: "stale_db" },
        })}
      />,
    );
    expect(await screen.findByTestId("vuln-badge")).toBeTruthy();
    expect(screen.queryByText(/before the switch/)).toBeNull();
  });

  it("is a hidden skeleton while the review loads", () => {
    const { container } = mount(<ReviewVerdictCell envId={ENV} loading />);
    const skeleton = container.querySelector("[aria-hidden='true']");
    expect(skeleton?.className).toContain("h-4");
    expect(skeleton?.className).toContain("w-16");
    expect(screen.queryByTestId("vuln-badge")).toBeNull();
  });

  it("says Not checked, muted and with no badge, for a row with no stored verdict", () => {
    mount(<ReviewVerdictCell envId={ENV} />);
    const text = screen.getByText("Not checked");
    expect(text.className).toContain("text-muted-foreground");
    expect(screen.queryByTestId("vuln-badge")).toBeNull();
  });

  it("lets a long caption wrap inside the cell", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "none", reason: "", state: "not_scanned" },
          state: "not_scanned",
          verdict: undefined,
        })}
      />,
    );
    const caption = await screen.findByText("Will be scanned before the switch.");
    expect(caption.className).toContain("break-words");
    expect(caption.className).toContain("min-w-0");
  });
  it("draws the Would be blocked marker beside the badge when blocking is on and the verdict would block", async () => {
    mount(
      <ReviewVerdictCell
        envId={ENV}
        blocking
        threshold={7}
        vuln={reviewVuln({
          badge: { dbAgeDays: 0, dbLevel: "current", reason: "", state: "vulnerable" },
          verdict: vulnVerdict({ notifyHigh: 2, block: 2 }),
          wouldBlock: true,
        })}
      />,
    );
    expect(await screen.findByText("Would be blocked")).toBeTruthy();
    expect(screen.getByTestId("would-block-marker").getAttribute("aria-describedby")).toBeTruthy();
    expect(
      screen.getByText(/blocks findings at or above .*TierPlan scans again when you deploy/),
    ).toBeTruthy();
  });
  it("draws no marker when blocking is off, and words an unscannable image for blocking when it is on", async () => {
    const unscannable = reviewVuln({
      badge: { dbAgeDays: 0, dbLevel: "none", reason: "scanner_unavailable", state: "unscannable" },
      state: "unscannable",
      verdict: undefined,
      wouldBlock: true,
    });
    const { unmount } = mount(<ReviewVerdictCell envId={ENV} vuln={unscannable} threshold={7} />);
    expect(await screen.findByText(/tries again before the switch/)).toBeTruthy();
    expect(screen.queryByTestId("would-block-marker")).toBeNull();
    unmount();
    mount(<ReviewVerdictCell envId={ENV} blocking threshold={7} vuln={unscannable} />);
    expect(
      await screen.findByText(
        "Couldn't be scanned. With blocking on, the switch is refused unless overridden.",
      ),
    ).toBeTruthy();
  });
});
