// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFindings } from "@/api/vuln-findings";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  applyFindingsPatch,
  type FindingsSearch,
  type FindingsSearchPatch,
  findingsSearchSchema,
} from "@/features/vulns/findings-search";
import type { FindingsChangeOptions } from "@/features/vulns/findings-toolbar";
import { VulnerabilitiesPage } from "@/features/vulns/vulnerabilities-page";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnFindings } from "@/test-vulns";

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: VulnFindings;
let requests: URL[];
// When set, the findings answer waits for it.
let hold: Promise<void> | undefined;
// Every change the toolbar made, with how it asked for it to be written.
let changes: { patch: FindingsSearchPatch; options: FindingsChangeOptions | undefined }[];

beforeEach(() => {
  me = makeMe({ allEnvironments: "viewer" });
  answer = vulnFindings({ chips: { all: 12, medium: 9, high: 4, critical: 1 } });
  flags.mobile = false;
  requests = [];
  hold = undefined;
  changes = [];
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

// The page held by state, as the route holds it in the URL: a change is laid over the search and parsed
// again, so the page asks the server for what the URL would say.
function Harness({ initial }: { initial: Record<string, unknown> }) {
  const [search, setSearch] = useState<FindingsSearch>(findingsSearchSchema.parse(initial));
  return (
    <VulnerabilitiesPage
      search={search}
      onChange={(patch, options) => {
        changes.push({ patch, options });
        setSearch((prev) => findingsSearchSchema.parse(applyFindingsPatch(prev, patch)));
      }}
    />
  );
}

function mount(initial: Record<string, unknown> = {}) {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <Harness initial={initial} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const last = () => requests[requests.length - 1] as URL;

describe("the severity chips", () => {
  it("read the server's counts, and a zero keeps its word with None found in its name", async () => {
    mount();
    expect(await screen.findByRole("radio", { name: "All 12" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Medium and above 9" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "High and above 4" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Critical 1" })).toBeTruthy();
    cleanup();

    answer = vulnFindings({ chips: { all: 12, medium: 9, high: 4, critical: 0 } });
    mount();
    const critical = await screen.findByRole("radio", { name: "Critical None found" });
    // The word is what is drawn; the count is for the accessible name, and is never an empty one.
    expect(critical.textContent).toContain("Critical");
    expect(critical.textContent).toContain("None found");
    expect(critical.textContent?.trim()).not.toBe("");
  });

  it("show their words with no numbers while the first answer is on its way, and the toolbar is usable", async () => {
    let release: () => void = () => {};
    hold = new Promise<void>((resolve) => {
      release = resolve;
    });
    mount();
    expect(await screen.findByRole("radio", { name: "Critical" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "By CVE" })).toBeTruthy();
    release();
    expect(await screen.findByRole("radio", { name: "Critical 1" })).toBeTruthy();
  });

  it("press High and above into the URL, the next request carries it, and a second press is All", async () => {
    mount();
    await screen.findByRole("radio", { name: "High and above 4" });
    expect(last().searchParams.has("severity")).toBe(false);

    fireEvent.click(screen.getByRole("radio", { name: "High and above 4" }));
    await waitFor(() => expect(last().searchParams.get("severity")).toBe("high"));
    expect(changes[0]?.patch).toEqual({ severity: "high" });
    // A chip pushes a history entry: only typing replaces one.
    expect(changes[0]?.options?.replace).not.toBe(true);
    expect(
      screen.getByRole("radio", { name: "High and above 4" }).getAttribute("aria-checked"),
    ).toBe("true");

    fireEvent.click(screen.getByRole("radio", { name: "High and above 4" }));
    await waitFor(() => expect(last().searchParams.has("severity")).toBe(false));
    expect(screen.getByRole("radio", { name: "All 12" }).getAttribute("aria-checked")).toBe("true");
  });

  it("read severity=low as All", async () => {
    mount({ severity: "low" });
    const all = await screen.findByRole("radio", { name: "All 12" });
    expect(all.getAttribute("aria-checked")).toBe("true");
    expect(last().searchParams.has("severity")).toBe(false);
  });

  it("count nothing in the browser: the numbers are the answer's, whatever the rows hold", async () => {
    answer = vulnFindings({ chips: { all: 99, medium: 50, high: 20, critical: 7 } });
    mount();
    expect(await screen.findByRole("radio", { name: "All 99" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Critical 7" })).toBeTruthy();
  });
});

describe("the grouping", () => {
  it("has By image pressed when the URL names none, and By CVE pushes group=cve", async () => {
    mount();
    const image = await screen.findByRole("radio", { name: "By image" });
    expect(image.getAttribute("aria-checked")).toBe("true");

    fireEvent.click(screen.getByRole("radio", { name: "By CVE" }));
    await waitFor(() => expect(last().searchParams.get("group")).toBe("cve"));
    expect(changes[0]?.patch).toEqual({ group: "cve" });
    expect(screen.getByRole("radio", { name: "By CVE" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.getByRole("radio", { name: "By image" }).getAttribute("aria-checked")).toBe(
      "false",
    );
  });

  it("keeps one pressed: pressing the pressed one changes nothing", async () => {
    mount();
    const image = await screen.findByRole("radio", { name: "By image" });
    fireEvent.click(image);
    expect(changes).toEqual([]);
    expect(screen.getByRole("radio", { name: "By image" }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });
});
