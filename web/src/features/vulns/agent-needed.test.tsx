// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { AgentNeededAlert } from "@/features/vulns/agent-needed";
import "@/i18n";
import { makeMe } from "@/test-me";
import { splitPermissions } from "@/test-permissions";
import { TestRouter } from "@/test-router";
import { settled } from "@/test-settle";

let me: ReturnType<typeof makeMe>;

beforeEach(() => {
  setCsrfToken(null);
  me = makeMe({ instanceAdmin: true });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname === "/api/me") return Response.json(me);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

let client: QueryClient;

function show(node: React.ReactNode) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <TestRouter>{node}</TestRouter>
    </QueryClientProvider>,
  );
}

const TITLE = "Scanning needs an agent on this host";

describe("AgentNeededAlert", () => {
  it("says the wording of SCAN-06 and links Add an agent to the Add environment dialog", async () => {
    show(<AgentNeededAlert envId="e1" />);
    expect(screen.getByText(TITLE)).toBeTruthy();
    expect(
      screen.getByText(/TierPlan reaches this environment through its own Docker socket/),
    ).toBeTruthy();
    const link = await screen.findByRole("link", { name: "Add an agent" });
    expect(link.getAttribute("href")).toBe("/environments?add=1");
  });

  it("draws no Add an agent link without environments.configure, and the text stays", async () => {
    me = makeMe({
      permissions: splitPermissions(["environments.read", "environments.create"]),
    });
    show(<AgentNeededAlert envId="e1" />);
    expect(screen.getByText(TITLE)).toBeTruthy();
    expect(screen.getByText(/never shown as clean/)).toBeTruthy();
    await settled(client);
    expect(screen.queryByRole("link", { name: "Add an agent" })).toBeNull();
  });

  it("draws no link without environments.create, which the dialog it opens needs", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    show(<AgentNeededAlert envId="e1" />);
    await settled(client);
    expect(screen.getByText(TITLE)).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Add an agent" })).toBeNull();
  });
});
