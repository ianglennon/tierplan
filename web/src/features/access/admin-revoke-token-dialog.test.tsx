// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { searchTiming } from "@/features/search/use-debounced";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

const toasts = vi.hoisted(() => ({ success: vi.fn(), info: vi.fn() }));
vi.mock("@/lib/toast", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/toast")>()),
  toastSuccess: toasts.success,
  toastInfo: toasts.info,
}));

function owner(over: Record<string, unknown> = {}) {
  return { id: "u1", name: "alice", kind: "user", disabled: false, deleted: false, ...over };
}

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t1",
    name: "ci",
    hint: "tp_ab…wxyz",
    mode: "read",
    envScope: "all",
    createdAt: "2026-12-01T10:00:00Z",
    status: "active",
    owner: owner(),
    ...over,
  };
}

// How many times the list was read, and every DELETE /api/tokens/{id} as its id.
let listRequests: number;
let deletes: string[];
let items: Record<string, unknown>[];
let apiTokensEnabled: boolean;
let deleteAnswer: (id: string) => Response | Promise<Response>;

const defaultQueryOptions = queryClient.getDefaultOptions();
const defaultDebounce = searchTiming.debounceMs;

function problem(status: number, type: string) {
  return Response.json({ status, type, title: type }, { status });
}

// A DELETE the test holds until it lets it go.
function hold() {
  let release: () => void = () => {};
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { gate, release };
}

// A token list of four, named a to d, in the server's order.
function three() {
  return ["a", "b", "c", "d"].map((name) => token({ id: `t-${name}`, name }));
}

// The app answers a revoke by taking the token out of the list, or, under All statuses, by keeping
// the row as revoked.
function revokeKeepsRow() {
  deleteAnswer = (id) => {
    items = items.map((t) =>
      t.id === id ? { ...t, status: "revoked", revokedAt: "2026-12-18T10:00:00Z" } : t,
    );
    return new Response(null, { status: 204 });
  };
}

async function confirm(name: string) {
  const dialog = await screen.findByRole("alertdialog");
  expect(within(dialog).getByText(`Revoke ${name}?`)).toBeTruthy();
  fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
}

async function expectFocusOn(name: string) {
  await waitFor(() => {
    const active = document.activeElement as HTMLElement | null;
    expect(active?.getAttribute("aria-label") ?? active?.tagName).toBe(name);
  });
}

beforeEach(() => {
  searchTiming.debounceMs = 0;
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  items = [token()];
  apiTokensEnabled = true;
  listRequests = 0;
  deletes = [];
  toasts.success.mockReset();
  toasts.info.mockReset();
  deleteAnswer = (id) => {
    items = items.filter((t) => t.id !== id);
    return new Response(null, { status: 204 });
  };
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
        listRequests += 1;
        return Response.json({ items, apiTokensEnabled });
      }
      const target = /^\/api\/tokens\/([^/]+)$/.exec(url.pathname);
      if (target && req.method === "DELETE") {
        deletes.push(target[1] as string);
        return deleteAnswer(target[1] as string);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  searchTiming.debounceMs = defaultDebounce;
  queryClient.setDefaultOptions(defaultQueryOptions);
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  document.title = "";
});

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

async function revokeButton(name: string) {
  return screen.findByRole("button", { name });
}

async function openDialog(name = "Revoke ci, owned by alice") {
  renderTab();
  fireEvent.click(await revokeButton(name));
  return screen.findByRole("alertdialog");
}

describe("revoking a token from its row", () => {
  it("asks first: names the token and its owner, shows what it reaches and focuses Keep token", async () => {
    const dialog = await openDialog();
    expect(within(dialog).getByText("Revoke ci?")).toBeTruthy();
    expect(within(dialog).getByText(/This token belongs to alice\./)).toBeTruthy();
    expect(within(dialog).getByText(/alice will see that you revoked it/)).toBeTruthy();
    expect(within(dialog).getByText("Read-only, all environments. Last used never.")).toBeTruthy();
    expect(within(dialog).queryByLabelText(/password/i)).toBeNull();
    expect(document.activeElement).toBe(within(dialog).getByRole("button", { name: "Keep token" }));
    expect(deletes).toEqual([]);
  });

  it("revokes with one request, closes, says so and reads the list again", async () => {
    const dialog = await openDialog();
    const before = listRequests;
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual(["t1"]);
    expect(toasts.success).toHaveBeenCalledWith("Token revoked.");
    await settled(queryClient);
    expect(listRequests).toBeGreaterThan(before);
    expect(screen.queryByRole("button", { name: /^Revoke ci/ })).toBeNull();
  });

  it("reads the owner's lists, the service accounts and the bell's token warnings again", async () => {
    const dialog = await openDialog();
    const keys = [["tokens", "mine"], ["service-accounts"], ["token-warnings"]] as const;
    // Warm entries for the lists that other screens hold; the revoke must mark them stale.
    for (const key of keys) queryClient.setQueryData([...key], { items: [] });
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    for (const key of keys) {
      expect(queryClient.getQueryState([...key])?.isInvalidated).toBe(true);
    }
  });

  it("offers Revoke whether API tokens are on or off, and no button on a revoked row", async () => {
    apiTokensEnabled = false;
    items = [
      token(),
      token({ id: "t2", name: "old", status: "revoked", revokedAt: "2026-12-02T10:00:00Z" }),
    ];
    renderTab("/settings/access/tokens?status=all");
    const button = await revokeButton("Revoke ci, owned by alice");
    expect((button as HTMLButtonElement).disabled).toBe(false);
    expect(screen.queryByRole("button", { name: /^Revoke old/ })).toBeNull();
  });

  it("is enabled for a disabled owner's token", async () => {
    items = [token({ owner: owner({ disabled: true }) })];
    renderTab();
    const button = await revokeButton("Revoke ci, owned by alice");
    expect((button as HTMLButtonElement).disabled).toBe(false);
  });
});

describe("while the request runs and when it fails", () => {
  it("reads Revoking… and ignores Esc, an outside click and Keep token until the answer", async () => {
    const held = hold();
    deleteAnswer = async (id) => {
      await held.gate;
      items = items.filter((t) => t.id !== id);
      return new Response(null, { status: 204 });
    };
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    const pending = await within(dialog).findByRole("button", { name: "Revoking…" });
    expect((pending as HTMLButtonElement).disabled).toBe(true);

    fireEvent.keyDown(dialog, { key: "Escape" });
    fireEvent.pointerDown(document.body);
    fireEvent.click(document.body);
    fireEvent.click(within(dialog).getByRole("button", { name: "Keep token" }));
    expect(screen.queryByRole("alertdialog")).toBeTruthy();
    expect(deletes).toEqual(["t1"]);

    held.release();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual(["t1"]);
  });

  it("keeps a 500 inside the dialog as an alert and lets the admin try again", async () => {
    deleteAnswer = () => problem(500, "internal_error");
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toBe(
      "Couldn't revoke that token. Try again, and check the TierPlan logs if it keeps happening.",
    );
    expect(screen.queryByRole("alertdialog")).toBeTruthy();
    expect(toasts.success).not.toHaveBeenCalled();

    deleteAnswer = (id) => {
      items = items.filter((t) => t.id !== id);
      return new Response(null, { status: 204 });
    };
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual(["t1", "t1"]);
    expect(toasts.success).toHaveBeenCalledWith("Token revoked.");
  });

  it("says it cannot reach the server when the request fails to arrive", async () => {
    deleteAnswer = () => {
      throw new TypeError("network down");
    };
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toBe("Can't reach TierPlan. Check your connection and try again.");
    expect(screen.queryByRole("alertdialog")).toBeTruthy();
  });

  it("treats a 404 as already revoked: closes, reads the list again and says so", async () => {
    deleteAnswer = (id) => {
      items = items.filter((t) => t.id !== id);
      return problem(404, "token_not_found");
    };
    const dialog = await openDialog();
    const before = listRequests;
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(toasts.info).toHaveBeenCalledWith("That token was already revoked.");
    expect(toasts.success).not.toHaveBeenCalled();
    await settled(queryClient);
    expect(listRequests).toBeGreaterThan(before);
    expect(screen.queryByRole("button", { name: /^Revoke ci/ })).toBeNull();
  });

  it("shows another 404 as a failure, not as already revoked", async () => {
    deleteAnswer = () => problem(404, "not_found");
    const dialog = await openDialog();
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await within(dialog).findByRole("alert");
    expect(toasts.info).not.toHaveBeenCalled();
    expect(screen.queryByRole("alertdialog")).toBeTruthy();
  });
});

describe("what the dialog says", () => {
  it("speaks of the service account for a service account's token, and not of a person seeing it", async () => {
    items = [token({ owner: owner({ id: "sa1", name: "ci-bot", kind: "service" }) })];
    renderTab();
    fireEvent.click(await revokeButton("Revoke ci, owned by ci-bot"));
    const dialog = await screen.findByRole("alertdialog");
    expect(
      within(dialog).getByText(/This token belongs to the service account ci-bot\./),
    ).toBeTruthy();
    expect(
      within(dialog).getByText(/Scripts and pipelines using it stop working at once/),
    ).toBeTruthy();
    expect(within(dialog).queryByText(/will see that you revoked it/)).toBeNull();
  });

  it("counts environments instead of naming them, and says when the token was last used", async () => {
    const envs = [
      { id: "e1", name: "prod" },
      { id: "e2", name: "staging" },
    ];
    items = [
      token({
        mode: "write",
        envScope: "listed",
        envs,
        lastUsedAt: new Date(Date.now() - 3 * 3_600_000 - 60_000).toISOString(),
      }),
    ];
    const dialog = await openDialog();
    const summary = within(dialog).getByText(/^Read and write, 2 environments\. Last used /);
    expect(summary.textContent).not.toContain("never");
    expect(summary.textContent).not.toContain("prod");
    expect(summary.textContent).not.toContain("staging");
  });

  it("counts one environment in the singular", async () => {
    items = [token({ envScope: "listed", envs: [{ id: "e1", name: "prod" }] })];
    const dialog = await openDialog();
    expect(within(dialog).getByText("Read-only, 1 environment. Last used never.")).toBeTruthy();
  });

  it("wraps a 64-character name that has no break point", async () => {
    const name = "n".repeat(64);
    items = [token({ name })];
    renderTab();
    fireEvent.click(await revokeButton(`Revoke ${name}, owned by alice`));
    const dialog = await screen.findByRole("alertdialog");
    const title = within(dialog).getByText(`Revoke ${name}?`);
    expect(title.className).toContain("wrap-anywhere");
    expect(within(dialog).getByText(/This token belongs to alice/).className).toContain(
      "wrap-anywhere",
    );
  });

  it("names the owner in the row's button, so one press cannot be mistaken for another row", async () => {
    items = [
      token({ id: "t1", name: "ci", owner: owner({ name: "alice" }) }),
      token({ id: "t2", name: "ci", owner: owner({ id: "u2", name: "bob" }) }),
    ];
    renderTab();
    fireEvent.click(await revokeButton("Revoke ci, owned by bob"));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/This token belongs to bob\./)).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual(["t2"]);
  });
});

describe("the pinned Actions column", () => {
  it("is pinned to the right edge at every width on the header and on every cell", async () => {
    items = [
      token(),
      token({ id: "t2", name: "old", status: "revoked", revokedAt: "2026-12-02T10:00:00Z" }),
    ];
    renderTab("/settings/access/tokens?status=all");
    const button = await revokeButton("Revoke ci, owned by alice");
    const header = screen.getByRole("columnheader", { name: "Actions" });
    expect(header.className).toContain("sticky");
    expect(header.className).toContain("right-0");
    expect(header.className).toContain("z-20");
    expect(header.className).toContain("bg-muted");
    expect(header.className).toContain("shadow-[inset_1px_0_0_var(--border)]");
    const cell = button.closest("td") as HTMLElement;
    expect(cell.className).toContain("sticky right-0");
    // Opaque, on a hovered row too, and drawn with a line on its left edge.
    expect(cell.className).toContain("bg-background");
    expect(cell.className).toContain("group-hover/row:bg-[color-mix(");
    expect(cell.className).toContain("shadow-[inset_1px_0_0_var(--border)]");
    expect(cell.closest("tr")?.className).toContain("group/row");
    // Nothing turns the pin off at a wider screen.
    for (const el of [header, cell]) {
      expect(el.className).not.toContain("md:static");
      expect(el.className).not.toContain("md:bg-transparent");
      expect(el.className).not.toContain("max-md:right-0");
    }
    // A revoked row's Actions cell is empty, and still pinned, so the row keeps its shape.
    const revokedRow = screen.getByText("old").closest("tr") as HTMLElement;
    const last = revokedRow.querySelector("td:last-child") as HTMLElement;
    expect(last.textContent).toBe("");
    expect(last.className).toContain("sticky right-0");
    expect(last.className).toContain("bg-background");
  });
});

describe("where focus goes after a revoke", () => {
  it("lands on the button of the row now in the revoked row's place", async () => {
    items = three();
    renderTab();
    fireEvent.click(await revokeButton("Revoke b, owned by alice"));
    await confirm("b");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(queryClient);
    await expectFocusOn("Revoke c, owned by alice");
  });

  it("lands on the new last row after the last row", async () => {
    items = three();
    renderTab();
    fireEvent.click(await revokeButton("Revoke d, owned by alice"));
    await confirm("d");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(queryClient);
    await expectFocusOn("Revoke c, owned by alice");
  });

  it("lands on the search field after the only row", async () => {
    renderTab();
    fireEvent.click(await revokeButton("Revoke ci, owned by alice"));
    await confirm("ci");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(queryClient);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("searchbox")));
  });

  it("skips the row that stays without a button under All statuses", async () => {
    items = three();
    revokeKeepsRow();
    renderTab("/settings/access/tokens?status=all");
    fireEvent.click(await revokeButton("Revoke b, owned by alice"));
    await confirm("b");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(queryClient);
    expect(screen.queryByRole("button", { name: "Revoke b, owned by alice" })).toBeNull();
    await expectFocusOn("Revoke c, owned by alice");
  });

  it("falls back to the last row that has a button under All statuses", async () => {
    items = three();
    revokeKeepsRow();
    renderTab("/settings/access/tokens?status=all");
    fireEvent.click(await revokeButton("Revoke d, owned by alice"));
    await confirm("d");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await settled(queryClient);
    await expectFocusOn("Revoke c, owned by alice");
  });

  it("returns to the row's own button when the admin keeps the token", async () => {
    items = three();
    renderTab();
    const own = await revokeButton("Revoke b, owned by alice");
    fireEvent.click(own);
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Keep token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(own));
    expect(deletes).toEqual([]);
  });
});
