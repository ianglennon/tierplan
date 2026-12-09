// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFindings } from "@/api/vuln-findings";
import { TooltipProvider } from "@/components/ui/tooltip";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { VulnerabilitiesPage } from "@/features/vulns/vulnerabilities-page";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnFindings, vulnFindingsGroup, vulnFindingsImage } from "@/test-vulns";

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: VulnFindings;
let status: number;
let requests: URL[];
let release: (() => void) | undefined;
let hold: Promise<void> | undefined;

const SEARCH: FindingsSearch = { group: "image", severity: undefined };

beforeEach(() => {
  me = makeMe({ allEnvironments: "viewer" });
  answer = vulnFindings();
  status = 200;
  requests = [];
  release = undefined;
  hold = undefined;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/vulns/findings") {
        requests.push(url);
        if (hold) await hold;
        if (status !== 200) {
          return Response.json({ title: "x", status }, { status });
        }
        return Response.json(answer);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mount(search: FindingsSearch = SEARCH) {
  const ui = (s: FindingsSearch) => (
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <VulnerabilitiesPage search={s} onChange={() => {}} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>
  );
  const view = render(ui(search));
  return { rerender: (s: FindingsSearch) => view.rerender(ui(s)) };
}

describe("By image list", () => {
  it("draws each environment's header and its image rows in the answer's order", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          envId: "e1",
          envName: "Prod",
          images: [
            vulnFindingsImage({ envId: "e1", envName: "Prod", key: "k1", names: ["nginx:1.27"] }),
            vulnFindingsImage({
              envId: "e1",
              envName: "Prod",
              key: "k2",
              names: ["redis:7"],
              worstScore: 7.5,
              counts: { critical: 0, high: 4, low: 0, medium: 0 },
              fixable: 0,
            }),
          ],
        }),
        vulnFindingsGroup({
          envId: "e2",
          envName: "Staging",
          lastScanAt: undefined,
          images: [
            vulnFindingsImage({ envId: "e2", envName: "Staging", key: "k3", names: ["api:2"] }),
          ],
        }),
      ],
    });
    mount();

    const prod = await screen.findByRole("region", { name: "Prod" });
    const staging = screen.getByRole("region", { name: "Staging" });
    expect(within(prod).getByRole("link", { name: "Prod" }).getAttribute("href")).toBe("/env/e1");
    expect(within(prod).getByText(/^Last scan/)).toBeTruthy();
    expect(within(staging).getByText("Not scanned yet")).toBeTruthy();

    const rows = within(prod).getAllByRole("button", { expanded: false });
    expect(rows.map((r) => within(r).getByText(/:/).textContent)).toEqual([
      "nginx:1.27",
      "redis:7",
    ]);
    const [first, second] = rows as [HTMLElement, HTMLElement];
    expect(within(first).getByText("9.8")).toBeTruthy();
    expect(within(first).getByText("2 Critical")).toBeTruthy();
    expect(within(first).getByText("1 High")).toBeTruthy();
    expect(within(first).getByText("3 fixable")).toBeTruthy();
    expect(within(first).queryByText(/Medium|Low/)).toBeNull();
    expect(within(second).getByText("7.5")).toBeTruthy();
    expect(within(second).queryByText(/fixable/)).toBeNull();
    // The caption's tooltip says once what the list counts.
    expect(
      screen.getAllByRole("button", {
        name: "Alerts count only images a container uses. This list shows every scanned image.",
      }),
    ).toHaveLength(1);
  });

  it("draws three skeleton groups with three rows each inside aria-busy while it loads", async () => {
    hold = new Promise<void>((resolve) => {
      release = resolve;
    });
    const { container } = render(
      <QueryClientProvider client={client}>
        <TestRouter>
          <TooltipProvider>
            <VulnerabilitiesPage search={SEARCH} onChange={() => {}} />
          </TooltipProvider>
        </TestRouter>
      </QueryClientProvider>,
    );
    await screen.findByRole("heading", { name: "Vulnerabilities" });
    const busy = container.querySelector('[aria-busy="true"]');
    expect(busy).toBeTruthy();
    expect(busy?.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(3 * 4);
    release?.();
    await waitFor(() => expect(container.querySelector('[aria-busy="true"]')).toBeNull());
  });

  it("says Nothing to show with Retry environments when the whole request fails", async () => {
    status = 500;
    mount();
    expect(await screen.findByText("Nothing to show")).toBeTruthy();
    status = 200;
    fireEvent.click(screen.getByRole("button", { name: "Retry environments" }));
    expect(await screen.findByRole("region", { name: "e1" })).toBeTruthy();
    expect(requests).toHaveLength(2);
  });

  it("asks GET /api/vulns/findings with the search's parameters and none of the defaults", async () => {
    mount();
    await screen.findByRole("region", { name: "e1" });
    expect(requests).toHaveLength(1);
    expect(requests[0]?.search).toBe("");

    cleanup();
    requests = [];
    mount({
      group: "image",
      env: "e1,e2",
      severity: "high",
      fixable: "fixable",
      showIgnored: true,
      q: "ssl",
    });
    await screen.findByRole("region", { name: "e1" });
    expect(Object.fromEntries(requests[0]?.searchParams ?? [])).toEqual({
      env: "e1,e2",
      severity: "high",
      fixable: "fixable",
      showIgnored: "true",
      q: "ssl",
    });
  });
});
