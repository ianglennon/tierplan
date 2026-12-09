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
    blockEnabled: false,
    overrideAllowed: true,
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
// What the stubbed server answers to a save instead of the usual, and to the first read, when a test
// needs it to.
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

beforeEach(() => {
  setCsrfToken(null);
  me = makeMe({ instanceAdmin: true });
  held = defaults();
  saves = [];
  saveAnswer = undefined;
  readAnswer = undefined;
  for (const m of Object.values(toasts)) m.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/settings/vulns/scan" && req.method === "GET") {
        return readAnswer ? readAnswer() : Response.json(held);
      }
      if (url.pathname === "/api/settings/vulns/scan" && req.method === "PUT") {
        const body = (await req.json()) as Record<string, unknown>;
        saves.push(body);
        if (saveAnswer) return saveAnswer();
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
const reasonOf = (el: HTMLElement) =>
  document.getElementById(el.getAttribute("aria-describedby")?.split(" ").pop() ?? "")?.textContent;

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

  it("says what Block at does", async () => {
    mount();
    await screen.findByRole("switch", { name: "Scan images for vulnerabilities" });
    expect(
      screen.getByText(
        "Images with a finding at or above this score are blocked when blocking is on.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText(/Stored for blocking/)).toBeNull();
  });

  it("shows Block vulnerable images Off and Allow overrides On after Block at, with no origin line", async () => {
    mount();
    const blocking = await screen.findByRole("switch", { name: "Block vulnerable images" });
    const overrides = screen.getByRole("switch", { name: "Allow overrides" });
    expect(blocking.getAttribute("aria-checked")).toBe("false");
    expect(overrides.getAttribute("aria-checked")).toBe("true");
    expect(blocking.getAttribute("aria-disabled")).toBeNull();
    expect(overrides.getAttribute("aria-disabled")).toBeNull();
    const followsBlockAt = (el: HTMLElement) =>
      screen.getByRole("combobox", { name: "Block at" }).compareDocumentPosition(el) ===
      Node.DOCUMENT_POSITION_FOLLOWING;
    expect(followsBlockAt(blocking)).toBe(true);
    expect(followsBlockAt(overrides)).toBe(true);
    expect(
      screen.getByText(
        "Refuse a deploy or update when an image has a finding at or above Critical (9.0). Rollbacks are never blocked.",
      ),
    ).toBeTruthy();
    expect(screen.getByText(/This only matters while blocking is on\.$/)).toBeTruthy();
    expect(screen.queryByText(/Inherited from global|Set for this environment/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Use global/ })).toBeNull();
  });

  it("keeps the gate switches editable while scanning is off by default", async () => {
    held = defaults({ enabled: false });
    mount();
    const blocking = await screen.findByRole("switch", { name: "Block vulnerable images" });
    expect(blocking.getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(blocking);
    expect(blocking.getAttribute("aria-checked")).toBe("true");
    expect(screen.queryByText("Blocking is paused while scanning is off.")).toBeNull();
  });

  it("saves blockEnabled true and overrideAllowed false with the version it read", async () => {
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Block vulnerable images" }));
    fireEvent.click(screen.getByRole("switch", { name: "Allow overrides" }));
    expect(screen.getByText("Unsaved changes")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]).toMatchObject({
      version: 4,
      blockEnabled: true,
      overrideAllowed: false,
      enabled: true,
      notifyMin: 7,
      blockMin: 9,
    });
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith("Scanning defaults saved."));
    await waitFor(() =>
      expect(
        screen
          .getByRole("switch", { name: "Block vulnerable images" })
          .getAttribute("aria-checked"),
      ).toBe("true"),
    );
  });

  it("sends both switches on every save, even one that edits something else", async () => {
    held = defaults({ blockEnabled: true, overrideAllowed: false });
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]).toMatchObject({ blockEnabled: true, overrideAllowed: false });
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

describe("ScanDefaultsCardRefusals", () => {
  it("shows the conflict with who changed it, and Reload brings in their changes and drops the edits", async () => {
    saveAnswer = () =>
      problem("settings_changed", 409, "changed by Ada", [
        { location: "changedBy", message: "Ada" },
      ]);
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    expect(
      await screen.findByText(
        "Ada changed these settings while you were editing. Reload to see their changes.",
      ),
    ).toBeTruthy();
    // Someone else's save is what Reload shows.
    held = defaults({ version: 5, notifyMin: 4 });
    saveAnswer = undefined;
    fireEvent.click(screen.getByRole("button", { name: "Reload settings" }));
    await waitFor(() =>
      expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
        "Medium (4.0 and above)",
      ),
    );
    expect(screen.queryByText(/while you were editing/)).toBeNull();
    expect(
      screen
        .getByRole("switch", { name: "Scan images for vulnerabilities" })
        .getAttribute("aria-checked"),
    ).toBe("true");
    // The next save carries the version it was reloaded to.
    fireEvent.click(screen.getByRole("switch", { name: "Scan images for vulnerabilities" }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    await waitFor(() => expect(saves.at(-1)).toMatchObject({ version: 5 }));
  });

  it("names the conflict without a person when the server did not know them", async () => {
    saveAnswer = () =>
      problem("settings_changed", 409, "changed", [{ location: "changedBy", message: "" }]);
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    expect(
      await screen.findByText(
        "These settings were changed while you were editing. Reload to see the changes.",
      ),
    ).toBeTruthy();
  });

  it.each([
    ["notify", "Notify at", "the notify threshold must be from 0.1 to 10.0"],
    ["block", "Block at", "the block threshold must be from 0.1 to 10.0"],
  ])(
    "puts a refused %s threshold on its own field and keeps the edits",
    async (_n, name, detail) => {
      saveAnswer = () => problem("policy_out_of_range", 422, detail);
      mount();
      await pick(name, "Medium (4.0 and above)");
      fireEvent.click(screen.getByRole("button", { name: SAVE }));
      const alert = await screen.findByRole("alert");
      expect(alert.textContent).toBe("Enter a score from 0.1 to 10.0 with one decimal.");
      // It sits on the field the server named: the select that field owns points at it.
      expect(screen.getByRole("combobox", { name }).getAttribute("aria-describedby")).toContain(
        alert.id,
      );
      expect(screen.getByRole("combobox", { name }).textContent).toContain(
        "Medium (4.0 and above)",
      );
      expect(screen.getByText("Unsaved changes")).toBeTruthy();
      // Editing lifts the refusal.
      await pick(name, "High (7.0 and above)");
      expect(screen.queryByRole("alert")).toBeNull();
    },
  );

  it("puts a refused schedule on the schedule field", async () => {
    saveAnswer = () => problem("schedule_too_frequent", 422, "too often");
    mount();
    await pick("Scan", "Hourly");
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    expect(await screen.findByText("Scans can be at most once an hour.")).toBeTruthy();
  });

  it("says the save failed in an inline alert for any other refusal", async () => {
    saveAnswer = () => problem("internal_error", 500, "boom");
    mount();
    fireEvent.click(await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }));
    fireEvent.click(screen.getByRole("button", { name: SAVE }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("TierPlan couldn't save the scanning defaults. Try again.");
    expect(toasts.success).not.toHaveBeenCalled();
  });
});

describe("ScanDefaultsCardLoading", () => {
  it("shows a skeleton and a Save that cannot be pressed until the defaults have loaded", async () => {
    let release: (r: Response) => void = () => {};
    readAnswer = () => new Promise<Response>((resolve) => (release = resolve));
    mount();
    const loading = await screen.findByRole("status", { name: "Loading the scanning defaults" });
    expect(loading.getAttribute("aria-busy")).toBe("true");
    const save = screen.getByRole("button", { name: SAVE });
    expect(save.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(save);
    expect(saves).toHaveLength(0);
    release(Response.json(held));
    expect(
      await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }),
    ).toBeTruthy();
    expect(screen.queryByRole("status", { name: "Loading the scanning defaults" })).toBeNull();
  });

  it("says the defaults could not be read and offers to try again", async () => {
    readAnswer = async () => problem("internal_error", 500, "boom");
    mount();
    expect(await screen.findByText("Couldn't load the scanning defaults.")).toBeTruthy();
    readAnswer = undefined;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading settings" }));
    expect(
      await screen.findByRole("switch", { name: "Scan images for vulnerabilities" }),
    ).toBeTruthy();
  });
});

describe("ScanDefaultsCardReadOnly", () => {
  beforeEach(() => {
    me = makeMe({ permissions: { global: ["settings.read"], environments: {} } });
  });

  it("shows every control read-only with the reason, and sends nothing", async () => {
    mount();
    const toggle = await screen.findByRole("switch", { name: "Scan images for vulnerabilities" });
    await waitFor(() => expect(toggle.getAttribute("aria-disabled")).toBe("true"));
    const reason = reasonOf(toggle);
    expect(reason).toBeTruthy();
    for (const name of ["Scan", "Notify at", "Block at"]) {
      expect(reasonOf(screen.getByRole("combobox", { name }))).toBe(reason);
    }
    for (const name of ["Block vulnerable images", "Allow overrides"]) {
      const gate = screen.getByRole("switch", { name });
      expect(gate.getAttribute("aria-disabled")).toBe("true");
      expect(reasonOf(gate)).toBe(reason);
      fireEvent.click(gate);
      expect(gate.getAttribute("aria-checked")).toBe(name === "Allow overrides" ? "true" : "false");
    }
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    const save = screen.getByRole("button", { name: SAVE });
    expect(save.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(save);
    expect(saves).toHaveLength(0);
  });

  it("holds a custom score read-only too", async () => {
    held = defaults({ notifyMin: 5.5 });
    mount();
    const score = (await screen.findByLabelText("Score")) as HTMLInputElement;
    await waitFor(() => expect(score.readOnly).toBe(true));
    fireEvent.change(score, { target: { value: "6.5" } });
    expect(score.value).toBe("5.5");
    expect(saves).toHaveLength(0);
  });
});
