// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnIgnore } from "@/api/vuln-ignores";
import { TooltipProvider } from "@/components/ui/tooltip";
import { AllIgnoresCard } from "@/features/vulns/all-ignores-card";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The Ignores for all environments card (plan 34-12, D-11 card 3, D-13): the install-wide ignores with
// "Add ignore", and nothing at all for someone without vulns.ignore_all.

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

vi.mock("@/lib/toast", () => ({
  toastSuccess: vi.fn(),
  toastError: vi.fn(),
  toastInfo: vi.fn(),
}));

const DAY_MS = 24 * 60 * 60 * 1000;

const ignore = (extra: Partial<VulnIgnore> = {}): VulnIgnore => ({
  id: "ig1",
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "",
  envId: null,
  scope: "all",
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
  body: string;
}
let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let ignores: VulnIgnore[];

beforeEach(() => {
  flags.mobile = false;
  sent = [];
  me = makeMe({ instanceAdmin: true });
  ignores = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      sent.push({ method: req.method, path, body: req.method === "GET" ? "" : await req.text() });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") return Response.json({ items: [] });
      if (path === "/api/vulns/ignores" && req.method === "GET") {
        return Response.json({ ignores });
      }
      if (path === "/api/vulns/ignores" && req.method === "POST") {
        return Response.json(ignore({ id: "new", vulnId: "CVE-2026-9999" }), { status: 201 });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

function renderCard() {
  return render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <AllIgnoresCard />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const reads = () => sent.filter((s) => s.path === "/api/vulns/ignores" && s.method === "GET");
const writes = () => sent.filter((s) => s.method !== "GET");

describe("with vulns.ignore_all", () => {
  it("lists the ignores of every environment", async () => {
    ignores = [ignore(), ignore({ id: "ig2", vulnId: "CVE-2026-0002", pkg: "zlib" })];
    renderCard();
    expect(
      await screen.findByRole("heading", { name: "Ignores for all environments" }),
    ).toBeTruthy();
    expect(await screen.findByText("CVE-2026-0001")).toBeTruthy();
    expect(screen.getByText("CVE-2026-0002")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Add ignore" })).toBeTruthy();
  });

  it("says there are no ignores yet when the list is empty", async () => {
    renderCard();
    expect(
      await screen.findByText(
        "No ignores yet. An ignore hides one finding from the page, badges and alerts until it expires.",
      ),
    ).toBeTruthy();
  });

  it("opens the add dialog for every environment and posts to the all-environments route", async () => {
    renderCard();
    await screen.findByText(/No ignores yet/);
    fireEvent.click(screen.getByRole("button", { name: "Add ignore" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("Add an ignore");
    expect(within(dialog).queryByRole("radiogroup", { name: "Environments" })).toBeNull();
    fireEvent.change(within(dialog).getByLabelText("Vulnerability ID"), {
      target: { value: "CVE-2026-9999" },
    });
    fireEvent.click(within(dialog).getByRole("radio", { name: /^Mitigated/ }));
    fireEvent.change(within(dialog).getByLabelText("Reason"), { target: { value: "patched" } });
    const add = within(dialog).getByRole("button", { name: "Add ignore" }) as HTMLButtonElement;
    await waitFor(() => expect(add.disabled).toBe(false));
    fireEvent.click(add);
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect(writes()[0]?.path).toBe("/api/vulns/ignores");
    expect(JSON.parse(writes()[0]?.body ?? "{}")).toMatchObject({ vulnId: "CVE-2026-9999" });
  });

  it("opens an ignore in edit mode from its menu", async () => {
    ignores = [ignore()];
    renderCard();
    await screen.findByText("CVE-2026-0001");
    fireEvent.pointerDown(screen.getByRole("button", { name: "Actions for CVE-2026-0001" }), {
      button: 0,
      ctrlKey: false,
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Edit ignore" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("Edit ignore for CVE-2026-0001");
  });

  it("asks for a confirmation before removing an ignore", async () => {
    ignores = [ignore()];
    renderCard();
    await screen.findByText("CVE-2026-0001");
    fireEvent.pointerDown(screen.getByRole("button", { name: "Actions for CVE-2026-0001" }), {
      button: 0,
      ctrlKey: false,
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Remove ignore" }));
    expect(await screen.findByRole("alertdialog")).toBeTruthy();
    expect(writes()).toHaveLength(0);
  });
});

describe("without vulns.ignore_all", () => {
  it("draws nothing, not even an empty card, and never asks for the list", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    renderCard();
    // Wait for who is signed in, then for every query the card might have started to finish: the card
    // asks for the list in the render that follows, so the settled client is the proof it did not.
    await waitFor(() => expect(client.getQueryState(["me"])?.status).toBe("success"));
    await settled(client);
    expect(screen.queryByRole("heading", { name: "Ignores for all environments" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add ignore" })).toBeNull();
    expect(screen.queryByText(/No ignores yet/)).toBeNull();
    expect(reads()).toHaveLength(0);
  });
});
