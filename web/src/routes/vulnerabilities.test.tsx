// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";

let me: ReturnType<typeof makeMe>;

beforeEach(() => {
  me = makeMe({ allEnvironments: "viewer" });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/instance") {
        return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") return Response.json({ items: [] });
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  document.title = "";
});

function renderAt(path: string) {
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

describe("/vulnerabilities", () => {
  it("opens from a URL with its title and the link to how scanning works", async () => {
    renderAt("/vulnerabilities?group=cve");
    expect(await screen.findByRole("heading", { level: 1, name: "Vulnerabilities" })).toBeTruthy();
    const link = screen.getByRole("link", { name: "How scanning works" });
    expect(link.getAttribute("href")).toMatch(/\/blob\/main\/docs\/vulnerabilities\.md$/);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toContain("noopener");
    await waitFor(() => expect(document.title).toBe("Vulnerabilities · Lab"));
  });

  it("keeps the search it was opened with and drops a value it does not know", async () => {
    const router = renderAt("/vulnerabilities?group=cve&severity=bogus&q=openssl");
    await screen.findByRole("heading", { name: "Vulnerabilities" });
    expect(router.state.location.search).toEqual({ group: "cve", q: "openssl" });
  });

  it("leaves the URL clean for the defaults, also when a link spells the default out", async () => {
    const router = renderAt("/vulnerabilities?group=image");
    await screen.findByRole("heading", { name: "Vulnerabilities" });
    expect(router.state.location.search).toEqual({});
    expect(router.state.location.searchStr).toBe("");
  });

  it("tells a user with images.read on no environment who to ask", async () => {
    me = makeMe({ permissions: { global: [], environments: {} } });
    renderAt("/vulnerabilities");
    expect(await screen.findByText("You don't have access to any environments yet")).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Vulnerabilities" })).toBeNull();
    expect(screen.queryByRole("link", { name: "How scanning works" })).toBeNull();
  });
});
