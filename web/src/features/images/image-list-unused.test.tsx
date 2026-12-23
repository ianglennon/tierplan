// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  ImageList,
  type ImageSearch,
  type ImageSearchPatch,
  imageSearchSchema,
} from "@/features/images/image-list";
import "@/i18n";
import { formatClock } from "@/lib/format";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

// The unused half of the images list (plan 48-12, CLEAN-02, D-12, D-13): the Unused chip, which
// rows can be ticked, why the others cannot, the page's notices and a Select all that reads past
// the 500-row cap.

const ENV = "e1";
const hex = (n: number) => n.toString(16).padStart(64, "0");

interface Block {
  code: string;
  users?: { kind: string; name: string }[];
  userCount?: number;
  source?: string;
  until?: string;
}

interface Holder {
  nodeId: string;
  name: string;
  containers: number;
  blocked?: Block;
}

const node = (name: string, blocked?: Block, containers = 0): Holder => ({
  nodeId: `${name}-id`,
  name,
  containers,
  ...(blocked ? { blocked } : {}),
});

const users = (kind: string, ...names: string[]) => names.map((name) => ({ kind, name }));
const byContainer: Block = { code: "image_in_use", users: users("container", "web") };
const byStack: Block = { code: "named_by_stack", users: users("stack", "shop") };

const image = (n: number, extra: Record<string, unknown> = {}) => ({
  node: "node-1",
  nodeId: "node-1-id",
  id: `sha256:${hex(n)}`,
  shortId: hex(n).slice(-12),
  repoTags: [`app-${n}:1`],
  dangling: false,
  size: 5 * 1024 * 1024,
  created: "2026-10-01T10:00:00Z",
  usedByContainers: 0,
  usedByServices: 0,
  readOnly: false,
  unused: true,
  nodes: [node("node-1")],
  ...extra,
});

const list = (items: unknown[], extra: Record<string, unknown> = {}) => ({
  items,
  total: items.length,
  truncated: false,
  nodes: ["node-1"],
  nodeRefs: [{ nodeId: "node-1-id", name: "node-1", containers: 0 }],
  nodeCount: 1,
  notReporting: [],
  danglingCount: 0,
  unusedCount: 0,
  deletableCount: 0,
  unreadableStacks: [],
  unfilteredTotal: items.length,
  ...extra,
});

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let swarmEnv: boolean;
let urls: string[];
let search: ImageSearch;
let changes: ImageSearchPatch[];
let listAnswer: (url: URL) => Response | Promise<Response>;
let body: Record<string, unknown>;
let posts: { scope?: string; targets: { nodeId: string; imageId: string }[] }[];

beforeEach(() => {
  me = makeMe({ envs: { [ENV]: "admin" } });
  swarmEnv = false;
  urls = [];
  search = {};
  changes = [];
  posts = [];
  body = list([image(1)]);
  listAnswer = () => Response.json(body);
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      urls.push(url.pathname + url.search);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === `/api/env/${ENV}/images`) return listAnswer(url);
      if (url.pathname === `/api/env/${ENV}/images/remove`) {
        const sent = await req.clone().json();
        posts.push(sent);
        return Response.json({
          results: sent.targets.map((t: object) => ({ ...t, result: "done" })),
        });
      }
      if (url.pathname === `/api/env/${ENV}/vulns/images`) return Response.json({ images: [] });
      if (url.pathname === "/api/environments") {
        return Response.json({
          items: swarmEnv
            ? [{ id: ENV, name: "Swarm", kind: "agent", envType: "swarm" }]
            : [{ id: ENV, name: "Host", kind: "agent" }],
        });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  client.clear();
});

function ui() {
  return (
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <ImageList envId={ENV} search={search} onSearchChange={(patch) => changes.push(patch)} />
          <Toaster />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>
  );
}

const mount = () => render(ui());

const row = async (text: string) => (await screen.findByText(text)).closest("tr") as HTMLElement;
const boxOf = async (text: string) => within(await row(text)).getByRole("checkbox");
// The Used by cell: the checkbox, Image and Image ID stand before it, and Nodes on a swarm.
const usedByOf = async (text: string) =>
  within(await row(text)).getAllByRole("cell")[swarmEnv ? 4 : 3] as HTMLElement;

// The reason a checkbox gives: the text it is described by.
function reasonOfBox(box: HTMLElement): string {
  const id = box.getAttribute("aria-describedby");
  return id ? (document.getElementById(id)?.textContent ?? "") : "";
}

async function refetch() {
  await act(async () => {
    await client.invalidateQueries();
  });
}

describe("ImageList Unused chip", () => {
  const chips = async () => screen.findByRole("group", { name: "Filter images" });

  it("counts beside Dangling, and has no numbers before the list is there", async () => {
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    body = list([image(1)], { danglingCount: 2, unusedCount: 5 });
    listAnswer = async () => {
      await gate;
      return Response.json(body);
    };
    mount();
    const before = within(await chips()).getAllByRole("button");
    expect(before.map((b) => b.textContent)).toEqual(["Dangling", "Unused"]);
    release();
    await within(await chips()).findByRole("button", { name: "Unused 5" });
    const after = within(await chips()).getAllByRole("button");
    expect(after.map((b) => b.textContent)).toEqual(["Dangling 2", "Unused 5"]);
  });

  it("writes unused=1 when it is pressed", async () => {
    body = list([image(1)], { unusedCount: 1 });
    mount();
    const chip = await screen.findByRole("button", { name: "Unused 1" });
    expect(chip.getAttribute("aria-pressed")).toBe("false");
    fireEvent.click(chip);
    expect(changes).toEqual([{ unused: 1 }]);
  });

  it("is pressed with a ring when unused is in the address, and asks the server for it", async () => {
    search = { unused: 1 };
    body = list([image(1)], { unusedCount: 1, unfilteredTotal: 4 });
    mount();
    const chip = await screen.findByRole("button", { name: "Unused 1" });
    expect(chip.getAttribute("aria-pressed")).toBe("true");
    expect(chip.className).toContain("aria-pressed:border-ring");
    expect(chip.className).toContain("aria-pressed:text-ring");
    expect(chip.className).toContain("max-md:h-11");
    expect(urls.some((u) => u.includes("unused=true"))).toBe(true);
    fireEvent.click(chip);
    expect(changes.at(-1)).toEqual({ unused: undefined });
  });

  it("asks for both when both are on, and Clear filters clears both", async () => {
    search = { dangling: 1, unused: 1 };
    mount();
    await screen.findByText("app-1:1");
    expect(urls.some((u) => u.includes("dangling=true") && u.includes("unused=true"))).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(changes.at(-1)).toEqual({
      q: undefined,
      dangling: undefined,
      unused: undefined,
      node: undefined,
    });
  });

  it("reads unused=1 from the address as the number or the text, and drops anything else", () => {
    expect(imageSearchSchema.parse({ unused: 1 }).unused).toBe(1);
    expect(imageSearchSchema.parse({ unused: "1" }).unused).toBe(1);
    expect(imageSearchSchema.parse({ unused: 0 }).unused).toBeUndefined();
    expect(imageSearchSchema.parse({ unused: true }).unused).toBeUndefined();
  });
});

describe("ImageList rows a bulk delete can take", () => {
  beforeEach(() => {
    swarmEnv = true;
    const merged = (n: number, nodes: Holder[]) => image(n, { node: "", nodeId: "", nodes });
    body = list(
      [
        merged(1, [node("node-1")]),
        merged(2, [node("node-1", byStack), node("node-2", byStack)]),
        merged(3, [node("node-1"), node("node-2", byStack)]),
      ],
      {
        nodes: ["node-1", "node-2"],
        nodeRefs: [node("node-1"), node("node-2")],
        nodeCount: 2,
        deletableCount: 2,
      },
    );
  });

  it("can tick a tagged row that has a free copy, and not one held on every node", async () => {
    mount();
    const free = await boxOf("app-1:1");
    fireEvent.click(free);
    await waitFor(() => expect(free.getAttribute("aria-checked")).toBe("true"));
    const held = await boxOf("app-2:1");
    expect(held.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(held);
    expect(held.getAttribute("aria-checked")).toBe("false");
    const some = await boxOf("app-3:1");
    expect(some.getAttribute("aria-disabled")).toBeNull();
  });

  it("says how many copies can go on a row where only some can, and gives it no reason line", async () => {
    mount();
    const some = await row("app-3:1");
    expect(within(some).getByText("1 of 2 can be deleted")).toBeTruthy();
    expect((await usedByOf("app-3:1")).textContent).toBe("Not in use");
    expect(within(await row("app-1:1")).queryByText(/can be deleted/)).toBeNull();
    expect(within(await row("app-2:1")).queryByText(/can be deleted/)).toBeNull();
  });

  it("sends only the free copy of such a row, and lists the other as skipped", async () => {
    mount();
    fireEvent.click(await boxOf("app-3:1"));
    fireEvent.click(await screen.findByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Delete 1 image?")).toBeTruthy();
    expect(within(dialog).getAllByText("Skipped: named by stack shop").length).toBeGreaterThan(0);
    fireEvent.change(within(dialog).getByRole("textbox"), {
      target: { value: "delete 1 image" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete 1 image" }));
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0]?.scope).toBe("unused");
    expect(posts[0]?.targets).toEqual([{ nodeId: "node-1-id", imageId: `sha256:${hex(3)}` }]);
  });

  it("selects every row that has a free copy from the header checkbox", async () => {
    mount();
    await screen.findByText("app-1:1");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all unused images" }));
    expect(await screen.findByText("2 selected")).toBeTruthy();
  });

  it("keeps a ticked row ticked when it becomes held, and lets it be unticked", async () => {
    mount();
    const box = await boxOf("app-1:1");
    fireEvent.click(box);
    await waitFor(() => expect(box.getAttribute("aria-checked")).toBe("true"));
    body = {
      ...body,
      items: (body.items as { id: string }[]).map((i) =>
        i.id === `sha256:${hex(1)}` ? { ...i, nodes: [node("node-1", byStack)] } : i,
      ),
    };
    await refetch();
    // The reason arrives under the row, in place.
    expect(await within(await row("app-1:1")).findByText("Named by stack shop")).toBeTruthy();
    expect((await row("app-1:1")).getAttribute("data-changed")).toBe("true");
    const after = await boxOf("app-1:1");
    expect(after.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Nothing to remove")).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    fireEvent.click(await boxOf("app-1:1"));
    await waitFor(() => expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull());
  });
});

describe("ImageList reasons on a row", () => {
  const until = "2026-12-22T14:05:00Z";

  // The row's block, the sentence its checkbox gives, and the second line of Used by.
  const cases: [string, Block, string, string][] = [
    [
      "stack",
      byStack,
      "Stack shop names it. Take it out of the stack and deploy to free it.",
      "Named by stack shop",
    ],
    [
      "three stacks",
      { code: "named_by_stack", users: users("stack", "shop", "blog", "wiki"), userCount: 3 },
      "Stack shop and 2 more name it. Take it out of them and deploy to free it.",
      "Named by stack shop +2",
    ],
    [
      "previous version",
      { code: "image_in_use", users: users("previous_service", "api") },
      "Service api needs it to roll back. It's freed when the service is updated again.",
      "Previous version of service api",
    ],
    [
      "scan",
      { code: "image_in_use", users: users("scan", "") },
      "A vulnerability scan is reading it. Try again when the scan finishes.",
      "Being scanned",
    ],
    [
      "keep",
      { code: "kept", source: "janitor" },
      "Kept on the Janitor page. Choose Stop keeping there to free it.",
      "Kept",
    ],
    [
      "too new",
      { code: "recently_pulled", until },
      `Pulled, tagged or first seen under an hour ago. Deletable after ${formatClock(until)}.`,
      `Deletable after ${formatClock(until)}`,
    ],
    [
      "cannot tell",
      { code: "cannot_tell", source: "services" },
      "Can't tell which services use it, because no swarm manager has answered. Try again when one is connected.",
      "Can't tell if it's used",
    ],
  ];

  it.each(cases)("says %s in full on the checkbox and in short under Used by", async (...c) => {
    const [, blocked, full, short] = c;
    body = list([image(1, { unused: false, nodes: [node("node-1", blocked)] })]);
    mount();
    const box = await boxOf("app-1:1");
    expect(box.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOfBox(box)).toBe(full);
    const cell = await usedByOf("app-1:1");
    expect(within(cell).getByText("Not in use")).toBeTruthy();
    const line = within(cell).getByText(short);
    expect(line.className).toContain("text-xs");
    expect(line.className).toContain("text-muted-foreground");
    expect(line.className).toContain("truncate");
    fireEvent.focus(line);
    expect((await screen.findByRole("tooltip")).textContent).toContain(short);
  });

  it("adds no line when the first one already counts the container that holds it", async () => {
    body = list([
      image(1, { unused: false, usedByContainers: 1, nodes: [node("node-1", byContainer, 1)] }),
    ]);
    mount();
    expect(reasonOfBox(await boxOf("app-1:1"))).toBe(
      "Used by container web. Remove the container first.",
    );
    expect((await usedByOf("app-1:1")).textContent).toBe("1 container");
  });

  it("adds no line when the first one already counts the service that holds it", async () => {
    swarmEnv = true;
    const blocked = { code: "image_in_use", users: users("service", "api") };
    body = list([image(1, { unused: false, usedByServices: 1, nodes: [node("node-1", blocked)] })]);
    mount();
    await boxOf("app-1:1");
    expect((await usedByOf("app-1:1")).textContent).toBe("0 containers, 1 service");
  });

  it("adds the line when a container holds it that the first line does not count", async () => {
    body = list([image(1, { unused: false, nodes: [node("node-1", byContainer)] })]);
    mount();
    await boxOf("app-1:1");
    expect((await usedByOf("app-1:1")).textContent).toBe("Not in useUsed by a container");
  });

  it("names the node of the first reason in the server's order when the nodes differ", async () => {
    swarmEnv = true;
    body = list(
      [
        image(1, {
          node: "",
          nodeId: "",
          unused: false,
          nodes: [node("node-1", { code: "kept", source: "label" }), node("node-2", byStack)],
        }),
      ],
      { nodeRefs: [node("node-1"), node("node-2")], nodeCount: 2 },
    );
    mount();
    expect(reasonOfBox(await boxOf("app-1:1"))).toBe(
      "On node-2: Stack shop names it. Take it out of the stack and deploy to free it.",
    );
    expect(within(await usedByOf("app-1:1")).getByText("Named by stack shop")).toBeTruthy();
  });

  it("names no node when every node gives the same reason", async () => {
    swarmEnv = true;
    body = list(
      [
        image(1, {
          node: "",
          nodeId: "",
          unused: false,
          nodes: [node("node-1", byStack), node("node-2", byStack)],
        }),
      ],
      { nodeRefs: [node("node-1"), node("node-2")], nodeCount: 2 },
    );
    mount();
    expect(reasonOfBox(await boxOf("app-1:1"))).toBe(
      "Stack shop names it. Take it out of the stack and deploy to free it.",
    );
  });
});

describe("ImageList empty states of the chips", () => {
  const BODY =
    "Only tagged images that can be deleted show here. One that a container, service or stack holds, that is kept, or that is too new isn't listed. Clear the filter to see why each one is held.";

  it.each([
    ["Unused alone", { unused: 1 }, "No unused images"],
    ["both chips", { dangling: 1, unused: 1 }, "No dangling or unused images"],
  ] as const)("says why nothing is listed with %s, with Clear filters", async (...c) => {
    const [, on, title] = c;
    search = { ...on };
    body = list([], { unfilteredTotal: 3 });
    mount();
    const heading = await screen.findByRole("heading", { name: title });
    const empty = heading.closest('[data-slot="empty"]') as HTMLElement;
    expect(within(empty).getByText(BODY)).toBeTruthy();
    fireEvent.click(within(empty).getByRole("button", { name: "Clear filters" }));
    expect(changes.at(-1)).toEqual({
      q: undefined,
      dangling: undefined,
      unused: undefined,
      node: undefined,
    });
  });
});

describe("ImageList notices", () => {
  const stacks = (...names: string[]) => names.map((name) => ({ id: `id-${name}`, name }));
  const alerts = () =>
    [...document.querySelectorAll<HTMLElement>('[data-slot="alert"]')].map((a) => a.textContent);

  it("names one stack that cannot be read and links it", async () => {
    body = list([image(1)], { unreadableStacks: stacks("shop") });
    mount();
    expect(
      await screen.findByText(
        "TierPlan can't work out which images stack shop names, so it can't tell which images are unused. No image can be bulk-deleted until you fix it.",
      ),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open stack shop" });
    expect(link.getAttribute("href")).toBe(`/env/${ENV}/stacks/id-shop`);
    expect(link.className).toContain("max-md:min-h-11");
    // Above the table.
    expect(
      link.compareDocumentPosition(screen.getByRole("table")) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it("names every one of five stacks and links the first three", async () => {
    body = list([image(1)], { unreadableStacks: stacks("a1", "b2", "c3", "d4", "e5") });
    mount();
    expect(
      await screen.findByText(
        "TierPlan can't work out which images 5 stacks name (a1, b2, c3, d4, e5), so it can't tell which images are unused. No image can be bulk-deleted until you fix them.",
      ),
    ).toBeTruthy();
    expect(screen.getAllByRole("link", { name: /^Open stack / }).map((l) => l.textContent)).toEqual(
      ["Open stack a1", "Open stack b2", "Open stack c3"],
    );
  });

  it("says when no swarm manager has answered", async () => {
    swarmEnv = true;
    body = list([image(1)], { servicesUnread: true });
    mount();
    expect(
      await screen.findByText(
        "No swarm manager has answered, so TierPlan can't tell which images services use. No image can be bulk-deleted until one does.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("link", { name: /^Open stack / })).toBeNull();
  });

  it("draws a stack's name as text", async () => {
    body = list([image(1)], {
      unreadableStacks: [{ id: "s1", name: '<img src="x">' }],
    });
    mount();
    expect(await screen.findByRole("link", { name: 'Open stack <img src="x">' })).toBeTruthy();
    expect(document.querySelector('img[src="x"]')).toBeNull();
  });

  it("draws none when there is nothing to say", async () => {
    mount();
    await screen.findByText("app-1:1");
    expect(alerts()).toEqual([]);
  });

  it("draws none while the list is loading", async () => {
    listAnswer = () => new Promise<Response>(() => undefined);
    mount();
    await screen.findByRole("searchbox", { name: "Search images" });
    expect(alerts()).toEqual([]);
  });
});

describe("ImageList for a viewer", () => {
  it("shows the chips and the reasons, and Remove… says what it needs", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    body = list([image(1), image(2, { unused: false, nodes: [node("node-1", byStack)] })], {
      unusedCount: 1,
    });
    mount();
    expect(await screen.findByRole("button", { name: "Unused 1" })).toBeTruthy();
    expect(within(await usedByOf("app-2:1")).getByText("Named by stack shop")).toBeTruthy();
    fireEvent.click(await boxOf("app-1:1"));
    const bar = await screen.findByRole("toolbar", { name: "Bulk actions" });
    const remove = within(bar).getByRole("button", { name: "Remove…" });
    expect(remove.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOfBox(remove)).toMatch(/Operator/);
  });

  it("gives the read-only reason when every selected row is read-only", async () => {
    body = list([image(1, { readOnly: true }), image(2)]);
    mount();
    fireEvent.click(await boxOf("app-1:1"));
    const bar = await screen.findByRole("toolbar", { name: "Bulk actions" });
    const remove = () => within(bar).getByRole("button", { name: "Remove…" });
    expect(reasonOfBox(remove())).toBe("This host is read-only (set on the host)");
    fireEvent.click(await boxOf("app-2:1"));
    await waitFor(() => expect(remove().getAttribute("aria-disabled")).toBeNull());
  });
});

// A server with more rows than one answer holds: it answers size of them from offset on, as the
// real one does past its 500. The list's own read sends no offset; a page read for Select all does.
function paged(
  items: readonly ReturnType<typeof image>[],
  size: number,
  extra: Record<string, unknown> = {},
) {
  const deletable = items.filter((i) => i.nodes.some((n) => !n.blocked)).length;
  return (url: URL) => {
    const offset = Number(url.searchParams.get("offset") ?? 0);
    const page = items.slice(offset, offset + size);
    return Response.json(
      list(page, {
        total: items.length,
        unfilteredTotal: items.length,
        truncated: offset + page.length < items.length,
        deletableCount: deletable,
        unusedCount: deletable,
        ...extra,
      }),
    );
  };
}

const rows = (count: number) => Array.from({ length: count }, (_, i) => image(i + 1));
const heldImage = (n: number) => image(n, { unused: false, nodes: [node("node-1", byStack)] });

// The offsets the pages for Select all were asked at, in order.
const offsets = () =>
  urls
    .map((u) => new URL(u, "http://tierplan.test"))
    .filter((u) => u.searchParams.has("offset"))
    .map((u) => Number(u.searchParams.get("offset")));

async function selectShown() {
  await screen.findByText("app-1:1");
  fireEvent.click(screen.getByRole("checkbox", { name: "Select all unused images" }));
  return screen.findByRole("toolbar", { name: "Bulk actions" });
}

describe("ImageList Select all past the rows shown", () => {
  const FAILED = "Couldn't read every image, so no more were selected. Try again.";

  // A gate on one page, so what happens while it is out can be looked at.
  function holding(at: number, answer: (url: URL) => Response) {
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    listAnswer = async (url) => {
      if (url.searchParams.get("offset") === String(at)) await gate;
      return answer(url);
    };
    return () => release();
  }

  it("reads 1,203 rows in three pages with the filters, and deletes rows not on screen", async () => {
    search = { unused: 1, q: "app" };
    listAnswer = paged(rows(1203), 500);
    mount();
    const bar = await selectShown();
    expect(within(bar).getByText("500 selected")).toBeTruthy();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 1,203" }));
    expect(await screen.findByText("1,203 selected")).toBeTruthy();
    expect(offsets()).toEqual([0, 500, 1000]);
    for (const u of urls.filter((u) => u.includes("offset="))) {
      expect(u).toContain("unused=true");
      expect(u).toContain("q=app");
    }
    expect(screen.queryByRole("button", { name: /^Select all \d/ })).toBeNull();
    expect(screen.queryByText("app-1203:1")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Delete 1203 images?")).toBeTruthy();
    expect(within(dialog).getByText("app-1203:1")).toBeTruthy();
  }, 120_000);

  it("selects no held row it read, and keeps what was ticked before", async () => {
    listAnswer = paged([image(1), image(2), image(3), heldImage(4), image(5), heldImage(6)], 2);
    mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 4" }));
    expect(await screen.findByText("4 selected")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Select all \d/ })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    for (const name of ["app-1:1", "app-2:1", "app-3:1", "app-5:1"]) {
      expect(within(dialog).getByText(name)).toBeTruthy();
    }
    expect(within(dialog).queryByText("app-4:1")).toBeNull();
    expect(within(dialog).queryByText("app-6:1")).toBeNull();
  });

  it("drops the rows it read for the last filter when the filter changes", async () => {
    const other = paged([image(100)], 2);
    const all = paged(rows(6), 2);
    listAnswer = (url) => (url.searchParams.has("q") ? other(url) : all(url));
    const view = mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    expect(await screen.findByText("6 selected")).toBeTruthy();
    search = { q: "other" };
    view.rerender(ui());
    await screen.findByText("app-100:1");
    await waitFor(() => expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull());
  });

  it("keeps a row ticked earlier and not shown that a second read finds held", async () => {
    listAnswer = paged(rows(6), 2);
    mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    expect(await screen.findByText("6 selected")).toBeTruthy();
    // Row 5, which is not shown, becomes held, and two rows arrive.
    const after = rows(8).map((r, i) => (i === 4 ? heldImage(5) : r));
    listAnswer = paged(after, 2);
    await refetch();
    fireEvent.click(await screen.findByRole("button", { name: "Select all 7" }));
    expect(await screen.findByText("8 selected")).toBeTruthy();
  });

  it("says Selecting… while it reads, and ignores a second press", async () => {
    const release = holding(2, paged(rows(6), 2));
    mount();
    const bar = await selectShown();
    const button = within(bar).getByRole("button", { name: "Select all 6" });
    button.focus();
    fireEvent.click(button);
    await waitFor(() => expect(button.textContent).toBe("Selecting…"));
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.isConnected).toBe(true);
    expect(document.activeElement).toBe(button);
    await waitFor(() => expect(offsets()).toEqual([0, 2]));
    fireEvent.click(button);
    release();
    expect(await screen.findByText("6 selected")).toBeTruthy();
    expect(offsets()).toEqual([0, 2, 4]);
  });

  it("selects nothing more when the third page fails, and says so", async () => {
    // The app's client retries a query once: a page read for Select all is not retried.
    client.setDefaultOptions({ queries: { retry: 1, retryDelay: 0 } });
    const answer = paged(rows(6), 2);
    listAnswer = (url) =>
      url.searchParams.get("offset") === "4" ? Response.json({}, { status: 500 }) : answer(url);
    mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    expect(await screen.findByText(FAILED)).toBeTruthy();
    expect(screen.getByText("2 selected")).toBeTruthy();
    expect(offsets()).toEqual([0, 2, 4]);
    // The list itself is as it was, and the offer stands.
    expect(screen.queryByText("Couldn't load images.")).toBeNull();
    const again = within(bar).getByRole("button", { name: "Select all 6" });
    expect(again.getAttribute("aria-disabled")).toBeNull();
  });

  it.each([
    ["a middle page", 2, [0, 2]],
    ["the last page", 4, [0, 2, 4]],
  ])("drops the answer when the filter changes while %s is out", async (_, at, asked) => {
    const other = paged([image(100), image(101)], 2);
    const all = paged(rows(6), 2);
    const release = holding(at, (url) => (url.searchParams.has("q") ? other(url) : all(url)));
    const view = mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    await waitFor(() => expect(offsets()).toEqual(asked));
    search = { q: "other" };
    view.rerender(ui());
    await screen.findByText("app-100:1");
    await act(async () => {
      release();
    });
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryByRole("toolbar", { name: "Bulk actions" })).toBeNull();
    expect(screen.queryByText(FAILED)).toBeNull();
    // No page of a list nobody is looking at is asked for.
    expect(offsets()).toEqual(asked);
  });
});

describe("ImageList a change to the selection while Select all reads", () => {
  // The two rows shown are ticked and Select all is held on its second page.
  async function reading() {
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const answer = paged(rows(6), 2);
    listAnswer = async (url) => {
      if (url.searchParams.get("offset") === "2") await gate;
      return answer(url);
    };
    mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    await waitFor(() => expect(offsets()).toEqual([0, 2]));
    return async () => {
      await act(async () => {
        release();
      });
      await waitFor(() => expect(client.isFetching()).toBe(0));
    };
  }

  const toolbar = () => screen.queryByRole("toolbar", { name: "Bulk actions" });

  it.each([
    [
      "Clear selection",
      async () => fireEvent.click(screen.getByRole("button", { name: "Clear selection" })),
    ],
    ["Escape", async () => fireEvent.keyDown(await boxOf("app-1:1"), { key: "Escape" })],
  ])("selects nothing after %s", async (_, change) => {
    const done = await reading();
    await change();
    await waitFor(() => expect(toolbar()).toBeNull());
    await done();
    expect(toolbar()).toBeNull();
    expect(offsets()).toEqual([0, 2]);
  });

  it("adds nothing after a row is unticked", async () => {
    const done = await reading();
    fireEvent.click(await boxOf("app-1:1"));
    await done();
    expect(await screen.findByText("1 selected")).toBeTruthy();
  });

  it("selects nothing after a delete is confirmed", async () => {
    const done = await reading();
    fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.change(within(dialog).getByRole("textbox"), {
      target: { value: "delete 2 images" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete 2 images" }));
    await waitFor(() => expect(toolbar()).toBeNull());
    await done();
    expect(toolbar()).toBeNull();
  });
});

describe("ImageList rows not shown are read again before the delete dialog", () => {
  const AGAIN = "Couldn't read the selected images again, so nothing was opened. Try again.";
  const removeButton = () =>
    within(screen.getByRole("toolbar", { name: "Bulk actions" })).getByRole("button", {
      name: /^(Remove…|Reading…)$/,
    });

  // Six rows, the list showing two, and all of them chosen.
  async function allSix() {
    listAnswer = paged(rows(6), 2);
    mount();
    const bar = await selectShown();
    fireEvent.click(within(bar).getByRole("button", { name: "Select all 6" }));
    expect(await screen.findByText("6 selected")).toBeTruthy();
    urls = [];
  }

  it("builds the dialog from the new answer: gone rows out, names and holds as they are", async () => {
    search = { unused: 1, q: "app" };
    await allSix();
    const after = rows(6)
      .filter((_, i) => i !== 4)
      .map((r) => {
        if (r.id === `sha256:${hex(4)}`) return { ...r, repoTags: ["app-4:1", "app-4:new"] };
        if (r.id === `sha256:${hex(6)}`) return heldImage(6);
        return r;
      });
    listAnswer = paged(after, 2);
    fireEvent.click(removeButton());
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Delete 4 images?")).toBeTruthy();
    expect(within(dialog).queryByText("app-5:1")).toBeNull();
    expect(within(dialog).getByText("app-4:new")).toBeTruthy();
    const held = within(dialog).getByText("app-6:1").closest("tr") as HTMLElement;
    expect(held.getAttribute("data-skipped")).toBe("true");
    expect(held.textContent).toContain("Skipped: named by stack shop");
    // Read without the search and the chips: a row they no longer match is still there.
    expect(offsets()).toEqual([0, 2, 4]);
    for (const u of urls.filter((u) => u.includes("offset="))) {
      expect(u).not.toContain("unused=");
      expect(u).not.toContain("q=");
    }
  });

  it("keeps a row whose copies changed", async () => {
    swarmEnv = true;
    await allSix();
    const after = rows(6).map((r) =>
      r.id === `sha256:${hex(5)}`
        ? { ...r, node: "", nodeId: "", nodes: [node("node-1"), node("node-2")] }
        : r,
    );
    listAnswer = paged(after, 2);
    fireEvent.click(removeButton());
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Delete 7 images?")).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(await screen.findByText("6 selected")).toBeTruthy();
  });

  it("is busy while it reads, and reads once", async () => {
    await allSix();
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const answer = paged(rows(6), 2);
    listAnswer = async (url) => {
      await gate;
      return answer(url);
    };
    const press = removeButton();
    fireEvent.click(press);
    await waitFor(() => expect(press.textContent).toBe("Reading…"));
    expect(press.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(press);
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await act(async () => {
      release();
    });
    expect(await screen.findByRole("alertdialog")).toBeTruthy();
    expect(offsets()).toEqual([0, 2, 4]);
  });

  it("says so when the read fails, and opens nothing on the old rows", async () => {
    await allSix();
    listAnswer = () => Response.json({}, { status: 500 });
    fireEvent.click(removeButton());
    expect(await screen.findByText(AGAIN)).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(removeButton().textContent).toBe("Remove…"));
    expect(screen.getByText("6 selected")).toBeTruthy();
  });

  it("opens nothing when the selection was cleared during the read", async () => {
    await allSix();
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const answer = paged(rows(6), 2);
    listAnswer = async (url) => {
      await gate;
      return answer(url);
    };
    fireEvent.click(removeButton());
    fireEvent.click(screen.getByRole("button", { name: "Clear selection" }));
    await act(async () => {
      release();
    });
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(screen.queryByText(AGAIN)).toBeNull();
  });

  it("says they are gone when none is left", async () => {
    await allSix();
    listAnswer = paged([], 2);
    fireEvent.click(removeButton());
    expect(await screen.findByText("The selected images are already gone.")).toBeTruthy();
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("reads nothing when every selected row is shown", async () => {
    mount();
    fireEvent.click(await boxOf("app-1:1"));
    fireEvent.click(removeButton());
    expect(await screen.findByRole("alertdialog")).toBeTruthy();
    expect(offsets()).toEqual([]);
  });
});

describe("ImageList cap note", () => {
  it("says Select all still covers every match past 500 rows", async () => {
    listAnswer = paged(rows(3), 2, { total: 1203 });
    mount();
    expect(
      await screen.findByText(
        "Showing the first 500 of 1,203. Narrow the search to see the rest. Select all still covers every match.",
      ),
    ).toBeTruthy();
  });
});
