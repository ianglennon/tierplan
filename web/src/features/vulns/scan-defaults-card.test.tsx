// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnScanDefaults } from "@/api/vuln-policy";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ScanDefaultsCard } from "@/features/vulns/scan-defaults-card";
import "@/i18n";
import { makeMe } from "@/test-me";

// The "Scanning defaults" card of Settings > Vulnerabilities (plan 34-21, D-11 card 1, S5).

const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
}));

function defaults(over: Partial<VulnScanDefaults> = {}): VulnScanDefaults {
  return {
    version: 4,
    timezone: "Europe/London",
    enabled: true,
    schedule: "0 */6 * * *",
    schedulePreset: "every_6h",
    notifyMin: 7,
    blockMin: 9,
    envCap: 2,
    globalCap: 4,
    rematchConcurrency: 2,
    budgetSeconds: 0,
    maxImageBytes: 0,
    memoryBytes: 0,
    nanoCpus: 0,
    ...over,
  };
}

let me: ReturnType<typeof makeMe>;
let held: VulnScanDefaults;
let saves: Record<string, unknown>[];
let client: QueryClient;

beforeEach(() => {
  setCsrfToken(null);
  me = makeMe({ instanceAdmin: true });
  held = defaults();
  saves = [];
  for (const m of Object.values(toasts)) m.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/settings/vulns/scan" && req.method === "GET") {
        return Response.json(held);
      }
      if (url.pathname === "/api/settings/vulns/scan" && req.method === "PUT") {
        const body = (await req.json()) as Record<string, unknown>;
        saves.push(body);
        held = { ...held, ...(body as Partial<VulnScanDefaults>), version: held.version + 1 };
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

function mount() {
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <ScanDefaultsCard />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const SAVE = "Save scanning defaults";

async function pick(name: string, option: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name }), { key: "Enter" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

describe("ScanDefaultsCard", () => {
  it("shows the defaults: the switch, the schedule and each threshold on its band", async () => {
    mount();
    expect(await screen.findByText("Scanning defaults")).toBeTruthy();
    expect(
      (await screen.findByRole("switch", { name: "Scan images for vulnerabilities" })).getAttribute(
        "aria-checked",
      ),
    ).toBe("true");
    expect(screen.getByRole("combobox", { name: "Scan" }).textContent).toContain("Every 6 hours");
    expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
      "High (7.0 and above)",
    );
    expect(screen.getByRole("combobox", { name: "Block at" }).textContent).toContain(
      "Critical (9.0 and above)",
    );
    expect(screen.getByText("Scan schedule")).toBeTruthy();
  });

  it("says that Block at is only stored, and draws no blocking switch", async () => {
    mount();
    await screen.findByRole("switch", { name: "Scan images for vulnerabilities" });
    expect(
      screen.getByText("Stored for blocking, which is off. Nothing is stopped by this yet."),
    ).toBeTruthy();
    expect(screen.getAllByRole("switch")).toHaveLength(1);
  });

  it("saves the switch off and a custom 5.5 with the version it read, then says so", async () => {
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }));
    await pick("Notify at", "Custom…");
    fireEvent.change(screen.getAllByLabelText("Score")[0] as HTMLInputElement, {
      target: { value: "5.5" },
    });
    expect(screen.getByText("Unsaved changes")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]).toMatchObject({
      version: 4,
      enabled: false,
      notifyMin: 5.5,
      blockMin: 9,
      schedule: "0 */6 * * *",
      schedulePreset: "every_6h",
      envCap: 2,
      globalCap: 4,
    });
    expect(saves[0]).not.toHaveProperty("timezone");
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith("Scanning defaults saved."));
    await waitFor(() => expect(screen.queryByText("Unsaved changes")).toBeNull());
    expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain("Custom…");
  });

  it("does not save while nothing changed", async () => {
    mount();
    fireEvent.click(await screen.findByRole("button", { name: SAVE }));
    expect(saves).toHaveLength(0);
  });

  it("blocks Save for a score the server would refuse", async () => {
    mount();
    await pick("Notify at", "Custom…");
    fireEvent.change(screen.getAllByLabelText("Score")[0] as HTMLInputElement, {
      target: { value: "10.1" },
    });
    expect(screen.getByRole("alert").textContent).toBe(
      "Enter a score from 0.1 to 10.0 with one decimal.",
    );
    const button = screen.getByRole("button", { name: SAVE });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(button);
    expect(saves).toHaveLength(0);
  });
});
