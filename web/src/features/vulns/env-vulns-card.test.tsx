// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { EnvironmentItem } from "@/api/environments";
import type { VulnIgnore } from "@/api/vuln-ignores";
import type { VulnAlertMute } from "@/api/vuln-mutes";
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

// The ignore list draws a table from 768px and cards below it.
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }));

const ENV = "e1";
const NGINX = "docker.io/library/nginx";

const ignore = (extra: Partial<VulnIgnore> = {}): VulnIgnore => ({
  id: "ig1",
  vulnId: "CVE-2026-0001",
  pkg: "openssl",
  repository: NGINX,
  envId: ENV,
  scope: "environment",
  category: "accepted_risk",
  reason: "Not reachable",
  expiresAt: null,
  expired: false,
  createdBy: "Ada",
  updatedBy: "Ada",
  createdAt: "2026-11-20T10:00:00Z",
  updatedAt: "2026-11-20T10:00:00Z",
  ...extra,
});
const mute = (repository: string): VulnAlertMute => ({
  repository,
  mutedBy: "Ada",
  mutedAt: "2026-12-01T10:00:00Z",
});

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
    blockEnabled: null,
    overrideAllowed: null,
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
      blockEnabled: false,
      blockEnabledOrigin: "global",
      overrideAllowed: true,
      overrideAllowedOrigin: "global",
      blocking: false,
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
// The ignores and mutes the stubbed server holds.
let ignores: VulnIgnore[];
let mutes: VulnAlertMute[];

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
    blockEnabled: (body.blockEnabled as boolean | undefined) ?? null,
    overrideAllowed: (body.overrideAllowed as boolean | undefined) ?? null,
  });
  next.effective = {
    ...next.effective,
    enabled: next.enabled ?? next.effective.enabled,
    notifyMin: next.notifyMin ?? 7,
    notifyMinOrigin: next.notifyMin === null ? "global" : "environment",
    blockMin: next.blockMin ?? 9,
    blockMinOrigin: next.blockMin === null ? "global" : "environment",
    blockEnabled: next.blockEnabled ?? false,
    blockEnabledOrigin: next.blockEnabled === null ? "global" : "environment",
    overrideAllowed: next.overrideAllowed ?? true,
    overrideAllowedOrigin: next.overrideAllowed === null ? "global" : "environment",
    blocking: (next.blockEnabled ?? false) && (next.enabled ?? next.effective.enabled),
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
  ignores = [];
  mutes = [];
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
      if (path === `/api/env/${ENV}/vulns/ignores` && req.method === "GET") {
        return Response.json({ ignores });
      }
      if (path === `/api/env/${ENV}/vulns/alerts/mutes` && req.method === "GET") {
        return Response.json({ mutes });
      }
      if (path.startsWith(`/api/env/${ENV}/vulns/alerts/mutes/`) && req.method === "DELETE") {
        const gone = decodeURIComponent(path.split("/mutes/")[1] ?? "");
        mutes = mutes.filter((m) => m.repository !== gone);
        return Response.json({ repository: gone, muted: false, changed: true });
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

  it("says what Block at does, and offers no resource fields", async () => {
    mount();
    const block = await row("Block at");
    expect(
      block.getByText(
        "Images with a finding at or above this score are blocked when blocking is on.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText(/memory|CPU|largest image|share/i)).toBeNull();
  });
});

describe("EnvVulnsCard gate switches", () => {
  it("shows Block vulnerable images Off and Allow overrides On after Block at, following the global default", async () => {
    mount();
    const blocking = await row("Block vulnerable images");
    expect(blocking.getByRole("switch").getAttribute("aria-checked")).toBe("false");
    expect(blocking.getByText("Inherited from global")).toBeTruthy();
    expect(
      blocking.getByText(
        "Refuse a deploy or update when an image has a finding at or above Critical (9.0). Rollbacks are never blocked.",
      ),
    ).toBeTruthy();
    const overrides = await row("Allow overrides");
    expect(overrides.getByRole("switch").getAttribute("aria-checked")).toBe("true");
    expect(overrides.getByText(/^Let people with the permission/)).toBeTruthy();
    expect(overrides.getByText(/This only matters while blocking is on\.$/)).toBeTruthy();
    // After Block at, in that order.
    const rows = ["Block at", "Block vulnerable images", "Allow overrides"].map((name) =>
      screen.getByRole("group", { name }),
    );
    expect(rows[0]?.compareDocumentPosition(rows[1] as Node)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
    expect(rows[1]?.compareDocumentPosition(rows[2] as Node)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING,
    );
  });

  it("turns blocking on, saves blockEnabled true with the version and shows On as set for this environment", async () => {
    mount();
    const blocking = await row("Block vulnerable images");
    fireEvent.click(blocking.getByRole("switch"));
    expect(screen.getByText("Unsaved changes")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({ blockEnabled: true, version: 3 });
    const after = await row("Block vulnerable images");
    await waitFor(() =>
      expect(after.getByRole("switch").getAttribute("aria-checked")).toBe("true"),
    );
    expect(after.getByText("Set for this environment")).toBeTruthy();
    expect(
      after.getByRole("button", { name: /Use global for Block vulnerable images/ }),
    ).toBeTruthy();
    // With blocking on, the override helper no longer says it matters only then.
    const overrides = await row("Allow overrides");
    expect(overrides.queryByText(/This only matters while blocking is on\./)).toBeNull();
  });

  it("sends null for a gate switch set back with Use global, and carries one it does not edit", async () => {
    held = policy({
      overrideAllowed: false,
      blockEnabled: true,
      effective: {
        ...policy().effective,
        blockEnabled: true,
        blockEnabledOrigin: "environment",
        overrideAllowed: false,
        overrideAllowedOrigin: "environment",
        blocking: true,
      },
    });
    mount();
    const overrides = await row("Allow overrides");
    expect(overrides.getByText("Set for this environment")).toBeTruthy();
    fireEvent.click(overrides.getByRole("button", { name: /Use global for Allow overrides/ }));
    // The caller cannot read the defaults, so the row keeps its value and says it follows them.
    await waitFor(() => expect(overrides.getByText("Inherited from global")).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(puts).toHaveLength(1));
    expect(puts[0]).toEqual({ blockEnabled: true, overrideAllowed: null, version: 3 });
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

describe("EnvVulnsCard where blocking cannot run", () => {
  const SCANNING_OFF = {
    enabled: false,
    effective: { ...policy().effective, enabled: false },
  } as const;

  it("holds the block switch shut with the reason while scanning is off, and leaves Allow overrides editable", async () => {
    held = policy(SCANNING_OFF);
    mount();
    const sw = (await row("Block vulnerable images")).getByRole("switch");
    expect(sw.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(sw)).toBe("Turn on scanning first. Blocking needs a scan.");
    fireEvent.click(sw);
    expect(sw.getAttribute("aria-checked")).toBe("false");
    const overrides = (await row("Allow overrides")).getByRole("switch");
    expect(overrides.getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(overrides);
    expect(overrides.getAttribute("aria-checked")).toBe("false");
  });

  it("keeps the held block switch drawn with an outline and shows the reason under it as text (G-35-6)", async () => {
    held = policy(SCANNING_OFF);
    mount();
    const blocking = await row("Block vulnerable images");
    const sw = blocking.getByRole("switch");
    expect(sw.className).toContain("data-unchecked:border-muted-foreground");
    // The reason is a line in the card, readable without hovering; the switch still cannot be turned on.
    const line = blocking.getByText("Turn on scanning first. Blocking needs a scan.", {
      selector: "p",
    });
    expect(line.getAttribute("aria-hidden")).toBe("true");
    expect(line.className).toContain("text-muted-foreground");
    fireEvent.click(sw);
    expect(sw.getAttribute("aria-checked")).toBe("false");
    // The switch's own description stays the sentence, from NeedsTooltip.
    expect(reasonOf(sw)).toBe("Turn on scanning first. Blocking needs a scan.");
  });

  it("shows the paused note, not the needs line, for a stored On while scanning is off", async () => {
    held = policy({
      ...SCANNING_OFF,
      blockEnabled: true,
      effective: {
        ...SCANNING_OFF.effective,
        blockEnabled: true,
        blockEnabledOrigin: "environment",
        blocking: false,
      },
    });
    mount();
    const blocking = await row("Block vulnerable images");
    expect(blocking.getByText("Blocking is paused while scanning is off.")).toBeTruthy();
    expect(blocking.queryByText("Turn on scanning first. Blocking needs a scan.")).toBeNull();
  });

  it("shows no needs line and no outline on the block switch while scanning is on", async () => {
    mount();
    const blocking = await row("Block vulnerable images");
    const sw = blocking.getByRole("switch");
    expect(sw.className).not.toContain("data-unchecked:border-muted-foreground");
    expect(blocking.queryByText("Turn on scanning first. Blocking needs a scan.")).toBeNull();
  });

  it("holds the block switch shut as soon as the draft turns scanning off, and opens it when scanning is on again", async () => {
    mount();
    // The switch is drawn again when it is held, so it is read afresh each time.
    const blockSwitch = async () => (await row("Block vulnerable images")).getByRole("switch");
    const scanning = (await row("Scan images for vulnerabilities")).getByRole("switch");
    expect((await blockSwitch()).getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(scanning);
    await waitFor(async () =>
      expect((await blockSwitch()).getAttribute("aria-disabled")).toBe("true"),
    );
    fireEvent.click((await row("Scan images for vulnerabilities")).getByRole("switch"));
    await waitFor(async () =>
      expect((await blockSwitch()).getAttribute("aria-disabled")).toBeNull(),
    );
  });

  it("keeps a stored On shown and says blocking is paused while scanning is off", async () => {
    held = policy({
      ...SCANNING_OFF,
      blockEnabled: true,
      effective: {
        ...SCANNING_OFF.effective,
        blockEnabled: true,
        blockEnabledOrigin: "environment",
        blocking: false,
      },
    });
    mount();
    const blocking = await row("Block vulnerable images");
    expect(blocking.getByRole("switch").getAttribute("aria-checked")).toBe("true");
    expect(blocking.getByText("Blocking is paused while scanning is off.")).toBeTruthy();
  });

  it("lets a stored On be switched off while scanning is off, and then holds it shut", async () => {
    held = policy({
      ...SCANNING_OFF,
      blockEnabled: true,
      effective: {
        ...SCANNING_OFF.effective,
        blockEnabled: true,
        blockEnabledOrigin: "environment",
        blocking: false,
      },
    });
    mount();
    const blockSwitch = async () => (await row("Block vulnerable images")).getByRole("switch");
    expect((await blockSwitch()).getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(await blockSwitch());
    await waitFor(async () =>
      expect((await blockSwitch()).getAttribute("aria-checked")).toBe("false"),
    );
    expect((await blockSwitch()).getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByText("Blocking is paused while scanning is off.")).toBeNull();
  });

  it("says nothing is paused while scanning is on, or while blocking is off", async () => {
    held = policy(SCANNING_OFF);
    mount();
    await row("Block vulnerable images");
    expect(screen.queryByText("Blocking is paused while scanning is off.")).toBeNull();
  });

  it("offers neither gate switch on a local environment", async () => {
    mount({ ...AGENT_ENV, kind: "local" } as EnvironmentItem);
    await screen.findByText(/^Scanning needs an agent on this host\./);
    expect(screen.queryByText("Block vulnerable images")).toBeNull();
    expect(screen.queryByText("Allow overrides")).toBeNull();
    expect(screen.queryByRole("switch")).toBeNull();
  });

  it("shows the server's refusal under the switch, linked to it, and keeps the draft", async () => {
    saveAnswer = () =>
      problem(
        "blocking_needs_scanning",
        422,
        "scanning would be off in this environment after the save",
      );
    mount({ ...AGENT_ENV, name: "Production" } as EnvironmentItem);
    const blocking = await row("Block vulnerable images");
    fireEvent.click(blocking.getByRole("switch"));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    const message = await screen.findByText(
      "Turn on scanning for Production before turning on blocking.",
    );
    expect(message.className).toContain("text-destructive");
    const sw = (await row("Block vulnerable images")).getByRole("switch");
    expect(sw.getAttribute("aria-describedby")?.split(" ")).toContain(message.id);
    expect(message.id).not.toBe("");
    expect(sw.getAttribute("aria-checked")).toBe("true");
    expect(screen.getByText("Unsaved changes")).toBeTruthy();
    expect(
      screen.queryByText("TierPlan couldn't save the scanning settings. Try again."),
    ).toBeNull();
    expect(toasts.success).not.toHaveBeenCalled();
    // Changing the switch again lifts the refusal.
    fireEvent.click(sw);
    await waitFor(() =>
      expect(
        screen.queryByText("Turn on scanning for Production before turning on blocking."),
      ).toBeNull(),
    );
  });

  it("holds both gate switches shut with the permission reason without vulns.policy", async () => {
    me = holding("vulns.toggle");
    mount();
    for (const name of ["Block vulnerable images", "Allow overrides"]) {
      const sw = (await row(name)).getByRole("switch");
      expect(sw.getAttribute("aria-disabled")).toBe("true");
      expect(reasonOf(sw)).toBe("Needs Admin to change this in e1.");
      const before = sw.getAttribute("aria-checked");
      fireEvent.click(sw);
      expect(sw.getAttribute("aria-checked")).toBe(before);
      // A switch held for want of permission keeps its outline too (G-35-6).
      expect(sw.className).toContain("data-unchecked:border-muted-foreground");
    }
    expect(puts).toHaveLength(0);
  });
});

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

describe("EnvVulnsCard ignores and muted alerts", () => {
  it("lists the environment's ignores, then the all-environment ones read-only under a separator", async () => {
    ignores = [
      ignore(),
      ignore({ id: "ig2", vulnId: "CVE-2026-0002", envId: null, scope: "all", repository: "" }),
    ];
    mount();
    const own = await screen.findByRole("heading", { name: "Ignores for this environment" });
    expect(own).toBeTruthy();
    expect(await screen.findByText("CVE-2026-0001")).toBeTruthy();
    expect(screen.getByText("CVE-2026-0002")).toBeTruthy();
    expect(screen.getByText("Applies to all environments")).toBeTruthy();
    expect(document.querySelector('[data-slot="separator"]')).not.toBeNull();
    // Only the environment's own ignore has an actions menu.
    expect(screen.getAllByRole("button", { name: /^Actions for / })).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Actions for CVE-2026-0001" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Add ignore" })).toBeTruthy();
  });

  it("says so when there are no ignores and no muted repositories, with no separator", async () => {
    mount();
    expect(await screen.findByText(/^No ignores yet\./)).toBeTruthy();
    expect(
      await screen.findByText(
        "No repositories are muted. Mute one from a row on the Vulnerabilities page.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText("Applies to all environments")).toBeNull();
    expect(document.querySelector('[data-slot="separator"]')).toBeNull();
  });

  it("opens the add dialog for this environment from Add ignore", async () => {
    mount();
    // The button is shut until /api/me has said what the caller holds.
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Add ignore" }).getAttribute("aria-disabled"),
      ).toBeNull(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Add ignore" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("Add an ignore");
  });

  it("unmutes a repository at once, with no Save", async () => {
    mutes = [mute(NGINX)];
    mount();
    expect(await screen.findByRole("heading", { name: "Muted alerts" })).toBeTruthy();
    const unmuteName = `Unmute alerts for ${NGINX}`;
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: unmuteName }).getAttribute("aria-disabled"),
      ).toBeNull(),
    );
    fireEvent.click(screen.getByRole("button", { name: unmuteName }));
    await waitFor(() =>
      expect(seen).toContain(
        `DELETE /api/env/${ENV}/vulns/alerts/mutes/${encodeURIComponent(NGINX)}`,
      ),
    );
    expect(puts).toHaveLength(0);
  });

  it("holds both lists read-only with the reason for someone without vulns.ignore", async () => {
    me = holding("vulns.policy");
    ignores = [ignore()];
    mutes = [mute(NGINX)];
    mount();
    const menu = await screen.findByRole("button", { name: "Actions for CVE-2026-0001" });
    expect(menu.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(menu)).toBe("Needs Admin to change this in e1.");
    const add = screen.getByRole("button", { name: "Add ignore" });
    expect(add.getAttribute("aria-disabled")).toBe("true");
    expect(reasonOf(add)).toBe("Needs Admin to change this in e1.");
    const unmute = await screen.findByRole("button", { name: `Unmute alerts for ${NGINX}` });
    expect(unmute.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(unmute);
    expect(seen.some((s) => s.startsWith("DELETE"))).toBe(false);
  });

  it("lets the lists grow with the page instead of scrolling in a box of their own", async () => {
    ignores = Array.from({ length: 30 }, (_, i) =>
      ignore({ id: `ig${i}`, vulnId: `CVE-2026-${i}` }),
    );
    mount();
    await screen.findByText("CVE-2026-0");
    expect(document.querySelector("[class*='max-h-'], [class*='overflow-y-auto']")).toBeNull();
  });
});
