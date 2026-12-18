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
