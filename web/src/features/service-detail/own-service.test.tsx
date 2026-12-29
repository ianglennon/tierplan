// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { serviceRetry } from "@/api/services";
import { Toaster } from "@/components/ui/sonner";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import {
  rollout,
  SERVICE_ENV,
  SERVICE_ID,
  type ServiceApiState,
  type ServiceDetailBody,
  serviceDetail,
  serviceFetch,
} from "@/test-service";

// The page of the service TierPlan runs in (D-55): the mark in the header, the one reason on every
// write control, the notice with the link to About, and the reads that stay.

const PAGE = `/env/${SERVICE_ENV}/services/${SERVICE_ID}`;
const REASON = "TierPlan runs in this service. Update it in Settings > About.";
const TITLE = "TierPlan runs in this service";
const BODY =
  "It isn't changed from here. To update TierPlan, open Settings > About. You can still read its logs and inspect it.";
const MARK = "TierPlan (this instance)";
const STACK_NOTICE = "Managed by stack tierplan";

let state: ServiceApiState;
const defaults = queryClient.getDefaultOptions();

// An update on offer, with the refusal the server marks the own service's with.
const update = {
  state: "update_available" as const,
  reason: "" as const,
  registry: "ghcr.io",
  repository: "ianglennon/tierplan",
  tag: "0.5",
  runningDigest: `sha256:${"a".repeat(64)}`,
  remoteDigest: `sha256:${"b".repeat(64)}`,
  changedPlatforms: [],
  checkedAt: "2026-11-04T10:00:00Z",
  successAt: "2026-11-04T10:00:00Z",
  note: "" as const,
  task: false,
  refusal: "own_service" as const,
};

// The own service of a stack, so that the own reason has to win over the stack's.
function own(extra: Partial<ServiceDetailBody> = {}) {
  state.detail = () =>
    Response.json(
      serviceDetail({
        name: "tierplan_server",
        own: true,
        running: 1,
        desired: 1,
        stack: "tierplan",
        tierplanStackId: "st-1",
        hasPreviousSpec: true,
        update,
        ...extra,
      }),
    );
}

beforeEach(() => {
  state = {
    sent: [],
    me: makeMe({ envs: { [SERVICE_ENV]: "admin" } }),
    detail: () => Response.json(serviceDetail()),
    inspect: () => Response.json({ masked: true, document: { ID: SERVICE_ID } }),
    scale: () => Response.json({ results: [] }),
  };
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  serviceRetry.attempts = 0;
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal("fetch", vi.fn(serviceFetch(state)));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  queryClient.setDefaultOptions(defaults);
  serviceRetry.attempts = 1;
  document.title = "";
});

function renderPage(path = PAGE) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
      <Toaster />
    </QueryClientProvider>,
  );
}

// The reads of the page are in: the caller's role among them.
async function ready() {
  await screen.findByRole("heading", { name: "tierplan_server" });
  await waitFor(() => expect(state.sent.some((s) => s.path === "/api/me")).toBe(true));
  await act(async () => {});
}

// The writes the page sent. The page records the environment as recently opened with a PUT of its
// own, which is not an action of a control under test.
const writes = () =>
  state.sent.filter(
    (s) => s.method !== "GET" && !s.path.startsWith("/api/me/recent-environments/"),
  );

const describedBy = (element: HTMLElement) =>
  document.getElementById(element.getAttribute("aria-describedby") ?? "")?.textContent;

const BUTTONS = ["Edit…", "Scale…", "Force update…", "Update"];

async function openMore() {
  const more = await screen.findByRole("button", { name: "More actions" });
  await act(async () => {
    fireEvent.keyDown(more, { key: "Enter" });
  });
}

describe("the header of the own service", () => {
  it("carries the mark once", async () => {
    own();
    renderPage();
    await ready();
    const header = screen.getByRole("heading", { level: 2 }).closest("header") as HTMLElement;
    expect(within(header).getAllByText(MARK)).toHaveLength(1);
  });

  it.each(["admin", "operator", "viewer"] as const)(
    "offers no write control to %s, with the one reason",
    async (role) => {
      state.me = makeMe({ envs: { [SERVICE_ENV]: role } });
      own();
      renderPage();
      await ready();
      for (const name of BUTTONS) {
        const button = await screen.findByRole("button", { name });
        expect(button.getAttribute("aria-disabled"), name).toBe("true");
        expect(button.hasAttribute("disabled"), name).toBe(false);
        expect(describedBy(button), name).toBe(REASON);
      }
      await openMore();
      for (const name of [/^Roll back…/, "Remove…"]) {
        const item = await screen.findByRole("menuitem", { name });
        expect(item.getAttribute("aria-disabled"), String(name)).toBe("true");
        expect(describedBy(item), String(name)).toBe(REASON);
      }
      const copy = screen.getByRole("menuitem", { name: "Copy service ID" });
      expect(copy.getAttribute("aria-disabled")).toBeNull();
    },
  );

  it("opens nothing and sends nothing when a control is pressed", async () => {
    own();
    renderPage();
    await ready();
    for (const name of BUTTONS) {
      fireEvent.click(await screen.findByRole("button", { name }));
      expect(screen.queryByRole("dialog"), name).toBeNull();
    }
    expect(writes()).toEqual([]);
  });

  it("leaves the tabs open", async () => {
    own();
    renderPage();
    await ready();
    for (const name of ["Overview", "Tasks", "Logs", "Inspect"]) {
      expect(screen.getByRole("tab", { name }).getAttribute("aria-disabled")).toBeNull();
    }
  });
});

describe("the notice of the own service", () => {
  it("says so once, above the tabs, with the link to About", async () => {
    own();
    renderPage();
    await ready();
    const titles = screen.getAllByText(TITLE);
    expect(titles).toHaveLength(1);
    const alert = titles[0]?.closest('[data-slot="alert"]') as HTMLElement;
    expect(alert.textContent).toContain(BODY);
    expect(alert.getAttribute("role")).toBe("status");
    expect(alert.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
    const link = within(alert).getByRole("link", { name: "Open About" });
    expect(link.getAttribute("href")).toBe("/settings/about");
    expect(
      alert.compareDocumentPosition(screen.getByRole("tablist")) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  // Its sentence says that the service can still be scaled and rolled back here, which is not so.
  it("stands in place of the managed-by-stack notice", async () => {
    own();
    renderPage();
    await ready();
    expect(screen.queryByText(STACK_NOTICE)).toBeNull();
  });

  it("is not on a plain service's page, which keeps its stack notice and its actions", async () => {
    state.detail = () => Response.json(serviceDetail({ stack: "tierplan" }));
    renderPage();
    await screen.findByText(STACK_NOTICE);
    expect(screen.queryByText(TITLE)).toBeNull();
    expect(screen.queryByText(MARK)).toBeNull();
    expect(
      screen.getByRole("button", { name: "Force update…" }).getAttribute("aria-disabled"),
    ).toBeNull();
  });
});

describe("the other places on the page that change the service", () => {
  it("turns off Roll back and Retry update of a paused update", async () => {
    own();
    state.rollout = () => Response.json(rollout({ state: "paused", message: "task failed" }));
    renderPage();
    await ready();
    const region = await screen.findByRole("group", { name: "Update paused" });
    for (const name of ["Roll back", "Retry update"]) {
      const button = within(region).getByRole("button", { name });
      expect(button.getAttribute("aria-disabled"), name).toBe("true");
      expect(describedBy(button), name).toBe(REASON);
    }
    expect(writes()).toEqual([]);
  });

  it("turns off Scale service of the overview at 0 replicas", async () => {
    own({ desired: 0, running: 0 });
    renderPage();
    await ready();
    const button = await screen.findByRole("button", { name: "Scale service" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(describedBy(button)).toBe(REASON);
  });

  it("offers no Scale on an empty Tasks tab", async () => {
    own({ desired: 0, running: 0 });
    state.tasks = () => Response.json({ slots: [], retention: 5, global: false });
    renderPage(`${PAGE}/tasks`);
    await ready();
    await screen.findByText("No tasks");
    // Scale… is the header's alone, and it is off.
    const scales = screen.getAllByRole("button", { name: "Scale…" });
    expect(scales).toHaveLength(1);
    expect(scales[0]?.getAttribute("aria-disabled")).toBe("true");
  });
});
