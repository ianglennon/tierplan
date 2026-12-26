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

  it("follows the URL's search when it changes from outside, and on back and forward", async () => {
    const router = renderTab("/settings/access/tokens?q=ops");
    await rows();
    const field = () =>
      screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    expect(field().value).toBe("ops");

    // The bell's link to the service account tokens carries no q.
    await act(async () => {
      await router.navigate({ to: "/settings/access/tokens", search: { kind: "service" } });
    });
    await waitFor(() => expect(field().value).toBe(""));
    expect(urlSearch(router)).toEqual({ kind: "service" });
    await waitFor(() => expect(requests.at(-1)?.has("q")).toBe(false));
    expect(screen.getByRole("combobox", { name: /^Owner/ }).textContent).toBe("Service accounts");

    await act(async () => {
      router.history.back();
    });
    await waitFor(() => expect(field().value).toBe("ops"));
    expect(urlSearch(router)).toEqual({ q: "ops" });
    await settled(queryClient);
    expect(urlSearch(router)).toEqual({ q: "ops" });
  });

  it("does not bring text typed before an outside change back, when its pause ends later", async () => {
    // A pause that never ends by itself: the text stays pending until the test shortens it.
    searchTiming.debounceMs = 60_000;
    const router = renderTab("/settings/access/tokens?q=ops");
    await rows();
    const field = () =>
      screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    fireEvent.change(field(), { target: { value: "abc" } });
    expect(field().value).toBe("abc");

    await act(async () => {
      await router.navigate({ to: "/settings/access/tokens", search: { kind: "service" } });
    });
    await waitFor(() => expect(field().value).toBe(""));

    // The pause is over now: a text that was waiting must not be pushed.
    searchTiming.debounceMs = 0;
    await choose(/^Status/, "Expired");
    await waitFor(() => expect(urlSearch(router)).toEqual({ kind: "service", status: "expired" }));
    await settled(queryClient);
    expect(urlSearch(router)).toEqual({ kind: "service", status: "expired" });
    expect(field().value).toBe("");
  });

  it("keeps what is typed while the field's own navigation is still on its way", async () => {
    const router = renderTab();
    await rows();
    const field = () =>
      screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    // No pause, so each change goes to the URL at once and the first answer arrives after the second.
    fireEvent.change(field(), { target: { value: "o" } });
    fireEvent.change(field(), { target: { value: "op" } });
    expect(field().value).toBe("op");
    await waitFor(() => expect(urlSearch(router)).toEqual({ q: "op" }));
    await settled(queryClient);
    expect(field().value).toBe("op");
    expect(urlSearch(router)).toEqual({ q: "op" });
    expect(requests.at(-1)?.get("q")).toBe("op");
  });

  it("does not let a pause still running undo Clear filters", async () => {
    searchTiming.debounceMs = 60_000;
    const router = renderTab("/settings/access/tokens?q=ops&kind=user");
    await rows();
    const field = () =>
      screen.getByRole("searchbox", { name: "Search API tokens" }) as HTMLInputElement;
    fireEvent.change(field(), { target: { value: "abc" } });
    fireEvent.click(await screen.findByRole("button", { name: "Clear filters" }));
    await waitFor(() => expect(urlSearch(router)).toEqual({}));
    expect(field().value).toBe("");
    searchTiming.debounceMs = 0;
    await choose(/^Status/, "Expired");
    await waitFor(() => expect(urlSearch(router)).toEqual({ status: "expired" }));
    await settled(queryClient);
    expect(urlSearch(router)).toEqual({ status: "expired" });
    expect(field().value).toBe("");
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

// The row of the token with this name.
async function rowOf(name: string) {
  const body = await rows();
  const found = body.find((r) => within(r).queryByText(name));
  if (!found) throw new Error(`no row for ${name}`);
  return found;
}

describe("facts that are missing, and the states of a row", () => {
  it("reads Never used, Never and a dash when there is no use, no expiry and no address", async () => {
    items = [token()];
    renderTab();
    const row = await rowOf("homepage");
    expect(within(row).getByText("Never used")).toBeTruthy();
    expect(within(row).getByText("Never")).toBeTruthy();
    expect(within(row).getByText("—")).toBeTruthy();
    expect(within(row).getByText("Never expires")).toBeTruthy();
  });

  it("shows what is known when it is there", async () => {
    items = [
      token({
        expiresAt: "2027-03-01T10:00:00Z",
        lastUsedAt: "2026-12-17T10:00:00Z",
        lastUsedIp: "203.0.113.7",
      }),
    ];
    renderTab();
    const row = await rowOf("homepage");
    expect(within(row).getByText("203.0.113.7").className).toContain("font-mono");
    expect(within(row).queryByText("Never used")).toBeNull();
    expect(within(row).queryByText("Never")).toBeNull();
    // The date is the same one the narrow Status line carries.
    const date = new Date("2027-03-01T10:00:00Z").toLocaleDateString();
    expect(within(row).getByText(`Expires ${date}`)).toBeTruthy();
  });

  it("writes a deleted owner as plain text with (deleted), and a disabled one keeps the link", async () => {
    items = [
      token({
        id: "t1",
        name: "orphaned",
        owner: owner({ id: "u9", name: "gone", deleted: true }),
      }),
      token({ id: "t2", name: "sleepy", owner: owner({ id: "u8", name: "bob", disabled: true }) }),
    ];
    renderTab();
    const orphaned = await rowOf("orphaned");
    expect(within(orphaned).getByText("gone")).toBeTruthy();
    expect(within(orphaned).getByText("(deleted)")).toBeTruthy();
    expect(within(orphaned).queryByRole("link", { name: "gone" })).toBeNull();
    const sleepy = await rowOf("sleepy");
    expect(within(sleepy).getByRole("link", { name: "bob" })).toBeTruthy();
    expect(within(sleepy).getByText("Disabled")).toBeTruthy();
    expect(within(sleepy).queryByText("(deleted)")).toBeNull();
  });

  it("mutes a revoked row, says who and when, and leaves 'by' out for an unknown revoker", async () => {
    items = [
      token({
        id: "t1",
        name: "by-name",
        status: "revoked",
        revokedAt: "2026-12-17T10:00:00Z",
        revokedBy: "ada",
      }),
      token({ id: "t2", name: "by-nobody", status: "revoked", revokedAt: "2026-12-17T10:00:00Z" }),
    ];
    renderTab("/settings/access/tokens?status=revoked");
    const named = await rowOf("by-name");
    expect(named.className).toContain("text-muted-foreground");
    expect(within(named).getByText("Revoked")).toBeTruthy();
    const line = within(named).getByText("by ada");
    expect(line.parentElement?.className).not.toContain("md:hidden");
    expect(line.parentElement?.querySelector("time")).not.toBeNull();
    const nobody = await rowOf("by-nobody");
    expect(within(nobody).getByText("Revoked")).toBeTruthy();
    expect(within(nobody).queryByText(/^by /)).toBeNull();
    expect(nobody.querySelectorAll("td")[2]?.querySelector("time")).not.toBeNull();
  });

  it("mutes an expired row and badges it", async () => {
    items = [token({ name: "stale", status: "expired", expiresAt: "2026-12-01T10:00:00Z" })];
    renderTab();
    const row = await rowOf("stale");
    expect(row.className).toContain("text-muted-foreground");
    expect(within(row).getByText("Expired")).toBeTruthy();
    // No second badge from the Expires cell: the Status column says it.
    expect(within(row).getAllByText("Expired")).toHaveLength(1);
    const date = new Date("2026-12-01T10:00:00Z").toLocaleDateString();
    expect(within(row).getByText(`Expired ${date}`)).toBeTruthy();
  });

  it("puts the second line of the Status cell for other rows on narrow screens only", async () => {
    items = [
      token({ id: "t1", name: "open-ended" }),
      token({ id: "t2", name: "dated", expiresAt: "2027-03-01T10:00:00Z" }),
    ];
    renderTab();
    const never = (await rowOf("open-ended")).querySelector("td:nth-child(3)") as HTMLElement;
    expect(within(never).getByText("Never expires").className).toContain("md:hidden");
    const dated = (await rowOf("dated")).querySelector("td:nth-child(3)") as HTMLElement;
    const date = new Date("2027-03-01T10:00:00Z").toLocaleDateString();
    expect(within(dated).getByText(`Expires ${date}`).className).toContain("md:hidden");
  });

  it("drops columns by width on the header and on every cell", async () => {
    items = [token()];
    renderTab();
    const row = await rowOf("homepage");
    const headers = screen.getAllByRole("columnheader");
    const cells = Array.from(row.querySelectorAll("td"));
    expect(headers.map((h) => h.textContent)).toEqual([
      "Token",
      "Owner",
      "Status",
      "Access",
      "Environments",
      "Created",
      "Expires",
      "Last used",
      "Last IP address",
      "Actions",
    ]);
    const shown: Record<string, string> = {
      Access: "md:table-cell",
      Expires: "md:table-cell",
      Environments: "lg:table-cell",
      "Last used": "lg:table-cell",
      Created: "xl:table-cell",
      "Last IP address": "xl:table-cell",
    };
    headers.forEach((header, i) => {
      const name = header.textContent ?? "";
      const rule = shown[name];
      for (const el of [header, cells[i] as HTMLElement]) {
        if (rule) {
          expect(el.className, name).toContain("hidden");
          expect(el.className, name).toContain(rule);
        } else {
          expect(el.className, name).not.toContain("hidden");
        }
      }
    });
    // The wrapper scrolls sideways at every width.
    expect(screen.getByRole("table", { name: "API tokens" }).parentElement?.className).toContain(
      "overflow-x-auto",
    );
  });

  it("gives the Owner cell the tall padding when it shows a badge, and the Status cell when it shows a second line under a badge", async () => {
    items = [
      token({ id: "t1", name: "plain" }),
      token({ id: "t2", name: "robot", owner: owner({ id: "s1", name: "ci", kind: "service" }) }),
      token({ id: "t3", name: "sleepy", owner: owner({ id: "u2", name: "bob", disabled: true }) }),
      token({ id: "t4", name: "orphan", owner: owner({ name: "gone", deleted: true }) }),
      token({
        id: "t5",
        name: "revoked-one",
        status: "revoked",
        revokedAt: "2026-12-17T10:00:00Z",
      }),
      token({ id: "t6", name: "stale", status: "expired", expiresAt: "2026-12-01T10:00:00Z" }),
    ];
    renderTab("/settings/access/tokens?status=all");
    const cellOf = async (name: string, nth: number) =>
      (await rowOf(name)).querySelectorAll("td")[nth - 1] as HTMLElement;
    const TALL = "py-2";
    const SHORT = "py-0";
    // Owner is the second column.
    expect((await cellOf("plain", 2)).className).toContain(SHORT);
    expect((await cellOf("robot", 2)).className).toContain(TALL);
    expect((await cellOf("sleepy", 2)).className).toContain(TALL);
    expect((await cellOf("orphan", 2)).className).toContain(SHORT);
    // Status is the third: plain text over a phone's second line stays short; a badge over a line is tall.
    expect((await cellOf("plain", 3)).className).toContain(SHORT);
    expect((await cellOf("revoked-one", 3)).className).toContain(TALL);
    expect((await cellOf("stale", 3)).className).toContain(TALL);
  });

  it("shows markup in a token name and an owner name as text", async () => {
    const name = "<img src=x onerror=alert(1)>";
    const who = "<b>mallory</b>";
    items = [token({ name, owner: owner({ name: who }) })];
    renderTab();
    const row = await rowOf(name);
    expect(within(row).getByText(who)).toBeTruthy();
    expect(document.querySelector("img[src=x]")).toBeNull();
    expect(row.querySelector("b")).toBeNull();
  });
});

describe("loading, failing, empty and off", () => {
  it("shows six skeleton rows, aria-busy and the loading text on the first load", async () => {
    answer = () => new Promise<Response>(() => {});
    renderTab();
    const table = await screen.findByRole("table", { name: "API tokens" });
    expect(table.getAttribute("aria-busy")).toBe("true");
    expect(screen.getByText("Loading API tokens")).toBeTruthy();
    expect(within(table).getAllByRole("row")).toHaveLength(1 + 6);
    // The toolbar is there while the rows are not.
    expect(screen.getByRole("searchbox", { name: "Search API tokens" })).toBeTruthy();
  });

  it("shows a destructive alert and no table when the first load fails, and Retry loads it", async () => {
    answer = () => Response.json({ title: "boom" }, { status: 500 });
    renderTab();
    expect(await screen.findByText("Couldn't load API tokens.")).toBeTruthy();
    expect(screen.getByText("Check the connection and try again.")).toBeTruthy();
    expect(screen.queryByRole("table", { name: "API tokens" })).toBeNull();
    expect(screen.queryByText("No API tokens")).toBeNull();
    answer = () => Response.json({ items, apiTokensEnabled: true });
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await rowOf("homepage")).toBeTruthy();
    expect(screen.queryByText("Couldn't load API tokens.")).toBeNull();
  });

  it.each([
    ["a server error", 500],
    ["a cursor the server refuses", 422],
  ])(
    "shows an alert in place of Load more when the next page fails with %s",
    async (_n, status) => {
      let fail = true;
      answer = (params) =>
        params.get("cursor") && fail
          ? Response.json({ status, title: "no" }, { status })
          : params.get("cursor")
            ? page("b", 1)
            : page("a", 2, "next");
      renderTab();
      await screen.findByText("Showing 2 tokens. There are more.");
      fireEvent.click(screen.getByRole("button", { name: "Load more" }));
      expect(await screen.findByText("Couldn't load more tokens.")).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
      // The rows already there stay.
      expect(screen.getByText("a-0")).toBeTruthy();
      fail = false;
      fireEvent.click(screen.getByRole("button", { name: "Retry" }));
      await screen.findByText("b-0");
      expect(screen.queryByText("Couldn't load more tokens.")).toBeNull();
    },
  );

  it("keeps the rows and says nothing when a refetch fails", async () => {
    renderTab();
    await rows();
    answer = () => Response.json({ title: "boom" }, { status: 500 });
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ["tokens", "admin"] });
    });
    await settled(queryClient);
    expect(screen.getByText("homepage")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText("Couldn't load API tokens.")).toBeNull();
  });

  it("says No API tokens on the default filters, with the hint, the toolbar and no caption", async () => {
    items = [];
    renderTab();
    expect(await screen.findByText("No API tokens")).toBeTruthy();
    expect(
      screen.getByText(
        "Nobody has a live API token on this server. Revoked tokens show under Status, Revoked.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("searchbox", { name: "Search API tokens" })).toBeTruthy();
    expect(screen.getByRole("combobox", { name: /^Status/ })).toBeTruthy();
    // The paused banner's region is always on the page, and is empty until TierPlan is updated.
    const banner = screen.getByTestId("updating-banner");
    expect(screen.queryAllByRole("status").filter((el) => el !== banner)).toEqual([]);
    expect(banner.textContent).toBe("");
    expect(screen.queryByRole("table", { name: "API tokens" })).toBeNull();
    expect(screen.queryByText("No tokens match")).toBeNull();
  });

  it("warns that API tokens are off, above the toolbar, with a link, and still lists the tokens", async () => {
    answer = () => Response.json({ items, apiTokensEnabled: false });
    renderTab();
    const title = await screen.findByText("API tokens are turned off");
    const alert = title.closest('[role="alert"]') as HTMLElement;
    expect(alert).toBeTruthy();
    const link = within(alert).getByRole("link", { name: "Open API token settings" });
    expect(link.getAttribute("href")).toBe("/settings/general#api-tokens");
    expect(
      alert.compareDocumentPosition(screen.getByRole("searchbox", { name: "Search API tokens" })) &
        Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(await rowOf("homepage")).toBeTruthy();
  });

  it("shows no off notice while API tokens are on", async () => {
    renderTab();
    await rows();
    expect(screen.queryByText("API tokens are turned off")).toBeNull();
  });
});
