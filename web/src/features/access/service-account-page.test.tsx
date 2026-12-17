// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";

function accountBody(over: Record<string, unknown> = {}) {
  return {
    id: "sa1",
    name: "ci-deploy",
    description: "Nightly deploys from CI",
    status: "active",
    teamCount: 0,
    liveTokens: 0,
    createdBy: "ada",
    createdByDeleted: false,
    createdAt: "2026-10-01T10:00:00Z",
    updatedAt: "2026-10-07T10:00:00.123456789Z",
    teams: [],
    ...over,
  };
}

let current: Record<string, unknown>;
let account: Record<string, unknown>;
// What GET /api/service-accounts/sa1 answers.
let getAccount: () => Response | Promise<Response>;
let seen: string[];

const defaultQueryOptions = queryClient.getDefaultOptions();

beforeEach(() => {
  // The app retries a failed read once after a second; a test of an error state should not wait.
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  current = makeMe({ instanceAdmin: true, id: "me" });
  account = accountBody();
  getAccount = () => Response.json(account);
  seen = [];
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      seen.push(`${req.method} ${path}`);
      if (path === "/api/instance") {
        return Response.json({ instanceName: "Lab", needsSetup: false, rememberDays: 30 });
      }
      if (path === "/api/me") return Response.json(current);
      if (path === "/api/version") {
        return Response.json({
          commit: "",
          display: "v0.1.0",
          sourceTreeUrl: "https://example.test/tree",
          sourceUrl: "https://example.test",
          version: "v0.1.0",
        });
      }
      if (path === "/api/service-accounts" && req.method === "GET") {
        return Response.json({ items: [account] });
      }
      if (path === "/api/service-accounts/sa1" && req.method === "GET") return getAccount();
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

const PAGE = "/settings/access/service-accounts/sa1";

// The value of the Created row of the Details card.
function createdValue(details: HTMLElement): HTMLElement {
  return within(details).getByText("Created").nextElementSibling as HTMLElement;
}

describe("the service account page", () => {
  it("shows the breadcrumb, the name as the title, the badge, the status and the created line", async () => {
    renderAt(PAGE);
    const nav = await screen.findByRole("navigation", { name: "Breadcrumb" });
    expect(
      within(nav)
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["Settings", "Access", "Service accounts", "ci-deploy"]);
    expect(within(nav).getByRole("link", { name: "Service accounts" }).getAttribute("href")).toBe(
      "/settings/access/service-accounts",
    );
    expect(screen.getByRole("heading", { level: 2, name: "ci-deploy" })).toBeTruthy();
    const header = screen.getByRole("heading", { level: 2, name: "ci-deploy" }).parentElement;
    expect(within(header as HTMLElement).getByText("Service account")).toBeTruthy();
    expect(within(header as HTMLElement).getByText("Active")).toBeTruthy();
    expect(document.title).toBe("ci-deploy · Lab");

    const details = screen.getByRole("region", { name: "Details" });
    expect(within(details).getByText("It can't be changed.")).toBeTruthy();
    expect(
      within(details).getByText(
        "Not possible. It has no password, and it never gets an invite or reset link.",
      ),
    ).toBeTruthy();
    // "{when} by {username}", the time as a <time> element.
    const created = createdValue(details);
    expect(created.textContent).toMatch(/ by ada$/);
    expect(created.querySelector("time")?.getAttribute("datetime")).toBe("2026-10-01T10:00:00Z");
  });

  it("marks a deleted creator and leaves the creator out when none is on record", async () => {
    account = accountBody({ createdByDeleted: true });
    renderAt(PAGE);
    const details = await screen.findByRole("region", { name: "Details" });
    expect(createdValue(details).textContent).toMatch(/ by ada \(deleted\)$/);

    cleanup();
    queryClient.clear();
    account = accountBody({ createdBy: "", createdByDeleted: false });
    renderAt(PAGE);
    const again = await screen.findByRole("region", { name: "Details" });
    expect(createdValue(again).textContent).not.toMatch(/ by /);
    expect(createdValue(again).querySelector("time")).not.toBeNull();
  });

  it("shows Disabled for a disabled account", async () => {
    account = accountBody({ status: "disabled" });
    renderAt(PAGE);
    expect(await screen.findByText("Disabled")).toBeTruthy();
  });

  it("wraps a 32-character name in the title and the breadcrumb", async () => {
    const name = "a".repeat(32);
    account = accountBody({ name });
    renderAt(PAGE);
    const heading = await screen.findByRole("heading", { level: 2, name });
    expect(heading.className).toContain("break-words");
    const nav = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(nav).getByText(name).className).toContain("break-words");
  });

  it("shows a skeleton in the final layout while the account loads", async () => {
    getAccount = () => new Promise<Response>(() => undefined);
    renderAt(PAGE);
    const busy = await screen.findByText("Loading service account");
    expect((busy.parentElement as HTMLElement).getAttribute("aria-busy")).toBe("true");
  });

  it("shows the error with Retry when the load fails, and loads on Retry", async () => {
    getAccount = () => Response.json({ status: 500, title: "x", detail: "x" }, { status: 500 });
    renderAt(PAGE);
    expect(await screen.findByText("Couldn't load this service account.")).toBeTruthy();
    getAccount = () => Response.json(account);
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { level: 2, name: "ci-deploy" })).toBeTruthy();
  });

  it("shows the Page not found page for an unknown id or a person's id", async () => {
    getAccount = () =>
      Response.json(
        { status: 404, type: "service_account_not_found", title: "Not Found", detail: "x" },
        { status: 404 },
      );
    renderAt(PAGE);
    expect(await screen.findByText("Page not found")).toBeTruthy();
    expect(seen.filter((s) => s === "GET /api/service-accounts/sa1")).toHaveLength(1); // a 404 is not retried
  });

  it("is refused for someone who does not hold users.manage", async () => {
    current = makeMe({ envs: { e1: "admin" } });
    renderAt(PAGE);
    await waitFor(() => expect(screen.queryByRole("heading", { name: "ci-deploy" })).toBeNull());
    expect(seen).not.toContain("GET /api/service-accounts/sa1");
  });

  it("offers no password, invite, reset, unlock, profile, session, instance-admin or owned control", async () => {
    renderAt(PAGE);
    await screen.findByRole("heading", { level: 2, name: "ci-deploy" });
    const forbidden =
      /password|invite|reset|unlock|profile|session|instance admin|instance administrator|owned/i;
    // A control is a button, link, checkbox, switch or text field by name; the Sign-in sentence is
    // text, not a control.
    for (const role of ["button", "link", "checkbox", "switch", "textbox", "menuitem"] as const) {
      for (const el of screen.queryAllByRole(role)) {
        const name = el.getAttribute("aria-label") ?? el.textContent ?? "";
        expect(name, `${role} "${name}"`).not.toMatch(forbidden);
      }
    }
    expect(
      screen.queryByRole("region", { name: /profile|sessions|owned|instance admin/i }),
    ).toBeNull();
  });
});
