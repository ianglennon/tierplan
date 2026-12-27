// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider, useQuery } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useRef } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { WARNINGS_KEY } from "@/api/warnings";
import { ItemGroup } from "@/components/ui/item";
import { Toaster } from "@/components/ui/sonner";
import { UpdateOutcomeItem, updateSeverity } from "@/components/update-outcome-item";
import "@/i18n";

type Update = Parameters<typeof UpdateOutcomeItem>[0]["update"];

const UPDATE: Update = {
  updateId: "update-1",
  outcome: "updated",
  nothingChanged: false,
  dataRestored: false,
  from: "v0.5.0",
  to: "v0.5.1",
  startedBy: "Ada",
  finishedAt: "2026-12-27T09:00:00Z",
};

const RESTORED = "Your data is as it was before the update.";
const UNSURE =
  "TierPlan can't say that everything is as it was. Check your environments and stacks.";

let items: Array<Record<string, unknown>> = [];
let dismissals: unknown[] = [];
let listReads = 0;
let answer: () => Response | Promise<Response> = () => new Response(null, { status: 204 });
let closed: boolean[] = [];

const listed = (update: Update) => ({ id: "update_outcome", update });
const problem = (status: number, type: string) =>
  Response.json(
    { status, type },
    { status, headers: { "Content-Type": "application/problem+json" } },
  );

beforeEach(() => {
  items = [];
  dismissals = [];
  listReads = 0;
  answer = () => new Response(null, { status: 204 });
  closed = [];
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/warnings") {
        listReads += 1;
        return Response.json({ items });
      }
      if (path === "/api/settings/self-update/dismiss" && req.method === "POST") {
        dismissals.push(await req.json());
        return answer();
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  toast.dismiss();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

// What the bell does with the entry: it lists the one update_outcome warning, and takes the focus
// when told to.
function Host() {
  const content = useRef<HTMLDivElement>(null);
  const { data } = useQuery({
    queryKey: WARNINGS_KEY,
    retry: false,
    queryFn: async () => {
      const response = await fetch(new Request("http://localhost/api/warnings"));
      if (!response.ok) throw new Error("GET /api/warnings failed");
      return ((await response.json()) as { items: Array<{ id: string; update: Update }> }).items;
    },
  });
  return (
    <div ref={content} tabIndex={-1} data-testid="content">
      <ItemGroup>
        {(data ?? []).map((w) => (
          <UpdateOutcomeItem
            key={`${w.id}:${w.update.updateId}:${w.update.outcome}`}
            update={w.update}
            close={(sameTab) => closed.push(sameTab)}
            onDismissed={() => content.current?.focus()}
          />
        ))}
      </ItemGroup>
    </div>
  );
}

let router: ReturnType<typeof makeRouter>;

function makeRouter() {
  const root = createRootRoute({
    component: () => (
      <>
        <Host />
        <Toaster />
        <Outlet />
      </>
    ),
  });
  const page = (path: string) =>
    createRoute({ getParentRoute: () => root, path, component: () => null });
  return createRouter({
    routeTree: root.addChildren([page("/"), page("/settings/about")]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
}

// The toasts are list items too, so the entry is found by its name.
const shown = () => document.querySelector<HTMLElement>('[data-warning="update_outcome"]');

async function renderEntry(update: Partial<Update> = {}, extra: Record<string, unknown> = {}) {
  items = [listed({ ...UPDATE, ...update, ...extra })];
  router = makeRouter();
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return await waitFor(() => {
    const entry = shown();
    if (!entry) throw new Error("no entry");
    return entry;
  });
}

const title = (entry: HTMLElement) => entry.querySelector("[data-slot=item-title]");
const body = (entry: HTMLElement) =>
  entry.querySelector("[data-slot=item-description]")?.textContent ?? null;
const icon = (entry: HTMLElement) => entry.querySelector("[data-slot=item-media] svg");
const dismiss = () =>
  screen.getByRole("button", { name: "Dismiss the TierPlan update notice" }) as HTMLButtonElement;

describe("UpdateOutcomeItem", () => {
  it.each([
    {
      case: "a good update",
      update: { outcome: "updated" },
      severity: "info",
      icon: "lucide-circle-check",
      colour: "text-muted-foreground",
      title: "TierPlan was updated to v0.5.1",
      body: "Started by Ada.",
    },
    {
      case: "a rollback that put the data back",
      update: { outcome: "rolled_back", dataRestored: true },
      severity: "warning",
      icon: "lucide-undo-2",
      colour: "text-status-warning-text",
      title: "TierPlan went back to v0.5.0",
      body: `The update to v0.5.1 didn't work. ${RESTORED}`,
    },
    {
      case: "a rollback that cannot say so",
      update: { outcome: "rolled_back" },
      severity: "warning",
      icon: "lucide-undo-2",
      colour: "text-status-warning-text",
      title: "TierPlan went back to v0.5.0",
      body: `The update to v0.5.1 didn't work. ${UNSURE}`,
    },
    {
      case: "a failure that changed nothing",
      update: { outcome: "failed", nothingChanged: true },
      severity: "warning",
      icon: "lucide-triangle-alert",
      colour: "text-status-warning-text",
      title: "TierPlan wasn't updated",
      body: "The update to v0.5.1 didn't start. Nothing was changed.",
    },
    {
      case: "a failure",
      update: { outcome: "failed" },
      severity: "warning",
      icon: "lucide-triangle-alert",
      colour: "text-status-warning-text",
      title: "The TierPlan update failed",
      body: `The update to v0.5.1 didn't finish properly. ${UNSURE}`,
    },
    {
      case: "a failure that put the data back",
      update: { outcome: "failed", dataRestored: true },
      severity: "warning",
      icon: "lucide-triangle-alert",
      colour: "text-status-warning-text",
      title: "The TierPlan update failed",
      body: `The update to v0.5.1 didn't finish properly. ${RESTORED}`,
    },
  ])("tells $case", async (want) => {
    const entry = await renderEntry(want.update);
    expect(entry.getAttribute("data-warning")).toBe("update_outcome");
    expect(updateSeverity({ ...UPDATE, ...want.update })).toBe(want.severity);
    expect(icon(entry)?.getAttribute("class")).toContain(want.icon);
    expect(icon(entry)?.getAttribute("class")).toContain(want.colour);
    expect(icon(entry)?.getAttribute("aria-hidden")).toBe("true");
    expect(title(entry)?.textContent).toBe(want.title);
    expect(body(entry)).toBe(want.body);
  });

  it.each([null, ""])("leaves out who started it when that is %j", async (startedBy) => {
    const entry = await renderEntry({ startedBy });
    expect(body(entry)).toBeNull();
    expect(entry.textContent).not.toContain("Started by");
  });

  it("says the least of an outcome it does not know, and never its code", async () => {
    const entry = await renderEntry({ outcome: "exploded", nothingChanged: true });
    expect(title(entry)?.textContent).toBe("The TierPlan update failed");
    expect(body(entry)).toBe(`The update to v0.5.1 didn't finish properly. ${UNSURE}`);
    expect(entry.textContent).not.toContain("exploded");
    expect(updateSeverity({ ...UPDATE, outcome: "exploded" })).toBe("warning");
  });

  it("shows no reason code and no line of the failed version's log", async () => {
    const entry = await renderEntry(
      { outcome: "rolled_back", dataRestored: true },
      { reason: "ready_timeout", exitCode: 137, log: "panic: secret line", step: "old_watched" },
    );
    expect(entry.textContent).toBe(
      `TierPlan went back to v0.5.0The update to v0.5.1 didn't work. ${RESTORED}View in AboutDismiss`,
    );
    expect(entry.innerHTML).not.toContain("ready_timeout");
    expect(entry.innerHTML).not.toContain("secret line");
  });

  it("wraps its title and shows names as text", async () => {
    const to = `v0.5.1-${"rc".repeat(40)}`;
    const entry = await renderEntry({ to, startedBy: "<b>Ada</b>" });
    expect(title(entry)?.textContent).toBe(`TierPlan was updated to ${to}`);
    expect(title(entry)?.className).toContain("wrap-anywhere");
    expect(title(entry)?.className).toContain("line-clamp-none");
    expect(title(entry)?.className).not.toMatch(/truncate|line-clamp-1/);
    expect(body(entry)).toBe("Started by <b>Ada</b>.");
    expect(entry.querySelector("b")).toBeNull();
  });

  it("links to the last update in About and closes the list", async () => {
    const entry = await renderEntry();
    const link = within(entry).getByRole("link", { name: "View in About" });
    expect(link.getAttribute("href")).toBe("/settings/about#last-update");
    fireEvent.click(link, { ctrlKey: true });
    expect(closed).toEqual([false]);
    fireEvent.click(link);
    expect(closed).toEqual([false, true]);
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/about"));
    expect(router.state.location.hash).toBe("last-update");
  });

  it("can put a success away as well as a warning", async () => {
    await renderEntry({ outcome: "updated" });
    expect(dismiss().textContent).toBe("Dismiss");
    cleanup();
    queryClient.clear();
    await renderEntry({ outcome: "failed" });
    expect(dismiss().textContent).toBe("Dismiss");
  });

  it("sends one dismissal with the update's ID and outcome and is aria-disabled while it is out", async () => {
    let finish = () => {};
    answer = () =>
      new Promise<Response>((resolve) => {
        finish = () => {
          items = [];
          resolve(new Response(null, { status: 204 }));
        };
      });
    await renderEntry();
    expect(dismiss().getAttribute("aria-disabled")).toBeNull();
    dismiss().focus();
    fireEvent.click(dismiss());
    fireEvent.click(dismiss());
    await waitFor(() => expect(dismissals).toHaveLength(1));
    expect(dismiss().getAttribute("aria-disabled")).toBe("true");
    expect(dismiss().disabled).toBe(false);
    expect(document.activeElement).toBe(dismiss());
    fireEvent.click(dismiss());
    finish();
    await waitFor(() => expect(shown()).toBeNull());
    expect(dismissals).toEqual([{ updateId: "update-1", outcome: "updated" }]);
    expect(document.activeElement).toBe(screen.getByTestId("content"));
  });

  it("takes the entry away even when the list cannot be read again", async () => {
    await renderEntry();
    answer = () => {
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => Response.json({}, { status: 500 })),
      );
      return new Response(null, { status: 204 });
    };
    fireEvent.click(dismiss());
    await waitFor(() => expect(shown()).toBeNull());
  });

  it.each([
    { case: "an error", respond: () => Response.json({ status: 500 }, { status: 500 }) },
    { case: "another conflict", respond: () => problem(409, "busy") },
    {
      case: "no answer",
      respond: (): Response => {
        throw new TypeError("Failed to fetch");
      },
    },
  ])("says so and keeps the entry after $case", async ({ respond }) => {
    answer = respond;
    await renderEntry();
    fireEvent.click(dismiss());
    expect(await screen.findByText("Couldn't dismiss the notice. Try again.")).toBeTruthy();
    expect(shown()).toBeTruthy();
    await waitFor(() => expect(dismiss().getAttribute("aria-disabled")).toBeNull());
    expect(listReads).toBe(1);
    fireEvent.click(dismiss());
    await waitFor(() => expect(dismissals).toHaveLength(2));
  });

  it("reads the list again when a newer update has ended meanwhile", async () => {
    await renderEntry();
    answer = () => {
      items = [listed({ ...UPDATE, updateId: "update-2", to: "v0.5.2" })];
      return problem(409, "update_outcome_changed");
    };
    dismiss().focus();
    fireEvent.click(dismiss());
    expect(await screen.findByText("TierPlan was updated to v0.5.2")).toBeTruthy();
    expect(screen.queryByText("TierPlan was updated to v0.5.1")).toBeNull();
    expect(screen.queryByText("Couldn't dismiss the notice. Try again.")).toBeNull();
    expect(dismiss().getAttribute("aria-disabled")).toBeNull();
    expect(document.activeElement).toBe(screen.getByTestId("content"));
  });
});
