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
});
