// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  stackHasNoContainers,
  VulnEnvironmentBadge,
  VulnImageCell,
  VulnRollupCell,
} from "@/features/vulns/vuln-cells";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnImage, vulnRollup, vulnSummary, vulnVerdict } from "@/test-vulns";

const ENV = "e1";

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let summary: unknown;
let images: unknown;
let summaryStatus: number;
let imagesStatus: number;
let summaryRequests: number;
let imageRequests: number;

beforeEach(() => {
  me = makeMe({ envs: { [ENV]: "admin" } });
  summary = vulnSummary();
  images = { images: [] };
  summaryStatus = 200;
  imagesStatus = 200;
  summaryRequests = 0;
  imageRequests = 0;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === `/api/env/${ENV}/vulns/summary`) {
        summaryRequests += 1;
        if (summaryStatus !== 200) {
          return Response.json({ title: "x", status: summaryStatus }, { status: summaryStatus });
        }
        return Response.json(summary);
      }
      if (path === `/api/env/${ENV}/vulns/images`) {
        imageRequests += 1;
        if (imagesStatus !== 200) {
          return Response.json({ title: "x", status: imagesStatus }, { status: imagesStatus });
        }
        return Response.json(images);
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

function mount(children: React.ReactNode) {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>{children}</TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

describe("VulnEnvironmentBadge", () => {
  it("draws the environment's own roll-up with the counts and a link to its findings", async () => {
    summary = vulnSummary({
      environment: vulnRollup({
        name: "",
        state: "vulnerable",
        verdict: vulnVerdict({ notifyHigh: 2 }),
      }),
    });
    mount(<VulnEnvironmentBadge envId={ENV} form="long" />);
    // The signed-in user is read first, then the summary: the Skeleton stands in until it answers.
    expect(await screen.findByTestId("vuln-badge-loading")).toBeTruthy();
    const link = await screen.findByRole("link", { name: "2 High" });
    expect(link.getAttribute("href")).toBe("/vulnerabilities?env=e1");
    expect(summaryRequests).toBe(1);
  });

  it("says Unavailable when the summary fails, never None found", async () => {
    summaryStatus = 500;
    mount(<VulnEnvironmentBadge envId={ENV} form="long" />);
    expect(await screen.findByText("Unavailable")).toBeTruthy();
    expect(screen.queryByText("None found")).toBeNull();
  });
});

describe("VulnImageCell", () => {
  const vulnerable = vulnImage({
    imageIds: ["sha256:aaa"],
    badge: { state: "vulnerable", reason: "", dbLevel: "current", dbAgeDays: 0 },
    verdict: vulnVerdict({ notifyCritical: 1, notifyHigh: 1 }),
  });
  const failed = vulnImage({
    imageIds: ["sha256:bbb"],
    badge: { state: "failed", reason: "", dbLevel: "none", dbAgeDays: 0 },
    code: "timeout",
    hasResult: false,
    verdict: undefined,
  });

  it("picks its image from the one list by image ID and draws its badge", async () => {
    images = { images: [vulnerable, failed] };
    mount(
      <>
        <VulnImageCell envId={ENV} imageId="sha256:aaa" form="long" />
        <VulnImageCell envId={ENV} imageId="sha256:bbb" form="long" />
      </>,
    );
    expect(await screen.findByRole("link", { name: "1 Critical · 1 High" })).toBeTruthy();
    expect(screen.getByText("Scan failed")).toBeTruthy();
    // Two cells, one request for the environment's list.
    expect(imageRequests).toBe(1);
  });

  it("reads Not scanned for an image the list does not hold, never None found", async () => {
    images = { images: [vulnerable] };
    mount(<VulnImageCell envId={ENV} imageId="sha256:zzz" form="long" />);
    expect(await screen.findByText("Not scanned")).toBeTruthy();
    expect(screen.queryByText("None found")).toBeNull();
  });

  it("says Unavailable when the list fails", async () => {
    imagesStatus = 500;
    mount(<VulnImageCell envId={ENV} imageId="sha256:aaa" form="long" />);
    expect(await screen.findByText("Unavailable")).toBeTruthy();
    expect(screen.queryByText("None found")).toBeNull();
  });

  it("shows a dash to someone who may not read images, and asks for nothing", async () => {
    me = makeMe({ envs: {} });
    mount(<VulnImageCell envId={ENV} imageId="sha256:aaa" form="long" />);
    await waitFor(() => expect(screen.getByText("—")).toBeTruthy());
    expect(imageRequests).toBe(0);
  });
});

describe("VulnRollupCell of a service and a container", () => {
  it("picks a service by name and a container by ID from the one summary", async () => {
    summary = vulnSummary({
      services: [
        vulnRollup({
          name: "web_web",
          state: "vulnerable",
          verdict: vulnVerdict({ notifyHigh: 3 }),
        }),
      ],
      containers: [vulnRollup({ id: "c1", name: "web.1", state: "queued" })],
    });
    mount(
      <div data-testid="cells">
        <VulnRollupCell envId={ENV} kind="service" name="web_web" />
        <VulnRollupCell envId={ENV} kind="container" id="c1" name="web.1" />
      </div>,
    );
    const cells = await screen.findByTestId("cells");
    await waitFor(() => expect(within(cells).getByRole("link", { name: "3 High" })).toBeTruthy());
    expect(within(cells).getByText("Queued")).toBeTruthy();
    expect(summaryRequests).toBe(1);
  });
});

describe("VulnRollupCell of a stack with no row (D-27)", () => {
  it("reads No running images only for a stack that holds no container, Not scanned for the rest", async () => {
    summary = vulnSummary();
    mount(
      <div data-testid="cells">
        <VulnRollupCell envId={ENV} kind="stack" name="idle" noContainers />
        <VulnRollupCell envId={ENV} kind="stack" name="running" />
        <VulnRollupCell envId={ENV} kind="service" name="idle_web" noContainers />
      </div>,
    );
    const cells = await screen.findByTestId("cells");
    await waitFor(() => expect(within(cells).getByText("No running images")).toBeTruthy());
    // The stack that holds a container and the service (which can still run tasks) read Not scanned.
    expect(within(cells).getAllByText("Not scanned")).toHaveLength(2);
    expect(within(cells).queryByText("None found")).toBeNull();
    expect(summaryRequests).toBe(1);
  });

  it("draws a row as the server sent it, whatever the stack's own data says", async () => {
    summary = vulnSummary({ stacks: [vulnRollup({ name: "idle", state: "queued" })] });
    mount(<VulnRollupCell envId={ENV} kind="stack" name="idle" noContainers />);
    expect(await screen.findByText("Queued")).toBeTruthy();
    expect(screen.queryByText("No running images")).toBeNull();
  });
});

describe("stackHasNoContainers", () => {
  const cases: [string, { state: string; servicesTotal?: number }, boolean][] = [
    ["not deployed, no count", { state: "not_deployed" }, true],
    [
      "deploy failed, the engine holds no service",
      { state: "deploy_failed", servicesTotal: 0 },
      true,
    ],
    ["running, two services", { state: "running", servicesTotal: 2 }, false],
    ["stopped keeps its services", { state: "stopped", servicesTotal: 2 }, false],
    ["unknown, no count", { state: "unknown" }, false],
    ["deploy failed, the engine could not be read", { state: "deploy_failed" }, false],
  ];
  for (const [name, stack, want] of cases) {
    it(`is ${want} for ${name}`, () => {
      expect(stackHasNoContainers(stack)).toBe(want);
    });
  }
});
