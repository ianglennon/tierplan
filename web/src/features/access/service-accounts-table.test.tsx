// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ServiceAccountsTable } from "@/features/access/service-accounts-table";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";

function row(over: Record<string, unknown> = {}) {
  return {
    id: "sa1",
    name: "ci-deploy",
    description: "Nightly deploys from CI",
    status: "active",
    teamCount: 2,
    liveTokens: 3,
    createdBy: "ada",
    createdByDeleted: false,
    createdAt: "2026-10-01T10:00:00Z",
    ...over,
  };
}

let items: Record<string, unknown>[] | null;
let answer: () => Response | Promise<Response>;

const defaultQueryOptions = queryClient.getDefaultOptions();

beforeEach(() => {
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  items = [row()];
  answer = () => Response.json({ items });
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/instance") {
        return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      if (path === "/api/me") return Response.json(makeMe({ instanceAdmin: true, id: "me" }));
      if (path === "/api/version") {
        return Response.json({
          commit: "",
          display: "v0.1.0",
          sourceTreeUrl: "https://example.test/tree",
          sourceUrl: "https://example.test",
          version: "v0.1.0",
        });
      }
      if (path === "/api/service-accounts" && req.method === "GET") return answer();
      if (path === "/api/users" || path === "/api/teams") return Response.json([]);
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

// The table links to the account page, so it renders inside a router. Only the table's own route
// exists here; the links just need an address.
function renderTable() {
  const root = createRootRoute({
    component: () => (
      <TooltipProvider>
        <ServiceAccountsTable />
      </TooltipProvider>
    ),
  });
  const router = createRouter({
    routeTree: root,
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

function twoAccounts() {
  items = [
    row(),
    row({
      id: "sa2",
      name: "backup",
      description: "",
      status: "disabled",
      teamCount: 0,
      liveTokens: 0,
      createdBy: "bob",
      createdByDeleted: true,
    }),
    row({
      id: "sa3",
      name: "orphan",
      description: "Made by an unknown hand",
      createdBy: "",
      createdByDeleted: false,
    }),
  ];
}

describe("ServiceAccountsTable", () => {
  it("lists each account with its badge, description, status as text, counts and creator", async () => {
    twoAccounts();
    renderTable();
    await screen.findByRole("link", { name: "ci-deploy" });
    const table = screen.getByRole("table", { name: "Service accounts" });
    expect(
      within(table)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Name", "Status", "Teams", "Tokens", "Created by", "Actions"]);
    const rows = within(table).getAllByRole("row");
    // The header row, then one row per account in the order the server sent.
    expect(rows).toHaveLength(4);

    const ci = rows[1] as HTMLElement;
    const backup = rows[2] as HTMLElement;
    const orphan = rows[3] as HTMLElement;
    const link = within(ci).getByRole("link", { name: "ci-deploy" });
    expect(link.getAttribute("href")).toBe("/settings/access/service-accounts/sa1");
    expect(within(ci).getByText("Service account")).toBeTruthy();
    expect(within(ci).getByText("Nightly deploys from CI")).toBeTruthy();
    expect(within(ci).getByText("Active")).toBeTruthy();
    expect(
      within(ci)
        .getAllByRole("cell")
        .map((c) => c.textContent),
    ).toEqual([expect.stringContaining("ci-deploy"), "Active", "2", "3", "ada", ""]);

    // No description leaves the second line out; a deleted creator is marked; zero stays 0.
    expect(within(backup).getByText("Service account")).toBeTruthy();
    expect(within(backup).getByText("Disabled")).toBeTruthy();
    const cells = within(backup).getAllByRole("cell");
    expect(cells[0]?.textContent).toBe("backupService account");
    expect(cells[2]?.textContent).toBe("0");
    expect(cells[3]?.textContent).toBe("0");
    expect(cells[4]?.textContent).toBe("bob(deleted)");

    // No creator on record.
    expect(within(orphan).getAllByRole("cell")[4]?.textContent).toBe("—");

    expect(screen.getByText("3 service accounts")).toBeTruthy();
  });

  it("counts one account in the singular", async () => {
    renderTable();
    expect(await screen.findByText("1 service account")).toBeTruthy();
  });

  it("searches name and description, case-insensitively, and says so when nothing matches", async () => {
    twoAccounts();
    renderTable();
    await screen.findByRole("link", { name: "ci-deploy" });
    const search = screen.getByRole("searchbox", { name: "Search service accounts" });

    fireEvent.change(search, { target: { value: "NIGHT" } });
    const table = screen.getByRole("table", { name: "Service accounts" });
    expect(within(table).getAllByRole("row")).toHaveLength(2);
    expect(within(table).getByRole("link", { name: "ci-deploy" })).toBeTruthy();

    fireEvent.change(search, { target: { value: "BACK" } });
    expect(within(screen.getByRole("table")).getByRole("link", { name: "backup" })).toBeTruthy();

    fireEvent.change(search, { target: { value: "zzz" } });
    expect(screen.getByText("No service accounts match “zzz”.")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
    // Not the empty state.
    expect(screen.queryByText("No service accounts")).toBeNull();
  });

  it("shows the empty state, with no search field, when there are no accounts", async () => {
    items = [];
    renderTable();
    expect(await screen.findByText("No service accounts")).toBeTruthy();
    expect(screen.getByText(/A service account holds API tokens for scripts and CI/)).toBeTruthy();
    expect(screen.queryByRole("searchbox")).toBeNull();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("keeps the Create button in the empty state as its one action, and opens the dialog from it", async () => {
    items = [];
    renderTable();
    await screen.findByText("No service accounts");
    expect(screen.getAllByRole("button", { name: "Create service account" })).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Create service account" }));
    expect(await screen.findByRole("dialog", { name: "Create service account" })).toBeTruthy();
  });

  it("puts the Create button in the toolbar, full width on a phone", async () => {
    renderTable();
    await screen.findByRole("link", { name: "ci-deploy" });
    const button = screen.getByRole("button", { name: "Create service account" });
    expect(button.className).toContain("w-full");
    expect(button.className).toContain("md:w-auto");
  });

  it("treats a null list as empty", async () => {
    items = null;
    answer = () => Response.json({ items: null });
    renderTable();
    expect(await screen.findByText("No service accounts")).toBeTruthy();
  });

  it("shows six skeleton rows with aria-busy while loading", async () => {
    answer = () => new Promise<Response>(() => undefined);
    renderTable();
    const table = await screen.findByRole("table", { name: "Service accounts" });
    expect(table.getAttribute("aria-busy")).toBe("true");
    // The header row and six placeholders.
    expect(within(table).getAllByRole("row")).toHaveLength(7);
    expect(screen.getByText("Loading service accounts")).toBeTruthy();
  });

  it("shows the alert with Retry and no table when the load fails", async () => {
    answer = () => Response.json({ status: 500, title: "x", detail: "x" }, { status: 500 });
    renderTable();
    expect(await screen.findByText("Couldn't load service accounts.")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
    answer = () => Response.json({ items });
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("table", { name: "Service accounts" })).toBeTruthy();
  });

  it("scrolls inside the page height with a sticky header", async () => {
    renderTable();
    await screen.findByRole("link", { name: "ci-deploy" });
    const table = screen.getByRole("table", { name: "Service accounts" });
    const wrapper = table.parentElement as HTMLElement;
    expect(wrapper.className).toContain("max-h-[calc(100dvh-18rem)]");
    expect(wrapper.className).toContain("overflow-x-auto");
    for (const h of within(table).getAllByRole("columnheader")) {
      expect(h.className).toContain("sticky");
    }
  });

  it("truncates a long name and description, keeping the whole text for the tooltip", async () => {
    const name = "n".repeat(32);
    const description = "d".repeat(200);
    items = [row({ name, description })];
    renderTable();
    const link = await screen.findByRole("link", { name });
    expect((link.firstElementChild as HTMLElement).className).toContain("truncate");
    expect(screen.getByText(description).className).toContain("truncate");
  });
});

describe("the Service accounts tab", () => {
  it("is the third Access tab, links to the list, and sets the document title", async () => {
    const router = createRouter({
      routeTree,
      history: createMemoryHistory({ initialEntries: ["/settings/access/service-accounts"] }),
    });
    render(
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    const tabs = await screen.findByRole("tablist", { name: "Access sections" });
    const names = within(tabs)
      .getAllByRole("tab")
      .map((t) => t.textContent);
    expect(names).toEqual(["Users", "Teams", "Service accounts"]);
    const tab = within(tabs).getByRole("tab", { name: "Service accounts" });
    expect(tab.getAttribute("href")).toBe("/settings/access/service-accounts");
    expect(tab.getAttribute("data-active")).not.toBeNull();
    await waitFor(() => expect(document.title).toBe("Service accounts · Lab"));
    expect(await screen.findByText("ci-deploy")).toBeTruthy();
  });
});
