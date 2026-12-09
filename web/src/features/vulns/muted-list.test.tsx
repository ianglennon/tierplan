// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnAlertMute } from "@/api/vuln-mutes";
import { TooltipProvider } from "@/components/ui/tooltip";
import { MutedList } from "@/features/vulns/muted-list";
import "@/i18n";
import { makeMe } from "@/test-me";

// The environment's muted repositories (plan 34-08, D-12 row 5, D-16): each with "Unmute alerts", the
// list read from the server, an empty line when none are muted.

const toasts = vi.hoisted(() => ({
  success: vi.fn<(m: string) => void>(),
  error: vi.fn<(m: string) => void>(),
  withAction: vi.fn<(m: string, label: string, onClick: () => void) => void>(),
  info: vi.fn<(m: string, ms?: number) => void>(),
}));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastSuccessWithAction: toasts.withAction,
  toastInfo: toasts.info,
}));

const ENV = "e1";
const NGINX = "docker.io/library/nginx";
const REDIS = "ghcr.io/acme/cache/redis";
const LONG = `registry.example.com/${"very-long-organisation-name/".repeat(6)}service`;

const mute = (repository: string, extra: Partial<VulnAlertMute> = {}): VulnAlertMute => ({
  repository,
  mutedBy: "Ada",
  mutedAt: "2026-12-01T10:00:00Z",
  ...extra,
});

interface Sent {
  method: string;
  path: string;
}
let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let mutes: VulnAlertMute[];
let listStatus: number;

beforeEach(() => {
  sent = [];
  mutes = [mute(NGINX), mute(REDIS, { mutedBy: "" })];
  listStatus = 200;
  me = makeMe({ envs: { [ENV]: "admin" } });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  for (const m of Object.values(toasts)) m.mockClear();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (path === `/api/env/${ENV}/vulns/alerts/mutes` && req.method === "GET") {
        sent.push({ method: "GET", path });
        if (listStatus !== 200) return Response.json({ title: "boom" }, { status: listStatus });
        return Response.json({ mutes });
      }
      if (path.startsWith(`/api/env/${ENV}/vulns/alerts/mutes/`)) {
        sent.push({ method: req.method, path });
        if (req.method === "DELETE") {
          const gone = decodeURIComponent(path.split("/mutes/")[1] ?? "");
          mutes = mutes.filter((m) => m.repository !== gone);
          return Response.json({ repository: gone, muted: false, changed: true });
        }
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

function mount() {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <MutedList envId={ENV} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const writes = () => sent.filter((s) => s.method !== "GET");

describe("MutedList", () => {
  it("shows a skeleton while the list loads", () => {
    mount();
    expect(document.querySelector("[data-slot=skeleton]")).not.toBeNull();
    expect(screen.getByRole("list").getAttribute("aria-busy")).toBe("true");
  });

  it("lists every muted repository with Unmute alerts and who muted it", async () => {
    mount();
    expect(await screen.findByText(NGINX)).toBeTruthy();
    expect(screen.getByText(REDIS)).toBeTruthy();
    expect(screen.getAllByRole("button", { name: /^Unmute alerts/ })).toHaveLength(2);
    expect(screen.getByText(/Muted by Ada on /)).toBeTruthy();
    expect(screen.getByText(/^Muted on /)).toBeTruthy();
  });

  it("unmutes one on a press, sends the DELETE and drops the row after the refetch", async () => {
    mount();
    await screen.findByText(NGINX);
    fireEvent.click(screen.getByRole("button", { name: `Unmute alerts for ${NGINX}` }));

    await waitFor(() => expect(writes()).toHaveLength(1));
    expect(writes()[0]).toEqual({
      method: "DELETE",
      path: `/api/env/${ENV}/vulns/alerts/mutes/docker.io%2Flibrary%2Fnginx`,
    });
    await waitFor(() => expect(screen.queryByText(NGINX)).toBeNull());
    expect(screen.getByText(REDIS)).toBeTruthy();
    expect(toasts.success).toHaveBeenCalledWith(`Alerts on for ${NGINX}.`);
  });

  it("says no repository is muted when the list is empty", async () => {
    mutes = [];
    mount();
    expect(
      await screen.findByText(
        "No repositories are muted. Mute one from a row on the Vulnerabilities page.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Unmute alerts/ })).toBeNull();
  });

  it("says so, with a Retry, when the list cannot be read", async () => {
    listStatus = 500;
    mount();
    expect(await screen.findByRole("alert")).toBeTruthy();
    listStatus = 200;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText(NGINX)).toBeTruthy();
  });

  it("makes the buttons unavailable with the reason without vulns.ignore and sends nothing", async () => {
    me = makeMe({ envs: { [ENV]: "operator" } });
    mount();
    await screen.findByText(NGINX);
    const button = await waitFor(() => {
      const b = screen.getByRole("button", { name: `Unmute alerts for ${NGINX}` });
      expect(b.getAttribute("aria-disabled")).toBe("true");
      return b;
    });
    fireEvent.click(button);
    expect(writes()).toHaveLength(0);
    expect(toasts.info).toHaveBeenCalledWith("Needs Admin to change the muted alerts in Prod.");
  });

  it("truncates a long repository name and keeps the whole name in a tooltip", async () => {
    mutes = [mute(LONG)];
    mount();
    const name = await screen.findByText(LONG);
    expect(name.className).toContain("truncate");
    fireEvent.pointerMove(name);
    fireEvent.focus(name);
    expect((await screen.findAllByText(LONG)).length).toBeGreaterThan(1);
  });

  it("names the images with no name and unmutes them by the dash segment", async () => {
    mutes = [mute("")];
    mount();
    fireEvent.click(
      await screen.findByRole("button", { name: "Unmute alerts for images with no name" }),
    );
    await waitFor(() => expect(writes()).toHaveLength(1));
    expect(writes()[0]?.path).toBe(`/api/env/${ENV}/vulns/alerts/mutes/-`);
  });
});
