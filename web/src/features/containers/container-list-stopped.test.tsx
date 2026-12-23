// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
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
// The server's stoppedCount, when a test wants another than the rows give.
let stoppedCount: number | undefined;
// Holds the list's own answer back.
let listGate: Promise<void> | undefined;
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
    stoppedCount: stoppedCount ?? stoppedOf(all),
    statusCounts: { running: 0, exited: 0, paused: 0, restarting: 0, unhealthy: 0 },
    nodes: [],
    notReporting: [],
  });
}

beforeEach(() => {
  matching = () => MATCHES;
  stoppedCount = undefined;
  listGate = undefined;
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
          await listGate;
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

function draw(initial: ContainerSearch = { group: "none" }) {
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
}

// Draws the list and waits for its rows, one of which is named by first.
async function mount(initial?: ContainerSearch, first = "job-06") {
  draw(initial);
  await screen.findByText(first);
  await waitFor(() => expect(screen.getAllByRole("checkbox").length).toBeGreaterThan(0));
}

const box = (name: string) => screen.getByRole("checkbox", { name: `Select ${name}` });
const isOn = (name: string) => box(name).getAttribute("aria-checked");
const button = () => screen.getByRole("button", { name: /^(Select all stopped|Selecting…)/ });
const busy = () => button().getAttribute("aria-disabled");
const bar = () => screen.queryByRole("toolbar", { name: "Bulk actions" });
const selected = (n: number) => screen.findByText(`${n} selected`);
const failedToast = "Couldn't read every stopped container, so no more were selected. Try again.";

const reasonShown = () =>
  document.getElementById(button().getAttribute("aria-describedby") ?? "")?.textContent;
const named = (name: string) => screen.findByRole("button", { name });
const running = (n: number) =>
  Array.from({ length: n }, (_, i) => row(`up-${two(i + 1)}`, { state: "running" }));

// An answer that is given when the test says so.
function deferred<T = Response>() {
  let resolve: (r: T) => void = () => {};
  const promise = new Promise<T>((r) => {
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

  it("keeps a row ticked earlier and not shown, as it is now, when a second read finds it running", async () => {
    await mount();
    fireEvent.click(button());
    await selected(54);
    matching = () =>
      MATCHES.map((r) => (r.name === "late-1" ? { ...r, state: "running" as const } : r));
    fireEvent.click(box("job-06"));
    await selected(53);
    fireEvent.click(button());
    await selected(54);
    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: "Start" }));
    await waitFor(() => expect(bar()).toBeNull());
    const sent = posts.flatMap((p) => p.body.targets.map((t) => t.id));
    expect(sent).toContain("id-late-2");
    expect(sent).not.toContain("id-late-1");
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

describe("container list: a change to the selection while the pages are read", () => {
  // The read is held on its first page, with what the test ticked before pressing.
  async function readingWith(...ticked: string[]) {
    const first = deferred();
    pageAnswer = (offset) => (offset === 0 ? first.promise : undefined);
    await mount();
    for (const name of ticked) fireEvent.click(box(name));
    fireEvent.click(await named("Select all stopped (54)"));
    await waitFor(() => expect(pageReads).toHaveLength(1));
    return async () => {
      first.resolve(pageOf(pageReads[0] as URL, 0));
      await waitFor(() => expect(button().textContent).not.toBe("Selecting…"));
    };
  }

  it.each([
    ["Clear selection", () => screen.getByRole("button", { name: "Clear selection" }), "click"],
    ["Escape", () => box("job-06"), "escape"],
  ] as const)("selects nothing after %s", async (_, target, how) => {
    const answer = await readingWith("job-06");
    if (how === "escape") fireEvent.keyDown(target(), { key: "Escape" });
    else fireEvent.click(target());
    await waitFor(() => expect(bar()).toBeNull());
    await answer();
    expect(bar()).toBeNull();
    expect(screen.queryByText(failedToast)).toBeNull();
    // No further page of a read nobody wants.
    expect(pageReads).toHaveLength(1);
  });

  it.each([
    ["a row is ticked", () => fireEvent.click(box("web")), 2],
    ["a row is unticked", () => fireEvent.click(box("job-06")), 0],
    [
      "the header checkbox is used",
      () => fireEvent.click(screen.getByRole("checkbox", { name: "Select all containers" })),
      50,
    ],
  ] as const)("adds nothing after %s", async (_, change, left) => {
    const answer = await readingWith("job-06");
    change();
    await answer();
    if (left === 0) expect(bar()).toBeNull();
    else expect(screen.getByText(`${left} selected`)).toBeTruthy();
  });

  it("selects nothing after a remove is confirmed", async () => {
    const answer = await readingWith("job-06");
    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove 1 container" }));
    await waitFor(() => expect(bar()).toBeNull());
    await answer();
    expect(bar()).toBeNull();
  });
});

describe("container list: rows the list does not show are read again before Remove…", () => {
  const AGAIN = "Couldn't read the selected containers again, so nothing was opened. Try again.";
  const removeButton = () =>
    within(bar() as HTMLElement).getByRole("button", { name: /^(Remove…|Reading…)$/ });
  const rowOf = (dialog: HTMLElement, name: string) =>
    within(dialog).getByText(name).closest("tr") as HTMLTableRowElement;
  const without = (...names: string[]) => MATCHES.filter((r) => !names.includes(r.name));

  async function allStopped() {
    await mount();
    fireEvent.click(await named("Select all stopped (54)"));
    await selected(54);
    pageReads = [];
  }

  it("builds the dialog from the new answer: gone rows out, names and holds as they are", async () => {
    await allStopped();
    matching = () =>
      without("late-1").map((r) => {
        if (r.name === "late-2") return { ...r, name: "late-2-renamed" };
        if (r.name === "late-3") return { ...r, kept: true };
        if (r.name === "late-4") return { ...r, state: "running" as const };
        return r;
      });
    fireEvent.click(removeButton());
    // 54 chosen, one gone and one kept now.
    const dialog = await screen.findByRole("alertdialog", { name: "Remove 52 containers?" });
    expect(within(dialog).queryByText("late-1")).toBeNull();
    expect(within(dialog).getByText("late-2-renamed")).toBeTruthy();
    expect(rowOf(dialog, "late-3").hasAttribute("data-skipped")).toBe(true);
    expect(rowOf(dialog, "late-3").textContent).toContain("Skipped: kept");
    expect(rowOf(dialog, "late-4").textContent).toContain("Running. Needs Force.");
    expect(pageReads.map((u) => u.search)).toEqual(["?offset=0", "?offset=50"]);
  });

  it("is busy while it reads, and reads once", async () => {
    await allStopped();
    const first = deferred();
    pageAnswer = (offset) => (offset === 0 ? first.promise : undefined);
    const press = removeButton();
    fireEvent.click(press);
    await waitFor(() => expect(press.textContent).toBe("Reading…"));
    expect(press.getAttribute("aria-disabled")).toBe("true");
    expect(press.querySelector('[data-slot="spinner"]')).not.toBeNull();
    fireEvent.click(press);
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(pageReads).toHaveLength(1);
    first.resolve(pageOf(pageReads[0] as URL, 0));
    expect(await screen.findByRole("alertdialog", { name: "Remove 54 containers?" })).toBeTruthy();
  });

  it("says so when the read fails, and opens nothing on the old rows", async () => {
    await allStopped();
    pageAnswer = () => Response.json({ status: 500 }, { status: 500 });
    fireEvent.click(removeButton());
    expect(await screen.findByText(AGAIN)).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(removeButton().textContent).toBe("Remove…"));
    expect(screen.getByText("54 selected")).toBeTruthy();
  });

  it("opens nothing when the selection changed during the read", async () => {
    await allStopped();
    const first = deferred();
    pageAnswer = () => first.promise;
    fireEvent.click(removeButton());
    await waitFor(() => expect(pageReads).toHaveLength(1));
    fireEvent.click(box("job-06"));
    await selected(53);
    first.resolve(pageOf(pageReads[0] as URL, 0));
    await waitFor(() => expect(removeButton().textContent).toBe("Remove…"));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(screen.queryByText(AGAIN)).toBeNull();
  });

  it("says they are gone when none is left", async () => {
    matching = () => [...running(PAGE), row("late-1")];
    await mount(undefined, "up-01");
    fireEvent.click(await named("Select all stopped (1)"));
    await selected(1);
    matching = () => running(PAGE);
    fireEvent.click(removeButton());
    expect(await screen.findByText("The selected containers are already gone.")).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(bar()).toBeNull());
  });

  it("reads nothing when every selected row is shown", async () => {
    await mount();
    fireEvent.click(box("job-06"));
    fireEvent.click(removeButton());
    expect(await screen.findByRole("alertdialog", { name: "Remove 1 container?" })).toBeTruthy();
    expect(pageReads).toHaveLength(0);
  });

  it("does not count a row removed elsewhere as selected once the list is read again", async () => {
    await allStopped();
    expect(busy()).toBe("true");
    // One that is not shown goes and another stops, so the server's count stays 54.
    matching = () => [...without("late-1"), row("late-7")];
    await act(async () => {
      await client.invalidateQueries();
    });
    await selected(53);
    await named("Select all stopped (54)");
    expect(busy()).toBeNull();
  });
});

describe("container list: an action of the bulk bar on one container", () => {
  it.each([
    ["Stop…", "Stop web?"],
    ["Kill…", "Kill web?"],
  ])("opens the single dialog from %s", async (action, title) => {
    await mount();
    fireEvent.click(box("web"));
    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: action }));
    const dialog = await screen.findByRole("alertdialog", { name: title });
    expect(within(dialog).getByRole("button", { name: "Advanced" })).toBeTruthy();
    expect(within(dialog).queryByRole("table")).toBeNull();
  });

  it("opens the bulk layout from Remove…", async () => {
    await mount();
    fireEvent.click(box("job-06"));
    fireEvent.click(within(bar() as HTMLElement).getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Remove 1 container?" });
    expect(within(dialog).getByRole("table")).toBeTruthy();
  });
});

describe("container list: the Select all stopped button", () => {
  it("shows no number and cannot be pressed while the list loads", async () => {
    const gate = deferred<void>();
    listGate = gate.promise;
    draw();
    const waiting = await named("Select all stopped");
    expect(waiting.getAttribute("aria-disabled")).toBe("true");
    expect(waiting.hasAttribute("disabled")).toBe(false);
    fireEvent.click(waiting);
    expect(pageReads).toHaveLength(0);
    gate.resolve();
    await named("Select all stopped (54)");
    expect(busy()).toBeNull();
  });

  it("shows no number while the rows of the last filter are still shown", async () => {
    await mount();
    await named("Select all stopped (54)");
    const gate = deferred<void>();
    listGate = gate.promise;
    fireEvent.click(screen.getByRole("button", { name: "Updates available" }));
    expect((await named("Select all stopped")).getAttribute("aria-disabled")).toBe("true");
    gate.resolve();
    await named("Select all stopped (54)");
  });

  it("says (0) and why when nothing is stopped", async () => {
    matching = () => running(2);
    await mount(undefined, "up-01");
    await named("Select all stopped (0)");
    expect(busy()).toBe("true");
    expect(reasonShown()).toBe("There are no stopped containers here.");
    fireEvent.click(button());
    expect(pageReads).toHaveLength(0);
  });

  it("uses other words for none when a search is set", async () => {
    matching = () => running(2);
    await mount({ group: "none", q: "up" }, "up-01");
    await named("Select all stopped (0)");
    expect(busy()).toBe("true");
    expect(reasonShown()).toBe("No stopped containers match these filters.");
  });

  it("groups the digits of the server's number and can be pressed", async () => {
    stoppedCount = 1203;
    await mount();
    await named("Select all stopped (1,203)");
    expect(busy()).toBeNull();
  });

  it("says Selecting… while it reads and ignores a second press", async () => {
    const first = deferred();
    pageAnswer = (offset) => (offset === 0 ? first.promise : undefined);
    await mount();
    fireEvent.click(await named("Select all stopped (54)"));
    const reading = await named("Selecting…");
    expect(reading.getAttribute("aria-disabled")).toBe("true");
    expect(reading.querySelector('[data-slot="spinner"]')).not.toBeNull();
    fireEvent.click(reading);
    expect(pageReads).toHaveLength(1);
    first.resolve(pageOf(pageReads[0] as URL, 0));
    await selected(54);
  });

  it("says they are all selected until one is unticked, and keeps the focus", async () => {
    await mount();
    const press = await named("Select all stopped (54)");
    press.focus();
    fireEvent.click(press);
    await selected(54);
    await waitFor(() => expect(busy()).toBe("true"));
    await waitFor(() => expect(button().textContent).toBe("Select all stopped (54)"));
    expect(reasonShown()).toBe("All stopped containers are already selected.");
    expect(document.activeElement).toBe(button());
    fireEvent.click(box("job-06"));
    await selected(53);
    expect(busy()).toBeNull();
    expect(document.activeElement).not.toBe(document.body);
  });

  it("does not open its tooltip by itself after a mouse press, only on hover and focus", async () => {
    await mount();
    const press = await named("Select all stopped (54)");
    // A mouse press as a browser gives it: the button takes the focus while the pointer is down.
    fireEvent.pointerDown(press);
    act(() => press.focus());
    fireEvent.pointerUp(press);
    fireEvent.click(press);
    await selected(54);
    await waitFor(() => expect(busy()).toBe("true"));
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.pointerMove(button());
    expect((await screen.findByRole("tooltip")).textContent).toBe(
      "All stopped containers are already selected.",
    );
    fireEvent.keyDown(button(), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    act(() => button().blur());
    act(() => button().focus());
    expect(await screen.findByRole("tooltip")).toBeTruthy();
  });

  it("says how many of the selected are not shown in the list", async () => {
    await mount();
    fireEvent.click(await named("Select all stopped (54)"));
    expect(
      await screen.findByText("Selected 54 stopped containers, including 6 not shown in the list."),
    ).toBeTruthy();
  });

  it("says it for one", async () => {
    matching = () => [...running(PAGE), row("late-1")];
    await mount(undefined, "up-01");
    fireEvent.click(await named("Select all stopped (1)"));
    expect(
      await screen.findByText("Selected 1 stopped container, including 1 not shown in the list."),
    ).toBeTruthy();
    await selected(1);
  });

  it("says nothing more when every selected row is shown", async () => {
    matching = () => SHOWN;
    const info = vi.spyOn(toast, "info");
    await mount();
    fireEvent.click(await named("Select all stopped (48)"));
    await selected(48);
    expect(info).not.toHaveBeenCalled();
  });

  it("can be used by a viewer, whose Remove keeps its reason", async () => {
    role = "viewer";
    await mount();
    fireEvent.click(await named("Select all stopped (54)"));
    await selected(54);
    const remove = within(bar() as HTMLElement).getByRole("button", { name: "Remove…" });
    expect(remove.getAttribute("aria-disabled")).toBe("true");
    expect(
      document.getElementById(remove.getAttribute("aria-describedby") ?? "")?.textContent,
    ).toBeTruthy();
  });

  it("is named by the cap note as covering every match", async () => {
    await mount();
    expect(
      screen.getByText(
        "Showing the first 500 of 62. Narrow the search to see the rest. Select all stopped still covers every match.",
      ),
    ).toBeTruthy();
  });
});
