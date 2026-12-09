// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFinding, VulnFindings, VulnFindingsImage } from "@/api/vuln-findings";
import { TooltipProvider } from "@/components/ui/tooltip";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { VulnerabilitiesPage } from "@/features/vulns/vulnerabilities-page";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnFinding, vulnFindings, vulnFindingsGroup, vulnFindingsImage } from "@/test-vulns";

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: VulnFindings;
// What a request with a key answers: the image with its finding lines.
let linesAnswer: VulnFindings;
let status: number;
let requests: URL[];
let release: (() => void) | undefined;
let hold: Promise<void> | undefined;

const SEARCH: FindingsSearch = { group: "image", severity: undefined };

beforeEach(() => {
  me = makeMe({ allEnvironments: "viewer" });
  answer = vulnFindings();
  linesAnswer = vulnFindings();
  flags.mobile = false;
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
        return Response.json(url.searchParams.has("key") ? linesAnswer : answer);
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
    expect(
      within(within(prod).getByRole("heading", { level: 2 }))
        .getByRole("link", { name: "Prod" })
        .getAttribute("href"),
    ).toBe("/env/e1");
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

// The answer to opening an image: its row carrying the finding lines the filters leave.
function withLines(findings: VulnFinding[], over: Partial<VulnFindingsImage> = {}): VulnFindings {
  return vulnFindings({
    groups: [vulnFindingsGroup({ images: [vulnFindingsImage({ findings, ...over })] })],
  });
}

async function openNginx() {
  mount();
  const row = await screen.findByRole("button", { name: /nginx:1\.27/ });
  fireEvent.click(row);
  return row;
}

describe("An image row's finding lines", () => {
  it("asks for the image's lines with the current filters and draws each line in full", async () => {
    linesAnswer = withLines([
      vulnFinding(),
      vulnFinding({
        band: "high",
        effective: { kind: "estimated", score: 7, source: "", version: "" },
        fixable: false,
        fixed: "",
        installed: "1.2",
        pkg: "zlib",
        vulnId: "CVE-2026-0002",
      }),
    ]);
    mount({ group: "image", severity: "high", q: "ssl" });
    const row = await screen.findByRole("button", { name: /nginx:1\.27/ });
    expect(row.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(row);
    expect(row.getAttribute("aria-expanded")).toBe("true");

    const table = await screen.findByRole("table");
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(Object.fromEntries(requests[1]?.searchParams ?? [])).toEqual({
      env: "e1",
      key: "aaa_linux_amd64",
      severity: "high",
      q: "ssl",
    });
    const [critical, estimated] = within(table).getAllByRole("row").slice(1) as [
      HTMLElement,
      HTMLElement,
    ];
    expect(within(critical).getByText("Critical")).toBeTruthy();
    expect(within(critical).getByText("9.8 · v3.x · nvd")).toBeTruthy();
    expect(within(critical).getByText("CVE-2026-0001")).toBeTruthy();
    expect(within(critical).getByText("openssl")).toBeTruthy();
    expect(within(critical).getByText("3.0.1")).toBeTruthy();
    expect(within(critical).getByText("3.0.2")).toBeTruthy();
    expect(within(estimated).getByText("High")).toBeTruthy();
    expect(within(estimated).getByText("7.0 est.")).toBeTruthy();
    expect(within(estimated).getByText("No fix yet")).toBeTruthy();
    // The estimate says why through the description a screen reader hears.
    expect(
      within(estimated).getByText(
        "TierPlan estimated this score from the severity word because no CVSS score was published.",
      ),
    ).toBeTruthy();
  });

  it("marks an ignored line and says who ignored it, when, why and until when", async () => {
    linesAnswer = withLines([
      vulnFinding({
        ignored: true,
        ignore: {
          category: "accepted_risk",
          createdAt: new Date(Date.now() - 2 * 3600_000).toISOString(),
          createdBy: "Ana",
          expiresAt: null,
          id: "i1",
          reason: "behind the proxy",
          scope: "environment",
        },
      }),
    ]);
    await openNginx();
    const table = await screen.findByRole("table");
    expect(within(table).getByText("Ignored")).toBeTruthy();
    expect(
      within(table).getByText(
        "Ana ignored this 2 h ago as accepted risk: behind the proxy. Never expires.",
      ),
    ).toBeTruthy();
  });

  it("names where the image runs with links, three holders and a Popover for the rest", async () => {
    mount();
    const row = await screen.findByRole("button", { name: /nginx:1\.27/ });
    const where = row.closest("[data-slot='collapsible']") as HTMLElement;
    expect(within(where).getByText(/Stack/).textContent).toContain("Stack web");
    expect(within(where).getByRole("link", { name: "web" }).getAttribute("href")).toBe(
      "/env/e1/stacks/web",
    );
    expect(within(where).getByRole("link", { name: "web_app" }).getAttribute("href")).toBe(
      "/env/e1/services/web_app",
    );
    expect(within(where).getByRole("link", { name: "e1" }).getAttribute("href")).toBe("/env/e1");
    expect(within(where).queryByText(/more/)).toBeNull();
  });

  it("shows three of five holders and opens the rest from and 2 more", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({
              stacks: ["web"],
              services: ["web_a", "web_b", "web_c", "web_d", "web_e"],
              containers: ["a", "b", "c", "d", "e"].map((x) => ({
                id: `c-${x}`,
                name: `web_${x}.1`,
                nodeId: "n1",
                service: `web_${x}`,
              })),
            }),
          ],
        }),
      ],
    });
    mount();
    await screen.findByRole("button", { name: /nginx:1\.27/ });
    expect(screen.getByRole("link", { name: "web_c" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "web_d" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "and 2 more" }));
    expect(await screen.findByRole("link", { name: "web_d" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "web_e" })).toBeTruthy();
  });

  it("says Not used by a container for an image nothing runs", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [vulnFindingsImage({ containers: [], services: [], stacks: [], used: false })],
        }),
      ],
    });
    mount();
    await screen.findByRole("button", { name: /nginx:1\.27/ });
    expect(screen.getByText("Not used by a container")).toBeTruthy();
  });

  it("draws stacked cards on a phone, with long values wrapping and nothing scrolling sideways", async () => {
    flags.mobile = true;
    linesAnswer = withLines([vulnFinding({ pkg: "a-very-long-package-name-with-no-break" })]);
    const { container } = render(
      <QueryClientProvider client={client}>
        <TestRouter>
          <TooltipProvider>
            <VulnerabilitiesPage search={SEARCH} onChange={() => {}} />
          </TooltipProvider>
        </TestRouter>
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("button", { name: /nginx:1\.27/ }));
    const pkg = await screen.findByText(/a-very-long-package-name-with-no-break/);
    expect(pkg.className).toContain("break-all");
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.getByText("Fixed in 3.0.2")).toBeTruthy();
    expect(screen.getByText("CVE-2026-0001")).toBeTruthy();
    expect(container.querySelector(".overflow-x-auto")).toBeNull();
  });

  it("keeps a row open across a refetch and closes it when the filters change", async () => {
    linesAnswer = withLines([vulnFinding()]);
    const view = mount();
    const row = await screen.findByRole("button", { name: /nginx:1\.27/ });
    fireEvent.click(row);
    await screen.findByRole("table");
    await act(async () => {
      await client.invalidateQueries({ queryKey: ["vulns", "findings"] });
    });
    await waitFor(() => expect(requests.length).toBeGreaterThanOrEqual(4));
    expect(screen.getByRole("button", { name: /nginx:1\.27/ }).getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect(screen.getByRole("table")).toBeTruthy();

    view.rerender({ group: "image", severity: "high" });
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: /nginx:1\.27/ }).getAttribute("aria-expanded"),
      ).toBe("false"),
    );
    expect(screen.queryByRole("table")).toBeNull();
  });
});
