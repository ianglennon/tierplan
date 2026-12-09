// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { EnvironmentItem } from "@/api/environments";
import type { VulnScanEnvPolicy } from "@/api/vuln-policy";
import { TooltipProvider } from "@/components/ui/tooltip";
import { EnvVulnsCard } from "@/features/vulns/env-vulns-card";
import "@/i18n";
import { makeMe } from "@/test-me";

// The environment's "Vulnerability scanning" card (plan 34-23, D-12, S6): the overrides with where
// each value comes from, "Use global", per-field permissions, the environment's ignores and the
// muted repositories.

const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
  toastSuccessWithAction: vi.fn(),
}));

const ENV = "e1";

const AGENT_ENV = {
  id: ENV,
  name: "e1",
  kind: "agent",
  envType: "swarm",
} as unknown as EnvironmentItem;

function policy(over: Partial<VulnScanEnvPolicy> = {}): VulnScanEnvPolicy {
  return {
    envId: ENV,
    version: 3,
    timezone: "Europe/London",
    enabled: null,
    schedule: null,
    schedulePreset: null,
    notifyMin: null,
    blockMin: null,
    shareResults: null,
    memoryBytes: null,
    nanoCpus: null,
    maxImageBytes: null,
    budgetSeconds: null,
    effective: {
      enabled: true,
      schedule: "0 */6 * * *",
      schedulePreset: "every_6h",
      notifyMin: 7,
      notifyMinOrigin: "global",
      blockMin: 9,
      blockMinOrigin: "global",
      shareResults: true,
      memoryBytes: 0,
      nanoCpus: 0,
      maxImageBytes: 0,
      budgetSeconds: 0,
    },
    ...over,
  };
}

let me: ReturnType<typeof makeMe>;
let held: VulnScanEnvPolicy;
let puts: Record<string, unknown>[];
let client: QueryClient;
// What the stubbed server answers to a save instead of the usual.
let saveAnswer: (() => Response) | undefined;
let readAnswer: (() => Promise<Response>) | undefined;

const problem = (
  type: string,
  status: number,
  detail: string,
  errors: { location: string; message: string }[] = [],
) =>
  new Response(JSON.stringify({ type, title: "Error", status, detail, errors }), {
    status,
    headers: { "Content-Type": "application/problem+json" },
  });

// What a save leaves stored: a field in the body is the new override, one left out follows the
// default (a PUT is a full replace).
function applied(body: Record<string, unknown>): VulnScanEnvPolicy {
  const next = policy({
    version: held.version + 1,
    enabled: (body.enabled as boolean | undefined) ?? null,
    schedule: (body.schedule as string | undefined) ?? null,
    schedulePreset: (body.schedulePreset as VulnScanEnvPolicy["schedulePreset"]) ?? null,
    notifyMin: (body.notifyMin as number | undefined) ?? null,
    blockMin: (body.blockMin as number | undefined) ?? null,
  });
  next.effective = {
    ...next.effective,
    enabled: next.enabled ?? next.effective.enabled,
    notifyMin: next.notifyMin ?? 7,
    notifyMinOrigin: next.notifyMin === null ? "global" : "environment",
    blockMin: next.blockMin ?? 9,
    blockMinOrigin: next.blockMin === null ? "global" : "environment",
  };
  return next;
}

beforeEach(() => {
  setCsrfToken(null);
  me = makeMe({ envs: { [ENV]: "admin" } });
  held = policy();
  puts = [];
  saveAnswer = undefined;
  readAnswer = undefined;
  for (const m of Object.values(toasts)) m.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "e1", envType: "swarm" }] });
      }
      if (path === `/api/env/${ENV}/vulns/scan/policy` && req.method === "GET") {
        return readAnswer ? readAnswer() : Response.json(held);
      }
      if (path === `/api/env/${ENV}/vulns/scan/policy` && req.method === "PUT") {
        const body = (await req.json()) as Record<string, unknown>;
        puts.push(body);
        if (saveAnswer) return saveAnswer();
        held = applied(body);
        return Response.json(held);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mount(env: EnvironmentItem = AGENT_ENV) {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <EnvVulnsCard env={env} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const SAVE = "Save scanning settings";
const row = async (name: string) => within(await screen.findByRole("group", { name }));

async function pick(name: string, option: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name }), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

describe("EnvVulnsCard overrides", () => {
  it("shows an inherited threshold on its band with 'Inherited from global' and no Use global", async () => {
    mount();
    const notify = await row("Notify at");
    expect(notify.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
      "High (7.0 and above)",
    );
    expect(notify.getByText("Inherited from global")).toBeTruthy();
    expect(notify.queryByText("Set for this environment")).toBeNull();
    expect(notify.queryByRole("button", { name: /Use global/ })).toBeNull();
  });

  it("saves one overridden threshold with the version and nothing else, then shows where it is set", async () => {
    mount();
    await pick("Notify at", "Critical (9.0 and above)");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({ notifyMin: 9, version: 3 });
    const notify = await row("Notify at");
    await waitFor(() => expect(notify.getByText("Set for this environment")).toBeTruthy());
    expect(notify.getByRole("button", { name: /Use global/ })).toBeTruthy();
    expect(toasts.success).toHaveBeenCalledWith("Scanning settings saved.");
  });

  it("sends null for a field set back with Use global", async () => {
    held = policy({
      notifyMin: 9,
      effective: { ...policy().effective, notifyMin: 9, notifyMinOrigin: "environment" },
    });
    mount();
    const notify = await row("Notify at");
    expect(notify.getByText("Set for this environment")).toBeTruthy();
    fireEvent.click(notify.getByRole("button", { name: /Use global/ }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({ notifyMin: null, version: 3 });
  });

  it("carries an override it does not edit back as read, so a save never clears it", async () => {
    held = policy({
      enabled: false,
      memoryBytes: 1_000_000,
      effective: { ...policy().effective, enabled: false },
    });
    mount();
    await pick("Notify at", "Critical (9.0 and above)");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({
      notifyMin: 9,
      enabled: false,
      memoryBytes: 1_000_000,
      version: 3,
    });
  });

  it("offers no blocking switch and no resource fields, and says Block at is stored only", async () => {
    mount();
    const block = await row("Block at");
    expect(
      block.getByText("Stored for blocking, which is off. Nothing is stopped by this yet."),
    ).toBeTruthy();
    expect(screen.queryByRole("switch", { name: /block/i })).toBeNull();
    expect(screen.queryByText(/memory|CPU|largest image|share/i)).toBeNull();
  });
});
