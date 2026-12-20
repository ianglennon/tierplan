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
import { Toaster } from "@/components/ui/sonner";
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
// The writes the table made, and what the server answers one with.
let sent: { path: string; method: string }[];
let mutate: (path: string, method: string) => Response | Promise<Response>;

function detail(over: Record<string, unknown> = {}) {
  return { ...row(), version: 1, updatedAt: "2026-12-17T10:00:00Z", ...over };
}

function problem(status: number, type: string) {
  return Response.json({ status, type, title: type, detail: type }, { status });
}

const defaultQueryOptions = queryClient.getDefaultOptions();

beforeEach(() => {
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  items = [row()];
  answer = () => Response.json({ items });
  sent = [];
  mutate = (_path, method) =>
    method === "DELETE" ? new Response(null, { status: 204 }) : Response.json(detail());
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
      if (path.startsWith("/api/service-accounts/") && req.method !== "GET") {
        sent.push({ path, method: req.method });
        return mutate(path, req.method);
      }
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
        <Toaster />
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

const openMenu = (name: string) =>
  fireEvent.keyDown(screen.getByRole("button", { name: `Actions for ${name}` }), {
    key: "Enter",
  });

function mixed() {
  items = [
    row({ liveTokens: 3 }),
    row({ id: "sa2", name: "backup", status: "disabled", liveTokens: 0 }),
  ];
}

describe("the row menu", () => {
  it("reads Open, Disable, Delete service account… for an active row", async () => {
    renderTable();
    await screen.findByRole("link", { name: "ci-deploy" });
    openMenu("ci-deploy");
    await screen.findByRole("menu");
    expect(screen.getAllByRole("menuitem").map((m) => m.textContent)).toEqual([
      "Open",
      "Disable",
      "Delete service account…",
    ]);
    expect(screen.getByRole("menuitem", { name: "Open" }).getAttribute("href")).toBe(
      "/settings/access/service-accounts/sa1",
    );
  });

  it("reads Open, Enable, Delete service account… for a disabled row, with no password or admin items", async () => {
    mixed();
    renderTable();
    await screen.findByRole("link", { name: "backup" });
    openMenu("backup");
    await screen.findByRole("menu");
    expect(screen.getAllByRole("menuitem").map((m) => m.textContent)).toEqual([
      "Open",
      "Enable",
      "Delete service account…",
    ]);
    for (const absent of [/reset/i, /regenerate/i, /unlock/i, /instance admin/i]) {
      expect(screen.queryByRole("menuitem", { name: absent })).toBeNull();
    }
  });

  it("enables at once, without a dialog, says so and reads the list again", async () => {
    mixed();
    renderTable();
    await screen.findByRole("link", { name: "backup" });
    openMenu("backup");
    fireEvent.click(await screen.findByRole("menuitem", { name: "Enable" }));
    expect(await screen.findByText("backup is enabled.")).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(sent).toEqual([{ path: "/api/service-accounts/sa2/enable", method: "POST" }]);
    await waitFor(() =>
      expect(queryClient.getQueryState(["service-accounts"])?.isInvalidated).not.toBe(true),
    );
  });

  it("says so in an error toast when enabling fails", async () => {
    mixed();
    mutate = () => problem(500, "about:blank");
    renderTable();
    await screen.findByRole("link", { name: "backup" });
    openMenu("backup");
    fireEvent.click(await screen.findByRole("menuitem", { name: "Enable" }));
    expect(await screen.findByText(/Couldn't enable backup/)).toBeTruthy();
  });
});

describe("the disable confirmation", () => {
  async function openDisable(name = "ci-deploy") {
    renderTable();
    await screen.findByRole("link", { name });
    openMenu(name);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Disable" }));
    return screen.findByRole("alertdialog", { name: `Disable ${name}?` });
  }

  it("asks first, with focus on Keep active and the live-token count, then disables, toasts and refreshes", async () => {
    const dialog = await openDisable();
    expect(document.activeElement).toBe(
      within(dialog).getByRole("button", { name: "Keep active" }),
    );
    expect(within(dialog).getByText("3 live tokens stop working.")).toBeTruthy();
    expect(sent).toHaveLength(0);

    fireEvent.click(within(dialog).getByRole("button", { name: "Disable service account" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(sent).toEqual([{ path: "/api/service-accounts/sa1/disable", method: "POST" }]);
    expect(await screen.findByText("ci-deploy is disabled.")).toBeTruthy();
  });

  it("leaves the token line out at zero, and says one token in the singular", async () => {
    items = [row({ liveTokens: 0 })];
    let dialog = await openDisable();
    expect(within(dialog).queryByText(/live token/)).toBeNull();
    fireEvent.click(within(dialog).getByRole("button", { name: "Keep active" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    cleanup();

    items = [row({ liveTokens: 1 })];
    dialog = await openDisable();
    expect(within(dialog).getByText("1 live token stops working.")).toBeTruthy();
  });

  it("cannot be dismissed while pending, shows Spinner and Disabling…, and sends one request", async () => {
    let release: (r: Response) => void = () => undefined;
    mutate = () => new Promise<Response>((resolve) => (release = resolve));
    const dialog = await openDisable();
    const confirm = within(dialog).getByRole("button", { name: "Disable service account" });
    fireEvent.click(confirm);
    const pending = await within(dialog).findByRole("button", { name: "Disabling…" });
    expect(pending.querySelector("svg")).toBeTruthy();
    fireEvent.click(pending);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Keep active" }).matches(":disabled")).toBe(
      true,
    );
    expect(sent).toHaveLength(1);
    release(Response.json(detail({ status: "disabled" })));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("keeps a 404 inside the dialog and reads the list again", async () => {
    mutate = () => problem(404, "not_found");
    const dialog = await openDisable();
    items = [];
    fireEvent.click(within(dialog).getByRole("button", { name: "Disable service account" }));
    expect(await within(dialog).findByText("ci-deploy no longer exists.")).toBeTruthy();
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    // The list was read again.
    expect(await screen.findByText("No service accounts")).toBeTruthy();
  });

  it("keeps another failure inside the dialog", async () => {
    mutate = () => problem(500, "about:blank");
    const dialog = await openDisable();
    fireEvent.click(within(dialog).getByRole("button", { name: "Disable service account" }));
    expect(await within(dialog).findByText(/Couldn't disable ci-deploy/)).toBeTruthy();
    expect(within(dialog).getByRole("alert")).toBeTruthy();
  });

  it("wraps a 32-character name in the title and body", async () => {
    const name = "n".repeat(32);
    items = [row({ name })];
    const dialog = await openDisable(name);
    expect(within(dialog).getByText(`Disable ${name}?`).className).toContain("break-words");
    expect(
      within(dialog).getByText(/tokens stop working on their next request/).className,
    ).toContain("break-words");
  });
});

describe("the delete confirmation", () => {
  async function openDelete(name = "ci-deploy") {
    renderTable();
    await screen.findByRole("link", { name });
    openMenu(name);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Delete service account…" }));
    return screen.findByRole("alertdialog", { name: `Delete ${name}?` });
  }

  it("asks first, says tokens are revoked for good, asks for nothing to type, then deletes, toasts and refreshes", async () => {
    const dialog = await openDelete();
    expect(document.activeElement).toBe(
      within(dialog).getByRole("button", { name: "Keep service account" }),
    );
    expect(within(dialog).getByText(/This can't be undone/)).toBeTruthy();
    expect(within(dialog).getByText("3 live tokens are revoked.")).toBeTruthy();
    // No ownership step and no type-to-confirm.
    expect(within(dialog).queryByRole("textbox")).toBeNull();
    expect(within(dialog).queryByRole("combobox")).toBeNull();
    expect(sent).toHaveLength(0);

    items = [];
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete service account" }));
    expect(await screen.findByText("ci-deploy was deleted.")).toBeTruthy();
    expect(sent).toEqual([{ path: "/api/service-accounts/sa1", method: "DELETE" }]);
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(await screen.findByText("No service accounts")).toBeTruthy();
  });

  it("leaves the token line out at zero", async () => {
    items = [row({ liveTokens: 0 })];
    const dialog = await openDelete();
    expect(within(dialog).queryByText(/live token/)).toBeNull();
  });

  it("cannot be dismissed while pending and shows Spinner and Deleting…", async () => {
    let release: (r: Response) => void = () => undefined;
    mutate = () => new Promise<Response>((resolve) => (release = resolve));
    const dialog = await openDelete();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete service account" }));
    const pending = await within(dialog).findByRole("button", { name: "Deleting…" });
    expect(pending.querySelector("svg")).toBeTruthy();
    fireEvent.click(pending);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(sent).toHaveLength(1);
    release(new Response(null, { status: 204 }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("keeps a 404 inside the dialog and reads the list again", async () => {
    mutate = () => problem(404, "not_found");
    const dialog = await openDelete();
    items = [];
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete service account" }));
    expect(await within(dialog).findByText("ci-deploy no longer exists.")).toBeTruthy();
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(await screen.findByText("No service accounts")).toBeTruthy();
  });

  it("keeps another failure inside the dialog", async () => {
    mutate = () => problem(500, "about:blank");
    const dialog = await openDelete();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete service account" }));
    expect(await within(dialog).findByText(/Couldn't delete ci-deploy/)).toBeTruthy();
  });

  it("wraps a 32-character name in the title and body", async () => {
    const name = "n".repeat(32);
    items = [row({ name })];
    const dialog = await openDelete(name);
    expect(within(dialog).getByText(`Delete ${name}?`).className).toContain("break-words");
    expect(within(dialog).getByText(/This can't be undone/).className).toContain("break-words");
  });
});

describe("the Service accounts tab", () => {
  it("is the third of four Access tabs, links to the list, and sets the document title", async () => {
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
    expect(names).toEqual(["Users", "Teams", "Service accounts", "API tokens"]);
    const tab = within(tabs).getByRole("tab", { name: "Service accounts" });
    expect(tab.getAttribute("href")).toBe("/settings/access/service-accounts");
    expect(tab.getAttribute("data-active")).not.toBeNull();
    await waitFor(() => expect(document.title).toBe("Service accounts · Lab"));
    expect(await screen.findByText("ci-deploy")).toBeTruthy();
  });
});
