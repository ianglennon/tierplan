// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, type Mock, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { environmentsQuery } from "@/api/environments";
import { listKey } from "@/api/resources";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { type BulkReport, BulkResultDialog } from "@/features/containers/bulk-result-dialog";
import { type PendingApi, PendingContext } from "@/features/containers/pending";
import { DeleteImagesDialog, type DeleteImageTarget } from "@/features/images/delete-images-dialog";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

// The one bulk delete of images, tagged and dangling (plan 48-20, CLEAN-02, D-10, D-14 to D-17).

const ENV = "e1";
const ID = (n: number) => `sha256:${n.toString(16).padStart(64, "0")}`;
const SHORT = (n: number) => ID(n).slice(7, 19);
const DANGLING_BODY = "Dangling images have no name. Ones you built here can't be pulled again.";
const TAGGED_BODY =
  "A deleted image must be pulled again before anything can use it. An image built on the host can't be pulled. Every name listed is removed.";
const CANT_SEE =
  "TierPlan checks containers, services and stacks. It can't see anything else that expects an image, such as a scheduled docker run.";
const PER_NODE = "Each node's copy is counted and deleted separately.";
const REFUSED = "Nothing was deleted. Try again when the other operation finishes.";
const LATER = "Not deleted: another operation started on Prod. Try again when it finishes.";
const STARTED = "2026-12-22T10:00:00Z";

interface Sent {
  method: string;
  path: string;
  body?: { bulkId?: string; scope?: string; targets?: { nodeId: string; imageId: string }[] };
}

let sent: Sent[];
let answer: (req: Sent, call: number) => Response | Promise<Response>;
let client: QueryClient;
let onClose: Mock<() => void>;
let onDone: Mock<() => void>;
let onDetails: Mock<(report: BulkReport) => void>;
let marked: string[];
let released: string[];

const answered = (req: Sent, of: (i: number) => Record<string, unknown> | undefined) =>
  Response.json({
    bulkId: req.body?.bulkId,
    results: (req.body?.targets ?? []).map((t, i) => ({ ...t, ...(of(i) ?? { result: "done" }) })),
  });

const doneAll = (req: Sent) => answered(req, () => undefined);

const locked = () =>
  Response.json(
    {
      type: "operation_locked",
      status: 409,
      detail: `shop is deploying since ${STARTED}.`,
      errors: [
        { location: "stack", message: "shop" },
        { location: "stackId", message: "s1" },
        { location: "started", message: STARTED },
      ],
    },
    { status: 409 },
  );

beforeEach(() => {
  sent = [];
  answer = doneAll;
  marked = [];
  released = [];
  onClose = vi.fn<() => void>();
  onDone = vi.fn<() => void>();
  onDetails = vi.fn<(report: BulkReport) => void>();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const entry: Sent = {
        method: req.method,
        path: decodeURIComponent(new URL(req.url).pathname),
        body: req.method === "POST" ? await req.clone().json() : undefined,
      };
      sent.push(entry);
      if (entry.path === "/api/me") return Response.json(makeMe({ envs: { [ENV]: "admin" } }));
      if (entry.path === `/api/env/${ENV}/images/remove`) {
        return answer(entry, sent.filter((s) => s.path.endsWith("/images/remove")).length);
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

const removes = () => sent.filter((s) => s.path.endsWith("/images/remove"));

const nodesOf = (n: number) =>
  Array.from({ length: n }, (_, k) => ({ nodeId: `n${k + 1}`, name: `node-${k + 1}` }));

const row = (n: number, extra: Partial<DeleteImageTarget> = {}): DeleteImageTarget => ({
  rowKey: `|${ID(n)}`,
  imageId: ID(n),
  shortId: SHORT(n),
  names: [],
  fingerprint: "fp",
  nodes: nodesOf(1),
  ...extra,
});

const tagged = (n: number, extra: Partial<DeleteImageTarget> = {}) =>
  row(n, { names: [`app-${n}:1`], ...extra });

const rowsOf = (n: number): DeleteImageTarget[] => Array.from({ length: n }, (_, i) => row(i + 1));

const kept = { code: "kept" as const, source: "label" as const };
const keptCopy = { nodeId: "n1", name: "node-1", blocked: kept };

const pendingApi: PendingApi = {
  mark: (rows) => {
    marked.push(...rows.map((r) => r.key));
  },
  release: (keys) => {
    released.push(...keys);
  },
};

function Harness({ rows, swarm }: { rows: DeleteImageTarget[]; swarm: boolean }) {
  const [report, setReport] = useState<BulkReport | null>(null);
  const [open, setOpen] = useState(true);
  return (
    <>
      <DeleteImagesDialog
        envId={ENV}
        rows={rows}
        swarm={swarm}
        open={open}
        onClose={() => {
          onClose();
          setOpen(false);
        }}
        onDone={onDone}
        onDetails={(r) => {
          onDetails(r);
          setReport(r);
        }}
      />
      <button type="button" onClick={() => setOpen(true)}>
        Reopen
      </button>
      <BulkResultDialog envId={ENV} report={report} onClose={() => setReport(null)} />
    </>
  );
}

async function mount(rows: DeleteImageTarget[], swarm = false) {
  // The environments are read by the shell long before a list page opens a dialog.
  client.setQueryData(environmentsQuery.queryKey, {
    items: [{ id: ENV, name: "Prod", kind: "agent" }],
  } as never);
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <PendingContext.Provider value={pendingApi}>
            <Harness rows={rows} swarm={swarm} />
          </PendingContext.Provider>
          <Toaster />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
  return await screen.findByRole("alertdialog");
}

const button = (dialog: HTMLElement, name: string) => within(dialog).getByRole("button", { name });
const field = (dialog: HTMLElement) => within(dialog).getByRole("textbox") as HTMLInputElement;
const type = (dialog: HTMLElement, text: string) =>
  fireEvent.change(field(dialog), { target: { value: text } });
const confirm = (dialog: HTMLElement, name: string) => fireEvent.click(button(dialog, name));
const headings = (dialog: HTMLElement) =>
  within(dialog)
    .queryAllByRole("heading", { level: 3 })
    .map((h) => h.textContent);
const results = () => screen.findByRole("dialog", { name: "Delete results" });

describe("DeleteImagesDialog", () => {
  it("has a section for the tagged and one for the dangling, and waits for the phrase", async () => {
    const dialog = await mount([tagged(1), tagged(2), row(3)]);
    expect(within(dialog).getByText("Delete 3 images?")).toBeTruthy();
    expect(within(dialog).getByText(TAGGED_BODY)).toBeTruthy();
    expect(within(dialog).getByText(CANT_SEE)).toBeTruthy();
    expect(within(dialog).queryByText(DANGLING_BODY)).toBeNull();
    expect(within(dialog).queryByText(PER_NODE)).toBeNull();
    expect(headings(dialog)).toEqual(["Tagged and unused (2)", "Dangling (1)"]);
    expect(within(dialog).getByText("app-1:1")).toBeTruthy();
    expect(within(dialog).getByText(SHORT(3))).toBeTruthy();
    expect(document.activeElement).toBe(button(dialog, "Cancel"));

    const go = button(dialog, "Delete 3 images");
    expect(go.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(go);
    type(dialog, "delete 2 images");
    expect(go.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(go);
    expect(removes()).toHaveLength(0);
    type(dialog, "delete 3 images");
    expect(go.getAttribute("aria-disabled")).toBe("false");
    fireEvent.click(go);
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    expect(removes()).toHaveLength(1);
    expect(removes()[0]?.body?.scope).toBe("unused");
    expect(removes()[0]?.body?.bulkId).toMatch(/^[0-9a-f-]{36}$/);
    expect(removes()[0]?.body?.targets).toEqual(
      [1, 2, 3].map((n) => ({ nodeId: "n1", imageId: ID(n) })),
    );
  });

  it("asks for delete 1 image, and takes Enter in the field", async () => {
    const dialog = await mount([tagged(1)]);
    expect(within(dialog).getByText("Delete 1 image?")).toBeTruthy();
    expect(headings(dialog)).toEqual(["Tagged and unused (1)"]);
    type(dialog, "delete 1 image");
    fireEvent.keyDown(field(dialog), { key: "Enter" });
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    expect(removes()).toHaveLength(1);
  });

  it("forgets what was typed once it is closed", async () => {
    const dialog = await mount([tagged(1)]);
    type(dialog, "delete 1 image");
    confirm(dialog, "Cancel");
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    fireEvent.click(screen.getByRole("button", { name: "Reopen" }));
    expect(field(await screen.findByRole("alertdialog")).value).toBe("");
  });

  it("asks for no phrase for dangling images only, and still judges them", async () => {
    const dialog = await mount([row(1), row(2)]);
    expect(within(dialog).getByText(DANGLING_BODY)).toBeTruthy();
    expect(within(dialog).queryByText(TAGGED_BODY)).toBeNull();
    expect(within(dialog).queryByText(CANT_SEE)).toBeNull();
    expect(within(dialog).queryByRole("textbox")).toBeNull();
    expect(headings(dialog)).toEqual(["Dangling (2)"]);
    expect(
      within(dialog)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Image", "Note"]);
    confirm(dialog, "Delete 2 images");
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    expect(removes()[0]?.body?.scope).toBe("unused");
    expect(removes()[0]?.body?.bulkId).toMatch(/^[0-9a-f-]{36}$/);
  });

  it("shows a held copy muted in its section, neither counted nor sent, and in the results", async () => {
    answer = (req) => answered(req, () => ({ result: "skipped", code: "kept", source: "janitor" }));
    const dialog = await mount([tagged(1, { nodes: [keptCopy] }), row(2)]);
    expect(within(dialog).getByText("Delete 1 image?")).toBeTruthy();
    expect(headings(dialog)).toEqual(["Tagged and unused (0)", "Dangling (1)"]);
    // Nothing tagged is being sent, so there is no phrase and no word about names.
    expect(within(dialog).queryByRole("textbox")).toBeNull();
    expect(within(dialog).getByText(DANGLING_BODY)).toBeTruthy();
    const held = within(dialog).getByText("app-1:1").closest("tr") as HTMLElement;
    expect(held.getAttribute("data-skipped")).toBe("true");
    expect(within(held).getAllByText("Skipped: kept").length).toBeGreaterThan(0);
    confirm(dialog, "Delete 1 image");
    const report = await results();
    expect(removes()[0]?.body?.targets).toEqual([{ nodeId: "n1", imageId: ID(2) }]);
    expect(marked).toEqual([`|${ID(2)}`]);
    expect(
      within(report).getAllByText(
        "Kept by the label tierplan.keep=true. You can still remove it on its own.",
      ).length,
    ).toBeGreaterThan(0);
    // A tagged image is named by its first name.
    expect(within(report).getByText("app-1:1")).toBeTruthy();
  });

  it.each([
    ["two lists 160px each", [tagged(1), row(2)], ["max-h-40", "max-h-40"]],
    ["one list 240px", [tagged(1), tagged(2)], ["max-h-60"]],
  ])("gives %s", async (_, rows, heights) => {
    const dialog = await mount(rows);
    const lists = [...dialog.querySelectorAll('[data-slot="target-list"]')];
    expect(lists.map((l) => l.className.split(" ").filter((c) => c.startsWith("max-h-")))).toEqual(
      heights.map((h) => [h]),
    );
  });

  it("lists every name of an image, as text", async () => {
    const names = ["app:1", "app:2", "registry.example.com/app:3", "<img src=x>:1"];
    const dialog = await mount([row(1, { names })]);
    for (const name of names) expect(within(dialog).getByText(name)).toBeTruthy();
    expect(dialog.querySelector("img")).toBeNull();
    expect(within(dialog).getByText("Delete 1 image?")).toBeTruthy();
  });

  it("counts each node's copy on a swarm and says so", async () => {
    const dialog = await mount(
      [tagged(1, { nodes: nodesOf(2) }), row(2, { nodes: nodesOf(2) })],
      true,
    );
    expect(within(dialog).getByText("Delete 4 images?")).toBeTruthy();
    expect(within(dialog).getByText(PER_NODE)).toBeTruthy();
    expect(headings(dialog)).toEqual(["Tagged and unused (2)", "Dangling (2)"]);
    const table = within(dialog).getAllByRole("table")[0] as HTMLElement;
    expect(
      within(table)
        .getAllByRole("columnheader")
        .map((h) => h.textContent),
    ).toEqual(["Image", "Node", "Note"]);
    expect(within(table).getAllByRole("row")).toHaveLength(3);
  });

  it("says Nothing to remove and offers no delete when every copy is held", async () => {
    const dialog = await mount([tagged(1, { nodes: [keptCopy] })]);
    expect(within(dialog).getByText("Nothing to remove")).toBeTruthy();
    expect(
      within(dialog).getByText(
        "None of the selected images can be deleted in bulk. Each one says why below.",
      ),
    ).toBeTruthy();
    expect(within(dialog).queryByRole("textbox")).toBeNull();
    expect(
      within(dialog)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["Cancel"]);
    expect(within(dialog).getAllByText("Skipped: kept").length).toBeGreaterThan(0);
  });

  it("sends 60 copies as 25, 25 and 10 under one bulk ID, counting up, and cannot be closed", async () => {
    const held: (() => void)[] = [];
    answer = (req) => new Promise<Response>((resolve) => held.push(() => resolve(doneAll(req))));
    const dialog = await mount(rowsOf(60));
    confirm(dialog, "Delete 60 images");
    await waitFor(() => expect(held).toHaveLength(1));
    expect(within(dialog).getByText("Deleting… 0 of 60")).toBeTruthy();
    held[0]?.();
    expect(await within(dialog).findByText("Deleting… 25 of 60")).toBeTruthy();
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(button(dialog, "Cancel").hasAttribute("disabled")).toBe(true);
    fireEvent.click(button(dialog, "Cancel"));
    expect(onClose).not.toHaveBeenCalled();
    await waitFor(() => expect(held).toHaveLength(2));
    held[1]?.();
    expect(await within(dialog).findByText("Deleting… 50 of 60")).toBeTruthy();
    await waitFor(() => expect(held).toHaveLength(3));
    held[2]?.();
    await waitFor(() => expect(onDone).toHaveBeenCalledTimes(1));
    expect(removes().map((r) => r.body?.targets?.length)).toEqual([25, 25, 10]);
    expect(removes().map((r) => r.body?.scope)).toEqual(["unused", "unused", "unused"]);
    const ids = removes().map((r) => r.body?.bulkId);
    expect(ids[0]).toMatch(/^[0-9a-f-]{36}$/);
    expect(new Set(ids).size).toBe(1);
  });

  it("reads Deleting… with no count for 25 copies or fewer", async () => {
    answer = () => new Promise<Response>(() => {});
    const dialog = await mount(rowsOf(25));
    confirm(dialog, "Delete 25 images");
    expect(await within(dialog).findByText("Deleting…")).toBeTruthy();
  });

  it("stays open on the lock's refusal, says nothing was deleted and names the holder", async () => {
    answer = locked;
    const dialog = await mount(rowsOf(30));
    confirm(dialog, "Delete 30 images");
    expect(await within(dialog).findByText(REFUSED)).toBeTruthy();
    expect(within(dialog).getByText(REFUSED).closest('[role="alert"]')).toBeTruthy();
    const lock = dialog.querySelector('[data-slot="operation-lock"]') as HTMLElement;
    expect(lock.textContent).toContain("shop");
    expect(dialog.textContent).not.toContain(STARTED);
    expect(removes()).toHaveLength(1);
    expect(onClose).not.toHaveBeenCalled();
    expect(onDone).not.toHaveBeenCalled();
    expect(released).toHaveLength(30);
  });

  it("marks the copies of a later refused chunk failed with the lock's reason", async () => {
    answer = (req, call) => (call === 1 ? doneAll(req) : locked());
    const dialog = await mount(rowsOf(30));
    confirm(dialog, "Delete 30 images");
    expect(await screen.findByText("Deleted 25, 5 failed")).toBeTruthy();
    const report = await results();
    expect(within(report).getAllByRole("row")).toHaveLength(31);
    expect(within(report).getAllByText(LATER)).toHaveLength(5);
    expect(within(report).getAllByText("Done")).toHaveLength(25);
    expect(released).toEqual(
      rowsOf(30)
        .slice(25)
        .map((r) => r.rowKey),
    );
  });

  it.each([
    [
      "there is no answer",
      () => Promise.reject(new TypeError("Failed to fetch")),
      "Deleted 25, 5 with no answer",
      "No answer",
      "No answer, so it may have been deleted. The list shows what happened.",
    ],
    [
      "a proxy gives up waiting",
      () => new Response(null, { status: 504 }),
      "Deleted 25, 5 with no answer",
      "No answer",
      "No answer, so it may have been deleted. The list shows what happened.",
    ],
    [
      "the permission was withdrawn",
      () => Response.json({ status: 403 }, { status: 403 }),
      "Deleted 25, 5 failed",
      "Failed",
      "You no longer have permission to do that. Your access may have changed.",
    ],
    [
      "the agent refused by its policy",
      () => Response.json({ status: 502, type: "agent_policy_denied" }, { status: 502 }),
      "Deleted 25, 5 failed",
      "Failed",
      "This host's agent needs an update",
    ],
  ])("words a later chunk for which %s", async (_, second, toasted, result, reason) => {
    answer = (req, call) => (call === 1 ? doneAll(req) : second());
    const dialog = await mount(rowsOf(30));
    confirm(dialog, "Delete 30 images");
    expect(await screen.findByText(toasted)).toBeTruthy();
    const report = await results();
    expect(within(report).getAllByText(reason, { selector: "td" })).toHaveLength(5);
    expect(within(report).getAllByText(result, { selector: "td" })).toHaveLength(5);
    const notice = within(report).queryByRole("alert");
    expect(notice !== null).toBe(reason === "This host's agent needs an update");
  });

  const LOST = "No answer, so it may have been deleted. The list shows what happened.";
  const UNSENT = "Not sent, because an earlier request got no answer.";
  const drop = () => Promise.reject(new TypeError("Failed to fetch"));
  const toastType = (title: HTMLElement) =>
    title.closest("[data-sonner-toast]")?.getAttribute("data-type");

  it.each([
    ["the connection drops", drop],
    ["a proxy gives up waiting", () => new Response(null, { status: 504 })],
    ["a proxy cannot get through", () => new Response("<html>502</html>", { status: 502 })],
    ["a proxy has no server to send to", () => new Response(null, { status: 503 })],
  ])("says there was no answer to the only request when %s", async (_, reply) => {
    answer = reply;
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const dialog = await mount(rowsOf(2));
    confirm(dialog, "Delete 2 images");
    const report = await results();
    expect(within(report).getAllByText(LOST, { selector: "td" })).toHaveLength(2);
    expect(within(report).getAllByText("No answer", { selector: "td" })).toHaveLength(2);
    expect(toastType(screen.getByText(LOST, { selector: "[data-title] span" }))).toBe("info");
    expect(screen.queryByText(/went wrong|failed|couldn't/i)).toBeNull();
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onDone).toHaveBeenCalledTimes(1);
    expect(removes()).toHaveLength(1);
    expect(released).toEqual(rowsOf(2).map((r) => r.rowKey));
    expect(invalidate).toHaveBeenCalledWith({ queryKey: listKey(ENV, "images") });
  });

  it("sends nothing after a first request with no answer, and says the rest were not sent", async () => {
    answer = drop;
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const dialog = await mount(rowsOf(30));
    confirm(dialog, "Delete 30 images");
    const report = await results();
    expect(within(report).getAllByText(LOST, { selector: "td" })).toHaveLength(25);
    expect(within(report).getAllByText("Not sent", { selector: "td" })).toHaveLength(5);
    expect(within(report).getAllByText(UNSENT, { selector: "td" })).toHaveLength(5);
    expect(
      screen.getByText(`${LOST} 5 more were not sent.`, { selector: "[data-title] span" }),
    ).toBeTruthy();
    expect(removes()).toHaveLength(1);
    expect(released).toHaveLength(30);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: listKey(ENV, "images") });
  });

  it("keeps the dialog for a 503 that TierPlan itself answered", async () => {
    answer = () => Response.json({ title: "Service Unavailable", status: 503 }, { status: 503 });
    const dialog = await mount(rowsOf(2));
    confirm(dialog, "Delete 2 images");
    expect((await within(dialog).findByRole("alert")).textContent).toContain(
      "Something went wrong on the server.",
    );
    expect(screen.queryByText(LOST)).toBeNull();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("adds that names came off when none was deleted and a later chunk got no answer", async () => {
    const stopped = { result: "skipped", code: "image_in_use", namesRemoved: 1 };
    answer = (req, call) =>
      call === 1 ? answered(req, () => stopped) : new Response(null, { status: 504 });
    const dialog = await mount(rowsOf(30));
    confirm(dialog, "Delete 30 images");
    expect(
      await screen.findByText("Deleted 0, 25 skipped, 5 with no answer. Some names were removed."),
    ).toBeTruthy();
  });

  it("says Nothing to have been deleted without a lock as an ordinary refusal", async () => {
    answer = () => Response.json({ title: "Forbidden", status: 403 }, { status: 403 });
    const dialog = await mount(rowsOf(2));
    confirm(dialog, "Delete 2 images");
    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toContain("You no longer have permission");
    expect(within(dialog).queryByText(REFUSED)).toBeNull();
    expect(onClose).not.toHaveBeenCalled();
    expect(released).toHaveLength(2);
  });

  const skip = { result: "skipped", code: "recently_pulled" };
  const fail = { result: "failed", code: "node_unreachable" };
  it.each([
    ["all done", 2, () => undefined, "Deleted 2 images.", false],
    ["one done", 1, () => undefined, "Deleted 1 image.", false],
    ["some skipped", 2, (i: number) => (i === 0 ? skip : undefined), "Deleted 1, 1 skipped", true],
    ["all skipped", 2, () => skip, "Nothing was deleted. 2 images were skipped.", true],
    ["one skipped", 1, () => skip, "Nothing was deleted. 1 image was skipped.", true],
    ["some failed", 2, (i: number) => (i === 0 ? fail : undefined), "Deleted 1, 1 failed", true],
    [
      "failed and skipped",
      3,
      (i: number) => [fail, skip][i],
      "Deleted 1, 1 failed, 1 skipped",
      true,
    ],
    ["all failed", 2, () => fail, "Couldn't delete 2 images.", true],
    ["the one failed", 1, () => fail, "Couldn't delete 1 image.", true],
  ])("sums up %s", async (_, count, of, message, opens) => {
    answer = (req) => answered(req, of);
    const dialog = await mount(rowsOf(count));
    confirm(dialog, `Delete ${count} ${count === 1 ? "image" : "images"}`);
    expect(await screen.findByText(message)).toBeTruthy();
    expect(onDetails).toHaveBeenCalledTimes(opens ? 1 : 0);
    // The results open by themselves, and the toast keeps the way back to them.
    expect(screen.queryByRole("dialog", { name: "Delete results" }) !== null).toBe(opens);
    expect(screen.queryByRole("button", { name: "Details", hidden: true }) !== null).toBe(opens);
  });

  it("does not open the results when only copies it never sent were skipped", async () => {
    const dialog = await mount([row(1, { nodes: [keptCopy] }), row(2)]);
    confirm(dialog, "Delete 1 image");
    expect(await screen.findByText("Deleted 1, 1 skipped")).toBeTruthy();
    expect(onDetails).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Details" }));
    const report = await results();
    expect(within(report).getAllByRole("row")).toHaveLength(3);
  });

  // An image that was kept or failed can have lost some of its names first.
  const stopped = { result: "skipped", code: "image_in_use", namesRemoved: 1 };
  const gained = { result: "skipped", code: "name_added", namesRemoved: 2 };
  const broke = { result: "failed", code: "node_unreachable", namesRemoved: 1 };
  it.each([
    ["skipped", [stopped, gained]],
    ["failed", [broke, broke]],
    ["both", [stopped, broke]],
  ])("never says nothing was deleted when names came off (%s)", async (_, answers) => {
    answer = (req) => answered(req, (i) => answers[i]);
    const dialog = await mount(rowsOf(2));
    confirm(dialog, "Delete 2 images");
    expect(await screen.findByText("No image was deleted. Some names were removed.")).toBeTruthy();
    expect(screen.queryByText(/Nothing was deleted|Couldn't delete/)).toBeNull();
    expect(onDetails).toHaveBeenCalledTimes(1);
  });

  it("says beside each image how many of its names came off", async () => {
    const answers = [stopped, gained, broke, undefined];
    answer = (req) => answered(req, (i) => answers[i]);
    const dialog = await mount(rowsOf(4));
    confirm(dialog, "Delete 4 images");
    expect(await screen.findByText("Deleted 1, 1 failed, 2 skipped")).toBeTruthy();
    const report = await results();
    for (const reason of [
      "Something is using it, so it was kept. 1 of its names was removed.",
      "It got a new name while being deleted, so it was kept. Some older names may already be gone. 2 of its names were removed.",
      "node-1 isn't reachable right now. Try again when it's back. 1 of its names was removed.",
    ]) {
      expect(within(report).getByText(reason)).toBeTruthy();
    }
  });

  it("words every reason itself and leaves a failure to its own words", async () => {
    const answers = [
      { result: "skipped", code: "image_in_use", detail: "server sentence" },
      { result: "failed", code: "image_in_use" },
      { result: "skipped", code: "name_added", detail: "server sentence" },
      { result: "failed", code: "not_found", detail: "server sentence" },
      { result: "failed", code: "node_unreachable" },
      {
        result: "skipped",
        code: "named_by_stack",
        users: [{ kind: "stack", name: "shop" }],
        userCount: 1,
      },
    ];
    answer = (req) => answered(req, (i) => answers[i]);
    const dialog = await mount(rowsOf(6));
    confirm(dialog, "Delete 6 images");
    expect(await screen.findByText("Deleted 0, 2 failed, 4 skipped")).toBeTruthy();
    const report = await results();
    expect(within(report).getAllByText("Something is using it, so it was kept.")).toHaveLength(2);
    expect(
      within(report).getByText(
        "It got a new name while being deleted, so it was kept. Some older names may already be gone.",
      ),
    ).toBeTruthy();
    expect(within(report).getByText("It's already gone.")).toBeTruthy();
    expect(
      within(report).getByText("node-1 isn't reachable right now. Try again when it's back."),
    ).toBeTruthy();
    expect(
      within(report).getByText(
        "Stack shop names it. Take it out of the stack and deploy to free it.",
      ),
    ).toBeTruthy();
    expect(within(report).queryByText("server sentence")).toBeNull();
  });
});
