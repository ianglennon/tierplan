// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { ContainerRow } from "@/api/resources";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ContainerList } from "@/features/containers/container-list";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

// The update helper (selfKind update_helper, D-23) is TierPlan's own: its own badge, a typed name for
// a single action and never in a bulk. The confirmation's words say what stopping it can leave behind.

const ENV = "e1";

function row(name: string, extra: Partial<ContainerRow> = {}): ContainerRow {
  return {
    node: "node-1",
    nodeId: "n1",
    id: `id-${name}`,
    name,
    state: "running",
    status: "Up 2 hours",
    image: "tierplan:1",
    created: "2026-10-01T10:00:00Z",
    ports: [],
    isSelf: false,
    ingressOwned: false,
    project: "",
    stack: "",
    tierplanStackId: "",
    service: "",
    health: "none",
    selfKind: "",
    readOnly: false,
    ...extra,
  };
}

const HELPER = "tierplan-update-helper-7f3a";
// One that has finished and was not cleared away: it looks like any stopped container.
const STOPPED = "tierplan-update-helper-02bc";

let client: QueryClient;
let posts: { path: string; body: Record<string, unknown> }[];

beforeEach(() => {
  posts = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(makeMe({ envs: { [ENV]: "operator" } }));
      if (url.pathname === "/api/environments")
        return Response.json({
          items: [
            {
              id: ENV,
              name: "Swarm",
              type: "swarm",
              envType: "swarm",
              status: { state: "online" },
            },
          ],
        });
      if (url.pathname === `/api/env/${ENV}/summary`)
        return Response.json({ environment: { id: ENV, type: "swarm" } });
      if (url.pathname.startsWith(`/api/env/${ENV}/containers/`) && req.method === "POST") {
        posts.push({ path: url.pathname, body: await req.clone().json() });
        return Response.json({ bulkId: "018f0000-0000-7000-8000-000000000001", results: [] });
      }
      if (url.pathname === `/api/env/${ENV}/containers`) {
        const items = [
          row(HELPER, { selfKind: "update_helper" }),
          row(STOPPED, { selfKind: "update_helper", state: "exited", status: "Exited (0)" }),
          row("web"),
        ];
        return Response.json({
          items,
          total: items.length,
          truncated: false,
          unfilteredTotal: items.length,
          statusCounts: { running: 2, exited: 1, paused: 0, restarting: 0, unhealthy: 0 },
          nodes: [],
          notReporting: [],
        });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  client.clear();
});

async function mountList() {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <ContainerList envId={ENV} search={{ group: "none" }} onSearchChange={() => {}} />
          <Toaster />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
  await screen.findByText("web");
  await waitFor(() => expect(screen.getAllByRole("checkbox").length).toBeGreaterThan(0));
}

const nameCell = (name: string) =>
  (screen.getByText(name).closest("td") as HTMLElement).textContent;

async function openRowMenu(name: string) {
  await waitFor(() =>
    expect(screen.getByRole("button", { name: `Actions for ${name}` })).toBeTruthy(),
  );
  await act(async () => {});
  await act(async () => {
    fireEvent.keyDown(screen.getByRole("button", { name: `Actions for ${name}` }), {
      key: "Enter",
    });
  });
  await screen.findByRole("menu");
}

describe("the update helper in the container list", () => {
  it("wears the update helper badge and an ordinary container does not", async () => {
    await mountList();
    expect(nameCell(HELPER)).toBe(`${HELPER}TierPlan update helper`);
    expect(nameCell(STOPPED)).toBe(`${STOPPED}TierPlan update helper`);
    expect(nameCell("web")).toBe("web");
  });

  it("keeps the helper, running or stopped, out of a bulk with the reason on its checkbox", async () => {
    await mountList();
    for (const name of [HELPER, STOPPED]) {
      const own = screen.getByRole("checkbox", { name: `Select ${name}` });
      expect(own.getAttribute("aria-disabled")).toBe("true");
      const reason = document.getElementById(own.getAttribute("aria-describedby") ?? "");
      expect(reason?.textContent).toBe("TierPlan's own containers can't be part of a bulk action.");
      fireEvent.click(own);
      expect(own.getAttribute("aria-checked")).toBe("false");
    }
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all containers" }));
    expect(within(screen.getByRole("toolbar")).getByText("1 selected")).toBeTruthy();
  });

  it.each([
    { action: "stop", verb: "Stop", gerund: "Stopping" },
    { action: "kill", verb: "Kill", gerund: "Killing" },
    { action: "restart", verb: "Restart", gerund: "Restarting" },
    { action: "pause", verb: "Pause", gerund: "Pausing" },
    { action: "remove", verb: "Remove", gerund: "Removing" },
  ])("asks for the typed name before $verb", async ({ action, verb, gerund }) => {
    await mountList();
    await openRowMenu(HELPER);
    fireEvent.click(await screen.findByRole("menuitem", { name: new RegExp(`^${verb}`) }));
    const dialog = await screen.findByRole("alertdialog", { name: `${verb} ${HELPER}?` });
    expect(dialog.textContent).toContain(
      `This is TierPlan's update helper on node-1. ${gerund} it can leave a TierPlan update unfinished.`,
    );
    const confirm = within(dialog).getByRole("button", { name: `${verb} update helper` });
    // Removing a running container also waits for Force.
    if (action === "remove")
      fireEvent.click(within(dialog).getByRole("checkbox", { name: /^Force/ }));
    expect(confirm.getAttribute("aria-disabled")).toBe("true");
    const field = within(dialog).getByLabelText(`Type ${HELPER} to confirm`);
    fireEvent.change(field, { target: { value: `${HELPER}-x` } });
    expect(confirm.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(confirm);
    expect(posts).toEqual([]);
    fireEvent.change(field, { target: { value: HELPER } });
    expect(confirm.getAttribute("aria-disabled")).not.toBe("true");
    fireEvent.click(confirm);
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0]?.body).toMatchObject({
      confirm: HELPER,
      targets: [{ nodeId: "n1", id: `id-${HELPER}` }],
    });
  });
});
