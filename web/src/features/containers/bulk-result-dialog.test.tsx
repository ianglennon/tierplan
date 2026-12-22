// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import {
  type BulkReport,
  BulkResultDialog,
  type BulkResultLabels,
} from "@/features/containers/bulk-result-dialog";
import "@/i18n";
import { makeMe } from "@/test-me";

const ENV = "e1";
const BULK = "018f0000-0000-7000-8000-000000000001";

let client: QueryClient;
let me: ReturnType<typeof makeMe>;

beforeEach(() => {
  setCsrfToken(null);
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname === "/api/me") return Response.json(me);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function report(bulkId: string | undefined): BulkReport {
  return {
    verb: "stop",
    bulkId,
    rows: [{ name: "web", node: "node-1", result: "failed", reason: "x", code: "action_failed" }],
  };
}

async function mount(r: BulkReport, labels?: BulkResultLabels, stacked?: boolean) {
  const root = createRootRoute({
    component: () => (
      <TooltipProvider>
        <BulkResultDialog
          envId={ENV}
          report={r}
          labels={labels}
          stacked={stacked}
          onClose={() => {}}
        />
      </TooltipProvider>
    ),
  });
  const audit = createRoute({ getParentRoute: () => root, path: "/audit", component: () => null });
  const router = createRouter({
    routeTree: root.addChildren([audit]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  await screen.findByRole("dialog");
}

describe("BulkResultDialog audit link", () => {
  it("links to the audit log filtered by the bulk ID for someone who can read the audit log", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount(report(BULK));
    const link = await screen.findByRole("link", { name: "View in audit log" });
    const url = new URL(link.getAttribute("href") ?? "", "http://x");
    expect(url.pathname).toBe("/audit");
    expect(url.searchParams.get("bulk")).toBe(BULK);
  });

  it("has no link for someone who cannot read the audit log", async () => {
    me = makeMe({ envs: { [ENV]: "operator" } });
    await mount(report(BULK));
    // The user is known once /api/me has answered; give it that, then look.
    await waitFor(() => expect(client.getQueryState(["me"])?.status).not.toBe("pending"));
    expect(screen.queryByRole("link", { name: "View in audit log" })).toBeNull();
  });

  it("has no link when the operation has no bulk ID", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount(report(undefined));
    await waitFor(() => expect(client.getQueryState(["me"])?.status).not.toBe("pending"));
    expect(screen.queryByRole("link", { name: "View in audit log" })).toBeNull();
  });
});

describe("BulkResultDialog column labels", () => {
  const headers = () => screen.getAllByRole("columnheader").map((h) => h.textContent);

  it("reads Container, Node, Result and Reason by default", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount(report(BULK));
    expect(headers()).toEqual(["Container", "Node", "Result", "Reason"]);
  });

  it("names the first column from labels.target", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount(report(BULK), { target: "Service" });
    expect(headers()).toEqual(["Service", "Node", "Result", "Reason"]);
  });

  it("drops the Node column for a bulk that has no nodes, as the services' does", async () => {
    me = makeMe({ instanceAdmin: true });
    const r: BulkReport = {
      verb: "scale",
      title: "Scale results",
      bulkId: BULK,
      rows: [{ name: "web", node: "", result: "failed", reason: "Not enough room" }],
    };
    await mount(r, { target: "Service", node: null });
    expect(headers()).toEqual(["Service", "Result", "Reason"]);
    expect(screen.getByRole("dialog", { name: "Scale results" })).toBeTruthy();
    expect(screen.getByText("Not enough room")).toBeTruthy();
    expect(screen.getByText("web")).toBeTruthy();
  });
});

describe("BulkResultDialog on a narrow screen", () => {
  const PINNED = `registry.example.com/shop/api@sha256:${"a".repeat(64)}`;
  const rows: BulkReport["rows"] = [
    { name: "web", node: "node-1", result: "failed", reason: "It's running now" },
    { name: PINNED, node: "", result: "done", reason: "" },
  ];
  const classes = (el: Element) => el.getAttribute("class")?.split(" ") ?? [];
  const headers = () => screen.getAllByRole("columnheader");
  // The cells of the row whose first cell starts with the name.
  const cellsOf = (name: string) => [
    ...(screen.getAllByText(name)[0]?.closest("tr")?.querySelectorAll("td") ?? []),
  ];
  const linesOf = (cell: Element | undefined) =>
    [...(cell?.querySelectorAll("span.md\\:hidden") ?? [])].map((s) => s.textContent);

  it("leaves a dialog that did not ask for it as it was", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount({ verb: "remove", bulkId: BULK, rows });
    for (const el of [...headers(), ...cellsOf("web"), ...cellsOf(PINNED)]) {
      expect(el.getAttribute("class")).not.toContain("max-md:");
    }
    expect(cellsOf("web").map((c) => c.textContent)).toEqual([
      "web",
      "node-1",
      "Failed",
      "It's running now",
    ]);
    expect(cellsOf(PINNED)[0]?.querySelector('[data-slot="tooltip-trigger"]')).toBeNull();
  });

  it("reads the name, the node with the result, and the reason in one column", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount({ verb: "remove", bulkId: BULK, rows }, undefined, true);
    for (const el of [...headers().slice(1), ...cellsOf("web").slice(1)]) {
      expect(classes(el)).toContain("max-md:hidden");
    }
    expect(classes(headers()[0] as Element)).not.toContain("max-md:hidden");
    expect(linesOf(cellsOf("web")[0])).toEqual(["node-1 · Failed", "It's running now"]);
    const [first, reason] = [...(cellsOf("web")[0]?.querySelectorAll("span.md\\:hidden") ?? [])];
    expect(classes(first as Element)).toContain("text-destructive");
    // The cell breaks a name anywhere; a sentence under it breaks between words.
    expect(classes(reason as Element)).toEqual(
      expect.arrayContaining(["[word-break:normal]", "wrap-anywhere"]),
    );
  });

  it("leaves out a node and a reason a row does not have", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount({ verb: "remove", bulkId: BULK, rows }, undefined, true);
    expect(linesOf(cellsOf(PINNED)[0])).toEqual(["Done"]);
  });

  it("has no node in the line of a bulk without nodes", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount({ verb: "remove", bulkId: BULK, rows }, { node: null }, true);
    expect(linesOf(cellsOf("web")[0])).toEqual(["Failed", "It's running now"]);
  });

  it("cuts a name with a digest, with the whole name in a tooltip", async () => {
    me = makeMe({ instanceAdmin: true });
    await mount({ verb: "remove", bulkId: BULK, rows }, undefined, true);
    const pinned = screen.getByText(PINNED);
    expect(classes(pinned)).toContain("truncate");
    expect(pinned.getAttribute("data-slot")).toBe("tooltip-trigger");
  });
});
