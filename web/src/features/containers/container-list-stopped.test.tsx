// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { ContainerRow } from "@/api/resources";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ContainerList } from "@/features/containers/container-list";
import type { ContainerSearch } from "@/features/containers/list-search";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { vulnSummary } from "@/test-vulns";

const ENV = "e1";

// The stubbed server's page. The real one is 500; the client moves its offset by what a page
// had, so a tenth of the size behaves the same and renders a tenth of the rows.
const PAGE = 50;

function row(name: string, extra: Partial<ContainerRow> = {}): ContainerRow {
  return {
    node: "node-1",
    nodeId: "n1",
    id: `id-${name}`,
    name,
    state: "exited",
    status: "Exited (0) 2 hours ago",
    image: "nginx:1.27",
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

const two = (n: number) => String(n).padStart(2, "0");

// 62 matches, 54 of them stopped (46 exited and 2 dead on the first page, 6 exited past it) and
// not TierPlan's own. The first page is what the list shows.
const SHOWN = [
  ...Array.from({ length: 46 }, (_, i) =>
    row(`job-${two(i + 1)}`, i < 5 ? { project: "batch" } : {}),
  ),
  row("dead-1", { state: "dead" }),
  row("dead-2", { state: "dead" }),
  row("web", { state: "running" }),
  row("fresh", { state: "created" }),
];
const LATE = Array.from({ length: 6 }, (_, i) => row(`late-${i + 1}`));
const MATCHES = [
  ...SHOWN,
  ...LATE,
  row("tierplan", { selfKind: "server", isSelf: true }),
  row("fresh-2", { state: "created" }),
  ...Array.from({ length: 4 }, (_, i) => row(`web-${i + 2}`, { state: "running" })),
];
const STOPPED_EXITED = [...SHOWN.filter((r) => r.state === "exited"), ...LATE];

const stoppedOf = (rows: ContainerRow[]) =>
  rows.filter((r) => (r.state === "exited" || r.state === "dead") && !r.selfKind).length;

// What the list matches for a request, before the page is cut.
let matching: (url: URL) => ContainerRow[];
// What a page read (one that names an offset) answers, when a test wants something else.
let pageAnswer:
  | ((offset: number, url: URL) => Response | Promise<Response> | undefined)
  | undefined;
let listUrls: URL[];
let pageReads: URL[];
let posts: { path: string; body: { targets: { id: string }[] } }[];
let role: "viewer" | "operator";
let client: QueryClient;

function pageOf(url: URL, offset: number) {
  const all = matching(url);
  const items = all.slice(offset, offset + PAGE);
  return Response.json({
    items,
    total: all.length,
    truncated: offset + items.length < all.length,
    unfilteredTotal: all.length,
    stoppedCount: stoppedOf(all),
    statusCounts: { running: 0, exited: 0, paused: 0, restarting: 0, unhealthy: 0 },
    nodes: [],
    notReporting: [],
  });
}

beforeEach(() => {
  matching = () => MATCHES;
  pageAnswer = undefined;
  listUrls = [];
  pageReads = [];
  posts = [];
  role = "operator";
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(makeMe({ envs: { [ENV]: role } }));
      if (url.pathname === "/api/environments")
        return Response.json({
          items: [
            {
              id: ENV,
              name: "Lab host",
              type: "standalone",
              envType: "standalone",
              status: { state: "online" },
            },
          ],
        });
      if (url.pathname === `/api/env/${ENV}/vulns/summary`) return Response.json(vulnSummary());
      if (url.pathname === `/api/env/${ENV}/summary`)
        return Response.json({ environment: { id: ENV, type: "standalone" } });
      if (url.pathname.startsWith(`/api/env/${ENV}/containers/`) && req.method === "POST") {
        const entry = { path: url.pathname, body: await req.clone().json() };
        posts.push(entry);
        return Response.json({
          results: entry.body.targets.map((t: { id: string }) => ({
            nodeId: "n1",
            id: t.id,
            name: t.id.replace("id-", ""),
            result: "done",
          })),
        });
      }
      if (url.pathname === `/api/env/${ENV}/containers`) {
        const at = url.searchParams.get("offset");
        if (at === null) {
          listUrls.push(url);
          return pageOf(url, 0);
        }
        pageReads.push(url);
        return (await pageAnswer?.(Number(at), url)) ?? pageOf(url, Number(at));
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

function Harness({ initial }: { initial: ContainerSearch }) {
  const [search, setSearch] = useState<ContainerSearch>(initial);
  return (
    <ContainerList
      envId={ENV}
      search={search}
      onSearchChange={(patch) => setSearch((prev) => ({ ...prev, ...patch }))}
    />
  );
}

async function mount(initial: ContainerSearch = { group: "none" }) {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <Harness initial={initial} />
          <Toaster />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
  await screen.findByText("job-06");
  await waitFor(() => expect(screen.getAllByRole("checkbox").length).toBeGreaterThan(0));
}

const box = (name: string) => screen.getByRole("checkbox", { name: `Select ${name}` });
const isOn = (name: string) => box(name).getAttribute("aria-checked");
const button = () => screen.getByRole("button", { name: /^(Select all stopped|Selecting…)/ });
const busy = () => button().getAttribute("aria-disabled");
const bar = () => screen.queryByRole("toolbar", { name: "Bulk actions" });
const selected = (n: number) => screen.findByText(`${n} selected`);
const failedToast = "Couldn't read every stopped container, so no more were selected. Try again.";

// A response that is answered when the test says so.
function deferred() {
  let resolve: (r: Response) => void = () => {};
  const promise = new Promise<Response>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

describe("container list: a selection that holds rows the list does not show", () => {
  it("selects every stopped match, page after page, and starts all the exited ones", async () => {
    await mount();
    fireEvent.click(button());
    await selected(54);
    expect(pageReads.map((u) => u.searchParams.get("offset"))).toEqual(["0", "50"]);
    expect(isOn("job-06")).toBe("true");
    expect(isOn("web")).toBe("false");
    expect(isOn("fresh")).toBe("false");

    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: "Start" }));
    await waitFor(() => expect(bar()).toBeNull());
    const sent = posts.flatMap((p) => p.body.targets.map((t) => t.id));
    expect([...sent].sort()).toEqual(STOPPED_EXITED.map((r) => r.id).sort());
  });

  it("opens Remove with the rows that are not on screen, and without the ones not stopped", async () => {
    await mount();
    fireEvent.click(button());
    await selected(54);
    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Remove 54 containers?" });
    for (const r of LATE) expect(within(dialog).getByText(r.name)).toBeTruthy();
    for (const name of ["tierplan", "fresh-2", "web-2", "fresh", "web"]) {
      expect(within(dialog).queryByText(name)).toBeNull();
    }
  });

  it("keeps what was ticked before, a running and a created container included", async () => {
    await mount();
    fireEvent.click(box("web"));
    fireEvent.click(box("fresh"));
    fireEvent.click(button());
    await selected(56);
    expect(isOn("web")).toBe("true");
    expect(isOn("fresh")).toBe("true");
  });

  it("selects the stopped rows of a folded group", async () => {
    await mount({});
    fireEvent.click(screen.getByRole("button", { name: "Collapse batch" }));
    expect(screen.queryByText("job-01")).toBeNull();
    fireEvent.click(button());
    await selected(54);
    fireEvent.click(screen.getByRole("button", { name: "Expand batch" }));
    expect(isOn("job-01")).toBe("true");
  });

  it("leaves the selection as it was when the second page fails", async () => {
    pageAnswer = (offset) =>
      offset > 0 ? Response.json({ title: "x", status: 500 }, { status: 500 }) : undefined;
    await mount();
    fireEvent.click(box("job-06"));
    fireEvent.click(button());
    expect(await screen.findByText(failedToast)).toBeTruthy();
    await waitFor(() => expect(busy()).toBeNull());
    expect(screen.getByText("1 selected")).toBeTruthy();
    expect(isOn("job-07")).toBe("false");
    expect(screen.getAllByText(failedToast)).toHaveLength(1);
  });

  it("drops the answer when the search changed while reading, and reads no further", async () => {
    const first = deferred();
    pageAnswer = () => first.promise;
    await mount();
    fireEvent.click(button());
    await waitFor(() => expect(pageReads).toHaveLength(1));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search containers" }), {
      target: { value: "job" },
    });
    await waitFor(() => expect(listUrls.at(-1)?.searchParams.get("q")).toBe("job"));
    first.resolve(pageOf(pageReads[0] as URL, 0));
    await waitFor(() => expect(busy()).toBeNull());
    expect(pageReads).toHaveLength(1);
    expect(bar()).toBeNull();
    expect(screen.queryByText(failedToast)).toBeNull();
  });

  it("reads once while a read is out", async () => {
    const first = deferred();
    pageAnswer = (offset) => (offset === 0 ? first.promise : undefined);
    await mount();
    fireEvent.click(button());
    await waitFor(() => expect(busy()).toBe("true"));
    fireEvent.click(button());
    first.resolve(pageOf(pageReads[0] as URL, 0));
    await selected(54);
    expect(pageReads.map((u) => u.searchParams.get("offset"))).toEqual(["0", "50"]);
  });

  it("drops the rows held from the last list when a filter changes", async () => {
    matching = (url) => (url.searchParams.get("updates") ? SHOWN : MATCHES);
    await mount();
    fireEvent.click(button());
    await selected(54);
    fireEvent.click(screen.getByRole("button", { name: "Updates available" }));
    await selected(48);
  });

  it("drops the held rows with Clear selection", async () => {
    await mount();
    fireEvent.click(button());
    await selected(54);
    fireEvent.click(screen.getByRole("button", { name: "Clear selection" }));
    expect(bar()).toBeNull();
    fireEvent.click(box("job-06"));
    expect(screen.getByText("1 selected")).toBeTruthy();
  });
});
