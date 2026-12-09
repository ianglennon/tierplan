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
// The requests the stubbed server saw, "METHOD path".
let seen: string[];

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
  seen = [];
  for (const m of Object.values(toasts)) m.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      seen.push(`${req.method} ${path}`);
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

// A caller who holds only the named permissions on the environment.
function holding(...names: string[]) {
  return makeMe({
    permissions: { global: [], environments: { [ENV]: ["environments.read", ...names] } },
  });
}

const reasonOf = (el: HTMLElement) =>
  document.getElementById(el.getAttribute("aria-describedby")?.split(" ").pop() ?? "")?.textContent;

describe("EnvVulnsCard permissions, local environments and failures", () => {
  it("lets vulns.policy change the thresholds while the switch and schedule say what they need, and saves only those", async () => {
    me = holding("vulns.policy");
    mount();
    const enabled = await row("Scan images for vulnerabilities");
    const sw = enabled.getByRole("switch");
    expect(sw.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(sw)).toBe("Needs Admin to change this in e1.");
    const schedule = await row("Scan schedule");
    const preset = schedule.getByRole("combobox");
    expect(preset.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(preset)).toBe("Needs Admin to change this in e1.");
    expect(
      screen.getByRole("combobox", { name: "Notify at" }).getAttribute("aria-disabled"),
    ).toBeNull();

    await pick("Notify at", "Critical (9.0 and above)");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({ notifyMin: 9, version: 3 });
  });

  it("holds every row and Save shut for a caller with none of the scanning permissions", async () => {
    me = holding();
    held = policy({
      notifyMin: 9,
      effective: { ...policy().effective, notifyMin: 9, notifyMinOrigin: "environment" },
    });
    mount();
    const notify = await row("Notify at");
    const band = notify.getByRole("combobox", { name: "Notify at" });
    expect(band.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(band)).toBe("Needs Admin to change this in e1.");
    // Use global is there, because the override is, and shut as well.
    expect(notify.getByRole("button", { name: /Use global/ }).getAttribute("aria-disabled")).toBe(
      "true",
    );
    const save = screen.getByRole("button", { name: SAVE });
    expect(save.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(save);
    expect(puts).toHaveLength(0);
  });

  it("explains a local environment in one sentence, with no switch, schedule or thresholds and no read", async () => {
    mount({ ...AGENT_ENV, kind: "local" } as EnvironmentItem);
    expect(
      await screen.findByText(
        "Scanning needs an agent on this host. There is nothing to set until one is added.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("switch")).toBeNull();
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.queryByRole("button", { name: SAVE })).toBeNull();
    expect(seen).not.toContain(`GET /api/env/${ENV}/vulns/scan/policy`);
  });

  it("shows a destructive alert and keeps the edited value when the save fails", async () => {
    saveAnswer = () => problem("internal_error", 500, "boom");
    mount();
    await pick("Notify at", "Critical (9.0 and above)");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("TierPlan couldn't save the scanning settings. Try again.");
    expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
      "Critical (9.0 and above)",
    );
    expect(toasts.success).not.toHaveBeenCalled();
  });

  it("names who changed the settings on a 409 and Reload settings reads again and clears the edits", async () => {
    saveAnswer = () =>
      problem("settings_changed", 409, "changed", [{ location: "changedBy", message: "Ada" }]);
    mount();
    await pick("Notify at", "Critical (9.0 and above)");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    expect(
      await screen.findByText(
        "Ada changed these settings while you were editing. Reload to see their changes.",
      ),
    ).toBeTruthy();
    const reads = () => seen.filter((s) => s === `GET /api/env/${ENV}/vulns/scan/policy`).length;
    const before = reads();
    fireEvent.click(screen.getByRole("button", { name: "Reload settings" }));
    await waitFor(() => expect(reads()).toBeGreaterThan(before));
    await waitFor(() =>
      expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
        "High (7.0 and above)",
      ),
    );
    expect(screen.queryByRole("button", { name: "Reload settings" })).toBeNull();
  });

  it("shows skeleton rows and no Save while the policy loads", async () => {
    readAnswer = () => new Promise<Response>(() => {});
    mount();
    expect(
      await screen.findByRole("status", { name: "Loading the scanning settings" }),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: SAVE })).toBeNull();
  });
});
