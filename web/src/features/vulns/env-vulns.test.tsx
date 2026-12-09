// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnRollup, VulnSummary } from "@/api/vulns";
import { TooltipProvider } from "@/components/ui/tooltip";
import { EnvVulnsNotice } from "@/features/vulns/env-vulns-notice";
import { VulnsTile } from "@/features/vulns/vulns-tile";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnCoverage, vulnRollup, vulnSummary, vulnVerdict } from "@/test-vulns";

const ENV = "e1";

interface Sent {
  method: string;
  path: string;
  body?: unknown;
}

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let summary: unknown;
let summaryStatus: number;
let sent: Sent[];

beforeEach(() => {
  me = makeMe({ envs: { [ENV]: "operator" } });
  summary = vulnSummary();
  summaryStatus = 200;
  sent = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      const entry: Sent = { method: req.method, path };
      if (req.method === "POST") entry.body = await req.json().catch(() => undefined);
      sent.push(entry);
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (path === `/api/env/${ENV}/vulns/summary`) {
        if (summaryStatus !== 200) {
          return Response.json({ title: "x", status: summaryStatus }, { status: summaryStatus });
        }
        return Response.json(summary);
      }
      if (path === `/api/env/${ENV}/vulns/scan` && req.method === "POST") {
        return Response.json({ jobId: "j1", items: 3 }, { status: 202 });
      }
      if (path === `/api/env/${ENV}/vulns/scan/jobs/j1`) {
        return Response.json({
          id: "j1",
          createdAt: "2026-12-09T10:00:00Z",
          finishedAt: "",
          force: false,
          image: "",
          platform: "",
          scope: "environment",
          stack: "",
          state: "running",
          done: 2,
          total: 5,
          items: [],
        });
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

// The environment row of a summary in one state.
function withEnvironment(over: Partial<VulnRollup>, rest: Partial<VulnSummary> = {}) {
  summary = vulnSummary({ environment: vulnRollup({ name: "", ...over }), ...rest });
}

const posts = () => sent.filter((s) => s.method === "POST");

describe("VulnsTile", () => {
  it("shows the notify count and the two highest non-zero bands, linking to the findings", async () => {
    withEnvironment({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyCritical: 2, notifyHigh: 5 }),
    });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("7")).toBeTruthy();
    expect(screen.getByText("2 Critical · 5 High")).toBeTruthy();
    expect(screen.getByRole("link").getAttribute("href")).toBe("/vulnerabilities?env=e1");
  });

  it("names a single band alone, and skips a zero band between two others", async () => {
    withEnvironment({ state: "vulnerable", verdict: vulnVerdict({ notifyCritical: 2 }) });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("2 Critical")).toBeTruthy();
    cleanup();
    withEnvironment({
      state: "vulnerable",
      verdict: vulnVerdict({ notifyCritical: 1, notifyMedium: 3, notifyLow: 4 }),
    });
    client.clear();
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("1 Critical · 3 Medium")).toBeTruthy();
    expect(screen.getByText("8")).toBeTruthy();
  });

  it("shows 0 and None found only for the server's clean state", async () => {
    withEnvironment({ state: "clean" });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("0")).toBeTruthy();
    expect(screen.getByText("None found")).toBeTruthy();
  });

  it("shows a dash and Agent needed for a local environment, never 0", async () => {
    withEnvironment({ state: "agent_needed" }, { local: true });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("Agent needed")).toBeTruthy();
    expect(screen.getByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
  });

  it("shows a dash and Scanning is off when scanning is off", async () => {
    withEnvironment({ state: "clean" }, { scanOn: false });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("Scanning is off")).toBeTruthy();
    expect(screen.getByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
  });

  it("says Nothing scanned yet for an environment nothing was scanned in", async () => {
    withEnvironment({ state: "not_scanned" });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("Nothing scanned yet")).toBeTruthy();
    expect(screen.getByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
  });

  it("says Scan failed when the scan failed and nothing counts", async () => {
    withEnvironment({ state: "failed", coverage: vulnCoverage({ failed: 1 }) });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("Scan failed")).toBeTruthy();
    expect(screen.getByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
  });

  it.each([
    ["scanning", "Scanning…"],
    ["queued", "Queued"],
    ["stale_db", "DB out of date"],
  ] as const)("shows a dash with %s's badge words when nothing counts", async (state, words) => {
    withEnvironment({ state });
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText(words)).toBeTruthy();
    expect(screen.getByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
  });

  it("shows the CountTile error state for a failed summary, never 0", async () => {
    summaryStatus = 500;
    mount(<VulnsTile envId={ENV} />);
    expect(await screen.findByText("—")).toBeTruthy();
    expect(screen.queryByText("0")).toBeNull();
    expect(screen.queryByText("None found")).toBeNull();
  });
});

describe("EnvVulnsNotice", () => {
  it("shows the Agent needed Alert and no Scan now for a local environment", async () => {
    withEnvironment({ state: "agent_needed" }, { local: true });
    mount(<EnvVulnsNotice envId={ENV} kind="local" />);
    expect(await screen.findByText("Scanning needs an agent on this host")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Scan now" })).toBeNull();
    expect(sent.filter((s) => s.path.includes("/vulns/summary"))).toHaveLength(0);
  });

  it("shows nothing until the environment's kind is known", () => {
    mount(<EnvVulnsNotice envId={ENV} />);
    expect(screen.queryByTestId("env-vulns-notice")).toBeNull();
    expect(screen.queryByRole("button", { name: "Scan now" })).toBeNull();
  });

  it("shows the Alert, not Scan now, when the summary calls the environment local", async () => {
    withEnvironment({ state: "agent_needed" }, { local: true });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    expect(await screen.findByText("Scanning needs an agent on this host")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Scan now" })).toBeNull();
  });

  it("shows the last scan and Scan now, which starts a scan of every image", async () => {
    summary = vulnSummary({ lastScanAt: new Date(Date.now() - 2 * 3600 * 1000).toISOString() });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    expect(await screen.findByText(/^Last scan 2 h ago$/)).toBeTruthy();
    fireEvent.click(await screen.findByRole("button", { name: "Scan now" }));
    expect(await screen.findByText("Scanning…")).toBeTruthy();
    expect(posts().find((p) => p.path === `/api/env/${ENV}/vulns/scan`)?.body).toEqual({
      all: true,
    });
  });

  it("says Not scanned yet when nothing was scanned", async () => {
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    expect(await screen.findByText("Not scanned yet")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Scan now" })).toBeTruthy();
  });

  it("shows the progress line when the summary lists a running scan of the environment", async () => {
    summary = vulnSummary({
      scans: [
        {
          jobId: "j1",
          state: "running",
          scope: "environment",
          image: "",
          platform: "",
          stack: "",
          done: 2,
          total: 5,
        },
      ],
    });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    expect(await screen.findByText("Scanning 2 of 5 images…")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Scan now" })).toBeNull();
  });

  it("offers no Scan now with scanning off", async () => {
    summary = vulnSummary({ scanOn: false });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    await vi.waitFor(
      () => expect(sent.some((s) => s.path === `/api/env/${ENV}/vulns/summary`)).toBe(true),
      { timeout: 30000 },
    );
    await vi.waitFor(() => expect(client.isFetching()).toBe(0), { timeout: 30000 });
    expect(screen.queryByRole("button", { name: "Scan now" })).toBeNull();
    expect(screen.queryByText("Not scanned yet")).toBeNull();
  });

  it("disables Scan now with the reason below Operator and sends nothing", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    const button = await screen.findByRole("button", { name: "Scan now" });
    fireEvent.click(button);
    expect(posts()).toHaveLength(0);
  });

  it("asks for nothing without images.read", async () => {
    me = makeMe({ envs: {} });
    mount(<EnvVulnsNotice envId={ENV} kind="agent" />);
    await vi.waitFor(() => expect(sent.some((s) => s.path === "/api/me")).toBe(true), {
      timeout: 30000,
    });
    await vi.waitFor(() => expect(client.isFetching()).toBe(0), { timeout: 30000 });
    expect(sent.some((s) => s.path.includes("/vulns/summary"))).toBe(false);
  });
});
