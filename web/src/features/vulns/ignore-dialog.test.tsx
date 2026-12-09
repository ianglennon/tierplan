// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, type Mock, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { IgnoreDialog, type IgnoreFinding } from "@/features/vulns/ignore-dialog";
import "@/i18n";
import { makeMe } from "@/test-me";

// The ignore dialog (plan 34-07, D-15, S8): a finding's ignore, from the row to the server and back.

const ENV = "e1";
const DAY_MS = 24 * 60 * 60 * 1000;

const finding: IgnoreFinding = {
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "docker.io/library/nginx",
  envId: ENV,
};

interface Sent {
  method: string;
  path: string;
  body?: Record<string, unknown>;
}

let sent: Sent[];
let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let answer: (req: Request) => Response;
let onOpenChange: Mock<(open: boolean) => void>;

const created = (extra: Record<string, unknown> = {}) => ({
  id: "ig1",
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: "docker.io/library/nginx",
  envId: ENV,
  scope: "environment",
  category: "accepted_risk",
  reason: "r",
  expiresAt: null,
  expired: false,
  createdBy: "admin",
  updatedBy: "admin",
  createdAt: new Date().toISOString(),
  updatedAt: new Date().toISOString(),
  ...extra,
});

beforeEach(() => {
  sent = [];
  onOpenChange = vi.fn<(open: boolean) => void>();
  me = makeMe({ envs: { [ENV]: "admin" } });
  answer = () => Response.json(created(), { status: 201 });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      const body = await req
        .clone()
        .json()
        .catch(() => undefined);
      sent.push({ method: req.method, path, body });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "prod", envType: "swarm" }] });
      }
      if (req.method !== "GET") return answer(req);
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

async function mount(f: IgnoreFinding = finding) {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <IgnoreDialog mode="finding" finding={f} open onOpenChange={onOpenChange} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  await screen.findByRole("radio", { name: "This environment (prod)" });
}

const submitButton = () => screen.getByRole("button", { name: "Ignore finding" });

async function fill(category = "Accepted risk", reason = "Not reachable from outside") {
  fireEvent.click(screen.getByRole("radio", { name: new RegExp(`^${category}`) }));
  fireEvent.change(screen.getByLabelText("Reason"), { target: { value: reason } });
  await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(false));
}

describe("IgnoreDialog, from a finding", () => {
  it("is pre-filled from the finding, with no category and no reason, and cannot be sent yet", async () => {
    await mount();
    expect(screen.getByRole("dialog").textContent).toContain("Ignore CVE-2026-0001");
    expect(screen.getByRole("radio", { name: "This package (openssl)" })).toBeTruthy();
    expect(
      screen.getByRole("radio", { name: "This image (docker.io/library/nginx)" }),
    ).toBeTruthy();
    expect(screen.getByRole("radio", { name: "This environment (prod)" })).toBeTruthy();
    for (const name of ["Not affected", "Accepted risk", "Mitigated"]) {
      const radio = screen.getByRole("radio", { name: new RegExp(`^${name}`) });
      expect(radio.getAttribute("aria-checked")).toBe("false");
    }
    expect((screen.getByLabelText("Reason") as HTMLTextAreaElement).value).toBe("");
    await waitFor(() => expect((submitButton() as HTMLButtonElement).disabled).toBe(true));
    expect(writes()).toEqual([]);
  });

  it("posts the finding's values to the environment route, then toasts, closes and refreshes", async () => {
    await mount();
    const refresh = vi.spyOn(client, "invalidateQueries");
    await fill();
    const before = Date.now();
    fireEvent.click(submitButton());
    await waitFor(() => expect(writes()).toHaveLength(1));
    const post = writes()[0] as Sent;
    expect(post.method).toBe("POST");
    expect(post.path).toBe(`/api/env/${ENV}/vulns/ignores`);
    expect(post.body).toMatchObject({
      vulnId: "CVE-2026-0001",
      pkg: "openssl",
      repository: "docker.io/library/nginx",
      category: "accepted_risk",
      reason: "Not reachable from outside",
    });
    const expiry = new Date(post.body?.expiresAt as string).getTime();
    expect(Math.abs(expiry - (before + 90 * DAY_MS))).toBeLessThan(60_000);

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(await screen.findByText("Ignored CVE-2026-0001.")).toBeTruthy();
    const keys = refresh.mock.calls.map((c) => JSON.stringify(c[0]?.queryKey));
    expect(keys).toContain(JSON.stringify(["env", ENV, "vulns"]));
    expect(keys).toContain(JSON.stringify(["env", ENV, "images"]));
    expect(keys).toContain(JSON.stringify(["vulns", "findings"]));
  });

  it("keeps the dialog open with the server's refusal and the typed reason on a 409", async () => {
    answer = () =>
      Response.json(
        {
          status: 409,
          type: "ignore_exists",
          title: "Conflict",
          detail: "An identical ignore is already active.",
        },
        { status: 409 },
      );
    await mount();
    await fill("Mitigated", "A WAF blocks it");
    fireEvent.click(submitButton());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("TierPlan couldn't save this ignore. Try again.");
    expect(alert.textContent).toContain("An identical ignore is already active.");
    expect(onOpenChange).not.toHaveBeenCalledWith(false);
    expect((screen.getByLabelText("Reason") as HTMLTextAreaElement).value).toBe("A WAF blocks it");
    expect(screen.getByRole("radio", { name: /^Mitigated/ }).getAttribute("aria-checked")).toBe(
      "true",
    );
  });

  it("closes without sending when it is dismissed with Don't ignore", async () => {
    await mount();
    fireEvent.click(screen.getByRole("button", { name: "Don't ignore" }));
    expect(onOpenChange).toHaveBeenCalledWith(false);
    expect(writes()).toEqual([]);
  });
});

describe("IgnoreDialog, while it saves", () => {
  it("shows the pending state and sends one request for two presses", async () => {
    let release: (() => void) | undefined;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    vi.mocked(fetch).mockImplementation(async (input: RequestInfo | URL) => {
      const req = input as Request;
      const path = new URL(req.url).pathname;
      const body = await req
        .clone()
        .json()
        .catch(() => undefined);
      sent.push({ method: req.method, path, body });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "prod", envType: "swarm" }] });
      }
      if (req.method === "POST") {
        await gate;
        return Response.json(created(), { status: 201 });
      }
      return Response.json({}, { status: 404 });
    });
    await mount();
    await fill();
    fireEvent.click(submitButton());
    expect(await screen.findByText("Saving…")).toBeTruthy();
    const pendingButton = screen.getByRole("button", { name: /Saving/ }) as HTMLButtonElement;
    fireEvent.click(pendingButton);
    fireEvent.submit(pendingButton.closest("form") as HTMLFormElement);
    await act(async () => {
      release?.();
    });
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(writes()).toHaveLength(1);
  });
});
