// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { searchTiming } from "@/features/search/use-debounced";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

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
const defaultDebounce = searchTiming.debounceMs;

beforeEach(() => {
  // The search waits for a pause in typing; a test needs no clock, so there is no wait.
  searchTiming.debounceMs = 0;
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
  searchTiming.debounceMs = defaultDebounce;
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

// The URL's search as the router holds it.
function urlSearch(router: ReturnType<typeof renderTab>): Record<string, unknown> {
  return router.state.location.search as Record<string, unknown>;
}

async function choose(label: RegExp, option: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name: label }), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

// A page of n tokens named after the page they are on.
function page(prefix: string, n: number, nextCursor?: string) {
  return Response.json({
    items: Array.from({ length: n }, (_, i) =>
      token({ id: `${prefix}${i}`, name: `${prefix}-${i}` }),
    ),
    apiTokensEnabled: true,
    ...(nextCursor ? { nextCursor } : {}),
  });
}

describe("the filters", () => {
  it("asks for a status and puts it in the URL, and takes it out again for the default", async () => {
    const router = renderTab();
    await rows();
    expect(requests[0]?.has("status")).toBe(false);

    await choose(/^Status/, "Expired");
    await waitFor(() => expect(requests.at(-1)?.get("status")).toBe("expired"));
    expect(urlSearch(router)).toEqual({ status: "expired" });

    await choose(/^Status/, "Active and expired");
    await waitFor(() => expect(urlSearch(router)).toEqual({}));
    await waitFor(() => expect(requests.at(-1)?.has("status")).toBe(false));
  });

  it("asks for the owner kind in the URL on the first request and reads it in the select", async () => {
    renderTab("/settings/access/tokens?kind=service");
    await rows();
    expect(requests[0]?.get("kind")).toBe("service");
    expect(screen.getByRole("combobox", { name: /^Owner/ }).textContent).toBe("Service accounts");
    expect(screen.getByRole("combobox", { name: /^Status/ }).textContent).toBe(
      "Active and expired",
    );
  });

  it("sends the search once, after the pause, and keeps the field's text and focus", async () => {
    const router = renderTab();
    await rows();
    const field = screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    expect(field.getAttribute("placeholder")).toBe("Search by token or owner name");
    expect(field.maxLength).toBe(100);
    field.focus();
    fireEvent.change(field, { target: { value: "ci-deploy" } });
    await waitFor(() => expect(requests.at(-1)?.get("q")).toBe("ci-deploy"));
    expect(urlSearch(router)).toEqual({ q: "ci-deploy" });
    await settled(queryClient);
    expect(requests.filter((r) => r.get("q") === "ci-deploy")).toHaveLength(1);
    const same = screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    expect(same).toBe(field);
    expect(same.value).toBe("ci-deploy");
    expect(document.activeElement).toBe(field);
  });

  it("shows Clear filters only when something differs, and leaves an empty URL after it", async () => {
    const router = renderTab();
    await rows();
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();

    await choose(/^Owner/, "Users");
    fireEvent.change(screen.getByRole("searchbox", { name: "Search API tokens" }), {
      target: { value: "ada" },
    });
    await waitFor(() => expect(urlSearch(router)).toEqual({ kind: "user", q: "ada" }));
    fireEvent.click(await screen.findByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(urlSearch(router)).toEqual({}));
    expect((screen.getByRole("searchbox") as HTMLInputElement).value).toBe("");
    await settled(queryClient);
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
    expect(urlSearch(router)).toEqual({});
  });

  it("never writes a default to the URL", async () => {
    const router = renderTab("/settings/access/tokens?status=active&kind=user");
    await rows();
    await choose(/^Status/, "Active and expired");
    await choose(/^Owner/, "All owners");
    await waitFor(() => expect(urlSearch(router)).toEqual({}));
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "  " } });
    await settled(queryClient);
    expect(urlSearch(router)).toEqual({});
  });

  it("treats an unknown status or kind in the URL as absent", async () => {
    renderTab("/settings/access/tokens?status=bogus&kind=robot&q=");
    await rows();
    expect(requests[0]?.has("status")).toBe(false);
    expect(requests[0]?.has("kind")).toBe(false);
    expect(requests[0]?.has("q")).toBe(false);
    expect(screen.queryByRole("button", { name: "Clear filters" })).toBeNull();
  });

  it("drops a search over 100 characters from the URL", async () => {
    renderTab(`/settings/access/tokens?q=${"x".repeat(101)}`);
    await rows();
    expect(requests[0]?.has("q")).toBe(false);
  });
});

describe("the caption and paging", () => {
  it("counts the tokens, in the singular and the plural", async () => {
    answer = () => page("a", 1);
    renderTab();
    await screen.findByText("1 token");
    cleanup();
    queryClient.clear();
    answer = () => page("a", 2);
    renderTab();
    await screen.findByText("2 tokens");
  });

  it("says there are more, and Load more adds the next page and then goes", async () => {
    answer = (params) => (params.get("cursor") === "next" ? page("b", 1) : page("a", 2, "next"));
    renderTab();
    await screen.findByText("Showing 2 tokens. There are more.");
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await screen.findByText("b-0");
    expect(screen.getByText("a-0")).toBeTruthy();
    expect(await screen.findByText("3 tokens")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(requests.at(-1)?.get("cursor")).toBe("next");
  });

  it("says 'Showing 1 token' for one row with more to load", async () => {
    answer = () => page("a", 1, "next");
    renderTab();
    await screen.findByText("Showing 1 token. There are more.");
  });

  it("keeps the old rows dimmed and the old caption while a new filter loads", async () => {
    let release: (r: Response) => void = () => {};
    answer = (params) =>
      params.get("status") === "expired"
        ? new Promise<Response>((resolve) => {
            release = resolve;
          })
        : page("a", 2);
    const router = renderTab();
    await screen.findByText("2 tokens");
    await choose(/^Status/, "Expired");
    await waitFor(() => expect(urlSearch(router)).toEqual({ status: "expired" }));
    const table = screen.getByRole("table", { name: "API tokens" });
    await waitFor(() => expect(table.getAttribute("aria-busy")).toBe("true"));
    expect(table.className).toContain("opacity-60");
    expect(screen.getByText("a-0")).toBeTruthy();
    expect(screen.getByText("2 tokens")).toBeTruthy();

    // The first page of the new filter replaces the old rows, and the caption follows.
    await act(async () => release(page("e", 1)));
    await screen.findByText("e-0");
    expect(screen.queryByText("a-0")).toBeNull();
    expect(screen.getByText("1 token")).toBeTruthy();
    expect(requests.at(-1)?.has("cursor")).toBe(false);
    await waitFor(() => expect(table.getAttribute("aria-busy")).toBeNull());
    expect(table.className).not.toContain("opacity-60");
  });

  it("scrolls the wrapper to the top when the rows of a new filter arrive", async () => {
    answer = () => page("a", 2);
    renderTab();
    await screen.findByText("2 tokens");
    const table = screen.getByRole("table", { name: "API tokens" });
    const wrapper = table.parentElement as HTMLElement;
    const tops: number[] = [];
    Object.defineProperty(wrapper, "scrollTop", {
      configurable: true,
      get: () => 0,
      set: (v: number) => tops.push(v),
    });
    await choose(/^Status/, "Revoked");
    await screen.findByText("a-0");
    await waitFor(() => expect(tops).toContain(0));
  });

  it("shows No tokens match, with Clear filters and no caption, for a filter that finds nothing", async () => {
    answer = (params) => (params.get("q") ? page("none", 0) : page("a", 2));
    const router = renderTab("/settings/access/tokens?q=zzz");
    expect(await screen.findByText("No tokens match")).toBeTruthy();
    expect(screen.getByText("Try another search, or clear the filters.")).toBeTruthy();
    expect(screen.queryByRole("table", { name: "API tokens" })).toBeNull();
    expect(screen.queryByText(/tokens?$/, { selector: "[role=status]" })).toBeNull();
    // The toolbar stays, and there are two ways to clear: its button and the empty state's.
    const clears = screen.getAllByRole("button", { name: "Clear filters" });
    expect(clears.length).toBeGreaterThan(0);
    fireEvent.click(clears[0] as HTMLElement);
    await waitFor(() => expect(urlSearch(router)).toEqual({}));
    await screen.findByText("2 tokens");
  });
});
