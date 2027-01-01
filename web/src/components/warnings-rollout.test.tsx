// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { bellEntries, HealthBell } from "@/components/warnings";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { EnvHealthStreamProvider } from "@/features/environments/health-stream";
import { meQueryOptions } from "@/hooks/use-me";
import "@/i18n";
import { Toaster } from "@/components/ui/sonner";
import { resetUpdatingForTests } from "@/lib/updating";
import { makeMe } from "@/test-me";

// What the bell says of an update of the proxies, virtual IPs and agents (D-33): one entry while it is stopped, and one
// once it has finished or was ended.

const ADMIN = makeMe({ instanceAdmin: true });
// Reads the instance warnings and is no instance admin, so may not open the progress page.
const READER = makeMe({ permissions: { global: ["settings.read"], environments: {} } });

const TO = "v0.5.1";
const PAGE = "/settings/about/update-progress";

let me = ADMIN;
let items: Array<Record<string, unknown>> = [];
let listReads = 0;
let dismissals: unknown[] = [];
let answer: () => Response | Promise<Response>;

const problem = (status: number, type: string) =>
  Response.json(
    { status, type },
    { status, headers: { "Content-Type": "application/problem+json" } },
  );

beforeEach(() => {
  me = ADMIN;
  items = [];
  listReads = 0;
  dismissals = [];
  answer = () => new Response(null, { status: 204 });
  setCsrfToken("csrf-1");
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/warnings") {
        listReads += 1;
        return Response.json({ items });
      }
      if (path === "/api/environments/warnings") return Response.json({ items: [] });
      if (path === "/api/registries/alerts") return Response.json({ items: [] });
      if (path === "/api/me/warnings") return Response.json({ items: [] });
      if (path === "/api/settings/self-update/rollout/dismiss" && req.method === "POST") {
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
  // A refusal for an update that runs is remembered outside React.
  resetUpdatingForTests();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

let router: ReturnType<typeof makeRouter>;

function makeRouter() {
  const root = createRootRoute({
    component: () => (
      <>
        <HealthBell />
        <Toaster />
        <Outlet />
      </>
    ),
  });
  const page = (path: string) =>
    createRoute({ getParentRoute: () => root, path, component: () => null });
  return createRouter({
    routeTree: root.addChildren([page("/"), page(PAGE)]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
}

function renderBell() {
  queryClient.setQueryData(meQueryOptions.queryKey, me);
  router = makeRouter();
  render(
    <QueryClientProvider client={queryClient}>
      <EnvHealthStreamProvider>
        <RouterProvider router={router} />
      </EnvHealthStreamProvider>
    </QueryClientProvider>,
  );
}

const bell = () => screen.getByRole("button", { name: /^(Warnings|Notices)/ });
const badge = () => bell().querySelector("[data-slot=badge]");

async function openBell(name: string) {
  fireEvent.click(await screen.findByRole("button", { name }));
  return await screen.findByRole("dialog");
}

// The toasts are list items too, so the entries are found by their names.
const listed = () =>
  [...document.querySelectorAll<HTMLElement>("[data-warning]")].map((e) => e.dataset.warning);
const entryOf = (id: string) => {
  const entry = document.querySelector<HTMLElement>(`[data-warning="${id}"]`);
  if (!entry) throw new Error(`no entry ${id}`);
  return entry;
};
const title = (entry: HTMLElement) => entry.querySelector("[data-slot=item-title]");
const body = (entry: HTMLElement) => entry.querySelector("[data-slot=item-description]");
const icon = (entry: HTMLElement) => entry.querySelector("[data-slot=item-media] svg");
const dismissButton = () =>
  screen.getByRole("button", {
    name: "Dismiss the update progress notice",
  }) as HTMLButtonElement;

const stopped = (environments: string[], since = "2026-12-31T09:00:00Z") => ({
  id: "rollout_stopped",
  since,
  rollout: { to: TO, environments, count: environments.length },
});
const finished = (over: Record<string, unknown> = {}, since = "2026-12-31T09:00:00Z") => ({
  id: "rollout_finished",
  since,
  rollout: { runId: "run-1", to: TO, notUpdated: 0, needsAttention: false, ...over },
});
const ended = (over: Record<string, unknown> = {}, since = "2026-12-31T09:00:00Z") => ({
  id: "rollout_ended",
  since,
  rollout: { runId: "run-1", to: TO, endedBy: "Ada", ...over },
});

const MUTED = "text-muted-foreground";
const WARNING = "text-status-warning-text";

describe("HealthBell update of the proxies and agents", () => {
  it.each([
    {
      case: "stopped in one environment",
      item: () => stopped(["Alpha"]),
      name: "Warnings, 1 item",
      severity: "warning",
      icon: "lucide-triangle-alert",
      colour: WARNING,
      title: "The TierPlan update stopped",
      body: "The update to v0.5.1 failed in Alpha and is waiting for you.",
      dismissable: false,
    },
    {
      case: "stopped in several",
      item: () => stopped(["Alpha", "Beta", "Gamma"]),
      name: "Warnings, 1 item",
      severity: "warning",
      icon: "lucide-triangle-alert",
      colour: WARNING,
      title: "The TierPlan update stopped",
      body: "The update to v0.5.1 failed in 3 environments and is waiting for you.",
      dismissable: false,
    },
    {
      case: "done, all updated",
      item: () => finished(),
      name: "Notices, TierPlan was updated",
      severity: "info",
      icon: "lucide-circle-check",
      colour: MUTED,
      title: "Everything was updated to v0.5.1",
      body: "TierPlan, its proxies and its agents are up to date.",
      dismissable: true,
    },
    {
      case: "done, one offline part left",
      item: () => finished({ notUpdated: 1 }),
      name: "Notices, TierPlan was updated",
      severity: "info",
      icon: "lucide-circle-check",
      colour: MUTED,
      title: "The update to v0.5.1 finished",
      body: "1 part wasn't updated.",
      dismissable: true,
    },
    {
      case: "done, several switched-off parts left",
      item: () => finished({ notUpdated: 2 }),
      name: "Notices, TierPlan was updated",
      severity: "info",
      icon: "lucide-circle-check",
      colour: MUTED,
      title: "The update to v0.5.1 finished",
      body: "2 parts weren't updated.",
      dismissable: true,
    },
    {
      case: "done, something left for a person",
      item: () => finished({ notUpdated: 2, needsAttention: true }),
      name: "Warnings, 1 item",
      severity: "warning",
      icon: "lucide-circle-minus",
      colour: WARNING,
      title: "The update to v0.5.1 finished",
      body: "2 parts weren't updated.",
      dismissable: true,
    },
    {
      case: "ended",
      item: () => ended(),
      name: "Notices, TierPlan was updated",
      severity: "info",
      icon: "lucide-circle-minus",
      colour: MUTED,
      title: "The update to v0.5.1 was ended",
      body: "Ended by Ada. What's left now updates by itself.",
      dismissable: true,
    },
    {
      case: "ended by nobody the server names",
      item: () => ended({ endedBy: undefined }),
      name: "Notices, TierPlan was updated",
      severity: "info",
      icon: "lucide-circle-minus",
      colour: MUTED,
      title: "The update to v0.5.1 was ended",
      body: "What's left now updates by itself.",
      dismissable: true,
    },
  ])("$case", async (c) => {
    const item = c.item();
    items = [item];
    renderBell();
    await openBell(c.name);
    const entry = entryOf(item.id);
    expect(title(entry)?.textContent).toBe(c.title);
    expect(body(entry)?.textContent).toBe(c.body);
    expect(icon(entry)?.getAttribute("class")).toContain(c.icon);
    expect(icon(entry)?.getAttribute("class")).toContain(c.colour);
    expect(icon(entry)?.getAttribute("aria-hidden")).toBe("true");
    expect(entry.getAttribute("role")).toBe("listitem");
    for (const text of [title(entry), body(entry)]) {
      expect(text?.className).toContain("line-clamp-none");
      expect(text?.className).toContain("wrap-anywhere");
      expect(text?.className).not.toContain("truncate");
    }
    const link = within(entry).getByRole("link", { name: "View progress" });
    expect(link.getAttribute("href")).toBe(`${PAGE}#update-progress`);
    expect(within(entry).queryAllByRole("button")).toHaveLength(c.dismissable ? 1 : 0);
    if (c.dismissable) expect(dismissButton().textContent).toBe("Dismiss");
    const [listEntry] = bellEntries([], {
      keyBackup: false,
      proxy: [],
      rollout: [item] as never,
    });
    expect(listEntry?.severity).toBe(c.severity);
    expect(listEntry?.since).toBe(item.since);
    expect(badge()?.textContent).toBe("1");
    expect(badge()?.className).toContain(
      c.severity === "info" ? "bg-muted-foreground" : "bg-status-warning",
    );
  });

  it("dates each entry by when the update stopped or ended and orders it with the others", () => {
    const clock = (node: string, since: string) =>
      ({
        id: "clock_skew",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        node,
        offsetSeconds: 400,
        since,
      }) as Parameters<typeof bellEntries>[0][number];
    const order = (item: Record<string, unknown>) =>
      bellEntries(
        [clock("older", "2026-12-31T08:00:00Z"), clock("newer", "2026-12-31T10:00:00Z")],
        {
          keyBackup: true,
          proxy: [],
          rollout: [item] as never,
          release: [{ id: "release_available", release: { version: "v0.6.0" } }] as never,
        },
      ).map((e) => (e.kind === "env" ? e.w.node : e.kind));

    expect(order(stopped(["Alpha"]))).toEqual([
      "newer",
      "rollout_stopped",
      "older",
      "keyBackup",
      "release",
    ]);
    expect(order(finished({ notUpdated: 1, needsAttention: true }))).toEqual([
      "newer",
      "rollout_finished",
      "older",
      "keyBackup",
      "release",
    ]);
    expect(order(finished())).toEqual([
      "newer",
      "older",
      "keyBackup",
      "rollout_finished",
      "release",
    ]);
    expect(order(ended())).toEqual(["newer", "older", "keyBackup", "rollout_ended", "release"]);
  });

  it.each([
    {
      case: "beside a warning",
      list: () => [{ id: "unknown_agents", count: 1 }, ended()],
      name: "Warnings, 1 item, and a TierPlan update notice",
    },
    {
      case: "beside a release",
      list: () => [finished(), { id: "release_available", release: { version: "v0.6.0" } }],
      name: "Notices, TierPlan was updated and a new release is available",
    },
    {
      case: "beside a warning and a release",
      list: () => [
        stopped(["Alpha"]),
        finished(),
        { id: "release_available", release: { version: "v0.6.0" } },
      ],
      name: "Warnings, 1 item, a TierPlan update notice and a new TierPlan release",
    },
  ])("counts an entry that is information as a TierPlan update notice, $case", async (c) => {
    items = c.list();
    renderBell();
    expect(await screen.findByRole("button", { name: c.name })).toBeTruthy();
  });

  it("lists no entry without a stop or an end", async () => {
    items = [];
    renderBell();
    const popover = await openBell("Warnings");
    expect(within(popover).getByText("No warnings")).toBeTruthy();
    expect(listed()).toEqual([]);
  });

  it("wraps an environment name of 255 characters", async () => {
    const long = "e".repeat(255);
    items = [stopped([long])];
    renderBell();
    await openBell("Warnings, 1 item");
    const text = body(entryOf("rollout_stopped"));
    expect(text?.textContent).toContain(long);
    expect(text?.className).toContain("wrap-anywhere");
  });

  it("closes the popover and goes to the progress page by its link", async () => {
    items = [stopped(["Alpha"])];
    renderBell();
    await openBell("Warnings, 1 item");
    fireEvent.click(screen.getByRole("link", { name: "View progress" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(router.state.location.pathname).toBe(PAGE);
    expect(router.state.location.hash).toBe("update-progress");
    // The page takes the focus on arrival, so the bell does not take it back.
    expect(document.activeElement).not.toBe(bell());
  });

  it("sends one dismissal with the run's ID, stays in the tab order while it is out and then goes", async () => {
    let done: (response: Response) => void = () => {};
    answer = () =>
      new Promise<Response>((resolve) => {
        done = resolve;
      });
    items = [finished()];
    renderBell();
    const popover = await openBell("Notices, TierPlan was updated");
    expect(dismissButton().getAttribute("aria-disabled")).toBeNull();
    dismissButton().focus();
    fireEvent.click(dismissButton());
    fireEvent.click(dismissButton());
    await waitFor(() => expect(dismissals).toHaveLength(1));
    expect(dismissals[0]).toEqual({ runId: "run-1" });
    expect(dismissButton().getAttribute("aria-disabled")).toBe("true");
    expect(dismissButton().disabled).toBe(false);
    expect(document.activeElement).toBe(dismissButton());

    items = [];
    const reads = listReads;
    done(new Response(null, { status: 204 }));
    await waitFor(() => expect(listed()).toEqual([]));
    await waitFor(() => expect(listReads).toBeGreaterThan(reads));
    expect(document.activeElement).toBe(popover);
    expect(within(popover).getByText("No warnings")).toBeTruthy();
  });

  it.each([
    { case: "the server fails", respond: () => problem(500, "about:blank") },
    { case: "an update holds changes", respond: () => problem(503, "updating") },
    {
      case: "there is no answer",
      respond: () => Promise.reject(new TypeError("Failed to fetch")),
    },
  ])("says so and keeps the entry when $case", async ({ respond }) => {
    answer = respond;
    items = [ended()];
    renderBell();
    await openBell("Notices, TierPlan was updated");
    fireEvent.click(dismissButton());
    expect(await screen.findByText("Couldn't dismiss the notice. Try again.")).toBeTruthy();
    expect(listed()).toEqual(["rollout_ended"]);
    await waitFor(() => expect(dismissButton().getAttribute("aria-disabled")).toBeNull());
  });

  it("reads the list again, without a failure, when the server has moved on", async () => {
    answer = () => {
      items = [finished({ runId: "run-2", to: "v0.6.0" })];
      return problem(409, "rollout_moved_on");
    };
    items = [finished()];
    renderBell();
    const popover = await openBell("Notices, TierPlan was updated");
    const reads = listReads;
    fireEvent.click(dismissButton());
    expect(await within(popover).findByText("Everything was updated to v0.6.0")).toBeTruthy();
    expect(listReads).toBeGreaterThan(reads);
    expect(screen.queryByText("Couldn't dismiss the notice. Try again.")).toBeNull();
    // The newer entry has a button of its own, which nothing has pressed.
    expect(dismissButton().getAttribute("aria-disabled")).toBeNull();
    expect(dismissals).toEqual([{ runId: "run-1" }]);
  });

  it("lists none for a person who may not open the progress page", async () => {
    me = READER;
    items = [stopped(["Alpha"]), finished(), ended(), { id: "unknown_agents", count: 1 }];
    renderBell();
    await openBell("Warnings, 1 item");
    expect(listed()).toEqual(["unknown_agents"]);
    expect(screen.queryByRole("link", { name: "View progress" })).toBeNull();
    expect(document.querySelector(`a[href^="${PAGE}"]`)).toBeNull();
  });
});
