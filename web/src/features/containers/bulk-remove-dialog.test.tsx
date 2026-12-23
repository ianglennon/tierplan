// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { environmentsQuery } from "@/api/environments";
import { type ContainerRow, listKey } from "@/api/resources";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ActionDialog } from "@/features/containers/action-dialog";
import { type BulkReport, BulkResultDialog } from "@/features/containers/bulk-result-dialog";
import { type PendingApi, PendingContext } from "@/features/containers/pending";
import "@/i18n";
import { makeMe } from "@/test-me";

// The bulk Remove of containers: what goes, what stays and why, and what a stack will need
// afterwards (D-19 to D-22).

const ENV = "e1";

function row(name: string, extra: Partial<ContainerRow> = {}): ContainerRow {
  return {
    node: "node-1",
    nodeId: "n1",
    id: `id-${name}`,
    name,
    state: "exited",
    status: "Exited (0) 3 days ago",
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

const running = (name: string, extra: Partial<ContainerRow> = {}) =>
  row(name, { state: "running", status: "Up 2 hours", ...extra });

// A container of a standalone TierPlan stack that is not stopped.
const ofStack = (name: string, project: string, extra: Partial<ContainerRow> = {}) =>
  row(name, { project, tierplanStackId: `s-${project}`, stackNeedsDeploy: true, ...extra });

interface Sent {
  path: string;
  body?: { targets: { nodeId: string; id: string }[]; [k: string]: unknown };
}

let sent: Sent[];
let answer: (req: Sent) => Response | Promise<Response>;
let client: QueryClient;

const api: PendingApi = { mark: () => {}, release: () => {} };

const allDone = (req: Sent) =>
  Response.json({
    bulkId: req.body?.bulkId,
    results: (req.body?.targets ?? []).map((t) => ({
      nodeId: "n1",
      id: t.id,
      name: t.id.replace("id-", ""),
      result: "done",
    })),
  });

beforeEach(() => {
  sent = [];
  answer = allDone;
  client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Number.POSITIVE_INFINITY } },
  });
  client.setQueryData(environmentsQuery.queryKey, { items: [] } as never);
  client.setQueryData(["me"], makeMe({ envs: { [ENV]: "operator" } }));
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const entry: Sent = {
        path: new URL(req.url).pathname,
        body: req.method === "POST" ? await req.clone().json() : undefined,
      };
      sent.push(entry);
      if (entry.path.startsWith(`/api/env/${ENV}/containers/`) && req.method === "POST")
        return answer(entry);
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

const posts = () => sent.filter((s) => s.path.includes("/containers/") && s.body !== undefined);
const body = () => posts()[0]?.body as NonNullable<Sent["body"]>;
const ids = () => posts().flatMap((p) => p.body?.targets.map((t) => t.id) ?? []);

type Props = Partial<Parameters<typeof ActionDialog>[0]>;

function mount(rows: ContainerRow[], props: Props = {}) {
  const onClose = vi.fn();
  const onDone = vi.fn();
  function Host({ rows, props }: { rows: ContainerRow[]; props: Props }) {
    const [report, setReport] = useState<BulkReport | null>(null);
    const [open, setOpen] = useState(true);
    return (
      <>
        <button type="button" onClick={() => setOpen(true)}>
          reopen
        </button>
        <ActionDialog
          envId={ENV}
          verb="remove"
          bulk
          rows={rows}
          open={open}
          onClose={() => {
            setOpen(false);
            onClose();
          }}
          onDone={onDone}
          onDetails={setReport}
          {...props}
        />
        <BulkResultDialog envId={ENV} report={report} stacked onClose={() => setReport(null)} />
      </>
    );
  }
  const tree = (rows: ContainerRow[], props: Props) => (
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <PendingContext.Provider value={api}>
          <Host rows={rows} props={props} />
        </PendingContext.Provider>
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>
  );
  const view = render(tree(rows, props));
  return { onClose, onDone, change: (next: ContainerRow[]) => view.rerender(tree(next, props)) };
}

const dialogOf = (name: string) => screen.findByRole("alertdialog", { name });
const press = (dialog: HTMLElement, name: string) =>
  fireEvent.click(within(dialog).getByRole("button", { name }));
const forceBox = (dialog: HTMLElement) =>
  within(dialog).queryByRole("checkbox", { name: "Force (stop if running)" });
const volumesBox = (dialog: HTMLElement) =>
  within(dialog).queryByRole("checkbox", { name: "Also remove anonymous volumes" });
const listRows = (dialog: HTMLElement) => within(dialog).getAllByRole("row").slice(1);
// The first cell without the node and note that stand under the name on a narrow screen.
const lines = (r: HTMLElement) =>
  [...(r as HTMLTableRowElement).cells].map((c) =>
    [...c.childNodes]
      .filter((n) => !(n instanceof HTMLElement && n.className.includes("md:hidden")))
      .map((n) => n.textContent),
  );
const warnings = (dialog: HTMLElement) =>
  within(dialog)
    .queryAllByRole("note")
    .map((n) => n.textContent);

const KEPT_ONE = "The container and its logs are deleted. Its image and volumes are kept.";
const KEPT_MANY = "The containers and their logs are deleted. Their images and volumes are kept.";
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

describe("bulk Remove: stopped containers", () => {
  it("asks 'Remove 3 containers?', keeps volumes, draws no Force and sends force false with its own bulkId", async () => {
    const { onDone } = mount([row("a"), row("b"), row("c", { state: "dead", status: "Dead" })]);
    const dialog = await dialogOf("Remove 3 containers?");
    expect(dialog.textContent).toContain(KEPT_MANY);
    expect(forceBox(dialog)).toBeNull();
    expect(volumesBox(dialog)?.getAttribute("aria-checked")).toBe("false");
    press(dialog, "Remove 3 containers");
    expect(await screen.findByText("Removed 3 containers.")).toBeTruthy();
    expect(posts()).toHaveLength(1);
    expect(body().force).toBe(false);
    expect(body().removeVolumes).toBe(false);
    expect(body().bulkId).toMatch(UUID);
    expect(ids()).toEqual(["id-a", "id-b", "id-c"]);
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it("sends 60 containers in three requests that carry the same bulkId from the first", async () => {
    mount(Array.from({ length: 60 }, (_, i) => row(`c${i}`)));
    press(await dialogOf("Remove 60 containers?"), "Remove 60 containers");
    await waitFor(() => expect(posts()).toHaveLength(3));
    const bulkIds = posts().map((p) => p.body?.bulkId);
    expect(bulkIds[0]).toMatch(UUID);
    expect(new Set(bulkIds).size).toBe(1);
    expect(ids()).toHaveLength(60);
  });

  it("makes a new bulkId for the next operation", async () => {
    mount([row("a")]);
    press(await dialogOf("Remove 1 container?"), "Remove 1 container");
    await waitFor(() => expect(posts()).toHaveLength(1));
    fireEvent.click(await screen.findByRole("button", { name: "reopen" }));
    press(await dialogOf("Remove 1 container?"), "Remove 1 container");
    await waitFor(() => expect(posts()).toHaveLength(2));
    expect(posts()[1]?.body?.bulkId).not.toBe(posts()[0]?.body?.bulkId);
  });

  it("is a bulk with one container: the list, the one form and a bulkId", async () => {
    mount([row("a")]);
    const dialog = await dialogOf("Remove 1 container?");
    expect(dialog.textContent).toContain(KEPT_ONE);
    expect(listRows(dialog)).toHaveLength(1);
    press(dialog, "Remove 1 container");
    expect(await screen.findByText("Removed 1 container.")).toBeTruthy();
    expect(body().bulkId).toMatch(UUID);
  });

  it("stays a single remove without bulk: its own dialog and no bulkId", async () => {
    mount([row("a")], { bulk: false });
    const dialog = await dialogOf("Remove a?");
    expect(within(dialog).queryByRole("table")).toBeNull();
    expect(forceBox(dialog)).not.toBeNull();
    press(dialog, "Remove container");
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(body()).not.toHaveProperty("bulkId");
  });

  it("lists each container with its stack or project and Docker's status text", async () => {
    mount(
      [
        ofStack("shop-web", "shop", { status: "Exited (137) 2 hours ago" }),
        row("blog-web", { project: "blog" }),
        row("loose", { state: "dead", status: "Dead" }),
      ],
      { swarm: true },
    );
    const dialog = await dialogOf("Remove 3 containers?");
    expect(listRows(dialog).map((r) => lines(r))).toEqual([
      [["shop-web", "Stack shop · Exited (137) 2 hours ago"], ["node-1"], []],
      [["blog-web", "Project blog · Exited (0) 3 days ago"], ["node-1"], []],
      [["loose", "Dead"], ["node-1"], []],
    ]);
  });
});

describe("bulk Remove: what is left out", () => {
  const skipped = [
    row("kept", { kept: true }),
    row("halted", { project: "old", tierplanStackId: "s-old", stackStopped: true }),
    row("going", { state: "removing", status: "Removal In Progress" }),
    row("helper", { selfKind: "update_helper" }),
    running("agent", { selfKind: "agent" }),
  ];
  const notes = [
    "Skipped: kept",
    "Skipped: stack is stopped",
    "Skipped: already being removed",
    "Skipped: update helper",
    "Skipped: TierPlan's own",
  ];

  it("shows each muted with its note, and neither counts nor sends it", async () => {
    mount([row("a"), ...skipped]);
    const dialog = await dialogOf("Remove 1 container?");
    const rest = listRows(dialog).slice(1);
    expect(rest.map((r) => r.hasAttribute("data-skipped"))).toEqual(notes.map(() => true));
    expect(rest.map((r) => (r as HTMLTableRowElement).cells[1]?.textContent)).toEqual(notes);
    // A running one that is not sent asks for no Force.
    expect(forceBox(dialog)).toBeNull();
    press(dialog, "Remove 1 container");
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(ids()).toEqual(["id-a"]);
  });

  it("says 'Nothing to remove', gives the reasons and has no confirm button when nothing can go", async () => {
    mount(skipped);
    const dialog = await dialogOf("Nothing to remove");
    expect(dialog.textContent).toContain(
      "None of the selected containers can be removed in bulk. Each one says why below.",
    );
    for (const note of notes) expect(dialog.textContent).toContain(note);
    expect(
      within(dialog)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["Cancel"]);
    expect(forceBox(dialog)).toBeNull();
    expect(volumesBox(dialog)).toBeNull();
  });

  it("never turns a selection of one kept container into a single remove", async () => {
    mount([row("kept", { kept: true })]);
    const dialog = await dialogOf("Nothing to remove");
    expect(within(dialog).queryByRole("button", { name: /^Remove/ })).toBeNull();
    expect(posts()).toEqual([]);
  });
});

describe("bulk Remove: Force", () => {
  it("is drawn for a running container, and the button waits for it", async () => {
    mount([row("a"), running("b")]);
    const dialog = await dialogOf("Remove 2 containers?");
    expect((listRows(dialog)[1] as HTMLTableRowElement).cells[1]?.textContent).toBe(
      "Running. Needs Force.",
    );
    const confirm = within(dialog).getByRole("button", { name: "Remove 2 containers" });
    expect(confirm.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(confirm);
    expect(posts()).toEqual([]);
    fireEvent.click(forceBox(dialog) as HTMLElement);
    await waitFor(() => expect(confirm.getAttribute("aria-disabled")).not.toBe("true"));
    fireEvent.click(confirm);
    // Force is for the running one: "a" goes without it, so if it has started since it is refused.
    await waitFor(() => expect(posts()).toHaveLength(2));
    const sent = posts().map((p) => p.body as NonNullable<Sent["body"]>);
    expect(sent.map((b) => [b.force, b.targets.map((x: { id: string }) => x.id)])).toEqual([
      [false, [row("a").id]],
      [true, [running("b").id]],
    ]);
    expect(sent[0]?.bulkId).toMatch(UUID);
    expect(sent[1]?.bulkId).toBe(sent[0]?.bulkId);
  });

  it("forgets a ticked Force once no container that is sent needs it", async () => {
    const { change } = mount([row("a"), running("b")]);
    const dialog = await dialogOf("Remove 2 containers?");
    fireEvent.click(forceBox(dialog) as HTMLElement);
    change([row("a")]);
    await dialogOf("Remove 1 container?");
    expect(forceBox(dialog)).toBeNull();
    press(dialog, "Remove 1 container");
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(body().force).toBe(false);
  });

  it("is off again, with the volumes box, after the dialog was closed", async () => {
    mount([row("a"), running("b")]);
    let dialog = await dialogOf("Remove 2 containers?");
    fireEvent.click(forceBox(dialog) as HTMLElement);
    fireEvent.click(volumesBox(dialog) as HTMLElement);
    press(dialog, "Cancel");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    fireEvent.click(screen.getByRole("button", { name: "reopen" }));
    dialog = await dialogOf("Remove 2 containers?");
    expect(forceBox(dialog)?.getAttribute("aria-checked")).toBe("false");
    expect(volumesBox(dialog)?.getAttribute("aria-checked")).toBe("false");
  });
});

describe("bulk Remove: volumes", () => {
  beforeEach(() => {
    client.setQueryData(
      ["me"],
      makeMe({ envs: { [ENV]: "operator" }, extras: { [ENV]: ["volumes.delete"] } }),
    );
  });

  it.each([
    [
      [row("a")],
      "Remove 1 container?",
      "The container, its logs and its anonymous volumes are deleted. Its image and named volumes are kept.",
    ],
    [
      [row("a"), row("b")],
      "Remove 2 containers?",
      "The containers, their logs and their anonymous volumes are deleted. Their images and named volumes are kept.",
    ],
  ])("says what goes when anonymous volumes are ticked (%#)", async (rows, title, text) => {
    mount(rows);
    const dialog = await dialogOf(title);
    fireEvent.click(volumesBox(dialog) as HTMLElement);
    await waitFor(() => expect(dialog.textContent).toContain(text));
    expect(dialog.textContent).not.toContain("and volumes are kept");
  });
});

describe("bulk Remove: the help of the volumes box", () => {
  const ONE =
    "Volumes Docker made for this container without a name. Named volumes are never removed.";
  const MANY =
    "Volumes Docker made for these containers without a name. Named volumes are never removed.";

  it.each([
    ["several are removed", [row("a"), row("b")], "Remove 2 containers?", MANY],
    ["one is removed", [row("a")], "Remove 1 container?", ONE],
    ["only one of several is", [row("a"), row("k", { kept: true })], "Remove 1 container?", ONE],
  ])("is worded for how many %s", async (_, rows, title, help) => {
    mount(rows);
    const dialog = await dialogOf(title);
    expect(within(dialog).getByText(help)).toBeTruthy();
  });
});

describe("bulk Remove: what a stack needs afterwards", () => {
  const several =
    "After this, 2 stacks need a Deploy (shop, blog). Start can't bring back a removed container.";

  it("names every stack that needs a Deploy and does not count its containers as projects", async () => {
    mount([ofStack("s1", "shop"), ofStack("s2", "shop"), ofStack("b1", "blog")]);
    expect(warnings(await dialogOf("Remove 3 containers?"))).toEqual([several]);
  });

  it("has the one-stack sentence, and still warns of the other projects", async () => {
    mount([ofStack("s1", "shop"), row("w", { project: "wiki" })]);
    expect(warnings(await dialogOf("Remove 2 containers?"))).toEqual([
      "After this, stack shop needs a Deploy. Start can't bring back a removed container.",
      "1 of these belongs to a project. The next deploy will recreate it.",
    ]);
  });

  it("does not warn for a container that stays", async () => {
    mount([row("a"), ofStack("s1", "shop", { kept: true })]);
    expect(warnings(await dialogOf("Remove 1 container?"))).toEqual([]);
  });

  it("warns a single remove too, in place of the project warning", async () => {
    mount([ofStack("s1", "shop")], { bulk: false });
    expect(warnings(await dialogOf("Remove s1?"))).toEqual([
      "After this, stack shop needs a Deploy. Start can't bring back a removed container.",
    ]);
  });

  it("warns a single remove that Start fails when the stack is stopped", async () => {
    mount([row("s1", { project: "shop", tierplanStackId: "s", stackStopped: true })], {
      bulk: false,
    });
    expect(warnings(await dialogOf("Remove s1?"))).toEqual([
      "Part of project shop. The next deploy will recreate it.",
      "Stack shop is stopped. Start fails without this container, so deploy the stack instead.",
    ]);
  });
});

describe("bulk Remove: task containers of swarm services", () => {
  const task = (name: string, state: ContainerRow["state"]) => row(name, { state, service: "web" });
  const WARNING = "Swarm will replace";

  it("says nothing of replacing for tasks that are over", async () => {
    mount([task("a", "exited"), task("b", "dead"), row("c")]);
    const dialog = await dialogOf("Remove 3 containers?");
    expect(warnings(dialog)).toEqual([]);
    expect(dialog.textContent).not.toContain(WARNING);
  });

  it("counts only the tasks that are running, paused or restarting", async () => {
    mount([
      task("a", "running"),
      task("b", "paused"),
      task("c", "restarting"),
      task("d", "exited"),
    ]);
    expect(warnings(await dialogOf("Remove 4 containers?"))).toEqual([
      "3 of these are tasks of swarm services. Swarm will replace them.",
    ]);
  });

  it("says nothing to a single remove of a task that is over", async () => {
    mount([task("a", "exited")], { bulk: false });
    expect(warnings(await dialogOf("Remove a?"))).toEqual([]);
  });
});

describe("bulk Remove: while it is being sent", () => {
  // Every request waits for the test to answer it.
  function holding() {
    const held: (() => void)[] = [];
    answer = (req) => new Promise<Response>((resolve) => held.push(() => resolve(allDone(req))));
    return held;
  }
  const cancel = (dialog: HTMLElement) => within(dialog).getByRole("button", { name: "Cancel" });
  const many = (n: number) => Array.from({ length: n }, (_, i) => row(`c${i}`));

  it("cannot be dismissed, and says that it is working", async () => {
    const held = holding();
    const { onClose } = mount(many(2));
    const dialog = await dialogOf("Remove 2 containers?");
    press(dialog, "Remove 2 containers");
    await waitFor(() => expect(held).toHaveLength(1));
    expect(await within(dialog).findByText("Removing…")).toBeTruthy();
    expect(dialog.querySelector('[data-slot="spinner"]')).not.toBeNull();
    expect(cancel(dialog).hasAttribute("disabled")).toBe(true);
    fireEvent.click(cancel(dialog));
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(onClose).not.toHaveBeenCalled();
    expect(screen.getByRole("alertdialog")).toBe(dialog);
    held[0]?.();
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
  });

  it("counts up over more than one request", async () => {
    const held = holding();
    mount(many(60));
    const dialog = await dialogOf("Remove 60 containers?");
    press(dialog, "Remove 60 containers");
    await waitFor(() => expect(held).toHaveLength(1));
    expect(await within(dialog).findByText("Removing… 0 of 60")).toBeTruthy();
    held[0]?.();
    expect(await within(dialog).findByText("Removing… 25 of 60")).toBeTruthy();
    await waitFor(() => expect(held).toHaveLength(2));
    held[1]?.();
    expect(await within(dialog).findByText("Removing… 50 of 60")).toBeTruthy();
    await waitFor(() => expect(held).toHaveLength(3));
    held[2]?.();
  });

  it.each([
    [
      "a bulk Stop",
      { verb: "stop" as const },
      many(2).map((r) => ({ ...r, state: "running" as const })),
      "Stop 2 containers?",
      "Stop 2 containers",
    ],
    ["a single remove", { bulk: false }, [row("a")], "Remove a?", "Remove container"],
  ])("leaves %s as it was: it can be closed", async (...c) => {
    const [, props, rows, title, confirm] = c;
    holding();
    const { onClose } = mount(rows, props);
    const dialog = await dialogOf(title);
    press(dialog, confirm);
    await waitFor(() => expect(posts()).toHaveLength(1));
    expect(cancel(dialog).hasAttribute("disabled")).toBe(false);
    fireEvent.click(cancel(dialog));
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

describe("the other actions from the bulk bar", () => {
  const one = () =>
    running("s1", { project: "shop", tierplanStackId: "s", stackNeedsDeploy: true });

  it.each([
    ["stop", "Stop s1?", "Stop container"],
    ["kill", "Kill s1?", "Kill container"],
  ] as const)(
    "are the single %s dialog for one container, with its options and no bulkId",
    async (...c) => {
      const [verb, title, confirm] = c;
      mount([one()], { verb });
      const dialog = await dialogOf(title);
      expect(within(dialog).queryByRole("table")).toBeNull();
      expect(within(dialog).getByRole("button", { name: "Advanced" })).toBeTruthy();
      expect(warnings(dialog)).toEqual(["Part of project shop. The next deploy will recreate it."]);
      press(dialog, confirm);
      await waitFor(() => expect(posts()).toHaveLength(1));
      expect(body()).not.toHaveProperty("bulkId");
    },
  );

  it("keep a failure of that one container inside the dialog", async () => {
    answer = (req) =>
      Response.json({
        results: [{ nodeId: "n1", id: req.body?.targets[0]?.id, name: "s1", result: "failed" }],
      });
    mount([one()], { verb: "stop" });
    const dialog = await dialogOf("Stop s1?");
    press(dialog, "Stop container");
    expect((await within(dialog).findByRole("alert")).textContent).toContain(
      "Something went wrong on the server.",
    );
  });

  it("keep their list and their warnings for two", async () => {
    mount([one(), running("s2")], { verb: "stop" });
    const dialog = await dialogOf("Stop 2 containers?");
    expect(lines(listRows(dialog)[0] as HTMLElement)).toEqual([["s1"], ["Part of project shop"]]);
  });
});

describe("bulk Remove: the results", () => {
  type Outcome = { result: "done" | "failed" | "skipped"; code?: string; detail?: string };

  // Answers each target as its name says, done unless told.
  const answering = (by: Record<string, Outcome>) => (req: Sent) =>
    Response.json({
      bulkId: req.body?.bulkId,
      results: (req.body?.targets ?? []).map((t) => {
        const name = t.id.replace("id-", "");
        return { nodeId: "n1", id: t.id, name, ...(by[name] ?? { result: "done" }) };
      }),
    });

  const many = (n: number) => Array.from({ length: n }, (_, i) => row(`c${i}`));

  async function remove(rows: ContainerRow[]) {
    mount(rows);
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /^Remove / }));
  }

  const results = () => screen.findByRole("dialog", { name: "Remove results" });
  const resultRows = (dialog: HTMLElement) =>
    within(dialog)
      .getAllByRole("row")
      .slice(1)
      .map((r) => {
        const cells = [...(r as HTMLTableRowElement).cells];
        // The name without the lines that stand under it on a narrow screen.
        return [cells[0]?.childNodes[0]?.textContent, cells[2]?.textContent, cells[3]?.textContent];
      });
  const toastType = (text: string) =>
    screen.getByText(text).closest("[data-sonner-toast]")?.getAttribute("data-type");

  it("says 'Removed 12 containers.' with no Details when all went", async () => {
    await remove(many(12));
    expect(await screen.findByText("Removed 12 containers.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Details" })).toBeNull();
    expect(screen.queryByRole("dialog", { name: "Remove results" })).toBeNull();
  });

  it("offers Details for rows that were never sent, and does not open them itself", async () => {
    await remove([...many(10), row("kept", { kept: true }), row("mine", { selfKind: "agent" })]);
    expect(await screen.findByText("Removed 10 containers. 2 skipped")).toBeTruthy();
    expect(toastType("Removed 10 containers. 2 skipped")).toBe("success");
    expect(screen.queryByRole("dialog", { name: "Remove results" })).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "Details" }));
    expect(resultRows(await results()).slice(10)).toEqual([
      [
        "kept",
        "Skipped",
        "Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.",
      ],
      ["mine", "Skipped", "One of TierPlan's own containers. It isn't removed in bulk."],
    ]);
  });

  it("reads a container that started in between as Skipped, and opens the results by itself", async () => {
    answer = answering({
      b: { result: "failed", code: "container_running", detail: "engine says no" },
    });
    await remove([row("a"), row("b"), row("kept", { kept: true })]);
    const dialog = await results();
    expect(resultRows(dialog)).toEqual([
      ["a", "Done", "\u2014"],
      ["b", "Skipped", "It's running now, so it was left alone."],
      [
        "kept",
        "Skipped",
        "Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.",
      ],
    ]);
    expect(dialog.textContent).not.toContain("engine says no");
    expect(dialog.textContent).not.toContain("Force");
    expect(screen.getByText("Removed 1 container. 2 skipped")).toBeTruthy();
    expect(toastType("Removed 1 container. 2 skipped")).toBe("success");
  });

  it("words every code the server can answer, and never its own detail", async () => {
    const codes = ["own_container", "kept", "stack_stopped", "update_in_progress", "cannot_tell"];
    answer = answering(
      Object.fromEntries(
        codes.map((code) => [code, { result: "skipped", code, detail: "engine says no" }]),
      ),
    );
    await remove(codes.map((code) => row(code, { project: "shop", tierplanStackId: "s" })));
    const dialog = await results();
    expect(resultRows(dialog).map((r) => r[2])).toEqual([
      "One of TierPlan's own containers. It isn't removed in bulk.",
      "Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.",
      "Stack shop is stopped and Start needs this container.",
      "It's part of an image update that hasn't finished. Try again when the update finishes.",
      "TierPlan couldn't check whether it can go, so it was kept. Try again.",
    ]);
    expect(dialog.textContent).not.toContain("engine says no");
    expect(screen.getByText("Nothing was removed. 5 containers were skipped.")).toBeTruthy();
  });

  it("says one container was skipped when nothing went", async () => {
    answer = answering({ a: { result: "skipped", code: "kept" } });
    await remove([row("a")]);
    expect(await screen.findByText("Nothing was removed. 1 container was skipped.")).toBeTruthy();
    expect(toastType("Nothing was removed. 1 container was skipped.")).toBe("success");
  });

  it("counts failed and skipped apart, in an error toast, and opens the results", async () => {
    answer = answering({ c0: { result: "failed", code: "action_failed", detail: "disk full" } });
    await remove([...many(10), row("k", { kept: true }), row("s", { stackStopped: true })]);
    const dialog = await results();
    expect(resultRows(dialog)[0]).toEqual(["c0", "Failed", "disk full"]);
    expect(screen.getByText("Removed 9, 1 failed, 2 skipped")).toBeTruthy();
    expect(toastType("Removed 9, 1 failed, 2 skipped")).toBe("error");
  });
});

// A forced remove goes in two requests: the stopped containers first, then the running ones. The
// first is answered and the second is not, or is refused.
describe("bulk Remove: a later request without a result", () => {
  async function removeBoth(second: () => Response | Promise<Response>) {
    answer = (req) => (req.body?.force ? second() : allDone(req));
    mount([row("a"), running("b")]);
    const dialog = await dialogOf("Remove 2 containers?");
    fireEvent.click(forceBox(dialog) as HTMLElement);
    press(dialog, "Remove 2 containers");
    return screen.findByRole("dialog", { name: "Remove results" });
  }
  const problem = (status: number, type?: string) => () =>
    Response.json({ status, type }, { status });
  const cellsOfSecond = (dialog: HTMLElement) =>
    [...(within(dialog).getAllByRole("row")[2] as HTMLTableRowElement).cells]
      .slice(2)
      .map((c) => c.textContent);
  const toastType = (text: string) =>
    screen.getByText(text).closest("[data-sonner-toast]")?.getAttribute("data-type");

  it.each([
    ["the connection drops", () => Promise.reject(new TypeError("Failed to fetch"))],
    ["a proxy gives up waiting", () => new Response("<html>504</html>", { status: 504 })],
  ])("says there was no answer, and counts it apart, when %s", async (_, second) => {
    const dialog = await removeBoth(second);
    expect(cellsOfSecond(dialog)).toEqual([
      "No answer",
      "No answer, so it may have been removed. The list shows what happened.",
    ]);
    expect(screen.getByText("Removed 1, 1 with no answer")).toBeTruthy();
    expect(toastType("Removed 1, 1 with no answer")).toBe("info");
    expect(screen.queryByText(/failed/i)).toBeNull();
    expect(screen.getByRole("button", { name: "Details", hidden: true })).toBeTruthy();
  });

  it("words a permission that was withdrawn as a single remove does", async () => {
    const dialog = await removeBoth(problem(403));
    expect(cellsOfSecond(dialog)).toEqual([
      "Failed",
      "You no longer have permission to do that. Your access may have changed.",
    ]);
    expect(screen.getByText("Removed 1, 1 failed")).toBeTruthy();
  });

  it("keeps the agent's notice when its policy refused the request", async () => {
    const dialog = await removeBoth(problem(502, "agent_policy_denied"));
    expect(cellsOfSecond(dialog)).toEqual(["Failed", "This host's agent needs an update"]);
    expect(within(dialog).getByRole("alert")).toBeTruthy();
  });

  it("calls a server fault a server fault", async () => {
    const dialog = await removeBoth(problem(500));
    expect(cellsOfSecond(dialog)[1]).toContain("Something went wrong on the server.");
  });
});

describe("bulk Remove: the first request gets no answer", () => {
  const LOST = "No answer, so it may have been removed. The list shows what happened.";
  const UNSENT = "Not sent, because an earlier request got no answer.";
  const drop = () => Promise.reject(new TypeError("Failed to fetch"));
  const many = (n: number) => Array.from({ length: n }, (_, i) => row(`c${i}`));
  const results = () => screen.findByRole("dialog", { name: "Remove results" });
  const cells = (dialog: HTMLElement, text: string) =>
    within(dialog).queryAllByText(text, { selector: "td" });
  const toast = async (text: string) =>
    (await screen.findByText(text, { selector: "[data-title] span" })).closest(
      "[data-sonner-toast]",
    );

  it.each([
    ["the connection drops", drop],
    ["a proxy gives up waiting", () => new Response("<html>504</html>", { status: 504 })],
    ["a proxy cannot get through", () => new Response("<html>502</html>", { status: 502 })],
    ["a proxy has no server to send to", () => new Response(null, { status: 503 })],
  ])("says there was no answer to the only request when %s", async (_, reply) => {
    answer = reply;
    const release = vi.spyOn(api, "release");
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const { onClose, onDone } = mount(many(2));
    press(await dialogOf("Remove 2 containers?"), "Remove 2 containers");
    const report = await results();
    expect(cells(report, "No answer")).toHaveLength(2);
    expect(cells(report, LOST)).toHaveLength(2);
    expect((await toast(LOST))?.getAttribute("data-type")).toBe("info");
    expect(screen.queryByText(/went wrong|failed|connection dropped/i)).toBeNull();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onDone).toHaveBeenCalledTimes(1);
    expect(posts()).toHaveLength(1);
    expect(release.mock.calls.flatMap((c) => c[0])).toHaveLength(2);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: listKey(ENV, "containers") });
  });

  it("sends nothing after it, and says the rest were not sent", async () => {
    answer = drop;
    const release = vi.spyOn(api, "release");
    const invalidate = vi.spyOn(client, "invalidateQueries");
    mount(many(60));
    press(await dialogOf("Remove 60 containers?"), "Remove 60 containers");
    const report = await results();
    expect(cells(report, "No answer")).toHaveLength(25);
    expect(cells(report, "Not sent")).toHaveLength(35);
    expect(cells(report, UNSENT)).toHaveLength(35);
    expect(await toast(`${LOST} 35 more were not sent.`)).toBeTruthy();
    expect(posts()).toHaveLength(1);
    expect(release.mock.calls.flatMap((c) => c[0])).toHaveLength(60);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: listKey(ENV, "containers") });
  });

  it("does not send the forced request after it either", async () => {
    answer = drop;
    mount([row("a"), running("b")]);
    const dialog = await dialogOf("Remove 2 containers?");
    fireEvent.click(forceBox(dialog) as HTMLElement);
    press(dialog, "Remove 2 containers");
    const report = await results();
    expect(cells(report, "No answer")).toHaveLength(1);
    expect(cells(report, "Not sent")).toHaveLength(1);
    expect(await toast(`${LOST} 1 more was not sent.`)).toBeTruthy();
    expect(posts()).toHaveLength(1);
  });

  it("keeps the dialog for a 503 that TierPlan itself answered", async () => {
    answer = () => Response.json({ title: "Service Unavailable", status: 503 }, { status: 503 });
    const { onClose } = mount(many(2));
    const dialog = await dialogOf("Remove 2 containers?");
    press(dialog, "Remove 2 containers");
    expect((await within(dialog).findByRole("alert")).textContent).toContain(
      "Something went wrong on the server.",
    );
    expect(screen.queryByText(LOST)).toBeNull();
    expect(onClose).not.toHaveBeenCalled();
  });
});
