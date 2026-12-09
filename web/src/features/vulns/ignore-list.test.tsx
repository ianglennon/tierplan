// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnIgnore } from "@/api/vuln-ignores";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { IgnoreList } from "@/features/vulns/ignore-list";
import "@/i18n";

// The ignore list and the remove confirmation (plan 34-07, D-13, S8): who added what, why and until
// when, whole and wrapping, with a confirmation before anything is removed.

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

const ENV = "e1";
const DAY_MS = 24 * 60 * 60 * 1000;
const day = (iso: string) =>
  new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(new Date(iso));

const ignore = (extra: Partial<VulnIgnore> = {}): VulnIgnore => ({
  id: "ig1",
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "docker.io/library/nginx",
  envId: ENV,
  scope: "environment",
  category: "accepted_risk",
  reason: "Not reachable",
  expiresAt: new Date(Date.now() + 20 * DAY_MS).toISOString(),
  expired: false,
  createdBy: "Ada",
  updatedBy: "Ada",
  createdAt: "2026-11-20T10:00:00Z",
  updatedAt: "2026-11-20T10:00:00Z",
  ...extra,
});

interface Sent {
  method: string;
  path: string;
}
let sent: Sent[];
let answerDelete: () => Response;
let client: QueryClient;

beforeEach(() => {
  flags.mobile = false;
  sent = [];
  answerDelete = () => new Response(null, { status: 204 });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      sent.push({ method: req.method, path: new URL(req.url).pathname });
      if (req.method === "DELETE") return answerDelete();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

const writes = () => sent.filter((s) => s.method !== "GET");

function mount(props: Partial<React.ComponentProps<typeof IgnoreList>> = {}) {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <IgnoreList
          ignores={[ignore()]}
          emptyText="Nothing ignored."
          canEdit
          environmentName="prod"
          {...props}
        />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const openMenu = (name: string) =>
  fireEvent.keyDown(screen.getByRole("button", { name }), { key: "Enter" });

describe("IgnoreList", () => {
  it("draws the columns of D-13 for each ignore", () => {
    mount({
      ignores: [
        ignore(),
        ignore({
          id: "ig2",
          vulnId: "CVE-2026-0002",
          pkg: "",
          envId: null,
          scope: "all",
          repository: "",
        }),
        ignore({ id: "ig3", vulnId: "CVE-2026-0003", createdBy: "", expiresAt: null }),
      ],
    });
    const headers = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers.slice(0, 7)).toEqual([
      "Vulnerability",
      "Package",
      "Scope",
      "Why",
      "Reason",
      "Added by",
      "Expires",
    ]);
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(3);
    const first = within(rows[0] as HTMLElement);
    expect(first.getByText("CVE-2026-0001")).toBeTruthy();
    expect(first.getByText("openssl")).toBeTruthy();
    expect(first.getByText("docker.io/library/nginx · prod")).toBeTruthy();
    expect(first.getByText("Accepted risk")).toBeTruthy();
    expect(first.getByText("Not reachable")).toBeTruthy();
    expect(first.getByText("Ada")).toBeTruthy();
    expect(first.getByText(day("2026-11-20T10:00:00Z"))).toBeTruthy();

    const second = within(rows[1] as HTMLElement);
    expect(second.getByText("Any package")).toBeTruthy();
    expect(second.getByText("All images · All environments")).toBeTruthy();

    const third = within(rows[2] as HTMLElement);
    expect(third.getByText("Someone")).toBeTruthy();
    expect(third.getByText("Never")).toBeTruthy();
  });

  it("mutes an expired ignore, says when it expired and keeps it listed", () => {
    const expiresAt = new Date(Date.now() - 3 * DAY_MS).toISOString();
    mount({ ignores: [ignore({ expired: true, expiresAt }), ignore({ id: "ig2" })] });
    const [expired, active] = screen.getAllByRole("row").slice(1) as HTMLElement[];
    expect(within(expired as HTMLElement).getByText(`Expired ${day(expiresAt)}`)).toBeTruthy();
    expect(expired?.className).toContain("text-muted-foreground");
    expect(active?.className).not.toContain("text-muted-foreground");
    expect(within(active as HTMLElement).queryByText(/^Expired/)).toBeNull();
  });

  it("shows a 300-character reason whole, with a wrapping class", () => {
    const reason = `${"because ".repeat(37)}ends`;
    expect(reason).toHaveLength(300);
    mount({ ignores: [ignore({ reason })] });
    const cell = screen.getByText(reason);
    expect(cell.textContent).toBe(reason);
    expect(cell.className).toContain("whitespace-pre-wrap");
    expect(cell.className).toContain("break-words");
    expect(cell.className).not.toContain("truncate");
  });

  it("says what is missing when there are no ignores", () => {
    mount({ ignores: [] });
    expect(screen.getByText("Nothing ignored.")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("draws stacked cards with the same fields under 768px", () => {
    flags.mobile = true;
    const expiresAt = new Date(Date.now() - DAY_MS).toISOString();
    mount({
      ignores: [
        ignore({ reason: "A long reason that wraps", expired: true, expiresAt, createdBy: "" }),
      ],
    });
    expect(screen.queryByRole("table")).toBeNull();
    const card = screen.getByRole("listitem");
    const text = card.textContent ?? "";
    for (const piece of [
      "CVE-2026-0001",
      "openssl",
      "docker.io/library/nginx · prod",
      "Accepted risk",
      "A long reason that wraps",
      "Added by: Someone",
      `Expired ${day(expiresAt)}`,
    ]) {
      expect(text).toContain(piece);
    }
    expect(card.className).toContain("text-muted-foreground");
    expect(within(card).getByRole("button", { name: "Actions for CVE-2026-0001" })).toBeTruthy();
  });
});

describe("IgnoreList, actions", () => {
  it("offers Edit ignore, which hands the ignore to the caller", () => {
    const onEdit = vi.fn();
    const one = ignore();
    mount({ ignores: [one], onEdit });
    openMenu("Actions for CVE-2026-0001");
    fireEvent.click(screen.getByRole("menuitem", { name: "Edit ignore" }));
    expect(onEdit).toHaveBeenCalledWith(one);
    expect(writes()).toEqual([]);
  });

  it("asks before removing, and Keep ignore sends nothing", async () => {
    mount();
    openMenu("Actions for CVE-2026-0001");
    fireEvent.click(screen.getByRole("menuitem", { name: "Remove ignore" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Remove this ignore?")).toBeTruthy();
    expect(dialog.textContent).toContain(
      "CVE-2026-0001 will show again in the page and badges, and can alert again. This can't be undone.",
    );
    expect(writes()).toEqual([]);
    fireEvent.click(within(dialog).getByRole("button", { name: "Keep ignore" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(writes()).toEqual([]);
  });

  it("removes the ignore when confirmed and says so", async () => {
    const refresh = vi.spyOn(client, "invalidateQueries");
    mount();
    openMenu("Actions for CVE-2026-0001");
    fireEvent.click(screen.getByRole("menuitem", { name: "Remove ignore" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove ignore" }));
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect(writes()[0]).toEqual({
      method: "DELETE",
      path: `/api/env/${ENV}/vulns/ignores/ig1`,
    });
    expect(await screen.findByText("Ignore removed.")).toBeTruthy();
    const keys = refresh.mock.calls.map((c) => JSON.stringify(c[0]?.queryKey));
    expect(keys).toContain(JSON.stringify(["env", ENV, "vulns"]));
    expect(keys).toContain(JSON.stringify(["vulns", "findings"]));
  });

  it("removes an ignore of every environment through the global route", async () => {
    mount({ ignores: [ignore({ envId: null, scope: "all" })] });
    openMenu("Actions for CVE-2026-0001");
    fireEvent.click(screen.getByRole("menuitem", { name: "Remove ignore" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove ignore" }));
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect(writes()[0]?.path).toBe("/api/vulns/ignores/ig1");
  });

  it("says when the removal failed", async () => {
    answerDelete = () =>
      Response.json({ status: 404, type: "ignore_not_found", title: "Not found" }, { status: 404 });
    mount();
    openMenu("Actions for CVE-2026-0001");
    fireEvent.click(screen.getByRole("menuitem", { name: "Remove ignore" }));
    const dialog = await screen.findByRole("alertdialog");
    await act(async () => {
      fireEvent.click(within(dialog).getByRole("button", { name: "Remove ignore" }));
    });
    expect(
      await screen.findByText("TierPlan couldn't remove this ignore. Try again."),
    ).toBeTruthy();
  });

  it("draws no actions for read-only rows", () => {
    mount({ readOnly: true });
    expect(screen.queryByRole("button", { name: /^Actions for/ })).toBeNull();
    expect(screen.getAllByRole("columnheader")).toHaveLength(7);
  });

  it("makes the actions unavailable with their reason without the permission, or hides them", () => {
    mount({ canEdit: false, needsReason: "Needs Admin to change ignores in prod." });
    const button = screen.getByRole("button", { name: "Actions for CVE-2026-0001" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    cleanup();
    mount({ canEdit: false });
    expect(screen.queryByRole("button", { name: /^Actions for/ })).toBeNull();
  });
});
