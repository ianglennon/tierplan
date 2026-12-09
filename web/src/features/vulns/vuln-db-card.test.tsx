// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { EnvVulnDB, VulnDBMirrorSchema, VulnDBStatus } from "@/api/vuln-db";
import { TooltipProvider } from "@/components/ui/tooltip";
import { VulnDBCard } from "@/features/vulns/vuln-db-card";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The Vulnerability database card (plan 34-12, D-11 card 2, S5): the mirror's build time, last refresh
// and last error, "Refresh now", and the DB state of each environment in words from the server's level.

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

const toasts = vi.hoisted(() => ({
  success: vi.fn<(m: string) => void>(),
  error: vi.fn<(m: string) => void>(),
  info: vi.fn<(m: string, ms?: number) => void>(),
}));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
}));

const HOUR_MS = 60 * 60 * 1000;
const DAY_MS = 24 * HOUR_MS;
const ago = (ms: number) => new Date(Date.now() - ms).toISOString();

function schema(over: Partial<VulnDBMirrorSchema> = {}): VulnDBMirrorSchema {
  return {
    schema: 2,
    digest: "sha256:abc",
    builtAt: ago(2 * DAY_MS),
    ageSeconds: (2 * DAY_MS) / 1000,
    fetchedAt: ago(3 * HOUR_MS),
    lastCheckAt: ago(HOUR_MS),
    lastErrorCode: "",
    lastErrorDetail: "",
    consecutiveFailures: 0,
    refusalCode: "",
    refusalCount: 0,
    ...over,
  };
}

function status(over: Partial<VulnDBStatus> = {}): VulnDBStatus {
  return {
    settings: { intervalMinutes: 360, rateCeilingMiB: 4, concurrency: 2, upstream: "" },
    upstreams: ["ghcr.io/aquasecurity/trivy-db"],
    refreshing: false,
    schemas: [schema()],
    ...over,
  };
}

function envDB(over: Partial<EnvVulnDB> = {}): EnvVulnDB {
  return { agents: [], level: "current", ...over };
}

function environment(id: string, name: string, kind: "local" | "agent" = "agent") {
  return { id, name, kind, enabled: true, createdAt: "2026-10-01T10:00:00Z" };
}

interface Sent {
  method: string;
  path: string;
}
let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let mirror: VulnDBStatus;
let mirrorStatus: number;
let environments: ReturnType<typeof environment>[];
let envAnswers: Record<string, EnvVulnDB>;

beforeEach(() => {
  flags.mobile = false;
  sent = [];
  me = makeMe({ instanceAdmin: true });
  mirror = status();
  mirrorStatus = 200;
  environments = [];
  envAnswers = {};
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  for (const m of Object.values(toasts)) m.mockClear();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      sent.push({ method: req.method, path });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") return Response.json({ items: environments });
      if (path === "/api/settings/vulns/db") {
        return mirrorStatus === 200
          ? Response.json(mirror)
          : Response.json({ title: "x", status: mirrorStatus }, { status: mirrorStatus });
      }
      if (path === "/api/settings/vulns/db/refresh") return Response.json({ state: "started" });
      const env = /^\/api\/env\/([^/]+)\/vulns\/db$/.exec(path);
      if (env?.[1] && envAnswers[env[1]]) return Response.json(envAnswers[env[1]]);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function renderCard() {
  return render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <VulnDBCard />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const requested = (path: string) => sent.filter((s) => s.path === path);

describe("the mirror's facts", () => {
  it("shows the build time, the last refresh and no error", async () => {
    renderCard();
    expect(await screen.findByText("Built 2 d ago")).toBeTruthy();
    expect(screen.getByText("Last refreshed 1 h ago")).toBeTruthy();
    expect(screen.getByText("Last error")).toBeTruthy();
    expect(screen.getByText("None")).toBeTruthy();
  });

  it("says Not refreshed yet while the mirror has never been checked", async () => {
    mirror = status({
      schemas: [schema({ builtAt: undefined, fetchedAt: undefined, lastCheckAt: undefined })],
    });
    renderCard();
    expect(await screen.findByText("Not refreshed yet")).toBeTruthy();
    expect(screen.getByText("No database built yet")).toBeTruthy();
  });

  it("words the last error from its code, and falls back for a code it does not know", async () => {
    mirror = status({ schemas: [schema({ lastErrorCode: "digest_mismatch" })] });
    renderCard();
    expect(
      await screen.findByText("The download didn't match its checksum, so it was thrown away."),
    ).toBeTruthy();
    cleanup();

    client.clear();
    mirror = status({
      schemas: [schema({ lastErrorCode: "brand_new_code" as VulnDBMirrorSchema["lastErrorCode"] })],
    });
    renderCard();
    expect(await screen.findByText("The last refresh failed.")).toBeTruthy();
  });

  it("lets a long error wrap inside the card", async () => {
    mirror = status({ schemas: [schema({ lastErrorCode: "size_out_of_band" })] });
    renderCard();
    const words = await screen.findByText(/The download was a size the scanner doesn't expect/);
    expect(words.className).toContain("break-words");
  });

  it("says it could not read the status when the route fails", async () => {
    mirrorStatus = 503;
    renderCard();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.getByText("TierPlan couldn't read the database status.")).toBeTruthy();
  });
});

describe("Refresh now", () => {
  it("posts the refresh route and toasts that it started", async () => {
    renderCard();
    await screen.findByRole("button", { name: "Refresh now" });
    // The button is unavailable until who is signed in has loaded, and is drawn again when they have.
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Refresh now" }).getAttribute("aria-disabled"),
      ).toBeNull(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Refresh now" }));
    await waitFor(() => expect(requested("/api/settings/vulns/db/refresh")).toHaveLength(1));
    expect(requested("/api/settings/vulns/db/refresh")[0]?.method).toBe("POST");
    await waitFor(() => expect(toasts.success).toHaveBeenCalledWith("Database refresh started."));
  });

  it("reads Refreshing… while the status says a check is running", async () => {
    mirror = status({ refreshing: true });
    renderCard();
    const button = await screen.findByRole("button", { name: "Refreshing…" });
    expect(button.getAttribute("aria-busy")).toBe("true");
    expect((button as HTMLButtonElement).disabled).toBe(true);
  });

  it("is unavailable with its reason, and posts nothing, without settings.write", async () => {
    me = makeMe({
      permissions: {
        global: ["settings.read"],
        environments: { "*": ["environments.read"] },
      },
    });
    renderCard();
    const button = await screen.findByRole("button", { name: "Refresh now" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    await waitFor(() => expect(client.getQueryState(["me"])?.status).toBe("success"));
    await settled(client);
    expect(button.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(button);
    // A press that started a refresh would have a mutation pending at once, which settled waits out.
    await settled(client);
    expect(requested("/api/settings/vulns/db/refresh")).toHaveLength(0);
  });
});

describe("the environment table", () => {
  it("words each environment from the server's level and asks no DB route for a local one", async () => {
    environments = [
      environment("e1", "Prod"),
      environment("e2", "Staging"),
      environment("e3", "Lab"),
      environment("e4", "Fresh"),
      environment("e5", "This host", "local"),
    ];
    envAnswers = {
      e1: envDB({ level: "current", ageSeconds: (1 * DAY_MS) / 1000, builtAt: ago(1 * DAY_MS) }),
      e2: envDB({ level: "stale", ageSeconds: (4 * DAY_MS) / 1000, builtAt: ago(4 * DAY_MS) }),
      e3: envDB({ level: "escalated", ageSeconds: (9 * DAY_MS) / 1000, builtAt: ago(9 * DAY_MS) }),
      e4: envDB({ level: "none" }),
    };
    renderCard();
    const row = async (name: string) => await screen.findByRole("row", { name: new RegExp(name) });
    await waitFor(async () => {
      expect(within(await row("Prod")).getByText("Current")).toBeTruthy();
    });
    await waitFor(async () => {
      expect(within(await row("Staging")).getByText("Out of date")).toBeTruthy();
    });
    await waitFor(async () => {
      expect(within(await row("Lab")).getByText("Out of date for 7 days or more")).toBeTruthy();
    });
    await waitFor(async () => {
      expect(within(await row("Fresh")).getByText("No database yet")).toBeTruthy();
    });
    expect(within(await row("This host")).getByText("Agent needed")).toBeTruthy();
    expect(within(await row("Staging")).getByText("4 days")).toBeTruthy();
    expect(requested("/api/env/e5/vulns/db")).toHaveLength(0);
    expect(requested("/api/env/e1/vulns/db")).toHaveLength(1);
  });

  it("takes the state word from the server's level, never from the age", async () => {
    environments = [environment("e1", "Prod")];
    // 100 days old and still "current": the server holds the thresholds, the browser does not.
    envAnswers = {
      e1: envDB({
        level: "current",
        ageSeconds: (100 * DAY_MS) / 1000,
        builtAt: ago(100 * DAY_MS),
      }),
    };
    renderCard();
    const row = await screen.findByRole("row", { name: /Prod/ });
    await waitFor(() => expect(within(row).getByText("Current")).toBeTruthy());
    expect(within(row).getByText("100 days")).toBeTruthy();
    expect(within(row).queryByText("Out of date")).toBeNull();
  });

  it("lists only the environments the person may read", async () => {
    me = makeMe({
      permissions: {
        global: ["settings.read"],
        environments: { e1: ["environments.read"] },
      },
    });
    environments = [environment("e1", "Prod"), environment("e2", "Hidden")];
    envAnswers = { e1: envDB(), e2: envDB() };
    renderCard();
    expect(await screen.findByRole("row", { name: /Prod/ })).toBeTruthy();
    expect(screen.queryByRole("row", { name: /Hidden/ })).toBeNull();
    expect(requested("/api/env/e2/vulns/db")).toHaveLength(0);
  });

  it("says no environment has a database when none is readable", async () => {
    renderCard();
    expect(await screen.findByText("No environment has a database yet.")).toBeTruthy();
  });

  it("stacks the rows under 768px", async () => {
    flags.mobile = true;
    environments = [environment("e1", "Prod")];
    envAnswers = { e1: envDB({ level: "stale", ageSeconds: (4 * DAY_MS) / 1000 }) };
    renderCard();
    expect(await screen.findByText("Out of date")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.getAllByRole("listitem")).toHaveLength(1);
  });
});
