// SPDX-License-Identifier: AGPL-3.0-or-later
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

// The scanner container (selfKind scanner, D-20) is TierPlan's own: its own badge, a typed name for a
// single action and never in a bulk. The confirmation's words say how it comes back.

const ENV = "e1";

function row(name: string, extra: Partial<ContainerRow> = {}): ContainerRow {
  return {
    node: "node-1",
    nodeId: "n1",
    id: `id-${name}`,
    name,
    state: "running",
    status: "Up 2 hours",
    image: "tierplan-scanner:1",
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

const SCANNER = "tierplan-scanner";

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
        const items = [row(SCANNER, { selfKind: "scanner" }), row("web")];
        return Response.json({
          items,
          total: items.length,
          truncated: false,
          unfilteredTotal: items.length,
          statusCounts: { running: 2, exited: 0, paused: 0, restarting: 0, unhealthy: 0 },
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

describe("the scanner container in the container list", () => {
  it("wears the TierPlan scanner badge and an ordinary container does not", async () => {
    await mountList();
    expect(nameCell(SCANNER)).toBe(`${SCANNER}TierPlan scanner`);
    expect(nameCell("web")).toBe("web");
  });

  it("keeps the scanner out of a bulk: a checkbox that cannot be ticked, and select all skips it", async () => {
    await mountList();
    const own = screen.getByRole("checkbox", { name: `Select ${SCANNER}` });
    expect(own.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(own);
    expect(own.getAttribute("aria-checked")).toBe("false");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all containers" }));
    expect(within(screen.getByRole("toolbar")).getByText("1 selected")).toBeTruthy();
  });

  it("opens the type-to-confirm with the scanner words, and the button waits for the name", async () => {
    await mountList();
    await openRowMenu(SCANNER);
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Stop/ }));
    const dialog = await screen.findByRole("alertdialog", { name: `Stop ${SCANNER}?` });
    expect(dialog.textContent).toContain(
      "This is the TierPlan scanner on node-1. Stopping it ends any scan running there; the agent starts it again for the next scan.",
    );
    const confirm = within(dialog).getByRole("button", { name: "Stop scanner" });
    expect(confirm.getAttribute("aria-disabled")).toBe("true");
    const field = within(dialog).getByLabelText(`Type ${SCANNER} to confirm`);
    fireEvent.change(field, { target: { value: `${SCANNER}-x` } });
    expect(confirm.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(confirm);
    expect(posts).toEqual([]);
    fireEvent.change(field, { target: { value: SCANNER } });
    expect(confirm.getAttribute("aria-disabled")).not.toBe("true");
    fireEvent.click(confirm);
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0]?.body).toMatchObject({
      action: "stop",
      confirm: SCANNER,
      targets: [{ nodeId: "n1", id: `id-${SCANNER}` }],
    });
  });

  it("says a pause freezes the scan, not that it ends it", async () => {
    await mountList();
    await openRowMenu(SCANNER);
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Pause/ }));
    const dialog = await screen.findByRole("alertdialog", { name: `Pause ${SCANNER}?` });
    expect(dialog.textContent).toContain(
      "This is the TierPlan scanner on node-1. Pausing it freezes any scan running there, and unpausing it resumes the scan. A scan still paused at the agent's deadline fails.",
    );
    expect(dialog.textContent).not.toContain("ends any scan");
    expect(within(dialog).getByRole("button", { name: "Pause scanner" })).toBeTruthy();
  });
});
