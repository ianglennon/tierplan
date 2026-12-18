// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";

function owner(over: Record<string, unknown> = {}) {
  return { id: "u1", name: "ada", kind: "user", disabled: false, deleted: false, ...over };
}

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t1",
    name: "homepage",
    hint: "tp_ab…wxyz",
    mode: "read",
    envScope: "all",
    createdAt: "2026-12-01T10:00:00Z",
    status: "active",
    owner: owner(),
    ...over,
  };
}

// Every GET /api/tokens the app made, as the query string it carried.
let requests: URLSearchParams[];
let answer: (params: URLSearchParams) => Response | Promise<Response>;
let items: Record<string, unknown>[];

const defaultQueryOptions = queryClient.getDefaultOptions();

beforeEach(() => {
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  items = [token()];
  requests = [];
  answer = () => Response.json({ items, apiTokensEnabled: true });
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/instance") {
        return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      if (url.pathname === "/api/me") {
        return Response.json(makeMe({ instanceAdmin: true, id: "me" }));
      }
      if (url.pathname === "/api/version") {
        return Response.json({
          commit: "",
          display: "v0.1.0",
          sourceTreeUrl: "https://example.test/tree",
          sourceUrl: "https://example.test",
          version: "v0.1.0",
        });
      }
      if (url.pathname === "/api/tokens" && req.method === "GET") {
        requests.push(url.searchParams);
        return answer(url.searchParams);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  queryClient.setDefaultOptions(defaultQueryOptions);
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  document.title = "";
});

// The tab is a route of the app, so it renders through the whole route tree.
function renderTab(path = "/settings/access/tokens") {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

// The body rows of the table named "API tokens", once there are any.
async function rows() {
  const table = await screen.findByRole("table", { name: "API tokens" });
  const body = () =>
    within(table)
      .queryAllByRole("row")
      .filter((r) => within(r).queryAllByRole("columnheader").length === 0);
  await waitFor(() => expect(body().length).toBeGreaterThan(0));
  return body();
}

describe("the API tokens tab", () => {
  it("shows every token with its owner, and sets the document title", async () => {
    items = [
      token(),
      token({
        id: "t2",
        name: "deploy-ci",
        mode: "write",
        owner: owner({ id: "sa1", name: "ci-deploy", kind: "service" }),
      }),
      token({
        id: "t3",
        name: "grafana",
        owner: owner({ id: "u2", name: "bob", disabled: true }),
      }),
    ];
    renderTab();
    const body = await rows();
    expect(body).toHaveLength(3);
    expect(within(body[0] as HTMLElement).getByText("homepage")).toBeTruthy();
    expect(within(body[0] as HTMLElement).getByText("tp_ab…wxyz")).toBeTruthy();

    const person = within(body[0] as HTMLElement).getByRole("link", { name: "ada" });
    expect(person.getAttribute("href")).toBe("/settings/access/users/u1");
    const service = within(body[1] as HTMLElement).getByRole("link", { name: "ci-deploy" });
    expect(service.getAttribute("href")).toBe("/settings/access/service-accounts/sa1");
    expect(within(body[1] as HTMLElement).getByText("Service account")).toBeTruthy();
    expect(within(body[2] as HTMLElement).getByRole("link", { name: "bob" })).toBeTruthy();
    expect(within(body[2] as HTMLElement).getByText("Disabled")).toBeTruthy();

    await waitFor(() => expect(document.title).toBe("API tokens · Lab"));
  });

  it("is the fourth Access tab and links to the list", async () => {
    renderTab();
    const tabs = await screen.findByRole("tablist", { name: "Access sections" });
    const tab = within(tabs).getByRole("tab", { name: "API tokens" });
    expect(tab.getAttribute("href")).toBe("/settings/access/tokens");
    expect(tab.getAttribute("data-active")).not.toBeNull();
  });

  it("names the status of each row in words", async () => {
    items = [
      token({ id: "t1", name: "live", status: "active" }),
      token({ id: "t2", name: "stale", status: "expired" }),
      token({ id: "t3", name: "gone", status: "revoked" }),
    ];
    renderTab("/settings/access/tokens?status=all");
    const body = await rows();
    expect(within(body[0] as HTMLElement).getByText("Active")).toBeTruthy();
    expect(within(body[1] as HTMLElement).getByText("Expired")).toBeTruthy();
    expect(within(body[2] as HTMLElement).getByText("Revoked")).toBeTruthy();
  });

  it("offers no way to create, edit or rotate a token, and shows no secret", async () => {
    items = [token({ mode: "write" })];
    renderTab();
    await rows();
    expect(screen.queryByRole("button", { name: /create|rotate|edit/i })).toBeNull();
    expect(screen.queryByText(/secret/i)).toBeNull();
  });
});
