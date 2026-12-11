// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFinding, VulnFindings, VulnFindingsImage } from "@/api/vuln-findings";
import { TooltipProvider } from "@/components/ui/tooltip";
import type { FindingsSearch, FindingsSearchPatch } from "@/features/vulns/findings-search";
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
// The environments the stub lists; when unset, the list is not answered.
let environmentItems: { id: string; name: string; envType: string }[] | undefined;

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
  environmentItems = undefined;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/environments" && environmentItems) {
        return Response.json({ items: environmentItems });
      }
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

function mount(
  search: FindingsSearch = SEARCH,
  onChange: (patch: FindingsSearchPatch) => void = () => {},
) {
  const ui = (s: FindingsSearch) => (
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <VulnerabilitiesPage search={s} onChange={onChange} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>
  );
  const view = render(ui(search));
  return { rerender: (s: FindingsSearch) => view.rerender(ui(s)) };
}

describe("By image list", () => {
  it("drops an environment ID in the address that is not readable, and asks for every environment", async () => {
    environmentItems = [{ id: "e1", name: "Prod", envType: "swarm" }];
    mount({ group: "image", severity: undefined, env: "gone,e1" });
    await screen.findByRole("button", { name: /^nginx:1\.27/ });
    expect(requests).toHaveLength(1);
    expect(requests[0]?.searchParams.get("env")).toBe("e1");

    cleanup();
    client.clear();
    requests = [];
    mount({ group: "image", severity: undefined, env: "gone" });
    await screen.findByRole("button", { name: /^nginx:1\.27/ });
    expect(requests).toHaveLength(1);
    expect(requests[0]?.searchParams.has("env")).toBe(false);
  });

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

    const rows = within(prod)
      .getAllByRole("button", { expanded: false })
      .filter((b) => !b.hasAttribute("aria-haspopup"));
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
  const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
  fireEvent.click(row);
  return row;
}

describe("An image row's finding lines", () => {
  it("draws two lines of the same package and version in one image, each with a key of its own", async () => {
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    linesAnswer = withLines([vulnFinding(), vulnFinding()]);
    await openNginx();
    const table = await screen.findByRole("table");
    expect(within(table).getAllByRole("row")).toHaveLength(3);
    const duplicateKey = errors.mock.calls.some((call) => String(call[0]).includes("same key"));
    errors.mockRestore();
    expect(duplicateKey).toBe(false);
  });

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
    const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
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
    // Long versions stay in their own column: both truncate, with the whole value in a tooltip.
    expect(within(critical).getByText("3.0.1").className).toContain("truncate");
    expect(within(critical).getByText("3.0.2").className).toContain("truncate");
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
    const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
    const where = row.closest("[data-slot='collapsible']") as HTMLElement;
    expect(within(where).getByText(/Stack/).textContent).toContain("Stack web");
    // The server names a stack by its project name, which is not a stack ID: the link opens the stacks
    // list searched for it.
    expect(within(where).getByRole("link", { name: "web" }).getAttribute("href")).toBe(
      "/env/e1/stacks?q=web",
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
                stack: "web",
              })),
            }),
          ],
        }),
      ],
    });
    mount();
    await screen.findByRole("button", { name: /^nginx:1\.27/ });
    expect(screen.getByRole("link", { name: "web_c" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "web_d" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "and 2 more" }));
    expect(await screen.findByRole("link", { name: "web_d" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "web_e" })).toBeTruthy();
  });

  it("places a container in the stack the server names, never one the browser guesses", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({
              // Two stacks, one named like the other's prefix: a service name cannot tell them apart.
              stacks: ["web", "web_app"],
              services: ["web_app_api"],
              containers: [
                {
                  id: "c1",
                  name: "web_app_api.1",
                  nodeId: "n1",
                  service: "web_app_api",
                  stack: "web_app",
                },
                // A standalone container that is in no stack.
                { id: "c2", name: "loner", nodeId: "n1", service: "", stack: "" },
              ],
            }),
          ],
        }),
      ],
    });
    mount();
    const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
    const where = row.closest("[data-slot='collapsible']") as HTMLElement;
    const stackLinks = within(where).getAllByRole("link", { name: /^web/ });
    expect(stackLinks.map((l) => l.getAttribute("href"))).toContain("/env/e1/stacks?q=web_app");
    expect(within(where).queryByRole("link", { name: "web" })).toBeNull();
    // Exactly one stack is named: the loner is not placed in a stack because the image has two.
    expect(within(where).getAllByText(/Stack/)).toHaveLength(1);
    expect(within(where).getByRole("link", { name: "loner" })).toBeTruthy();
  });

  it("names a container once when the same name runs on two nodes, with no stray comma", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({
              stacks: [],
              services: [],
              containers: [
                { id: "c1", name: "tierplan-scanner", nodeId: "n1", service: "", stack: "" },
                { id: "c2", name: "tierplan-scanner", nodeId: "n2", service: "", stack: "" },
                { id: "c3", name: "helper", nodeId: "n1", service: "", stack: "" },
              ],
            }),
          ],
        }),
      ],
    });
    mount();
    const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
    const where = row.closest("[data-slot='collapsible']") as HTMLElement;
    expect(within(where).getAllByRole("link", { name: "tierplan-scanner" })).toHaveLength(1);
    expect(within(where).getByRole("link", { name: "helper" })).toBeTruthy();
    // The comma closes the first place; no place starts with one.
    const text = within(where).getByRole("link", { name: "helper" }).closest("span.inline-flex")
      ?.parentElement?.textContent;
    expect(text).not.toMatch(/^,|\s,/);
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
    await screen.findByRole("button", { name: /^nginx:1\.27/ });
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
    fireEvent.click(await screen.findByRole("button", { name: /^nginx:1\.27/ }));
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
    const row = await screen.findByRole("button", { name: /^nginx:1\.27/ });
    fireEvent.click(row);
    await screen.findByRole("table");
    await act(async () => {
      await client.invalidateQueries({ queryKey: ["vulns", "findings"] });
    });
    await waitFor(() => expect(requests.length).toBeGreaterThanOrEqual(4));
    expect(screen.getByRole("button", { name: /^nginx:1\.27/ }).getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect(screen.getByRole("table")).toBeTruthy();

    view.rerender({ group: "image", severity: "high" });
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: /^nginx:1\.27/ }).getAttribute("aria-expanded"),
      ).toBe("false"),
    );
    expect(screen.queryByRole("table")).toBeNull();
  });
});

const NOTICE_E2 = { envId: "e2", envName: "e2" };

// An answer with no rows at all, for the empty states.
function noRows(over: Partial<VulnFindings> = {}): VulnFindings {
  return vulnFindings({ groups: [], total: 0, ...over });
}

describe("Notices", () => {
  it("names a failed environment in a destructive alert with Retry environment, above the rows", async () => {
    answer = vulnFindings({ failedEnvironments: [NOTICE_E2] });
    mount();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("e2 couldn't be read, so its findings aren't shown.");
    const list = screen.getByRole("region", { name: "e1" });
    expect(alert.compareDocumentPosition(list) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // The other environments' rows still render.
    expect(within(list).getByRole("button", { name: /^nginx:1\.27/ })).toBeTruthy();
    fireEvent.click(within(alert).getByRole("button", { name: "Retry environment" }));
    await waitFor(() => expect(requests).toHaveLength(2));
  });

  it("names a local environment in the Agent needed notice and draws it in no group", async () => {
    answer = vulnFindings({ agentNeeded: [{ envId: "local1", envName: "local1" }] });
    mount();
    expect(await screen.findByText("Scanning needs an agent on 1 environment")).toBeTruthy();
    expect(screen.getByRole("link", { name: "local1" }).getAttribute("href")).toBe("/env/local1");
    expect(screen.queryByRole("region", { name: "local1" })).toBeNull();
  });

  it("says scanning is off with the settings action only for someone who may toggle it", async () => {
    answer = vulnFindings({
      scanOff: [
        { envId: "e3", envName: "e3" },
        { envId: "e4", envName: "e4" },
      ],
    });
    mount();
    expect(
      await screen.findByText(
        "Scanning is off in 2 environments: e3, e4. Their images are not in this list.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Open scanning settings" })).toBeNull();

    // An administrator of environments has no settings.read, so the global page would say No permission:
    // the link goes to the Environments settings they may open.
    cleanup();
    me = makeMe({ allEnvironments: "admin" });
    client.clear();
    mount();
    const admin = await screen.findByRole("link", { name: "Open scanning settings" });
    expect(admin.getAttribute("href")).toBe("/settings/environments");

    cleanup();
    me = makeMe({ instanceAdmin: true });
    client.clear();
    mount();
    const several = await screen.findByRole("link", { name: "Open scanning settings" });
    expect(several.getAttribute("href")).toBe("/settings/vulnerabilities");

    cleanup();
    client.clear();
    answer = vulnFindings({ scanOff: [{ envId: "e3", envName: "e3" }] });
    mount();
    const one = await screen.findByRole("link", { name: "Open scanning settings" });
    expect(one.getAttribute("href")).toBe("/settings/environments/e3");
  });

  it("names the partly scanned environments and puts the notices in order", async () => {
    answer = vulnFindings({
      failedEnvironments: [NOTICE_E2],
      agentNeeded: [{ envId: "local1", envName: "local1" }],
      scanOff: [{ envId: "e3", envName: "e3" }],
      notScanned: [{ envId: "e5", envName: "e5" }],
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
    await screen.findByText("1 environment has nothing scanned yet: e5.");
    const text = container.textContent ?? "";
    const at = (needle: string) => text.indexOf(needle);
    expect(at("e2 couldn't be read")).toBeGreaterThan(-1);
    expect(at("e2 couldn't be read")).toBeLessThan(at("Scanning needs an agent"));
    expect(at("Scanning needs an agent")).toBeLessThan(at("Scanning is off in 1 environment"));
    expect(at("Scanning is off in 1 environment")).toBeLessThan(at("nothing scanned yet"));
    expect(at("nothing scanned yet")).toBeLessThan(at("Last scan"));
  });
});

describe("Empty states", () => {
  const NONE_FOUND = /None found/;

  it("says No vulnerabilities found only when everything visible was scanned clean", async () => {
    answer = noRows();
    mount();
    expect(await screen.findByText("No vulnerabilities found")).toBeTruthy();
    expect(screen.getByTestId("vuln-icon-ShieldCheck")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
  });

  it("limits the all-clear to the environments that were read when another is named in a notice", async () => {
    answer = noRows({ failedEnvironments: [NOTICE_E2] });
    mount();
    expect(await screen.findByText("No vulnerabilities found")).toBeTruthy();
    expect(
      screen.getByText(/Every image in the environments that could be read has been scanned/),
    ).toBeTruthy();
    expect(screen.queryByText(/Every image in these environments/)).toBeNull();
  });

  it("says nothing matches when a filter is on, with Clear filters that clears every filter", async () => {
    answer = noRows();
    const change = vi.fn();
    mount({ group: "image", severity: "high", q: "ssl" }, change);
    expect(await screen.findByText("No vulnerabilities match these filters")).toBeTruthy();
    // The toolbar has a Clear filters too, above the empty state; this one is the empty state's.
    const buttons = screen.getAllByRole("button", { name: "Clear filters" });
    expect(buttons).toHaveLength(2);
    fireEvent.click(buttons[1] as HTMLElement);
    expect(change).toHaveBeenCalledWith({
      env: undefined,
      severity: undefined,
      fixable: undefined,
      showIgnored: undefined,
      q: undefined,
    });
  });

  it("says Nothing has been scanned yet with the environment headers below", async () => {
    answer = noRows({ coverage: "none", notScanned: [{ envId: "e5", envName: "e5" }] });
    mount();
    expect(await screen.findByText("Nothing has been scanned yet")).toBeTruthy();
    const header = screen.getByRole("region", { name: "e5" });
    expect(within(header).getByText("Not scanned yet")).toBeTruthy();
    // The body points at a scan from the environment below, so the header has the Scan now to start it.
    expect(within(header).getByRole("button", { name: "Scan now" })).toBeTruthy();
    expect(screen.queryByText(NONE_FOUND)).toBeNull();
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
  });

  it("says Scanning is turned off when every readable environment has it off", async () => {
    answer = noRows({ coverage: "none", scanOff: [{ envId: "e3", envName: "e3" }] });
    mount();
    expect(await screen.findByText("Scanning is turned off")).toBeTruthy();
    expect(screen.getByText("Ask an admin to turn it on.")).toBeTruthy();
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();

    cleanup();
    client.clear();
    me = makeMe({ allEnvironments: "admin" });
    mount();
    expect(await screen.findByText("Scanning is turned off")).toBeTruthy();
    expect(screen.queryByText("Ask an admin to turn it on.")).toBeNull();
  });

  it("says Nothing to show with Retry environments when every environment failed", async () => {
    answer = noRows({ coverage: "none", failedEnvironments: [NOTICE_E2] });
    mount();
    expect(await screen.findByText("Nothing to show")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Retry environments" }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(screen.queryByText(NONE_FOUND)).toBeNull();
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
  });

  it("says Nothing found so far when only part of the images were scanned", async () => {
    answer = noRows({ coverage: "partial", unscannedImages: 2 });
    mount();
    expect(await screen.findByText("Nothing found so far")).toBeTruthy();
    expect(screen.getByText(/2 images have not finished a scan yet/)).toBeTruthy();
    expect(screen.queryByText("No vulnerabilities found")).toBeNull();
    expect(screen.queryByText(NONE_FOUND)).toBeNull();
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
  });

  it("draws the clean copy for no row only on a complete coverage", async () => {
    for (const coverage of ["none", "partial"] as const) {
      cleanup();
      client.clear();
      answer = noRows({ coverage });
      mount();
      await waitFor(() => expect(requests.length).toBeGreaterThan(0));
      await screen.findByRole("heading", { name: "Vulnerabilities" });
      await waitFor(() => expect(screen.queryByText("No vulnerabilities found")).toBeNull());
    }
  });
});

describe("Truncation footer", () => {
  const rowsOf = (n: number) =>
    Array.from({ length: n }, (_, i) => vulnFindingsImage({ key: `k${i}`, names: [`img${i}:1`] }));

  it("draws no footer when the server returned every row", async () => {
    answer = vulnFindings({ total: 500, truncated: false });
    mount();
    await screen.findByRole("region", { name: "e1" });
    expect(screen.queryByText(/Showing the first/)).toBeNull();
  });

  it("says the first 500 of 501 when the server cut the list, and draws no more than 500 rows", async () => {
    answer = vulnFindings({
      groups: [vulnFindingsGroup({ images: rowsOf(500) })],
      total: 501,
      truncated: true,
    });
    mount();
    expect(
      await screen.findByText("Showing the first 500 of 501. Narrow the filters to see the rest."),
    ).toBeTruthy();
    const rowButtons = screen
      .getAllByRole("button", { expanded: false })
      .filter((b) => !b.hasAttribute("aria-haspopup"));
    expect(rowButtons.length).toBeLessThanOrEqual(502);
  });
});

describe("Credit line", () => {
  const SENTENCE = /Vulnerability data comes from the Trivy database/;
  const creditLink = () => screen.findByRole("link", { name: /^Credits and licences/ });

  // The page column is the h1's grandparent: the title row sits in it, then the blocks.
  const column = () =>
    screen.getByRole("heading", { name: "Vulnerabilities" }).parentElement
      ?.parentElement as HTMLElement;

  it("is drawn while the first answer loads", async () => {
    hold = new Promise<void>((resolve) => {
      release = resolve;
    });
    mount();
    await screen.findByRole("heading", { name: "Vulnerabilities" });
    expect(await screen.findByText(SENTENCE)).toBeTruthy();
    expect(await creditLink()).toBeTruthy();
    release?.();
    await screen.findByRole("region", { name: "e1" });
  });

  it("is drawn when the whole request fails", async () => {
    status = 500;
    mount();
    expect(await screen.findByText("Nothing to show")).toBeTruthy();
    expect(screen.getByText(SENTENCE)).toBeTruthy();
    expect(await creditLink()).toBeTruthy();
  });

  it("is drawn in the empty state", async () => {
    answer = noRows();
    mount();
    expect(await screen.findByText("No vulnerabilities found")).toBeTruthy();
    expect(screen.getByText(SENTENCE)).toBeTruthy();
    expect(await creditLink()).toBeTruthy();
  });

  it("is the last element of the page column, after the findings and the Unscored section", async () => {
    answer = vulnFindings({
      unscored: {
        cves: [],
        images: [vulnFindingsImage({ key: "u0", names: ["legacy0:1"], unscored: 2 })],
        total: 1,
        truncated: false,
      },
    });
    mount();
    await screen.findByRole("region", { name: "e1" });
    const unscored = await screen.findByTestId("unscored-section");
    const line = screen.getByText(SENTENCE).closest("p") as HTMLElement;
    expect(column().lastElementChild).toBe(line);
    expect(unscored.compareDocumentPosition(line) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(
      screen.getByRole("region", { name: "e1" }).compareDocumentPosition(line) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("leaves the title row with only its How scanning works link", async () => {
    mount();
    await screen.findByRole("region", { name: "e1" });
    const row = screen.getByRole("heading", { name: "Vulnerabilities" })
      .parentElement as HTMLElement;
    expect(within(row).getAllByRole("link")).toHaveLength(1);
    expect(within(row).getByRole("link", { name: "How scanning works" })).toBeTruthy();
  });

  it("is not drawn for a person who may read no environment's images", async () => {
    me = makeMe({});
    mount();
    await screen.findByText(/No access|ask/i);
    expect(screen.queryByText(SENTENCE)).toBeNull();
    expect(screen.queryByRole("link", { name: /^Credits and licences/ })).toBeNull();
  });
});
