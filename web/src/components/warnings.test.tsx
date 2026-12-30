// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { ENV_WARNINGS_KEY, TOKEN_WARNINGS_KEY } from "@/api/warnings";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { bellEntries, DataNotPersistedBanner, HealthBell } from "@/components/warnings";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { EnvHealthStreamProvider } from "@/features/environments/health-stream";
import { meQueryOptions } from "@/hooks/use-me";
import { formatClock } from "@/lib/format";
import "@/i18n";
import { makeMe } from "@/test-me";
import { splitPermissions } from "@/test-permissions";

const ADMIN = makeMe({
  instanceAdmin: true,
  permissions: { global: ["settings.read", "settings.write"], environments: {} },
});
const VIEWER = { ...ADMIN, permissions: { global: [], environments: {} } };
// Reads every environment and may finish setting one up, but has no say over the instance.
const OPERATOR = {
  ...ADMIN,
  permissions: splitPermissions(["environments.read", "environments.token"]),
};
const ADMIN_AND_READER = {
  ...ADMIN,
  permissions: { global: ["settings.read"], environments: { "*": ["environments.read"] } },
};
const READER = {
  ...ADMIN,
  permissions: { global: [], environments: { "*": ["environments.read"] } },
};

interface Sent {
  path: string;
  method: string;
  csrf: string | null;
}

let sent: Sent[] = [];
let me = ADMIN;
let items: Array<Record<string, unknown>> = [];
let dismissals: unknown[] = [];
let ackStatus = 204;
// What GET /api/environments/warnings answers, how, and when (a gate holds the
// answer back to show the first-load state).
let envItems: Array<Record<string, unknown>> = [];
let envStatus = 200;
let envGate: Promise<void> | null = null;
// What GET /api/registries/alerts answers.
let registryItems: Array<Record<string, unknown>> = [];
// What GET /api/me/warnings answers (the signed-in person's expiring API tokens), and when and how.
let tokenItems: Array<Record<string, unknown>> = [];
let tokenStatus = 200;
let tokenGate: Promise<void> | null = null;
// What GET /api/me/tokens answers, for the dialog the bell opens.
let myTokens: Array<Record<string, unknown>> = [];
// What the server does to its warnings once a rotation of a token went through.
let afterRotate: (tokenId: string) => void = () => {};

beforeEach(() => {
  dismissals = [];
  sent = [];
  me = ADMIN;
  items = [];
  ackStatus = 204;
  envItems = [];
  envStatus = 200;
  envGate = null;
  registryItems = [];
  tokenItems = [];
  tokenStatus = 200;
  tokenGate = null;
  myTokens = [];
  afterRotate = () => {};
  setCsrfToken("csrf-1");
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      sent.push({ path, method: req.method, csrf: req.headers.get("X-CSRF-Token") });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/warnings") return Response.json({ items });
      if (path === "/api/environments/warnings") {
        await envGate;
        if (envStatus !== 200) return Response.json({}, { status: envStatus });
        return Response.json({ items: envItems });
      }
      if (path === "/api/registries/alerts") return Response.json({ items: registryItems });
      if (path === "/api/me/warnings") {
        await tokenGate;
        if (tokenStatus !== 200) return Response.json({}, { status: tokenStatus });
        return Response.json({ items: tokenItems });
      }
      const mine = /^\/api\/me\/tokens\/([^/]+)(\/rotate)?$/.exec(path);
      if (mine?.[1] && req.method === "DELETE") {
        myTokens = myTokens.filter((t) => t.id !== mine[1]);
        tokenItems = tokenItems.filter((w) => w.tokenId !== mine[1]);
        return new Response(null, { status: 204 });
      }
      if (mine?.[1] && mine[2] && req.method === "POST") {
        afterRotate(mine[1]);
        return Response.json({
          token: myTokens.find((t) => t.id === mine[1]),
          secret: `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`,
          previousUntil: new Date(Date.now() + HOUR_MS).toISOString(),
        });
      }
      if (path === "/api/me/tokens") {
        return Response.json({
          apiTokensEnabled: true,
          apiTokenWritesEnabled: true,
          rotationOverlapSeconds: 3600,
          tokens: myTokens,
        });
      }
      if (path === "/api/settings/self-update/dismiss" && req.method === "POST") {
        const asked = (await req.json()) as { updateId: string; outcome: string };
        dismissals.push(asked);
        // As the server does: only the outcome that is listed now can be put away.
        const listed = items.find((w) => w.id === "update_outcome")?.update as
          | { updateId?: string; outcome?: string }
          | undefined;
        if (listed?.updateId !== asked.updateId || listed?.outcome !== asked.outcome) {
          return Response.json({ status: 409, type: "update_outcome_changed" }, { status: 409 });
        }
        items = items.filter((w) => w.id !== "update_outcome");
        return new Response(null, { status: 204 });
      }
      if (path === "/api/warnings/key-backup/ack") {
        if (ackStatus === 204) {
          items = items.filter((w) => w.id !== "key_backup");
          return new Response(null, { status: 204 });
        }
        return Response.json({ status: ackStatus }, { status: ackStatus });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

let router: ReturnType<typeof makeRouter>;

// A router with the pages the bell links to, so a click can be followed.
function makeRouter() {
  const root = createRootRoute({
    component: () => (
      <TooltipProvider>
        <DataNotPersistedBanner />
        <HealthBell />
        <Toaster />
        <Outlet />
      </TooltipProvider>
    ),
  });
  const page = (path: string) =>
    createRoute({
      getParentRoute: () => root,
      path,
      component: () => <p data-testid="page">{path}</p>,
    });
  return createRouter({
    routeTree: root.addChildren([
      page("/"),
      page("/environments"),
      page("/audit"),
      page("/registries"),
      page("/settings/backup"),
      page("/settings/https"),
      page("/settings/general"),
      page("/settings/about"),
      page("/env/$envId"),
      page("/env/$envId/ingress"),
      page("/env/$envId/ingress/certificates"),
      page("/env/$envId/services"),
      page("/env/$envId/services/$serviceId"),
      page("/env/$envId/stacks"),
      page("/env/$envId/stacks/$stackId"),
      page("/settings/environments"),
      page("/settings/environments/$envId"),
      page("/settings/access/service-accounts/$id"),
      page("/settings/access/tokens"),
    ]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
}

function renderWarnings() {
  queryClient.setQueryData(meQueryOptions.queryKey, me);
  router = makeRouter();
  render(
    <QueryClientProvider client={queryClient}>
      <EnvHealthStreamProvider>
        <RouterProvider router={router} />
      </EnvHealthStreamProvider>
    </QueryClientProvider>,
  );
}

const warningsCalls = () => sent.filter((s) => s.path === "/api/warnings");
const registryAlertCalls = () => sent.filter((s) => s.path === "/api/registries/alerts");
const envWarningsCalls = () => sent.filter((s) => s.path === "/api/environments/warnings");

async function openBell(name: string | RegExp = "Warnings") {
  fireEvent.click(await screen.findByRole("button", { name }));
}

describe("HealthBell", () => {
  it("says there are no warnings, with no count badge, when nothing applies", async () => {
    renderWarnings();
    await waitFor(() => expect(warningsCalls()).toHaveLength(1));
    const bell = screen.getByRole("button", { name: "Warnings" });
    expect(bell.textContent).toBe("");
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("counts and lists the key backup reminder", async () => {
    items = [{ id: "key_backup", keyPath: "/data/tierplan.key" }];
    renderWarnings();
    const bell = await screen.findByRole("button", { name: "Warnings, 1 item" });
    expect(bell.textContent).toBe("1");
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Back up your encryption key.")).toBeTruthy();
    expect(
      screen.getByText("Stored secrets can't be recovered without /data/tierplan.key."),
    ).toBeTruthy();
    expect(screen.queryByText("No warnings")).toBeNull();
  });

  it("acknowledges the key backup once and the item disappears", async () => {
    items = [{ id: "key_backup", keyPath: "/data/tierplan.key" }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("button", { name: "I've backed it up" }));

    await waitFor(() => expect(screen.queryByText("Back up your encryption key.")).toBeNull());
    const acks = sent.filter((s) => s.path === "/api/warnings/key-backup/ack");
    expect(acks).toHaveLength(1);
    expect(acks[0]?.method).toBe("POST");
    expect(acks[0]?.csrf).toBe("csrf-1");
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("toasts a failure and keeps the reminder when the acknowledgement fails", async () => {
    items = [{ id: "key_backup", keyPath: "/data/tierplan.key" }];
    ackStatus = 500;
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("button", { name: "I've backed it up" }));
    expect(await screen.findByText("Something went wrong. Try again.")).toBeTruthy();
    expect(screen.getByText("Back up your encryption key.")).toBeTruthy();
  });

  it("never asks the server for warnings without settings.read", async () => {
    me = VIEWER;
    renderWarnings();
    await screen.findByRole("button", { name: "Warnings" });
    expect(warningsCalls()).toHaveLength(0);
  });
});

describe("HealthBell reverse proxy items", () => {
  const DOCS = "https://github.com/ianglennon/tierplan/blob/main/docs/reverse-proxy.md";

  it("lists untrusted forwarded headers with the address and a docs link that opens in a new tab", async () => {
    items = [{ id: "proxy_untrusted_forwarded", ip: "10.0.0.5" }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Forwarded headers from an untrusted address")).toBeTruthy();
    expect(
      screen.getByText(
        "TierPlan got X-Forwarded headers from 10.0.0.5, which isn't in TIERPLAN_TRUSTED_PROXIES. They were ignored.",
      ),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "Reverse proxy docs" });
    expect(link.getAttribute("href")).toBe(DOCS);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it("lists a URL mismatch with the host, the scheme and the public URL", async () => {
    items = [
      {
        id: "proxy_url_mismatch",
        host: "tierplan:7480",
        scheme: "http",
        url: "https://tierplan.example.com",
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Requests don't match the public URL")).toBeTruthy();
    expect(
      screen.getByText(
        "Requests arrive for tierplan:7480 over http, but the public URL is https://tierplan.example.com. Sign-in and agent connections may fail.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Reverse proxy docs" }).getAttribute("href")).toBe(
      DOCS,
    );
  });

  it("lists failing WebSocket connections", async () => {
    items = [{ id: "proxy_websocket_failing", ip: "203.0.113.9" }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("WebSocket connections are failing")).toBeTruthy();
    expect(
      screen.getByText(
        "Agents or terminals can't connect through your proxy. Check that it passes the Upgrade headers.",
      ),
    ).toBeTruthy();
  });

  it("counts every proxy item with the others and lists them all", async () => {
    items = [
      { id: "key_backup", keyPath: "/data/tierplan.key" },
      { id: "proxy_untrusted_forwarded", ip: "10.0.0.5" },
      { id: "proxy_websocket_failing", ip: "203.0.113.9" },
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    expect(screen.getAllByRole("link", { name: "Reverse proxy docs" })).toHaveLength(2);
  });

  it("never shows a proxy item to a user without settings.read", async () => {
    me = VIEWER;
    items = [{ id: "proxy_websocket_failing", ip: "203.0.113.9" }];
    renderWarnings();
    await openBell("Warnings");
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(screen.queryByText("WebSocket connections are failing")).toBeNull();
  });

  it("drops the item when the server stops listing it", async () => {
    items = [{ id: "proxy_websocket_failing", ip: "203.0.113.9" }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("WebSocket connections are failing")).toBeTruthy();
    items = [];
    await queryClient.invalidateQueries({ queryKey: ["warnings"] });
    await waitFor(() => expect(screen.queryByText("WebSocket connections are failing")).toBeNull());
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });
});

describe("DataNotPersistedBanner", () => {
  it("shows the UI-SPEC copy when the data directory is not persisted, with no way to dismiss it", async () => {
    items = [{ id: "data_not_persisted", reason: "not a mount point" }];
    renderWarnings();
    const banner = await screen.findByRole("status");
    expect(banner.textContent).toBe(
      "Data isn't being persisted. /data isn't a mounted volume, so users, sessions and the audit log are lost when this container is removed. Mount a volume at /data and restart.",
    );
    expect(banner.querySelector("button")).toBeNull();
  });

  it("is absent when the data directory is persisted", async () => {
    renderWarnings();
    await waitFor(() => expect(warningsCalls()).toHaveLength(1));
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("is not part of the bell's count", async () => {
    items = [{ id: "data_not_persisted", reason: "tmpfs" }];
    renderWarnings();
    await screen.findByRole("status");
    expect(screen.getByRole("button", { name: "Warnings" })).toBeTruthy();
  });
});

// The environment problems of the bell (plan 02-31, ENV-06, ENV-08, D-37, D-39).

const SINCE = "2026-10-04T14:05:00Z";
const offline = (id: string, name: string, since = SINCE, reason = "timeout") => ({
  id: "env_offline",
  severity: "error",
  envId: id,
  envName: name,
  reason,
  since,
});

// The bell's list, top to bottom: each item's kind and title.
function listed(): Array<[string | null, string]> {
  return Array.from(document.querySelectorAll("[data-warning]")).map((el) => [
    el.getAttribute("data-warning"),
    el.querySelector("[data-slot=item-title]")?.textContent ?? "",
  ]);
}

function badge(): string | null {
  const bell = screen.getByRole("button", { name: /^Warnings/ });
  return bell.textContent === "" ? null : bell.textContent;
}

describe("HealthBell environment items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("lists each offline environment with its time and reason and a View link to it", async () => {
    envItems = [
      offline("e1", "Edge"),
      offline("e2", "Beta", "2026-10-04T13:00:00Z", "agent_offline"),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Edge is offline")).toBeTruthy();
    expect(screen.getByText("Beta is offline")).toBeTruthy();

    const edge = document.querySelector('[data-warning="env_offline"]') as HTMLElement;
    expect(edge.textContent).toContain(`Offline since ${formatClock(SINCE)}.`);
    expect(edge.textContent).toContain("A node stopped answering.");
    const links = screen.getAllByRole("link", { name: "View" });
    expect(links.map((l) => l.getAttribute("href"))).toEqual(["/env/e1", "/env/e2"]);
  });

  it("collapses more than five offline environments into one item that links to the overview", async () => {
    envItems = ["a", "b", "c", "d", "e", "f"].map((id) => offline(id, `Env ${id}`));
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("6 environments are offline")).toBeTruthy();
    expect(screen.getByText("Open the overview to see which.")).toBeTruthy();
    expect(screen.queryByText("Env a is offline")).toBeNull();
    expect(listed()).toHaveLength(1);
    expect(screen.getByRole("link", { name: "View environments" }).getAttribute("href")).toBe(
      "/environments",
    );
  });

  it("keeps five offline environments as five items", async () => {
    envItems = ["a", "b", "c", "d", "e"].map((id) => offline(id, `Env ${id}`));
    renderWarnings();
    await openBell("Warnings, 5 items");
    expect(await screen.findByText("Env a is offline")).toBeTruthy();
    expect(listed()).toHaveLength(5);
    expect(screen.queryByText(/environments are offline/)).toBeNull();
  });

  it("orders errors before warnings and then newest first, with the instance items after the dated ones", async () => {
    items = [{ id: "key_backup", keyPath: "/data/tierplan.key" }];
    envItems = [
      { id: "fold_offered", severity: "warning", envId: "s1", envName: "Prod swarm" },
      offline("old", "Older", "2026-10-04T10:00:00Z"),
      {
        id: "clock_skew",
        severity: "warning",
        envId: "c1",
        envName: "Edge",
        node: "node-a",
        offsetSeconds: 45,
        since: "2026-10-04T11:00:00Z",
      },
      offline("new", "Newer", "2026-10-04T12:00:00Z"),
    ];
    me = ADMIN_AND_READER;
    renderWarnings();
    await openBell("Warnings, 5 items");
    await screen.findByText("Newer is offline");
    expect(listed().map(([, title]) => title)).toEqual([
      "Newer is offline",
      "Older is offline",
      "The clock is off on node-a",
      "This host is part of Prod swarm",
      "Back up your encryption key.",
    ]);
  });

  it("counts the items on the badge, caps it at 9+ and hides it at none", async () => {
    envItems = Array.from({ length: 9 }, (_, i) => ({
      id: "fold_offered",
      severity: "warning",
      envId: `s${i}`,
      envName: `Swarm ${i}`,
    }));
    renderWarnings();
    await screen.findByRole("button", { name: "Warnings, 9 items" });
    expect(badge()).toBe("9");
    cleanup();

    envItems = [
      ...envItems,
      { id: "fold_offered", severity: "warning", envId: "s9", envName: "S9" },
    ];
    queryClient.clear();
    renderWarnings();
    await screen.findByRole("button", { name: "Warnings, 10 items" });
    expect(badge()).toBe("9+");
    cleanup();

    envItems = [];
    queryClient.clear();
    renderWarnings();
    await waitFor(() => expect(envWarningsCalls().length).toBeGreaterThan(0));
    expect(badge()).toBeNull();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("words a certificate that is not renewing with its node, environment and expiry", async () => {
    const expires = new Date(Date.now() + 6.5 * 86_400_000).toISOString();
    envItems = [
      {
        id: "cert_not_renewing",
        severity: "warning",
        envId: "e1",
        envName: "Edge",
        node: "node-a",
        expiresAt: expires,
        since: new Date().toISOString(),
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("An agent certificate isn't renewing")).toBeTruthy();
    expect(
      screen.getByText(
        "node-a on Edge: the certificate expires in 6 days. Check that the agent can reach TierPlan.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "View nodes" }).getAttribute("href")).toBe(
      "/settings/environments/e1",
    );
  });

  it("words an expired certificate as expired", async () => {
    envItems = [
      {
        id: "cert_not_renewing",
        severity: "error",
        envId: "e1",
        envName: "Edge",
        node: "node-a",
        expiresAt: new Date(Date.now() - 3 * 3_600_000).toISOString(),
        since: new Date().toISOString(),
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText(/node-a on Edge: the certificate expired .+\. Check/),
    ).toBeTruthy();
  });

  it("counts the agents that need a manual update", async () => {
    envItems = [{ id: "manual_update_needed", severity: "warning", count: 2 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("2 agents need a manual update")).toBeTruthy();
    expect(
      screen.getByText("Auto-update is off or the agent is outside the compatibility window."),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "View" }).getAttribute("href")).toBe(
      "/settings/environments",
    );
    cleanup();

    envItems = [
      { id: "manual_update_needed", severity: "warning", count: 1, envId: "e1", envName: "Edge" },
    ];
    queryClient.clear();
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("1 agent needs a manual update")).toBeTruthy();
    expect(screen.getByRole("link", { name: "View" }).getAttribute("href")).toBe(
      "/settings/environments/e1",
    );
  });

  it("names the standby agent on a clock item", async () => {
    envItems = [
      {
        id: "clock_skew",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        node: "node-2",
        offsetSeconds: 45,
        standby: true,
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The clock is off on node-2 (standby agent)")).toBeTruthy();
    expect(screen.getByText(/^node-2 \(standby agent\) on prod is 45 s out of step/)).toBeTruthy();
  });

  it("names the standby agent on a certificate item and leaves other agents' text alone", async () => {
    const expires = new Date(Date.now() + 3 * 86_400_000).toISOString();
    envItems = [
      {
        id: "cert_not_renewing",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        node: "node-2",
        expiresAt: expires,
        standby: true,
      },
      {
        id: "cert_not_renewing",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        node: "node-3",
        expiresAt: expires,
      },
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(
      await screen.findByText(/^node-2 \(standby agent\) on prod: the certificate expires/),
    ).toBeTruthy();
    expect(screen.getByText(/^node-3 on prod: the certificate expires/)).toBeTruthy();
  });

  it("says the standby agent is among those needing a manual update, and never hides the item", async () => {
    envItems = [
      { id: "manual_update_needed", severity: "warning", count: 1, envId: "e1", standby: true },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("1 agent needs a manual update (standby agent)")).toBeTruthy();
    expect(screen.getByRole("link", { name: "View" })).toBeTruthy();
    cleanup();

    envItems = [
      { id: "manual_update_needed", severity: "warning", count: 3, envId: "e1", standby: true },
    ];
    queryClient.clear();
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText("3 agents need a manual update (including the standby agent)"),
    ).toBeTruthy();
    cleanup();

    envItems = [{ id: "manual_update_needed", severity: "warning", count: 3, envId: "e1" }];
    queryClient.clear();
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("3 agents need a manual update")).toBeTruthy();
  });

  it("names the node and the offset when a clock is out of step", async () => {
    envItems = [
      {
        id: "clock_skew",
        severity: "warning",
        envId: "e1",
        envName: "Edge",
        node: "node-a",
        offsetSeconds: -45,
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The clock is off on node-a")).toBeTruthy();
    expect(
      screen.getByText(
        "node-a on Edge is 45 s out of step. TierPlan refuses agents beyond 5 minutes.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "View nodes" }).getAttribute("href")).toBe(
      "/settings/environments/e1",
    );
  });

  it("offers Finish setup for an environment that has had no agent for days, and it opens the install dialog", async () => {
    envItems = [
      {
        id: "pending_long",
        severity: "warning",
        envId: "e1",
        envName: "Waiting",
        days: 8,
        since: SINCE,
      },
    ];
    me = OPERATOR;
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Waiting still has no agent")).toBeTruthy();
    expect(
      screen.getByText("It was added 8 days ago. Finish installing the agent or remove it."),
    ).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Finish setup" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("heading", { name: "Show install command" })).toBeTruthy();
    // The popover made way for the dialog.
    expect(screen.queryByText("Waiting still has no agent")).toBeNull();
  });

  it("puts focus back on the bell when the install dialog it opened is closed", async () => {
    envItems = [
      {
        id: "pending_long",
        severity: "warning",
        envId: "e1",
        envName: "Waiting",
        days: 8,
        since: SINCE,
      },
    ];
    me = OPERATOR;
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("button", { name: "Finish setup" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole("button", { name: "Warnings, 1 item" })),
    );
  });

  it("links a pending environment to its page when the caller may not make tokens", async () => {
    envItems = [
      {
        id: "pending_long",
        severity: "warning",
        envId: "e1",
        envName: "Waiting",
        days: 1,
        since: SINCE,
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText("It was added 1 day ago. Finish installing the agent or remove it."),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Finish setup" })).toBeNull();
    expect(screen.getByRole("link", { name: "View" }).getAttribute("href")).toBe("/env/e1");
  });

  it("words a re-initialised swarm and the fold offer, each with its link", async () => {
    envItems = [
      {
        id: "cluster_changed",
        severity: "error",
        envId: "e1",
        envName: "Swarm",
        reason: "cluster_changed",
        since: SINCE,
      },
      { id: "fold_offered", severity: "warning", envId: "s1", envName: "Prod swarm" },
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Swarm was re-initialised")).toBeTruthy();
    expect(screen.getByText("Adopt the new cluster or remove the environment.")).toBeTruthy();
    expect(screen.getByText("This host is part of Prod swarm")).toBeTruthy();
    expect(
      screen.getByText("Fold it into the swarm environment so it isn't listed twice."),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "View" }).getAttribute("href")).toBe("/env/e1");
    expect(screen.getByRole("link", { name: "Review" }).getAttribute("href")).toBe(
      "/settings/environments/s1#fold",
    );
  });

  it("opens with focus on the popover, so Tab reaches the first item rather than the first button in the list", async () => {
    envItems = [
      offline("e1", "Edge"),
      {
        id: "pending_long",
        severity: "warning",
        envId: "p1",
        envName: "Waiting",
        days: 8,
        since: SINCE,
      },
    ];
    me = OPERATOR;
    renderWarnings();
    await openBell("Warnings, 2 items");
    await screen.findByText("Edge is offline");
    await waitFor(() =>
      expect(document.activeElement?.getAttribute("data-slot")).toBe("popover-content"),
    );
  });

  it("closes the popover and follows the link when one is used", async () => {
    envItems = [offline("e1", "Edge")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "View" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/env/e1"));
    expect(screen.queryByText("Edge is offline")).toBeNull();
  });

  it("shows a name an agent supplied as text, and a long name with its whole title on hover", async () => {
    const hostile = "<img src=x onerror=alert(1)>";
    const long = "a-very-long-environment-name-".repeat(3);
    envItems = [
      {
        id: "clock_skew",
        severity: "warning",
        envId: "e1",
        envName: hostile,
        node: "<b>node</b>",
        offsetSeconds: 60,
      },
      offline("e2", long),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    await screen.findByText("The clock is off on <b>node</b>");
    expect(document.querySelector("img")).toBeNull();
    expect(document.querySelector("[data-warning=clock_skew] b")).toBeNull();
    const title = screen.getByText(`${long} is offline`);
    expect(title.getAttribute("title")).toBe(`${long} is offline`);
  });

  it("asks for environment problems only when the caller may read an environment", async () => {
    me = ADMIN;
    renderWarnings();
    await waitFor(() => expect(warningsCalls()).toHaveLength(1));
    expect(envWarningsCalls()).toHaveLength(0);
  });

  it("shows no badge and one skeleton item until the first answer, and never No warnings before it", async () => {
    let release: () => void = () => {};
    envGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    renderWarnings();
    await openBell();
    expect(badge()).toBeNull();
    await waitFor(() =>
      expect(document.querySelectorAll("[data-slot=skeleton]").length).toBeGreaterThan(0),
    );
    expect(document.querySelectorAll("[data-warning]")).toHaveLength(0);
    expect(screen.queryByText("No warnings")).toBeNull();

    envItems = [offline("e1", "Edge")];
    await act(async () => release());
    expect(await screen.findByText("Edge is offline")).toBeTruthy();
    expect(document.querySelectorAll("[data-slot=skeleton]")).toHaveLength(0);
  });

  it("keeps the last items when a refresh fails, and polls every 30 seconds", async () => {
    envItems = [offline("e1", "Edge")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Edge is offline")).toBeTruthy();

    const query = queryClient.getQueryCache().find({ queryKey: ENV_WARNINGS_KEY });
    expect(query?.observers[0]?.options.refetchInterval).toBe(30_000);

    envStatus = 500;
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ENV_WARNINGS_KEY });
    });
    await waitFor(() => expect(query?.state.fetchStatus).toBe("idle"));
    expect(screen.getByText("Edge is offline")).toBeTruthy();
    expect(screen.queryByText("No warnings")).toBeNull();
  });

  it("reads the environment problems again when the health stream reports a change", async () => {
    envItems = [];
    renderWarnings();
    await waitFor(() => expect(envWarningsCalls()).toHaveLength(1));
    const stream = FakeEventSource.instances[0];
    if (!stream) throw new Error("the health stream was not opened");
    await act(async () => stream.open());

    envItems = [offline("e1", "Edge")];
    await act(async () => {
      stream.sendFrame("env.status", { envId: "e1", at: "2026-10-04T14:05:00Z" }, "7");
    });
    await waitFor(() => expect(envWarningsCalls().length).toBeGreaterThan(1));
    expect(await screen.findByRole("button", { name: "Warnings, 1 item" })).toBeTruthy();
  });

  it("reads them again on a failover frame, which the stream now delivers", async () => {
    renderWarnings();
    await waitFor(() => expect(envWarningsCalls()).toHaveLength(1));
    const stream = FakeEventSource.instances[0];
    if (!stream) throw new Error("the health stream was not opened");
    await act(async () => stream.open());
    await act(async () => {
      stream.sendFrame(
        "failover",
        { envId: "e1", at: "2026-10-04T14:06:00Z", fromNode: "mgr-1", toNode: "mgr-2" },
        "8",
      );
    });
    await waitFor(() => expect(envWarningsCalls().length).toBeGreaterThan(1));
  });
});

// Restart-loop items (plan 06-35, RES-13, D-15, UI-SPEC "Restart loop"): one named item for one
// service, one collapsed item per environment for several.

const loop = (
  service: string,
  extra: Record<string, unknown> = {},
  envId = "e1",
  envName = "Lab",
) => ({
  id: "restart_loop",
  severity: "error",
  envId,
  envName,
  service,
  serviceId: `svc-${service}`,
  count: 3,
  windowMinutes: 10,
  latestError: "task: non-zero exit (1)",
  since: "2026-10-04T14:05:00Z",
  ...extra,
});

describe("HealthBell restart-loop items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("names the service, counts its failures and links to it", async () => {
    envItems = [loop("web")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Lab: web is in a restart loop")).toBeTruthy();
    expect(
      screen.getByText(
        "3 tasks failed in the last 10 minutes. Latest error: task: non-zero exit (1)",
      ),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open service" });
    expect(link.getAttribute("href")).toBe("/env/e1/services/svc-web");
  });

  it("gives the count alone when no error is known, and reads singular for one task", async () => {
    envItems = [loop("web", { count: 1, windowMinutes: 1, latestError: "" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("1 task failed in the last 1 minute.")).toBeTruthy();
  });

  it("collapses several services of one environment into one item that opens the loop filter", async () => {
    envItems = [loop("web"), loop("api"), loop("db")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Lab: 3 services are in a restart loop")).toBeTruthy();
    expect(screen.getByText("See which, or mute the ones that are meant to fail.")).toBeTruthy();
    expect(screen.queryByText(/web is in a restart loop/)).toBeNull();
    expect(screen.getByRole("link", { name: "Show services" }).getAttribute("href")).toBe(
      "/env/e1/services?status=loop",
    );
  });

  it("keeps the environments apart", async () => {
    envItems = [loop("web"), loop("api"), loop("db", {}, "e2", "Edge")];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Lab: 2 services are in a restart loop")).toBeTruthy();
    expect(screen.getByText("Edge: db is in a restart loop")).toBeTruthy();
  });

  it("is an error item, ahead of warnings", async () => {
    envItems = [
      { id: "fold_offered", severity: "warning", envId: "s1", envName: "Prod swarm" },
      loop("web"),
    ];
    me = ADMIN_AND_READER;
    renderWarnings();
    await openBell("Warnings, 2 items");
    await screen.findByText("Lab: web is in a restart loop");
    expect(listed().map(([kind]) => kind)).toEqual(["restart_loop", "fold_offered"]);
  });

  it("draws a hostile name and error as text, and keeps a long title to one line with the whole text on hover", async () => {
    const long = "n".repeat(120);
    envItems = [loop(long, { latestError: "<b>boom</b>" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const title = await screen.findByText(`Lab: ${long} is in a restart loop`);
    expect(title.className).toContain("truncate");
    expect(title.getAttribute("title")).toBe(`Lab: ${long} is in a restart loop`);
    expect(screen.getByText(/Latest error: <b>boom<\/b>/)).toBeTruthy();
    expect(document.querySelector("b")).toBeNull();
  });

  it("does not widen the popover for nine items with long names", async () => {
    envItems = Array.from({ length: 9 }, (_, i) =>
      loop("x".repeat(80), {}, `e${i}`, `Environment number ${i}`),
    );
    renderWarnings();
    await openBell("Warnings, 9 items");
    await screen.findAllByText(/is in a restart loop/);
    expect(listed()).toHaveLength(9);
    for (const el of document.querySelectorAll("[data-slot=item-title]")) {
      expect(el.className).toContain("truncate");
    }
  });
});

// Container-loop items (plan 06-36, RES-13, D-15, UI-SPEC "Restart loop"): one named item for one
// container, one collapsed item per environment for several. The services have theirs apart.

const containerLoop = (
  container: string,
  extra: Record<string, unknown> = {},
  envId = "e1",
  envName = "Lab",
) => ({
  id: "restart_loop_container",
  severity: "error",
  envId,
  envName,
  container,
  containerId: `id-${container}`,
  nodeId: "n1",
  count: 3,
  windowMinutes: 10,
  lastExitCode: "137",
  since: "2026-10-04T14:05:00Z",
  ...extra,
});

describe("HealthBell container restart-loop items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("names the container, counts its restarts, gives the last exit code and links to it", async () => {
    envItems = [containerLoop("crashy")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Lab: crashy keeps restarting")).toBeTruthy();
    expect(screen.getByText("3 restarts in the last 10 minutes. Last exit code 137.")).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open container" });
    expect(link.getAttribute("href")).toBe("/env/e1/containers/id-crashy?node=n1");
  });

  it("reads as singular for one restart in one minute", async () => {
    envItems = [containerLoop("crashy", { count: 1, windowMinutes: 1, lastExitCode: "1" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText("1 restart in the last 1 minute. Last exit code 1."),
    ).toBeTruthy();
  });

  it("collapses several containers of one environment into one item that opens the list", async () => {
    envItems = [containerLoop("a"), containerLoop("b"), containerLoop("c")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Lab: 3 containers keep restarting")).toBeTruthy();
    expect(screen.queryByText(/a keeps restarting/)).toBeNull();
    expect(screen.getByRole("link", { name: "Show containers" }).getAttribute("href")).toBe(
      "/env/e1/containers",
    );
  });

  it("keeps the containers and the services of one environment apart", async () => {
    envItems = [loop("web"), containerLoop("crashy")];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Lab: web is in a restart loop")).toBeTruthy();
    expect(screen.getByText("Lab: crashy keeps restarting")).toBeTruthy();
  });

  it("draws a hostile name as text and keeps a long title to one line with the whole text on hover", async () => {
    const long = "n".repeat(120);
    envItems = [containerLoop(long, { lastExitCode: "<b>1</b>" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const title = await screen.findByText(`Lab: ${long} keeps restarting`);
    expect(title.className).toContain("truncate");
    expect(title.getAttribute("title")).toBe(`Lab: ${long} keeps restarting`);
    expect(document.querySelector("b")).toBeNull();
  });
});

// Failed image updates (plan 12-25, IMG-07, D-12): one item for an update that was put back, one for a
// put-back that failed too, one with a count past five, and wording that never calls a pull failure a
// rollback.

const rolledBack = (
  service: string,
  extra: Record<string, unknown> = {},
  envId = "e1",
  envName = "Lab",
) => ({
  id: "update_rolled_back",
  severity: "warning",
  envId,
  envName,
  service,
  serviceId: `svc-${service}`,
  digest: "bbbbbbbbbbbb",
  reason: "timeout",
  since: "2026-11-04T14:05:00Z",
  ...extra,
});

describe("HealthBell failed image updates", () => {
  beforeEach(() => {
    me = READER;
  });

  it("names the rolled-back service, the digest that failed and the environment, with a link to it", async () => {
    envItems = [rolledBack("web")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("web was rolled back")).toBeTruthy();
    expect(
      screen.getByText("The update to bbbbbbbbbbbb failed and web runs the previous version. Lab."),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open update" }).getAttribute("href")).toBe(
      "/env/e1/services/svc-web",
    );
    expect(listed()[0]?.[0]).toBe("update_rolled_back");
  });

  it("links a container's update to the container, on its node", async () => {
    envItems = [
      rolledBack("", {
        service: undefined,
        serviceId: undefined,
        container: "cache",
        containerId: "id-cache",
        nodeId: "n1",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("cache was rolled back")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open update" }).getAttribute("href")).toBe(
      "/env/e1/containers/id-cache?node=n1",
    );
  });

  it("says a failed rollback means the workload may be partly updated, as an error ahead of warnings", async () => {
    envItems = [
      rolledBack("api"),
      rolledBack("web", { id: "update_rollback_failed", severity: "error" }),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("web may be partly updated")).toBeTruthy();
    expect(
      screen.getByText(
        "The update to bbbbbbbbbbbb failed and TierPlan couldn't put the previous version back. Lab.",
      ),
    ).toBeTruthy();
    expect(listed().map(([kind]) => kind)).toEqual([
      "update_rollback_failed",
      "update_rolled_back",
    ]);
  });

  it("folds more than five put-back updates of one environment into one item with the count", async () => {
    envItems = [
      {
        id: "update_rolled_back",
        severity: "warning",
        envId: "e1",
        envName: "Lab",
        count: 6,
        since: "2026-11-04T14:05:00Z",
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("6 updates failed and were rolled back")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open services" }).getAttribute("href")).toBe(
      "/env/e1/services",
    );
  });

  it("counts each item once in the bell's badge", async () => {
    envItems = [rolledBack("web"), rolledBack("api"), rolledBack("db", {}, "e2", "Edge")];
    renderWarnings();
    expect(await screen.findByRole("button", { name: "Warnings, 3 items" })).toBeTruthy();
  });

  it("says the image could not be pulled and nothing was changed, and never that it was rolled back (user decision)", async () => {
    envItems = [rolledBack("web", { reason: "pull_failed" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("web wasn't updated")).toBeTruthy();
    expect(
      screen.getByText(
        "The image for bbbbbbbbbbbb couldn't be pulled, so nothing was changed. Lab.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open update" })).toBeTruthy();
    const popover = document.querySelector("[data-warning=update_rolled_back]");
    expect(popover?.textContent).not.toMatch(/rolled back/i);
  });

  it("draws a hostile name as text and keeps a long title to one line with the whole text on hover", async () => {
    const long = "n".repeat(120);
    envItems = [rolledBack(`<b>${long}</b>`)];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const title = await screen.findByText(`<b>${long}</b> was rolled back`);
    expect(title.className).toContain("truncate");
    expect(title.getAttribute("title")).toBe(`<b>${long}</b> was rolled back`);
    expect(document.querySelector("b")).toBeNull();
  });
});

describe("HealthBell refusal bursts", () => {
  it("lists a burst for an instance admin with the user, the count and a link to the audit log", async () => {
    items = [{ id: "refusal_burst", subject: "mallory", count: 12 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("12 requests were refused")).toBeTruthy();
    expect(
      screen.getByText("mallory was refused 12 times in the last minute. Look at the audit log."),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "View audit log" });
    expect(link.getAttribute("href")).toContain("/audit");
    expect(link.getAttribute("href")).toContain("action=permission.denied");
    // Derived from live state: there is nothing to dismiss.
    expect(screen.queryByRole("button", { name: /dismiss|acknowledge/i })).toBeNull();
  });

  it("says a single refusal in the singular", async () => {
    items = [{ id: "refusal_burst", subject: "mallory", count: 1 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("1 request was refused")).toBeTruthy();
  });

  it("shows the unchanged empty bell when no burst or other condition holds", async () => {
    renderWarnings();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });
});

describe("HealthBell failed scheduled backups", () => {
  const TWO_DAYS_AGO = new Date(Date.now() - 2 * 86_400_000).toISOString();

  it("lists the failure for an instance admin with the reason, when the last good backup was, and a link to the backups", async () => {
    items = [{ id: "backup_failed", subject: "no space left on device", since: TWO_DAYS_AGO }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The scheduled backup failed")).toBeTruthy();
    expect(
      screen.getByText("no space left on device. The last good backup was 2 d ago."),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open backups" });
    expect(link.getAttribute("href")).toContain("/settings/backup");
    // Derived from live state: there is nothing to dismiss.
    expect(screen.queryByRole("button", { name: /dismiss|acknowledge/i })).toBeNull();
  });

  it("gives only the reason when there has never been a good backup", async () => {
    items = [{ id: "backup_failed", subject: "no space left on device" }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("no space left on device.")).toBeTruthy();
  });

  it("follows the link to the backup page and closes the list", async () => {
    items = [{ id: "backup_failed", subject: "boom", since: TWO_DAYS_AGO }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "Open backups" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/backup"));
    await waitFor(() => expect(screen.queryByText("The scheduled backup failed")).toBeNull());
  });

  it("counts with the other items", async () => {
    items = [
      { id: "backup_failed", subject: "boom" },
      { id: "key_backup", keyPath: "/data/tierplan.key" },
    ];
    renderWarnings();
    expect(await screen.findByRole("button", { name: "Warnings, 2 items" })).toBeTruthy();
  });

  it("shows nothing for someone who is not an instance admin, and nothing when no failure is current", async () => {
    me = VIEWER;
    items = [{ id: "backup_failed", subject: "boom" }];
    renderWarnings();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(screen.queryByText("The scheduled backup failed")).toBeNull();
  });
});

describe("HealthBell agents not known after a restore", () => {
  it("lists how many agents are not known with the reason and a link to Settings > Environments", async () => {
    items = [{ id: "unknown_agents", count: 3 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("3 agents aren't known to this TierPlan")).toBeTruthy();
    expect(screen.getByText("They were installed after the backup you restored.")).toBeTruthy();
    const link = screen.getByRole("link", { name: "View" });
    expect(link.getAttribute("href")).toContain("/settings/environments");
    // Derived from what agents tried lately: there is nothing to dismiss.
    expect(screen.queryByRole("button", { name: /dismiss|acknowledge/i })).toBeNull();
  });

  it("says it in the singular for one agent", async () => {
    items = [{ id: "unknown_agents", count: 1 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("1 agent isn't known to this TierPlan")).toBeTruthy();
    expect(screen.getByText("It was installed after the backup you restored.")).toBeTruthy();
  });

  it("follows the link to the environments settings and closes the list", async () => {
    items = [{ id: "unknown_agents", count: 2 }];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "View" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/environments"));
    await waitFor(() =>
      expect(screen.queryByText("2 agents aren't known to this TierPlan")).toBeNull(),
    );
  });

  it("shows nothing for someone who is not an instance admin", async () => {
    me = VIEWER;
    items = [{ id: "unknown_agents", count: 2 }];
    renderWarnings();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(screen.queryByText(/aren't known to this TierPlan/)).toBeNull();
  });
});

// The credential items of the bell (plan 05-21, IMG-01, D-07).

// An instance administrator, and an Admin of one environment, who can fix credentials; and
// Operators and Viewers, who cannot.
const REGISTRY_ADMIN = makeMe({ instanceAdmin: true });
const ENV_ADMIN = makeMe({ envs: { "env-a": "admin" } });
const ENV_OPERATOR = makeMe({ envs: { "env-a": "operator" } });
const ENV_VIEWER = makeMe({ envs: { "env-a": "viewer" } });

const alertOf = (kind: string, id: string, name: string, extra: Record<string, unknown> = {}) => ({
  kind,
  credentialId: id,
  name,
  host: "ghcr.io",
  prefix: "",
  scope: { kind: "instance", envId: null, envName: null },
  days: 3,
  at: "2026-10-15T23:59:59Z",
  ...extra,
});
const expiring = (id: string, name: string, days: number, extra: Record<string, unknown> = {}) =>
  alertOf("expiring", id, name, { days, ...extra });

describe("HealthBell registry credential items", () => {
  it("lists an instance credential that expires in 3 days and opens its sheet", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [expiring("cred-1", "ghcr-acme", 3)];
    renderWarnings();
    await openBell("Warnings, 1 item");

    expect(await screen.findByText("“ghcr-acme” expires in 3 days")).toBeTruthy();
    expect(
      screen.getByText("Instance credential for ghcr.io. Pulls that use it fail after that."),
    ).toBeTruthy();
    const link = screen.getByRole("link", { name: "Open registries" });
    expect(link.getAttribute("href")).toBe("/registries?credential=cred-1");
    fireEvent.click(link);
    await waitFor(() => expect(router.state.location.pathname).toBe("/registries"));
    expect(router.state.location.search).toEqual({ credential: "cred-1" });
  });

  it("says one day in the singular and names the environment of an environment credential", async () => {
    me = ENV_ADMIN;
    registryItems = [
      expiring("cred-2", "team", 1, {
        scope: { kind: "environment", envId: "env-a", envName: "Production" },
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("“team” expires in 1 day")).toBeTruthy();
    expect(
      screen.getByText("Production credential for ghcr.io. Pulls that use it fail after that."),
    ).toBeTruthy();
  });

  it("asks only an instance administrator or an Admin of an environment", async () => {
    // Both read their environment, so the bell does ask about those problems; the credential
    // alerts are the part they are not for.
    for (const who of [ENV_OPERATOR, ENV_VIEWER]) {
      sent = [];
      queryClient.clear();
      me = who;
      registryItems = [expiring("cred-1", "ghcr-acme", 3)];
      renderWarnings();
      await waitFor(() => expect(envWarningsCalls()).toHaveLength(1));
      await openBell();
      expect(await screen.findByText("No warnings")).toBeTruthy();
      expect(registryAlertCalls()).toHaveLength(0);
      cleanup();
    }
    sent = [];
    me = ENV_ADMIN;
    renderWarnings();
    await waitFor(() => expect(registryAlertCalls()).toHaveLength(1));
  });

  it("adds no item and no count when no credential needs attention", async () => {
    me = REGISTRY_ADMIN;
    renderWarnings();
    await waitFor(() => expect(registryAlertCalls()).toHaveLength(1));
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(badge()).toBeNull();
  });

  it("drops the item once the server stops listing it", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [expiring("cred-1", "ghcr-acme", 3)];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("“ghcr-acme” expires in 3 days")).toBeTruthy();
    registryItems = [];
    await queryClient.invalidateQueries({ queryKey: ["registries"] });
    await waitFor(() => expect(screen.queryByText("“ghcr-acme” expires in 3 days")).toBeNull());
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("lists an expired credential as an error and links to it", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [
      alertOf("expired", "cred-3", "old-token", { at: "2026-10-01T23:59:59Z", days: undefined }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("“old-token” has expired")).toBeTruthy();
    expect(
      screen.getByText("Instance credential for ghcr.io. Pulls that use it are being refused."),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open registries" }).getAttribute("href")).toBe(
      "/registries?credential=cred-3",
    );
  });

  it("lists a refused credential with when it failed and a Test credential link", async () => {
    me = REGISTRY_ADMIN;
    const failed = new Date(Date.now() - 2 * 3_600_000).toISOString();
    registryItems = [alertOf("auth_failed", "cred-4", "ghcr-acme", { at: failed })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("“ghcr-acme” was refused by ghcr.io")).toBeTruthy();
    expect(
      screen.getByText(/^Its last use failed .+\. Check its token or test it\.$/),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Test credential" }).getAttribute("href")).toBe(
      "/registries?credential=cred-4",
    );
  });

  it("collapses several of a kind into one item that links to the filtered table", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [
      alertOf("expiring", "cred-1", "one", { days: 2 }),
      alertOf("expiring", "cred-2", "two", { days: 5 }),
      alertOf("expired", "cred-3", "three"),
      alertOf("expired", "cred-4", "four"),
      alertOf("auth_failed", "cred-5", "five"),
      alertOf("auth_failed", "cred-6", "six"),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    expect(await screen.findByText("2 registry credentials have expired")).toBeTruthy();
    expect(screen.getByText("2 registry credentials were refused")).toBeTruthy();
    expect(screen.getByText("2 registry credentials expire within 7 days")).toBeTruthy();
    expect(screen.getByText("Pulls that use them are being refused.")).toBeTruthy();
    expect(screen.getByText("Pulls that use them fail after that.")).toBeTruthy();
    expect(
      screen.getByText("Their last use failed. Check their tokens or test them."),
    ).toBeTruthy();
    expect(screen.queryByText(/“one”/)).toBeNull();
    // Most severe first: expired, then refused, then the expiry to come.
    expect(listed().map(([id]) => id)).toEqual([
      "registry_expired",
      "registry_auth_failed",
      "registry_expiring",
    ]);
    expect(
      screen.getAllByRole("link", { name: "Open registries" }).map((l) => l.getAttribute("href")),
    ).toEqual([
      "/registries?alert=expired",
      "/registries?alert=auth_failed",
      "/registries?alert=expiring",
    ]);
  });

  it("puts an expired credential among the errors, before the warnings", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [alertOf("expiring", "cred-1", "soon"), alertOf("expired", "cred-2", "gone")];
    renderWarnings();
    await openBell("Warnings, 2 items");
    await screen.findByText("“gone” has expired");
    expect(listed().map(([id]) => id)).toEqual(["registry_expired", "registry_expiring"]);
  });

  it("truncates a long name with its whole text on hover and wraps a long host", async () => {
    me = REGISTRY_ADMIN;
    const name = "a-very-long-credential-name-".repeat(6);
    const host = `${"registry-".repeat(12)}example.org`;
    registryItems = [alertOf("expired", "cred-7", name, { host })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const title = await screen.findByText(`“${name}” has expired`);
    expect(title.className).toContain("truncate");
    expect(title.getAttribute("title")).toBe(`“${name}” has expired`);
    const description = screen.getByText(new RegExp(host));
    expect(description.className).toContain("wrap-anywhere");
  });

  it("renders a name that holds markup as text", async () => {
    me = REGISTRY_ADMIN;
    registryItems = [alertOf("expired", "cred-8", "<img src=x onerror=alert(1)>")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("“<img src=x onerror=alert(1)>” has expired")).toBeTruthy();
    expect(document.querySelector("img")).toBeNull();
  });
});

// Git sync items (plan 09-17, GIT-09, D-19, UI-SPEC "Bell"): one named item for a stack that cannot sync, one collapsed
// item per environment for several.

const gitSync = (
  stackName: string,
  extra: Record<string, unknown> = {},
  envId = "e1",
  envName = "Lab",
) => ({
  id: "git_sync_error",
  severity: "error",
  envId,
  envName,
  stackId: `stack-${stackName}`,
  stackName,
  reasonCode: "ref_gone",
  reasonDetail: "The branch or tag no longer exists.",
  since: "2026-10-28T14:05:00Z",
  ...extra,
});

describe("HealthBell git sync items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("names the stack, says why in the words of the reason and links to the stack", async () => {
    envItems = [gitSync("web")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("web can't sync with its repository")).toBeTruthy();
    expect(
      screen.getByText(
        "The branch or tag no longer exists. The last good version is still running.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open stack" }).getAttribute("href")).toBe(
      "/env/e1/stacks/stack-web",
    );
  });

  it("says a host key changed without naming a host it does not know", async () => {
    envItems = [
      gitSync("web", {
        reasonCode: "host_key_changed",
        reasonDetail: "The server's host key changed.",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText(
        "The host key of the repository's server has changed. The last good version is still running.",
      ),
    ).toBeTruthy();
  });

  it("falls back to the server's sentence for a code this build has no words for", async () => {
    envItems = [
      gitSync("web", {
        reasonCode: "from_a_newer_server",
        reasonDetail: "Something new went wrong.",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText("Something new went wrong. The last good version is still running."),
    ).toBeTruthy();
  });

  it("collapses several stacks of one environment into one item that opens the list in error", async () => {
    envItems = [gitSync("web"), gitSync("api"), gitSync("db")];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("3 stacks can't sync with their repositories")).toBeTruthy();
    expect(screen.queryByText(/web can't sync/)).toBeNull();
    expect(screen.getByRole("link", { name: "Open stacks" }).getAttribute("href")).toBe(
      "/env/e1/stacks?status=sync-error",
    );
  });

  it("keeps the environments apart and lists each stack once", async () => {
    envItems = [gitSync("web"), gitSync("api"), gitSync("db", {}, "e2", "Edge")];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("2 stacks can't sync with their repositories")).toBeTruthy();
    expect(screen.getByText("db can't sync with its repository")).toBeTruthy();
  });

  it("draws a hostile stack name and reason as text", async () => {
    envItems = [
      gitSync("<b>web</b>", {
        reasonCode: "checks_failed",
        reasonDetail: "compose.yaml: <img src=x>",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("<b>web</b> can't sync with its repository")).toBeTruthy();
    expect(document.querySelector("b")).toBeNull();
    expect(document.querySelector("img")).toBeNull();
  });
});

// Auto-deploy items (plan 09-27, GIT-07, D-19, D-23, UI-SPEC "Bell"): a commit held back, drift that was put back, and a
// pause. One stack reads in the singular; several of one kind in one environment collapse into one item with a count.

const autoDeploy = (
  id: "git_autodeploy_skipped" | "git_autodeploy_reverted" | "git_autodeploy_paused",
  stackName: string,
  extra: Record<string, unknown> = {},
  envId = "e1",
  envName = "Lab",
) => ({
  id,
  severity: "warning",
  envId,
  envName,
  stackId: `stack-${stackName}`,
  stackName,
  since: "2026-10-29T09:05:00Z",
  ...extra,
});

describe("HealthBell auto-deploy items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("tells a skipped auto-deploy with the reason and the commit, once, and links to the stack", async () => {
    envItems = [
      autoDeploy("git_autodeploy_skipped", "web", {
        commit: "89abcde",
        reasonDetail: "Commit 89abcde asks for host access.",
      }),
      // The stack is also in error because of it: one item says it all.
      gitSync("web", { reasonCode: "auto_deploy_blocked", reasonDetail: "Waiting." }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Auto-deploy of web was skipped")).toBeTruthy();
    expect(
      screen.getByText(
        "Commit 89abcde asks for host access. Commit 89abcde is waiting for a fix or a manual review.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText("web can't sync with its repository")).toBeNull();
    expect(screen.getByRole("link", { name: "Open stack" }).getAttribute("href")).toBe(
      "/env/e1/stacks/stack-web",
    );
  });

  it("keeps the sync error of a stack whose auto-deploy was not skipped", async () => {
    envItems = [autoDeploy("git_autodeploy_skipped", "web", { commit: "89abcde" }), gitSync("api")];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("api can't sync with its repository")).toBeTruthy();
  });

  it("tells drift that an auto-deploy put back, in the singular for one change, and opens the revision", async () => {
    envItems = [
      autoDeploy("git_autodeploy_reverted", "web", {
        count: 1,
        example: "web replicas 5 → 3",
        revision: 7,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("web was auto-deployed and reverted drift")).toBeTruthy();
    expect(
      screen.getByText(
        "1 change made outside the stack was put back, for example web replicas 5 → 3.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open revision" }).getAttribute("href")).toBe(
      "/env/e1/stacks/stack-web/history?rev=7",
    );
  });

  it("counts several changes", async () => {
    envItems = [
      autoDeploy("git_autodeploy_reverted", "web", {
        count: 3,
        example: "db created again",
        revision: 2,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText(
        "3 changes made outside the stack were put back, for example db created again.",
      ),
    ).toBeTruthy();
  });

  it("tells a pause because the owner lost permission, and one after a roll back", async () => {
    envItems = [
      autoDeploy("git_autodeploy_paused", "web", { reasonCode: "owner", owner: "Ada" }),
      autoDeploy(
        "git_autodeploy_paused",
        "api",
        { reasonCode: "rollback", revision: 4 },
        "e2",
        "Edge",
      ),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Auto-deploy of web is paused")).toBeTruthy();
    expect(screen.getByText("Ada no longer has permission to deploy here.")).toBeTruthy();
    expect(screen.getByText("Auto-deploy of api is paused")).toBeTruthy();
    expect(screen.getByText("Rolled back to #4.")).toBeTruthy();
  });

  it("says so when the person it ran for is gone", async () => {
    envItems = [autoDeploy("git_autodeploy_paused", "web", { reasonCode: "owner" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(
      await screen.findByText("The person who set it up no longer has permission to deploy here."),
    ).toBeTruthy();
  });

  it("collapses several skipped stacks of one environment into one item that opens the list in error", async () => {
    envItems = [
      autoDeploy("git_autodeploy_skipped", "web", { commit: "1111111" }),
      autoDeploy("git_autodeploy_skipped", "api", { commit: "2222222" }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Auto-deploy was skipped for 2 stacks")).toBeTruthy();
    expect(screen.queryByText("Auto-deploy of web was skipped")).toBeNull();
    expect(screen.getByRole("link", { name: "Open stacks" }).getAttribute("href")).toBe(
      "/env/e1/stacks?status=sync-error",
    );
  });

  it("collapses paused and reverted stacks by kind and keeps the kinds and environments apart", async () => {
    envItems = [
      autoDeploy("git_autodeploy_paused", "web", { reasonCode: "owner", owner: "Ada" }),
      autoDeploy("git_autodeploy_paused", "api", { reasonCode: "owner", owner: "Ada" }),
      autoDeploy(
        "git_autodeploy_paused",
        "db",
        { reasonCode: "owner", owner: "Ada" },
        "e2",
        "Edge",
      ),
      autoDeploy("git_autodeploy_reverted", "web", { count: 2, example: "x", revision: 1 }),
      autoDeploy("git_autodeploy_reverted", "api", { count: 1, example: "y", revision: 1 }),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    expect(await screen.findByText("Auto-deploy is paused for 2 stacks")).toBeTruthy();
    expect(screen.getByText("Auto-deploy of db is paused")).toBeTruthy();
    expect(screen.getByText("2 stacks were auto-deployed and reverted drift")).toBeTruthy();
  });

  it("draws a hostile stack name and example as text", async () => {
    envItems = [
      autoDeploy("git_autodeploy_reverted", "<b>web</b>", {
        count: 1,
        example: "<img src=x>",
        revision: 1,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("<b>web</b> was auto-deployed and reverted drift")).toBeTruthy();
    expect(document.querySelector("b")).toBeNull();
    expect(document.querySelector("img")).toBeNull();
  });
});

// The HTTPS items of the bell (plan 17-06, OBS-04, D-01 to D-05).
const httpsWarning = (id: string, https: Record<string, unknown> = {}) => ({ id, https });

// The words of an open bell, to check that no empty placeholder or dangling "until ." got in.
const bellText = () => document.querySelector("[data-slot=popover-content]")?.textContent ?? "";

describe("HealthBell HTTPS items", () => {
  it("words a failed renewal with the HTTPS page's own copy and links to Settings > HTTPS", async () => {
    items = [
      httpsWarning("https_renewal_failed", {
        class: "rate_limited",
        host: "tierplan.example.org",
        nextAttemptAt: "2026-11-13T14:05:00Z",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The certificate couldn't be renewed")).toBeTruthy();
    const at = formatClock("2026-11-13T14:05:00Z");
    expect(
      screen.getByText(
        `Let's Encrypt is limiting requests. TierPlan waits until ${at} before it tries again. There is nothing to do.`,
      ),
    ).toBeTruthy();
    const links = within(screen.getByRole("list")).getAllByRole("link", {
      name: "Open HTTPS settings",
    });
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/settings/https");
    expect(screen.queryByRole("button", { name: /dismiss|acknowledge/i })).toBeNull();
  });

  it("appends the next attempt when the class's fix does not name it", async () => {
    items = [
      httpsWarning("https_renewal_failed", {
        class: "validation_unreachable",
        host: "tierplan.example.org",
        port: 7480,
        nextAttemptAt: "2026-11-13T14:05:00Z",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const at = formatClock("2026-11-13T14:05:00Z");
    const text = bellText();
    expect(text).toContain(
      "couldn't reach http://tierplan.example.org/.well-known/acme-challenge/.",
    );
    expect(text).toContain("-p 80:7480");
    expect(text).toContain(`Next attempt ${at}.`);
    expect(text).not.toContain("{{");
  });

  it("adds no next-attempt sentence when none is known", async () => {
    items = [
      httpsWarning("https_renewal_failed", {
        class: "validation_unreachable",
        host: "tierplan.example.org",
        port: 7480,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The certificate couldn't be renewed")).toBeTruthy();
    expect(bellText()).not.toContain("Next attempt");
    expect(bellText()).not.toContain("{{");
  });

  it("is titled issue, not renew, when no certificate exists yet", async () => {
    items = [
      httpsWarning("https_renewal_failed", {
        class: "validation_unreachable",
        host: "tierplan.example.org",
        port: 7480,
        noCertificate: true,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The certificate couldn't be issued")).toBeTruthy();
    expect(screen.queryByText("The certificate couldn't be renewed")).toBeNull();
  });

  it("falls back to the internal copy for a class it does not know, and to the public host for no host", async () => {
    items = [httpsWarning("https_renewal_failed", { class: "from_the_future" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText(/Something went wrong inside TierPlan\./)).toBeTruthy();
    expect(bellText()).not.toContain("{{");

    cleanup();
    queryClient.clear();
    items = [httpsWarning("https_renewal_failed", { class: "validation_unreachable", port: 7480 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText(/reach http:\/\/the public host\//)).toBeTruthy();
    expect(bellText()).not.toContain("{{");
  });

  it("renders no HTTPS item when none is in the feed, and keeps the empty line", async () => {
    items = [];
    renderWarnings();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(document.querySelector('[data-warning^="https_"]')).toBeNull();
  });

  it("shows the skeleton and a zero count until the first answer, with no HTTPS item before it", async () => {
    me = ADMIN_AND_READER;
    items = [httpsWarning("https_renewal_failed", { class: "internal" })];
    let release: () => void = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    envGate = gate;
    renderWarnings();
    await openBell();
    await waitFor(() =>
      expect(document.querySelectorAll("[data-slot=skeleton]").length).toBeGreaterThan(0),
    );
    expect(badge()).toBeNull();
    expect(document.querySelector('[data-warning^="https_"]')).toBeNull();
    release();
    expect(await screen.findByText("The certificate couldn't be renewed")).toBeTruthy();
    expect(badge()).toBe("1");
  });

  it("shows nothing to someone who is not an instance admin", async () => {
    me = VIEWER;
    items = [httpsWarning("https_renewal_failed", { class: "internal" })];
    renderWarnings();
    await openBell();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(screen.queryByText("The certificate couldn't be renewed")).toBeNull();
  });

  it("follows the link to Settings > HTTPS and closes the list", async () => {
    items = [httpsWarning("https_renewal_failed", { class: "internal" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "Open HTTPS settings" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/https"));
    await waitFor(() =>
      expect(screen.queryByText("The certificate couldn't be renewed")).toBeNull(),
    );
  });

  // The one link of an item, read inside the item so a missing or doubled link is caught per kind.
  const itemLinks = (id: string) => {
    const item = document.querySelector(`[data-warning="${id}"]`);
    if (!item) throw new Error(`no ${id} item in the bell`);
    return within(item as HTMLElement).queryAllByRole("link", { name: "Open HTTPS settings" });
  };

  it("lists the fallback as an error ahead of every warning, saying how long ago", async () => {
    items = [
      { id: "key_backup", keyPath: "/data/tierplan.key" },
      httpsWarning("https_renewal_failed", { class: "internal" }),
      httpsWarning("https_cert_fallback", {
        notAfter: new Date(Date.now() - 2 * 86_400_000).toISOString(),
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    expect(await screen.findByText("The HTTPS certificate expired")).toBeTruthy();
    expect(listed().map(([id]) => id)).toEqual([
      "https_cert_fallback",
      "https_renewal_failed",
      "key_backup",
    ]);
    expect(bellText()).toContain("The certificate expired 2 d ago. TierPlan is serving its");
    expect(itemLinks("https_cert_fallback")).toHaveLength(1);
    expect(itemLinks("https_cert_fallback")[0]?.getAttribute("href")).toBe("/settings/https");
  });

  describe.each([
    ["restore", {}, /restored from a backup, so it won't issue or renew until you resume\./],
    [
      "told_to_wait",
      { until: "2026-11-13T14:05:00Z" },
      /asked TierPlan to wait until \d{1,2}:\d{2}.*\. Automatic attempts continue/,
    ],
    ["told_to_wait", {}, /asked TierPlan to wait\. Automatic attempts continue/],
    [
      "failure_guard",
      { until: "2026-11-13T14:05:00Z" },
      /holds back until \d{1,2}:\d{2}.*\. Fix the cause/,
    ],
    ["failure_guard", {}, /holds back for now\. Fix the cause/],
  ])("the paused item, reason %s", (reason, extra, body) => {
    it(`words it ${JSON.stringify(extra)} with no empty placeholder and one link`, async () => {
      items = [httpsWarning("https_acme_paused", { reason, ...extra })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("Let's Encrypt is paused")).toBeTruthy();
      expect(bellText()).toMatch(body);
      expect(bellText()).not.toMatch(/until \./);
      expect(bellText()).not.toContain("{{");
      expect(itemLinks("https_acme_paused")).toHaveLength(1);
      expect(itemLinks("https_acme_paused")[0]?.getAttribute("href")).toBe("/settings/https");
    });
  });

  it.each([
    [600, "10 minutes ahead of Let's Encrypt's"],
    [-600, "10 minutes behind Let's Encrypt's"],
    [-10_800, "3 hours behind Let's Encrypt's"],
  ])("says by how much and which way the clock is off (%s s)", async (offsetSeconds, words) => {
    items = [httpsWarning("https_clock_off", { offsetSeconds })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The server clock is off")).toBeTruthy();
    expect(bellText()).toContain(`TierPlan's clock is ${words}`);
    expect(bellText()).toContain("Fix NTP on the TierPlan host.");
    expect(bellText()).not.toContain("{{");
    expect(itemLinks("https_clock_off")).toHaveLength(1);
    expect(itemLinks("https_clock_off")[0]?.getAttribute("href")).toBe("/settings/https");
  });

  describe("the expiring item", () => {
    const inDays = (days: number) =>
      new Date(Date.now() + days * 86_400_000 + 60_000).toISOString();

    it("words a Let's Encrypt certificate that has not renewed with the time left", async () => {
      items = [
        httpsWarning("https_cert_expiring", { source: "lets_encrypt", notAfter: inDays(5) }),
      ];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("The HTTPS certificate expires soon")).toBeTruthy();
      expect(bellText()).toContain(
        "The certificate expires in 5 days and hasn't renewed. Open the HTTPS page to see why.",
      );
      expect(itemLinks("https_cert_expiring")).toHaveLength(1);
    });

    it("tells certificate files to be replaced, and says so once they have expired", async () => {
      items = [httpsWarning("https_cert_expiring", { source: "cert_files", notAfter: inDays(3) })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("The HTTPS certificate expires soon")).toBeTruthy();
      expect(bellText()).toContain(
        "The certificate files expire in 3 days. TierPlan never renews them. Replace the files and it picks the new ones up within a minute.",
      );

      cleanup();
      queryClient.clear();
      items = [httpsWarning("https_cert_expiring", { source: "cert_files", notAfter: inDays(-2) })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("The HTTPS certificate has expired")).toBeTruthy();
      expect(bellText()).toContain("The certificate files expired 1 d ago.");
      expect(bellText()).not.toContain("expires soon");
      expect(itemLinks("https_cert_expiring")).toHaveLength(1);
    });

    // Review 17 IN-05: a served certificate that has already expired is an error, listed ahead of
    // every warning like the fallback; one that only expires soon stays a warning.
    it("lists an expired certificate as an error and one that expires soon as a warning", async () => {
      items = [
        { id: "key_backup", keyPath: "/data/tierplan.key" },
        httpsWarning("https_renewal_failed", { class: "internal" }),
        httpsWarning("https_cert_expiring", { source: "cert_files", notAfter: inDays(-2) }),
      ];
      renderWarnings();
      await openBell("Warnings, 3 items");
      expect(await screen.findByText("The HTTPS certificate has expired")).toBeTruthy();
      expect(listed().map(([id]) => id)).toEqual([
        "https_cert_expiring",
        "https_renewal_failed",
        "key_backup",
      ]);

      cleanup();
      queryClient.clear();
      items = [
        { id: "key_backup", keyPath: "/data/tierplan.key" },
        httpsWarning("https_renewal_failed", { class: "internal" }),
        httpsWarning("https_cert_expiring", { source: "cert_files", notAfter: inDays(3) }),
      ];
      renderWarnings();
      await openBell("Warnings, 3 items");
      expect(await screen.findByText("The HTTPS certificate expires soon")).toBeTruthy();
      expect(listed().map(([id]) => id)).toEqual([
        "https_renewal_failed",
        "https_cert_expiring",
        "key_backup",
      ]);
    });

    it("judges the expiry against the time it is given", () => {
      const notAfter = "2026-11-13T12:00:00Z";
      const w = {
        id: "https_cert_expiring" as const,
        https: { source: "cert_files" as const, notAfter },
      };
      const severity = (now: number) =>
        bellEntries([], { keyBackup: false, proxy: [], https: [w] }, now)[0]?.severity;
      expect(severity(Date.parse(notAfter) - 1)).toBe("warning");
      expect(severity(Date.parse(notAfter))).toBe("error");
      const noTime = {
        id: "https_cert_expiring" as const,
        https: { source: "cert_files" as const },
      };
      expect(
        bellEntries([], { keyBackup: false, proxy: [], https: [noTime] }, Date.parse(notAfter))[0]
          ?.severity,
      ).toBe("warning");
    });

    it("words any other source, before and after the end, without a dangling future tense", async () => {
      items = [httpsWarning("https_cert_expiring", { source: "self_signed", notAfter: inDays(4) })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText(/The certificate expires in 4 days\./)).toBeTruthy();
      expect(bellText()).toContain("Open the HTTPS page to replace it.");

      cleanup();
      queryClient.clear();
      items = [httpsWarning("https_cert_expiring", { source: "", notAfter: inDays(-3) })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("The HTTPS certificate has expired")).toBeTruthy();
      expect(bellText()).toContain("The certificate expired 2 d ago.");
      expect(bellText()).not.toContain("{{");
    });
  });

  describe("the TXT-left item", () => {
    it("names the record, with no tail for one", async () => {
      items = [
        httpsWarning("https_txt_left", { record: "_acme-challenge.tierplan.example.org", more: 0 }),
      ];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("A DNS record was left behind")).toBeTruthy();
      expect(bellText()).toContain(
        "TierPlan couldn't delete _acme-challenge.tierplan.example.org from your Cloudflare zone. It keeps trying. If it stays, delete the record in Cloudflare.",
      );
      expect(bellText()).not.toContain("more record");
      expect(itemLinks("https_txt_left")).toHaveLength(1);
    });

    it.each([
      [1, "1 more record."],
      [2, "2 more records."],
    ])("appends the plural tail for %s more", async (more, tail) => {
      items = [httpsWarning("https_txt_left", { record: "_acme-challenge.a.example.org", more })];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("A DNS record was left behind")).toBeTruthy();
      expect(bellText()).toContain(`delete the record in Cloudflare. ${tail}`);
    });

    it("says the retry waits for Let's Encrypt when retries are paused", async () => {
      items = [
        httpsWarning("https_txt_left", {
          record: "_acme-challenge.a.example.org",
          retryPaused: true,
        }),
      ];
      renderWarnings();
      await openBell("Warnings, 1 item");
      expect(await screen.findByText("A DNS record was left behind")).toBeTruthy();
      expect(bellText()).toContain("It tries again once Let's Encrypt is running.");
      expect(bellText()).not.toContain("It keeps trying.");
    });
  });

  describe("all six items together", () => {
    const ALL = [
      "https_txt_left",
      "https_cert_expiring",
      "https_clock_off",
      "https_acme_paused",
      "https_renewal_failed",
      "https_cert_fallback",
    ];
    const everything = () =>
      ALL.map((id) =>
        httpsWarning(id, {
          class: "internal",
          reason: "restore",
          offsetSeconds: 900,
          source: "lets_encrypt",
          notAfter: new Date(Date.now() + 5 * 86_400_000).toISOString(),
          record: "_acme-challenge.a.example.org",
        }),
      );

    it("lists them once each in the D-04 order with the fallback first, and counts six", async () => {
      items = [{ id: "key_backup", keyPath: "/data/tierplan.key" }, ...everything()];
      renderWarnings();
      await openBell("Warnings, 7 items");
      expect(listed().map(([id]) => id)).toEqual([
        "https_cert_fallback",
        "https_renewal_failed",
        "https_acme_paused",
        "https_clock_off",
        "https_cert_expiring",
        "https_txt_left",
        "key_backup",
      ]);
      expect(badge()).toBe("7");
    });

    it("gives every item exactly one link to Settings > HTTPS, and counts six for six", async () => {
      items = everything();
      renderWarnings();
      await openBell("Warnings, 6 items");
      expect(badge()).toBe("6");
      const links = screen.getAllByRole("link", { name: "Open HTTPS settings" });
      expect(links).toHaveLength(6);
      for (const link of links) expect(link.getAttribute("href")).toBe("/settings/https");
      for (const id of ALL) expect(itemLinks(id)).toHaveLength(1);
      expect(bellText()).not.toContain("{{");
    });

    it("counts one for one item, and caps the badge at 9+ past nine", async () => {
      items = [httpsWarning("https_clock_off", { offsetSeconds: -600 })];
      renderWarnings();
      await screen.findByRole("button", { name: "Warnings, 1 item" });
      expect(badge()).toBe("1");

      cleanup();
      queryClient.clear();
      me = ADMIN_AND_READER;
      envItems = Array.from({ length: 4 }, (_, i) => offline(`e${i}`, `Edge ${i}`));
      items = everything();
      renderWarnings();
      await screen.findByRole("button", { name: "Warnings, 10 items" });
      expect(badge()).toBe("9+");
    });

    it("scrolls inside a 320px list so a long record cannot widen the popover", async () => {
      items = [
        httpsWarning("https_txt_left", { record: `_acme-challenge.${"a".repeat(80)}.example.org` }),
      ];
      renderWarnings();
      await openBell("Warnings, 1 item");
      const area = document.querySelector("[data-slot=scroll-area]");
      expect(area?.className).toContain("max-h-80");
      const body = document.querySelector(
        '[data-warning="https_txt_left"] [data-slot=item-description]',
      );
      expect(body?.className).toContain("wrap-anywhere");
    });
  });
});

// The per-hostname certificate items of the bell (plan 20-20, CRT-04, D-10, D-32, D-41, D-45).
const ingressWarning = (id: string, ingress: Record<string, unknown> = {}) => ({ id, ingress });
const certDay = (iso: string) =>
  new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(Date.parse(iso));
const certTime = (iso: string) =>
  new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(
    Date.parse(iso),
  );
const itemOf = (id: string) => {
  const item = document.querySelector(`[data-warning="${id}"]`);
  if (!item) throw new Error(`no ${id} item in the bell`);
  return item as HTMLElement;
};

describe("HealthBell ingress certificate items", () => {
  it("words a certificate 14 days out with its hostname and end date, and links to its certificate", async () => {
    const end = "2026-12-01T09:00:00Z";
    items = [
      ingressWarning("ingress_cert_expiring", {
        envId: "e1",
        hostname: "app.example.com",
        source: "acme",
        issuer: "production",
        notAfter: end,
        days: 14,
        more: 0,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Certificate expires soon")).toBeTruthy();
    expect(itemOf("ingress_cert_expiring").textContent).toContain(
      `The certificate for app.example.com expires on ${certDay(end)} and has not renewed.`,
    );
    const links = within(itemOf("ingress_cert_expiring")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe(
      "/env/e1/ingress/certificates?host=app.example.com",
    );
    expect(links[0]?.textContent).toBe("View certificate");
    expect(screen.queryByRole("button", { name: /dismiss|acknowledge/i })).toBeNull();
  });

  it("adds how many others the item covers", async () => {
    items = [
      ingressWarning("ingress_cert_expiring", {
        hostname: "app.example.com",
        source: "acme",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
        more: 2,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Certificate expires soon")).toBeTruthy();
    expect(itemOf("ingress_cert_expiring").textContent).toContain("and 2 more");
  });

  it("uses the stronger wording at 7 days, and tells an upload to be replaced", async () => {
    items = [
      ingressWarning("ingress_cert_expiring", {
        hostname: "app.example.com",
        source: "acme",
        notAfter: "2026-12-01T09:00:00Z",
        days: 7,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Certificate expires within a week")).toBeTruthy();
    expect(itemOf("ingress_cert_expiring").textContent).toContain("still has not renewed");

    cleanup();
    queryClient.clear();
    items = [
      ingressWarning("ingress_cert_expiring", {
        hostname: "up.example.com",
        source: "upload",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Certificate expires soon")).toBeTruthy();
    expect(itemOf("ingress_cert_expiring").textContent).toContain(
      "TierPlan never renews an uploaded certificate",
    );
  });

  it("words a failed renewal with the hostname, the class in words and the next attempt", async () => {
    const next = "2026-11-13T14:05:00Z";
    items = [
      ingressWarning("ingress_cert_renewal_failed", {
        envId: "e1",
        hostname: "app.example.com",
        issuer: "production",
        source: "acme",
        class: "rate_limited",
        nextAttemptAt: next,
        more: 1,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("A certificate couldn't be renewed")).toBeTruthy();
    const text = itemOf("ingress_cert_renewal_failed").textContent ?? "";
    expect(text).toContain(
      "The certificate for app.example.com couldn't be renewed: the certificate authority is limiting requests.",
    );
    expect(text).toContain(`Next attempt ${certTime(next)}.`);
    expect(text).toContain("and 1 more");
    const links = within(itemOf("ingress_cert_renewal_failed")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe(
      "/env/e1/ingress/certificates?host=app.example.com",
    );
    expect(links[0]?.textContent).toBe("View certificate");
  });

  it("falls back to a generic phrase for a class it has no words for", async () => {
    items = [
      ingressWarning("ingress_cert_renewal_failed", {
        hostname: "app.example.com",
        issuer: "production",
        class: "from_the_future",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("A certificate couldn't be renewed")).toBeTruthy();
    const text = itemOf("ingress_cert_renewal_failed").textContent ?? "";
    expect(text).toContain("couldn't be renewed: the order failed.");
    expect(text).not.toContain("Next attempt");
    expect(text).not.toContain("from_the_future");
  });

  it("says a failing staging certificate is a test certificate that is never served", async () => {
    items = [
      ingressWarning("ingress_cert_renewal_failed", {
        hostname: "stg.example.com",
        issuer: "staging",
        source: "acme",
        class: "validation_dns",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("A staging certificate failed")).toBeTruthy();
    const text = itemOf("ingress_cert_renewal_failed").textContent ?? "";
    expect(text).toContain("The staging (test) certificate for stg.example.com failed");
    expect(text).toContain("never served");
  });

  it("says certificates are paused after a restore and links to Settings > HTTPS to resume them", async () => {
    items = [ingressWarning("ingress_certs_paused", { reason: "restore" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Certificates are paused")).toBeTruthy();
    expect(itemOf("ingress_certs_paused").textContent).toContain(
      "restored from a backup, so it won't order or renew certificates until an instance admin resumes them.",
    );
    const links = within(itemOf("ingress_certs_paused")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/settings/https");
    expect(links[0]?.textContent).toBe("Open HTTPS settings");
  });

  it("draws no link for a certificate item that arrives without an environment", async () => {
    items = [
      ingressWarning("ingress_cert_expiring", {
        hostname: "a.example.com",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
      }),
      ingressWarning("ingress_cert_renewal_failed", {
        hostname: "a.example.com",
        class: "internal",
        issuer: "production",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("Certificate expires soon")).toBeTruthy();
    expect(within(itemOf("ingress_cert_expiring")).queryAllByRole("link")).toHaveLength(0);
    expect(within(itemOf("ingress_cert_renewal_failed")).queryAllByRole("link")).toHaveLength(0);
  });

  it("follows the certificate link to the Certificates tab and closes the list", async () => {
    items = [
      ingressWarning("ingress_cert_expiring", {
        envId: "e1",
        hostname: "app.example.com",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "View certificate" }));
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/env/e1/ingress/certificates"),
    );
    expect(router.state.location.search).toEqual({ host: "app.example.com" });
    await waitFor(() => expect(screen.queryByText("Certificate expires soon")).toBeNull());
  });

  it("lists the items after the HTTPS ones, in the order paused, renewal failed, expiring", async () => {
    items = [
      ingressWarning("ingress_cert_expiring", {
        hostname: "a.example.com",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
      }),
      ingressWarning("ingress_cert_renewal_failed", {
        hostname: "a.example.com",
        class: "internal",
        issuer: "production",
      }),
      ingressWarning("ingress_certs_paused", { reason: "restore" }),
      httpsWarning("https_clock_off", { offsetSeconds: 600 }),
    ];
    renderWarnings();
    await openBell("Warnings, 4 items");
    expect(await screen.findByText("Certificates are paused")).toBeTruthy();
    expect(listed().map(([id]) => id)).toEqual([
      "https_clock_off",
      "ingress_certs_paused",
      "ingress_cert_renewal_failed",
      "ingress_cert_expiring",
    ]);
  });
});

// The render failure item of the bell (plan 21-15, RTE-01, D-20, D-29).
const renderWarning = (ingressRender: Record<string, unknown>) => ({
  id: "ingress_render_failed",
  ingressRender,
});

describe("HealthBell ingress render failure item", () => {
  it("names the route, the reason in words and that the proxy keeps its last working configuration, with a link to the routes", async () => {
    items = [
      renderWarning({
        envId: "e1",
        hostname: "app.example.com",
        path: "/api",
        code: "ingress_render_unsafe_value",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    const text = itemOf("ingress_render_failed").textContent ?? "";
    expect(text).toContain("app.example.com/api");
    expect(text).toContain("a brace or backtick");
    expect(text).toContain("keeps serving its last working configuration");
    expect(text).not.toContain("ingress_render_unsafe_value");
    const links = within(itemOf("ingress_render_failed")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/env/e1/ingress");
    expect(links[0]?.textContent).toBe("View routes");
  });

  it("draws no link for a render item that arrives without an environment", async () => {
    items = [renderWarning({ hostname: "app.example.com", code: "ingress_render_failed" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    expect(within(itemOf("ingress_render_failed")).queryAllByRole("link")).toHaveLength(0);
  });

  it("adds the count of the other failures", async () => {
    items = [
      renderWarning({
        hostname: "app.example.com",
        path: "/api",
        code: "ingress_render_strip_root",
        more: 2,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    expect(itemOf("ingress_render_failed").textContent).toContain("and 2 more");
  });

  it("says a read failure without naming a route", async () => {
    items = [renderWarning({ code: "ingress_render_read_failed" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    const text = itemOf("ingress_render_failed").textContent ?? "";
    expect(text).toContain("couldn't read the routes or certificates");
    expect(text).toContain("keeps serving its last working configuration");
    expect(text).not.toContain("undefined");
    expect(text).not.toContain("for /");
  });

  it("falls back to a generic reason for a code this build does not know", async () => {
    items = [
      renderWarning({
        hostname: "app.example.com",
        path: "/",
        code: "ingress_render_from_the_future",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    expect(itemOf("ingress_render_failed").textContent).toContain("the render failed");
  });

  it("lists the item before the certificate items", async () => {
    items = [
      ingressWarning("ingress_certs_paused", { reason: "restore" }),
      renderWarning({ hostname: "app.example.com", path: "/", code: "ingress_render_failed" }),
      ingressWarning("ingress_cert_expiring", {
        hostname: "a.example.com",
        notAfter: "2026-12-01T09:00:00Z",
        days: 14,
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    expect(await screen.findByText("Proxy configuration not updated")).toBeTruthy();
    expect(listed().map(([id]) => id)).toEqual([
      "ingress_render_failed",
      "ingress_certs_paused",
      "ingress_cert_expiring",
    ]);
  });
});

// The vulnerability DB mirror item (plan 31-20, D-20): the install-wide stale item for instance admins.
const staleWarning = (vulnDb: Record<string, unknown>) => ({
  id: "vuln_db_stale",
  vulnDb: { schema: 2, level: "warning", neverFilled: false, lastErrorCode: "", ...vulnDb },
});

describe("HealthBell vulnerability DB mirror item", () => {
  it("vuln_db_stale: a build 3 days old is a warning with the age in whole days", async () => {
    items = [staleWarning({ ageSeconds: 259_200, builtAt: "2026-12-03T00:00:00Z" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The vulnerability DB is out of date")).toBeTruthy();
    const text = itemOf("vuln_db_stale").textContent ?? "";
    expect(text).toContain("is 3 days old");
    expect(text).not.toContain("attempt to refresh");
    const links = within(itemOf("vuln_db_stale")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/settings/general");
  });

  it("vuln_db_stale: the age rounds down, so 2 days 23 hours reads 2 days", async () => {
    items = [staleWarning({ ageSeconds: 3 * 86_400 - 3_600 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The vulnerability DB is out of date")).toBeTruthy();
    expect(itemOf("vuln_db_stale").textContent).toContain("is 2 days old");
  });

  it("vuln_db_stale: the error level reads the escalated title and lists before a warning", async () => {
    items = [
      { id: "unknown_agents", count: 1 },
      staleWarning({ level: "error", ageSeconds: 7 * 86_400 }),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("The vulnerability DB is badly out of date")).toBeTruthy();
    expect(itemOf("vuln_db_stale").textContent).toContain("is 7 days old");
    expect(listed().map(([id]) => id)).toEqual(["vuln_db_stale", "unknown_agents"]);
  });

  it("vuln_db_stale: a mirror never filled reads its own title and tells no day count", async () => {
    items = [staleWarning({ neverFilled: true, lastErrorCode: "fetch_failed" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("The vulnerability DB has never been downloaded")).toBeTruthy();
    const text = itemOf("vuln_db_stale").textContent ?? "";
    expect(text).not.toMatch(/\d+ days?/);
    expect(text).toContain("The last attempt to refresh it failed: the download failed.");
  });

  it("vuln_db_stale: the last error reads as a sentence for a known code and a generic one for an unknown code", async () => {
    items = [
      staleWarning({ ageSeconds: 300_000, lastErrorCode: "digest_mismatch" }),
      { ...staleWarning({ schema: 3, ageSeconds: 300_000, lastErrorCode: "from_the_future" }) },
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    const text = bellText();
    expect(text).toContain("failed: the download didn't match its checksum.");
    expect(text).toContain("failed: TierPlan couldn't tell why.");
    expect(text).not.toContain("from_the_future");
  });
});

// The environment item (plan 31-20, D-20): a scanning agent's vulnerability DB lags the mirror.
const daysAgo = (days: number) => new Date(Date.now() - days * 86_400_000).toISOString();
const behindWarning = (extra: Record<string, unknown> = {}) => ({
  id: "vuln_db_behind",
  severity: "warning",
  envId: "e1",
  envName: "prod",
  node: "node-1",
  agentId: "agent-1",
  dbBuiltAt: daysAgo(3.5),
  dbState: "",
  dbError: "",
  ...extra,
});

describe("HealthBell vulnerability DB behind item", () => {
  beforeEach(() => {
    me = READER;
  });

  it("vuln_db_behind: names the environment and the node, the age in whole days and the last sync error", async () => {
    envItems = [behindWarning({ dbError: "digest_mismatch", count: 1 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    const text = itemOf("vuln_db_behind").textContent ?? "";
    expect(text).toContain("node-1");
    expect(text).toContain("built 3 days ago");
    expect(text).toContain("The last sync failed: the download didn't match its checksum.");
    const links = within(itemOf("vuln_db_behind")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/env/e1");
  });

  it("vuln_db_behind: says nothing of a sync error when the agent has none", async () => {
    envItems = [behindWarning()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).not.toContain("last sync");
  });

  it("vuln_db_behind: the error level reads the escalated title", async () => {
    envItems = [behindWarning({ severity: "error", dbBuiltAt: daysAgo(7.5) })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB badly out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).toContain("built 7 days ago");
  });

  it("vuln_db_behind: an absent agent has no vulnerability DB yet and shows no age", async () => {
    envItems = [behindWarning({ dbState: "absent", dbBuiltAt: undefined })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const text = (await screen.findByText(/has no vulnerability DB yet/)).textContent ?? "";
    expect(text).toContain("node-1 has no vulnerability DB yet");
    expect(text).not.toMatch(/\d+ days?/);
  });

  it("vuln_db_behind: a count above 1 says how many more agents, and a count of 1 adds nothing", async () => {
    envItems = [behindWarning({ count: 3 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).toContain("2 more agents are behind too.");
    cleanup();
    queryClient.clear();
    envItems = [behindWarning({ count: 2 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).toContain("1 more agent is behind too.");
    cleanup();
    queryClient.clear();
    envItems = [behindWarning({ count: 1 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).not.toContain("more agent");
  });

  it("vuln_db_behind: an agent-only code reads its own sentence and an unknown code the generic one", async () => {
    envItems = [behindWarning({ dbError: "scanner_unavailable" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    expect(itemOf("vuln_db_behind").textContent).toContain(
      "The last sync failed: the scanner isn't available on the host.",
    );
    cleanup();
    queryClient.clear();
    envItems = [behindWarning({ dbError: "from_the_future" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("Vulnerability DB out of date on prod")).toBeTruthy();
    const text = itemOf("vuln_db_behind").textContent ?? "";
    expect(text).toContain("The last sync failed: TierPlan couldn't tell why.");
    expect(text).not.toContain("from_the_future");
  });
});

// The findings items (Phase 33, D-16): minimal wording drawn from the vuln facts alone.
const findingsNew = (extra: Record<string, unknown> = {}, vuln: Record<string, unknown> = {}) => ({
  id: "vuln_findings_new",
  severity: "warning",
  envId: "e1",
  envName: "prod",
  count: 2,
  since: daysAgo(1),
  vuln: {
    repository: "docker.io/library/nginx",
    repositoryCount: 1,
    newCount: 2,
    noFixCount: 1,
    worstScore: 9.8,
    vulnIds: ["CVE-2026-0001", "CVE-2026-0002"],
    ...vuln,
  },
  ...extra,
});

describe("HealthBell vulnerability findings items", () => {
  beforeEach(() => {
    me = READER;
  });

  it("vuln_findings_new: names the repository, the environment, the count, the worst score, no fix and the IDs", async () => {
    envItems = [findingsNew()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("New vulnerabilities in docker.io/library/nginx")).toBeTruthy();
    const text = itemOf("vuln_findings_new").textContent ?? "";
    expect(text).toContain("prod");
    expect(text).toContain("2 new findings");
    expect(text).toContain("worst 9.8");
    expect(text).toContain("1 with no fix yet");
    expect(text).toContain("CVE-2026-0001");
    const links = within(itemOf("vuln_findings_new")).getAllByRole("link");
    expect(links).toHaveLength(1);
    expect(links[0]?.getAttribute("href")).toBe("/env/e1");
  });

  it("vuln_findings_new: the title wraps, so the repository at its end is never cut off", async () => {
    envItems = [findingsNew()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const title = await screen.findByText("New vulnerabilities in docker.io/library/nginx");
    expect(title.className).toContain("wrap-anywhere");
    expect(title.className).not.toContain("truncate");
  });

  it("vuln_findings_new: one decimal on a whole score and nothing said of no fix when all are fixable", async () => {
    envItems = [findingsNew({}, { worstScore: 7, noFixCount: 0, newCount: 1 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("New vulnerabilities in docker.io/library/nginx")).toBeTruthy();
    const text = itemOf("vuln_findings_new").textContent ?? "";
    expect(text).toContain("1 new finding at or above");
    expect(text).toContain("worst 7.0");
    expect(text).not.toContain("no fix");
  });

  it("vuln_findings_new: draws no reason text", async () => {
    envItems = [findingsNew({ reason: "do-not-show" }, { reason: "do-not-show" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("New vulnerabilities in docker.io/library/nginx")).toBeTruthy();
    expect(bellText()).not.toContain("do-not-show");
  });

  it("vuln_findings_new: a collapsed item names the repository count", async () => {
    envItems = [findingsNew({}, { repository: undefined, repositoryCount: 6 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("New vulnerabilities in 6 repositories")).toBeTruthy();
  });

  it("vuln_findings_new: an empty repository reads an image with no name", async () => {
    envItems = [findingsNew({}, { repository: undefined })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("New vulnerabilities in an image with no name")).toBeTruthy();
  });

  it("vuln_findings_new: two repositories of one environment are two items", async () => {
    envItems = [findingsNew({}, { repository: "a/one" }), findingsNew({}, { repository: "b/two" })];
    renderWarnings();
    await openBell("Warnings, 2 items");
    expect(await screen.findByText("New vulnerabilities in a/one")).toBeTruthy();
    expect(screen.getByText("New vulnerabilities in b/two")).toBeTruthy();
  });

  it("vuln_findings_baseline: lists the bands that are not zero and the image count", async () => {
    envItems = [
      {
        id: "vuln_findings_baseline",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        count: 7,
        since: daysAgo(1),
        vuln: { critical: 2, high: 5, medium: 0, low: 0, images: 3 },
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("First vulnerability scan of prod")).toBeTruthy();
    const item = itemOf("vuln_findings_baseline");
    expect(item.textContent).toContain("2 critical and 5 high across 3 images");
    expect(within(item).getAllByRole("link")[0]?.getAttribute("href")).toBe("/env/e1");
  });

  it("vuln_findings_baseline: three bands read as a list", async () => {
    envItems = [
      {
        id: "vuln_findings_baseline",
        severity: "warning",
        envId: "e1",
        envName: "prod",
        count: 8,
        since: daysAgo(1),
        vuln: { critical: 1, high: 5, medium: 0, low: 2, images: 1 },
      },
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("First vulnerability scan of prod")).toBeTruthy();
    expect(itemOf("vuln_findings_baseline").textContent).toContain(
      "1 critical, 5 high and 2 low across 1 image.",
    );
  });
});

// The bell as a person with no role at all reads it: the only thing it can hold is their own tokens.
const PLAIN = makeMe({ permissions: { global: [], environments: {} } });
const DAY_MS = 86_400_000;
const HOUR_MS = 3_600_000;

// One item of GET /api/me/warnings. By default a person's own token that runs out in 7 days.
function tokenWarning(over: Record<string, unknown> = {}) {
  const threshold = typeof over.threshold === "number" ? over.threshold : 7;
  return {
    tokenId: "a".repeat(32),
    name: "Homepage",
    threshold,
    // An hour over, so the time left reads as whole days however long the test takes.
    expiresAt: new Date(Date.now() + threshold * DAY_MS + HOUR_MS).toISOString(),
    ownerKind: "user",
    ownerId: "u-1",
    ownerName: "alice",
    ...over,
  };
}

const tokenWarningCalls = () => sent.filter((s) => s.path === "/api/me/warnings");

describe("API token expiry in the bell", () => {
  it("shows a person with no role their expiring token and opens their tokens from it", async () => {
    me = PLAIN;
    tokenItems = [tokenWarning()];
    renderWarnings();
    const bell = await screen.findByRole("button", { name: "Warnings, 1 item" });
    expect(bell.textContent).toBe("1");
    // Nothing but the person's own tokens is read for them.
    expect(warningsCalls()).toHaveLength(0);
    expect(envWarningsCalls()).toHaveLength(0);
    expect(registryAlertCalls()).toHaveLength(0);
    fireEvent.click(bell);

    const [entry] = await screen.findAllByRole("listitem");
    expect(entry?.getAttribute("data-warning")).toBe("api_token_expiring");
    expect(entry?.querySelector("[title]")?.textContent).toBe("“Homepage” expires in 7 days");
    expect(entry?.textContent).toContain(
      "Your API token stops working then. Rotate it first so anything using it keeps working.",
    );
    const actions = within(entry as HTMLElement).getAllByRole("button");
    expect(actions.map((b) => b.textContent)).toEqual(["Open API tokens"]);

    fireEvent.click(actions[0] as HTMLElement);
    const dialog = await screen.findByRole("dialog", { name: "API tokens" });
    // The popover is closed before the dialog opens.
    expect(screen.queryByText("No warnings")).toBeNull();
    expect(screen.queryAllByRole("listitem")).toHaveLength(0);

    fireEvent.keyDown(dialog, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(bell));
  });

  it("asks only GET /api/me/warnings of a person with no role, with no dismissal control and nothing stored", async () => {
    me = PLAIN;
    tokenItems = [tokenWarning()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const entry = (await screen.findAllByRole("listitem"))[0] as HTMLElement;
    expect(within(entry).queryByRole("button", { name: /dismiss|snooze|hide|close/i })).toBeNull();
    expect(JSON.stringify({ ...window.localStorage, ...window.sessionStorage })).not.toContain(
      "Homepage",
    );
    expect(tokenWarningCalls().length).toBeGreaterThan(0);
    expect(tokenWarningCalls().every((s) => s.method === "GET")).toBe(true);
  });

  it("draws a token name that holds a tag as text", async () => {
    me = PLAIN;
    tokenItems = [tokenWarning({ name: "<img src=x onerror=alert(1)>" })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const entry = (await screen.findAllByRole("listitem"))[0] as HTMLElement;
    expect(entry.querySelector("img")).toBeNull();
    expect(entry.querySelector("[title]")?.textContent).toBe(
      "“<img src=x onerror=alert(1)>” expires in 7 days",
    );
  });
});

describe("API token stages and order", () => {
  const titleOf = (el: HTMLElement) => el.querySelector("[title]")?.textContent;

  it("tells each stage with its urgency, its copy and its time", async () => {
    me = PLAIN;
    tokenItems = [
      tokenWarning({ tokenId: "1".repeat(32), name: "Fortnight", threshold: 14 }),
      tokenWarning({ tokenId: "2".repeat(32), name: "Week", threshold: 7 }),
      tokenWarning({
        tokenId: "3".repeat(32),
        name: "Tomorrow",
        threshold: 1,
        expiresAt: new Date(Date.now() + 5 * HOUR_MS + 600_000).toISOString(),
      }),
      tokenWarning({
        tokenId: "4".repeat(32),
        name: "Gone",
        threshold: 0,
        expiresAt: new Date(Date.now() - 2 * DAY_MS - HOUR_MS).toISOString(),
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 4 items");
    const byName = (name: string) =>
      screen
        .getAllByRole("listitem")
        .find((el) => titleOf(el)?.includes(`“${name}”`)) as HTMLElement;
    await screen.findAllByRole("listitem");

    const fortnight = byName("Fortnight");
    expect(fortnight.getAttribute("data-warning")).toBe("api_token_expiring");
    expect(titleOf(fortnight)).toBe("“Fortnight” expires in 14 days");
    expect(fortnight.textContent).toContain(
      "Your API token stops working then. Rotate it first so anything using it keeps working.",
    );
    expect(titleOf(byName("Week"))).toBe("“Week” expires in 7 days");
    expect(byName("Week").textContent).toContain("Rotate it first");

    const tomorrow = byName("Tomorrow");
    expect(tomorrow.getAttribute("data-warning")).toBe("api_token_expiring");
    expect(titleOf(tomorrow)).toBe("“Tomorrow” expires in 5 hours");
    expect(tomorrow.textContent).toContain(
      "Your API token stops working then. Rotate it now so anything using it keeps working.",
    );

    const gone = byName("Gone");
    expect(gone.getAttribute("data-warning")).toBe("api_token_expired");
    expect(titleOf(gone)).toBe("“Gone” expired 2 d ago");
    expect(gone.textContent).toContain(
      "Your API token is being refused. Rotate it to get a new secret, or revoke it if you no longer need it.",
    );
    for (const name of ["Fortnight", "Week", "Tomorrow", "Gone"]) {
      expect(within(byName(name)).getAllByRole("button")).toHaveLength(1);
    }
  });

  it("lists errors before warnings and the newest stage reached first inside a severity", async () => {
    me = PLAIN;
    const at = (ms: number) => new Date(Date.now() + ms).toISOString();
    tokenItems = [
      // Reached 14 days before its expiry: 14 days from now means it began just now.
      tokenWarning({
        tokenId: "1".repeat(32),
        name: "Began now",
        threshold: 14,
        expiresAt: at(14 * DAY_MS + HOUR_MS),
      }),
      tokenWarning({
        tokenId: "2".repeat(32),
        name: "Began a week ago",
        threshold: 14,
        expiresAt: at(7 * DAY_MS + HOUR_MS),
      }),
      tokenWarning({
        tokenId: "3".repeat(32),
        name: "Expired long ago",
        threshold: 0,
        expiresAt: at(-5 * DAY_MS),
      }),
      tokenWarning({
        tokenId: "4".repeat(32),
        name: "Expired lately",
        threshold: 0,
        expiresAt: at(-1 * DAY_MS),
      }),
      tokenWarning({
        tokenId: "5".repeat(32),
        name: "Last day",
        threshold: 1,
        expiresAt: at(3 * HOUR_MS + 600_000),
      }),
    ];
    // An environment problem of the same severity sits among them: errors first, whatever the source.
    me = ADMIN_AND_READER;
    envItems = [
      {
        id: "env_offline",
        severity: "error",
        envId: "e1",
        envName: "Edge",
        reason: "timeout",
        since: at(-3 * DAY_MS),
      },
    ];
    renderWarnings();
    await openBell("Warnings, 6 items");
    const els = await screen.findAllByRole("listitem");
    expect(els.map((el) => titleOf(el))).toEqual([
      "“Last day” expires in 3 hours",
      "“Expired lately” expired 1 d ago",
      "Edge is offline",
      "“Expired long ago” expired 5 d ago",
      "“Began now” expires in 14 days",
      "“Began a week ago” expires in 7 days",
    ]);
  });

  it("gives one item with one action to each token, whoever owns it", async () => {
    me = ADMIN;
    tokenItems = [
      tokenWarning({ tokenId: "1".repeat(32), name: "Mine", ownerKind: "user", ownerId: "u-1" }),
      tokenWarning({
        tokenId: "2".repeat(32),
        name: "Deploy",
        ownerKind: "service",
        ownerId: "sa-1",
        ownerName: "deployer",
      }),
      tokenWarning({
        tokenId: "3".repeat(32),
        name: "Mine too",
        ownerKind: "user",
        ownerId: "u-1",
      }),
      tokenWarning({
        tokenId: "4".repeat(32),
        name: "Mine three",
        ownerKind: "user",
        ownerId: "u-1",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 4 items");
    const els = await screen.findAllByRole("listitem");
    expect(els).toHaveLength(4);
    for (const el of els) {
      expect(
        within(el).queryAllByRole("button").length + within(el).queryAllByRole("link").length,
      ).toBe(1);
    }
  });

  it("names the account in a service account's item and links to its tokens card", async () => {
    me = ADMIN;
    tokenItems = [
      tokenWarning({
        name: "Deploy",
        ownerKind: "service",
        ownerId: "sa-1",
        ownerName: "deployer",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const [entry] = await screen.findAllByRole("listitem");
    expect(entry?.textContent).toContain(
      "API token of the service account deployer. It stops working then. Rotate it first so scripts and pipelines keep working.",
    );
    expect(within(entry as HTMLElement).queryByRole("button")).toBeNull();
    const link = within(entry as HTMLElement).getByRole("link", { name: "Open service account" });
    expect(link.getAttribute("href")).toBe("/settings/access/service-accounts/sa-1#tokens");
    fireEvent.click(link);
    expect(await screen.findByTestId("page")).toBeTruthy();
    expect(router.state.location.pathname).toBe("/settings/access/service-accounts/sa-1");
    expect(router.state.location.hash).toBe("tokens");
    expect(screen.queryAllByRole("listitem")).toHaveLength(0);
  });

  it("words the service account's token at 1 day and when it has expired", async () => {
    me = ADMIN;
    tokenItems = [
      tokenWarning({
        tokenId: "1".repeat(32),
        name: "Soon",
        threshold: 1,
        ownerKind: "service",
        ownerId: "sa-1",
        ownerName: "deployer",
        expiresAt: new Date(Date.now() + 5 * HOUR_MS + 600_000).toISOString(),
      }),
      tokenWarning({
        tokenId: "2".repeat(32),
        name: "Old",
        threshold: 0,
        ownerKind: "service",
        ownerId: "sa-1",
        ownerName: "deployer",
        expiresAt: new Date(Date.now() - 2 * DAY_MS - HOUR_MS).toISOString(),
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 2 items");
    // The stage reached last is listed first inside a severity: the 1 day stage began 19 hours ago.
    const [soon, expired] = await screen.findAllByRole("listitem");
    expect(expired?.getAttribute("data-warning")).toBe("api_token_expired");
    expect(expired?.textContent).toContain(
      "API token of the service account deployer. It is being refused. Rotate it to get a new secret, or revoke it if it isn't needed.",
    );
    expect(soon?.textContent).toContain(
      "API token of the service account deployer. It stops working then. Rotate it now so scripts and pipelines keep working.",
    );
  });

  it("shows one item for a token when the next read has a tighter stage", async () => {
    me = PLAIN;
    tokenItems = [tokenWarning({ threshold: 14 })];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(titleOf((await screen.findAllByRole("listitem"))[0] as HTMLElement)).toBe(
      "“Homepage” expires in 14 days",
    );
    tokenItems = [tokenWarning({ threshold: 7 })];
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: TOKEN_WARNINGS_KEY });
    });
    await waitFor(() =>
      expect(titleOf(screen.getAllByRole("listitem")[0] as HTMLElement)).toBe(
        "“Homepage” expires in 7 days",
      ),
    );
    expect(screen.getAllByRole("listitem")).toHaveLength(1);
  });

  it("draws a token and an account name that hold a tag as text, in a title that wraps", async () => {
    me = ADMIN;
    tokenItems = [
      tokenWarning({
        name: "<b>bold</b>",
        ownerKind: "service",
        ownerId: "sa-1",
        ownerName: "<i onmouseover=x>acct</i>",
      }),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const [entry] = await screen.findAllByRole("listitem");
    expect(entry?.querySelector("b, i")).toBeNull();
    expect(titleOf(entry as HTMLElement)).toBe("“<b>bold</b>” expires in 7 days");
    expect(entry?.textContent).toContain("service account <i onmouseover=x>acct</i>.");
    expect(entry?.querySelector("[title]")?.className).toContain("wrap-anywhere");
  });
});

describe("Service account tokens that expire together", () => {
  const titleOf = (el: HTMLElement) => el.querySelector("[title]")?.textContent;
  const serviceToken = (n: number, over: Record<string, unknown> = {}) =>
    tokenWarning({
      tokenId: String(n).repeat(32),
      name: `Deploy ${n}`,
      ownerKind: "service",
      ownerId: `sa-${n}`,
      ownerName: `account ${n}`,
      ...over,
    });
  const expiredToken = (n: number) =>
    serviceToken(n, {
      threshold: 0,
      expiresAt: new Date(Date.now() - 2 * DAY_MS - HOUR_MS).toISOString(),
    });

  it("tells three tokens at 7 days as one item that opens the list filtered to service accounts", async () => {
    me = ADMIN;
    tokenItems = [serviceToken(1), serviceToken(2), serviceToken(3)];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const [entry] = await screen.findAllByRole("listitem");
    expect(await screen.findAllByRole("listitem")).toHaveLength(1);
    expect(entry?.getAttribute("data-warning")).toBe("api_token_expiring_many");
    expect(titleOf(entry as HTMLElement)).toBe("3 service account tokens expire within 7 days");
    expect(entry?.textContent).toContain(
      "Scripts and pipelines that use them stop working then. Rotate them first.",
    );
    // No single token is named in the item.
    expect(entry?.textContent).not.toContain("Deploy 1");
    const link = within(entry as HTMLElement).getByRole("link", {
      name: "Review service account tokens",
    });
    expect(within(entry as HTMLElement).queryByRole("button")).toBeNull();
    expect(link.getAttribute("href")).toBe("/settings/access/tokens?kind=service");
    fireEvent.click(link);
    expect(await screen.findByTestId("page")).toBeTruthy();
    expect(router.state.location.pathname).toBe("/settings/access/tokens");
    expect(router.state.location.search).toEqual({ kind: "service" });
    expect(screen.queryAllByRole("listitem")).toHaveLength(0);
  });

  it("words each collapsed stage", async () => {
    me = ADMIN;
    tokenItems = [
      serviceToken(1, { threshold: 14 }),
      serviceToken(2, { threshold: 14 }),
      serviceToken(3, {
        threshold: 1,
        expiresAt: new Date(Date.now() + 5 * HOUR_MS + 600_000).toISOString(),
      }),
      serviceToken(4, {
        threshold: 1,
        expiresAt: new Date(Date.now() + 5 * HOUR_MS + 600_000).toISOString(),
      }),
      expiredToken(5),
      expiredToken(6),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items");
    const els = await screen.findAllByRole("listitem");
    const ids = els.map((el) => el.getAttribute("data-warning"));
    expect(ids).toContain("api_token_expired_many");
    expect(ids.filter((id) => id === "api_token_expiring_many")).toHaveLength(2);
    const byTitle = (title: string) => els.find((el) => titleOf(el) === title) as HTMLElement;
    expect(byTitle("2 service account tokens expire within 14 days").textContent).toContain(
      "Rotate them first.",
    );
    expect(byTitle("2 service account tokens expire within a day").textContent).toContain(
      "Rotate them now.",
    );
    const gone = byTitle("2 service account tokens have expired");
    expect(gone.getAttribute("data-warning")).toBe("api_token_expired_many");
    expect(gone.textContent).toContain(
      "Scripts and pipelines that use them are being refused. Rotate them, or revoke the ones you don't need.",
    );
  });

  it("gives two at 7 days as one counted item and one at 14 days as a named one", async () => {
    me = ADMIN;
    tokenItems = [serviceToken(1), serviceToken(2), serviceToken(3, { threshold: 14 })];
    renderWarnings();
    await openBell("Warnings, 2 items");
    const els = await screen.findAllByRole("listitem");
    expect(els.map((el) => el.getAttribute("data-warning")).sort()).toEqual([
      "api_token_expiring",
      "api_token_expiring_many",
    ]);
    const titles = els.map((el) => titleOf(el));
    expect(titles).toContain("2 service account tokens expire within 7 days");
    expect(titles).toContain("“Deploy 3” expires in 14 days");
  });

  it("gives two at 7 days and two expired as two counted items, the expired one first", async () => {
    me = ADMIN;
    tokenItems = [serviceToken(1), serviceToken(2), expiredToken(3), expiredToken(4)];
    renderWarnings();
    await openBell("Warnings, 2 items");
    const els = await screen.findAllByRole("listitem");
    expect(els.map((el) => titleOf(el))).toEqual([
      "2 service account tokens have expired",
      "2 service account tokens expire within 7 days",
    ]);
  });

  it("never merges a personal token into a group, nor counts it", async () => {
    me = ADMIN;
    tokenItems = [
      tokenWarning({ tokenId: "a".repeat(32), name: "Mine one" }),
      tokenWarning({ tokenId: "b".repeat(32), name: "Mine two" }),
      serviceToken(1),
      serviceToken(2),
    ];
    renderWarnings();
    // The bell counts items, not tokens: two named personal ones and one counted one.
    await openBell("Warnings, 3 items");
    const els = await screen.findAllByRole("listitem");
    expect(els).toHaveLength(3);
    const many = els.filter((el) => el.getAttribute("data-warning") === "api_token_expiring_many");
    expect(many).toHaveLength(1);
    expect(titleOf(many[0] as HTMLElement)).toBe("2 service account tokens expire within 7 days");
    const personal = els.filter((el) => el.getAttribute("data-warning") === "api_token_expiring");
    expect(personal.map((el) => titleOf(el)).sort()).toEqual([
      "“Mine one” expires in 7 days",
      "“Mine two” expires in 7 days",
    ]);
    for (const el of personal) {
      expect(within(el).getByRole("button", { name: "Open API tokens" })).toBeTruthy();
    }
  });

  it("counts a token once, at its tightest stage, when it is listed at two", async () => {
    me = ADMIN;
    tokenItems = [
      serviceToken(1, { threshold: 14 }),
      serviceToken(1, { threshold: 7 }),
      serviceToken(2),
    ];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const [entry] = await screen.findAllByRole("listitem");
    expect(titleOf(entry as HTMLElement)).toBe("2 service account tokens expire within 7 days");
  });

  it("falls back to a named item when the group drops to one token on the next read", async () => {
    me = ADMIN;
    tokenItems = [serviceToken(1), serviceToken(2)];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText("2 service account tokens expire within 7 days")).toBeTruthy();
    tokenItems = [serviceToken(1)];
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: TOKEN_WARNINGS_KEY });
    });
    await waitFor(() =>
      expect(screen.getAllByRole("listitem")[0]?.getAttribute("data-warning")).toBe(
        "api_token_expiring",
      ),
    );
    expect(screen.getAllByRole("listitem")).toHaveLength(1);
    expect(titleOf(screen.getAllByRole("listitem")[0] as HTMLElement)).toBe(
      "“Deploy 1” expires in 7 days",
    );
  });
});

describe("A fix made in the tokens dialog clears the bell at once (D-13)", () => {
  const myToken = (over: Record<string, unknown> = {}) => ({
    id: "a".repeat(32),
    name: "Homepage",
    hint: "tpu_…k2JK",
    mode: "read",
    envScope: "all",
    createdAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + 7 * DAY_MS + HOUR_MS).toISOString(),
    expired: false,
    ...over,
  });

  async function openDialogFromItem() {
    me = PLAIN;
    myTokens = [myToken()];
    tokenItems = [tokenWarning()];
    renderWarnings();
    const bell = await screen.findByRole("button", { name: "Warnings, 1 item" });
    fireEvent.click(bell);
    fireEvent.click(await screen.findByRole("button", { name: "Open API tokens" }));
    const dialog = await screen.findByRole("dialog", { name: "API tokens" });
    await within(dialog).findByText("Homepage");
    return { bell, dialog };
  }

  it("drops the item after a revoke there, and closing the dialog gives focus to the bell", async () => {
    const { bell, dialog } = await openDialogFromItem();
    const before = tokenWarningCalls().length;

    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke, Homepage" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Revoke Homepage?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));

    // The bell asks again at once, with no wait for the 60 s poll, and the server no longer lists it.
    await waitFor(() => expect(tokenWarningCalls().length).toBeGreaterThan(before));
    await waitFor(() => expect(bell.getAttribute("aria-label")).toBe("Warnings"));
    expect(bell.textContent).toBe("");

    fireEvent.keyDown(screen.getByRole("dialog", { name: "API tokens" }), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(bell));
    fireEvent.click(bell);
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("drops the item after a rotation that moved the expiry out of every threshold", async () => {
    const { bell, dialog } = await openDialogFromItem();
    afterRotate = () => {
      tokenItems = [];
    };
    const before = tokenWarningCalls().length;

    fireEvent.click(within(dialog).getByRole("button", { name: "Rotate, Homepage" }));
    fireEvent.click(await within(dialog).findByRole("button", { name: "Rotate token" }));
    expect(await within(dialog).findByText("Token rotated")).toBeTruthy();

    await waitFor(() => expect(tokenWarningCalls().length).toBeGreaterThan(before));
    await waitFor(() => expect(bell.getAttribute("aria-label")).toBe("Warnings"));
    expect(bell.textContent).toBe("");
  });

  it("keeps the item after a rotation that kept an expiry inside a threshold (AM-06)", async () => {
    const { bell, dialog } = await openDialogFromItem();
    // The server still answers the token at stage 7: nothing the browser does hides it.
    const before = tokenWarningCalls().length;

    fireEvent.click(within(dialog).getByRole("button", { name: "Rotate, Homepage" }));
    fireEvent.click(await within(dialog).findByRole("button", { name: "Rotate token" }));
    expect(await within(dialog).findByText("Token rotated")).toBeTruthy();

    await waitFor(() => expect(tokenWarningCalls().length).toBeGreaterThan(before));
    expect(bell.getAttribute("aria-label")).toBe("Warnings, 1 item");
    expect(bell.textContent).toBe("1");
  });
});

describe("API token source beside the others", () => {
  // The token read is held, failed or answered by the test itself: no timer, no retry wait.
  let release: () => void;
  const hold = () => {
    tokenGate = new Promise<void>((resolve) => {
      release = resolve;
    });
  };
  const tokenQueryState = () => queryClient.getQueryState(TOKEN_WARNINGS_KEY);
  const refetchTokens = () =>
    act(async () => {
      await queryClient.invalidateQueries({ queryKey: TOKEN_WARNINGS_KEY });
    });
  const edgeOffline = {
    id: "env_offline",
    severity: "error",
    envId: "e1",
    envName: "Edge",
    reason: "timeout",
    since: new Date(Date.now() - HOUR_MS).toISOString(),
  };

  beforeEach(() => {
    queryClient.setQueryDefaults(TOKEN_WARNINGS_KEY, { retry: false });
  });
  afterEach(() => {
    queryClient.setQueryDefaults(TOKEN_WARNINGS_KEY, { retry: 1 });
  });

  it("holds the skeleton for a person with no other source until the token read answers, then says No warnings", async () => {
    me = PLAIN;
    hold();
    renderWarnings();
    await waitFor(() => expect(tokenWarningCalls()).toHaveLength(1));
    await openBell();
    expect(document.querySelector('[data-loading="true"]')).toBeTruthy();
    expect(screen.queryByText("No warnings")).toBeNull();
    expect(badge()).toBeNull();

    release();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(document.querySelector('[data-loading="true"]')).toBeNull();
    expect(screen.getByRole("button", { name: "Warnings" }).textContent).toBe("");
  });

  it("says the tokens could not be checked, not No warnings, after a failed first read, and shows the items at the next answer", async () => {
    me = PLAIN;
    tokenStatus = 500;
    renderWarnings();
    await waitFor(() => expect(tokenQueryState()?.status).toBe("error"));
    await openBell();
    const line = await screen.findByText(
      "Couldn't check your API tokens. TierPlan will try again in a minute.",
    );
    expect(line.className).toContain("text-muted-foreground");
    // The line stands in for both the skeleton and "No warnings".
    expect(document.querySelector('[data-loading="true"]')).toBeNull();
    expect(document.querySelectorAll("[data-slot=skeleton]")).toHaveLength(0);
    expect(screen.queryByText("No warnings")).toBeNull();
    expect(badge()).toBeNull();

    tokenStatus = 200;
    tokenItems = [tokenWarning()];
    await refetchTokens();
    expect(await screen.findByRole("button", { name: "Warnings, 1 item" })).toBeTruthy();
    expect(await screen.findAllByRole("listitem")).toHaveLength(1);
    expect(screen.queryByText(/Couldn't check your API tokens/)).toBeNull();
  });

  it("keeps the skeleton while a failing first read is still being retried", async () => {
    me = PLAIN;
    queryClient.setQueryDefaults(TOKEN_WARNINGS_KEY, { retry: 1, retryDelay: 60_000 });
    tokenStatus = 500;
    renderWarnings();
    await waitFor(() => expect(tokenWarningCalls()).toHaveLength(1));
    await openBell();
    await waitFor(() => expect(tokenQueryState()?.fetchFailureCount).toBe(1));
    expect(tokenQueryState()?.status).toBe("pending");
    expect(document.querySelector('[data-loading="true"]')).toBeTruthy();
    expect(screen.queryByText(/Couldn't check your API tokens/)).toBeNull();
    expect(screen.queryByText("No warnings")).toBeNull();
  });

  it("says nothing of the failed token read to a person with another source", async () => {
    me = READER;
    envItems = [];
    tokenStatus = 500;
    renderWarnings();
    await waitFor(() => expect(tokenQueryState()?.status).toBe("error"));
    fireEvent.click(await screen.findByRole("button", { name: "Warnings" }));
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(screen.queryByText(/Couldn't check your API tokens/)).toBeNull();
  });

  it("shows the environment problems and their count while the token read is pending", async () => {
    me = READER;
    envItems = [edgeOffline];
    hold();
    renderWarnings();
    const bell = await screen.findByRole("button", { name: "Warnings, 1 item" });
    expect(tokenQueryState()?.status).toBe("pending");
    fireEvent.click(bell);
    expect(await screen.findByText("Edge is offline")).toBeTruthy();
    expect(document.querySelector('[data-loading="true"]')).toBeNull();

    // The source that answers late joins the count when it does.
    tokenItems = [tokenWarning()];
    release();
    expect(await screen.findByRole("button", { name: "Warnings, 2 items" })).toBeTruthy();
  });

  it("shows the environment problems and their count while the token read fails", async () => {
    me = READER;
    envItems = [edgeOffline];
    tokenStatus = 500;
    renderWarnings();
    await waitFor(() => expect(tokenQueryState()?.status).toBe("error"));
    const bell = await screen.findByRole("button", { name: "Warnings, 1 item" });
    fireEvent.click(bell);
    expect(await screen.findByText("Edge is offline")).toBeTruthy();
    expect(screen.queryByText("No warnings")).toBeNull();
  });

  it("keeps the token items after one good answer when a refresh fails", async () => {
    me = PLAIN;
    tokenItems = [tokenWarning()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findAllByRole("listitem")).toHaveLength(1);

    tokenStatus = 500;
    await refetchTokens();
    await waitFor(() => expect(tokenQueryState()?.status).toBe("error"));
    expect(tokenQueryState()?.data).toBeTruthy();
    expect(screen.getAllByRole("listitem")).toHaveLength(1);
    expect(screen.getByRole("button", { name: "Warnings, 1 item" })).toBeTruthy();
  });

  it("says No warnings, under a bell named Warnings with no count, when a person has nothing to report", async () => {
    me = PLAIN;
    renderWarnings();
    await waitFor(() => expect(tokenQueryState()?.status).toBe("success"));
    const bell = screen.getByRole("button", { name: "Warnings" });
    expect(bell.textContent).toBe("");
    expect(badge()).toBeNull();
    fireEvent.click(bell);
    expect(await screen.findByText("No warnings")).toBeTruthy();
  });

  it("scrolls twelve token items inside the popover and caps the badge at 9+", async () => {
    me = PLAIN;
    tokenItems = Array.from({ length: 12 }, (_, i) =>
      tokenWarning({ tokenId: String(i).padStart(32, "0"), name: `Token ${i}` }),
    );
    renderWarnings();
    await openBell("Warnings, 12 items");
    expect(badge()).toBe("9+");
    const area = document.querySelector("[data-slot=scroll-area]");
    expect(area?.className).toContain("max-h-80");
    expect(area?.querySelectorAll('[role="listitem"]')).toHaveLength(12);
  });
});

// The third kind of entry (plan 50-10, D-21, D-43, REL-04): a newer TierPlan release, which is information and no
// fault. The server alone says who is told of it.
const release = (version: string) => ({ id: "release_available", release: { version } });
// Some warnings that have nothing to do with the release.
const faults = (n: number) =>
  [{ id: "unknown_agents", count: 1 }, { id: "key_backup" }].slice(0, n);

// The bell button whatever it is named: the one that opens a popover, before it is opened.
const bellButton = () => {
  const button = document.querySelector<HTMLButtonElement>("button[aria-haspopup=dialog]");
  if (!button) throw new Error("no bell");
  return button;
};
const bellBadge = () => bellButton().querySelector<HTMLElement>("[data-slot=badge]");
const popoverTitle = () => document.querySelector("[data-slot=popover-title]")?.textContent;

const NOTICE = "Notices, a new TierPlan release";

describe("HealthBell new release entry", () => {
  it("says which version there is, with one link to About and no button", async () => {
    items = [release("v0.6.0")];
    renderWarnings();
    await openBell(NOTICE);
    expect(await screen.findByText("TierPlan v0.6.0 is available")).toBeTruthy();

    const item = itemOf("release_available");
    const title = item.querySelector("[data-slot=item-title]");
    expect(title?.getAttribute("title")).toBe("TierPlan v0.6.0 is available");
    expect(title?.className).toContain("truncate");
    expect(item.textContent).toContain(
      "The release notes and the upgrade guide are linked in Settings > About.",
    );
    const links = within(item).getAllByRole("link");
    expect(links.map((a) => [a.textContent, a.getAttribute("href")])).toEqual([
      ["View in About", "/settings/about#tierplan-updates"],
    ]);
    expect(within(item).queryAllByRole("button")).toHaveLength(0);
    const icon = item.querySelector("[data-slot=item-media] svg");
    expect(icon?.getAttribute("aria-hidden")).toBe("true");
    expect(icon?.getAttribute("class")).toContain("text-muted-foreground");
  });

  it("closes the list when the link to About is followed", async () => {
    items = [release("v0.6.0")];
    renderWarnings();
    await openBell(NOTICE);
    fireEvent.click(await screen.findByRole("link", { name: "View in About" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/about"));
    expect(router.state.location.hash).toBe("tierplan-updates");
    await waitFor(() => expect(screen.queryByText("TierPlan v0.6.0 is available")).toBeNull());
  });

  const AMBER = "bg-status-warning";
  const NEUTRAL = "bg-muted-foreground";
  it.each([
    { listed: "nothing", warnings: 0, rel: false, name: "Warnings", number: null, colour: null },
    {
      listed: "a warning alone",
      warnings: 1,
      rel: false,
      name: "Warnings, 1 item",
      number: "1",
      colour: AMBER,
    },
    {
      listed: "the release alone",
      warnings: 0,
      rel: true,
      name: NOTICE,
      number: "1",
      colour: NEUTRAL,
    },
    {
      listed: "a warning and the release",
      warnings: 1,
      rel: true,
      name: "Warnings, 1 item, and a new TierPlan release",
      number: "1",
      colour: AMBER,
    },
    {
      listed: "two warnings and the release",
      warnings: 2,
      rel: true,
      name: "Warnings, 2 items, and a new TierPlan release",
      number: "2",
      colour: AMBER,
    },
  ])("badge and names with $listed", async ({ warnings, rel, name, number, colour }) => {
    items = [...faults(warnings), ...(rel ? [release("v0.6.0")] : [])];
    renderWarnings();
    await openBell(name);
    await waitFor(() => expect(document.querySelector("[data-loading]")).toBeNull());
    expect(bellButton().getAttribute("aria-label")).toBe(name);
    expect(popoverTitle()).toBe(name === NOTICE ? "Notices" : "Warnings");
    if (colour === null) {
      expect(bellBadge()).toBeNull();
      return;
    }
    expect(bellBadge()?.textContent).toBe(number);
    expect(bellBadge()?.getAttribute("aria-hidden")).toBe("true");
    expect(bellBadge()?.classList.contains(colour)).toBe(true);
    expect(bellBadge()?.classList.contains(colour === AMBER ? NEUTRAL : AMBER)).toBe(false);
    expect(bellBadge()?.classList.contains("text-background")).toBe(colour === NEUTRAL);
  });

  it("counts ten warnings as 9+ and still names the release", async () => {
    items = [
      ...Array.from({ length: 10 }, (_, i) => staleWarning({ schema: i + 1, ageSeconds: 300_000 })),
      release("v0.6.0"),
    ];
    renderWarnings();
    await openBell("Warnings, 10 items, and a new TierPlan release");
    expect(bellBadge()?.textContent).toBe("9+");
    const rows = document.querySelectorAll('[data-slot=scroll-area] [role="listitem"]');
    expect(rows).toHaveLength(11);
    expect(rows[10]?.getAttribute("data-warning")).toBe("release_available");
  });

  it("lists it after an error, a dated warning and an undated one", async () => {
    items = [
      release("v0.6.0"),
      { id: "unknown_agents", count: 1 },
      // Newer than any release TierPlan could be told of, which has no date at all.
      { id: "backup_failed", subject: "disk full", since: "2100-01-01T00:00:00Z" },
      staleWarning({ level: "error", ageSeconds: 7 * 86_400 }),
    ];
    renderWarnings();
    await openBell("Warnings, 3 items, and a new TierPlan release");
    expect(await screen.findByText("TierPlan v0.6.0 is available")).toBeTruthy();
    expect(listed().map(([id]) => id)).toEqual([
      "vuln_db_stale",
      "backup_failed",
      "unknown_agents",
      "release_available",
    ]);
  });

  it("neither lists nor counts an entry without a version, or one it has no words for", async () => {
    items = [{ id: "release_available" }, release(""), { id: "from_the_future" }];
    renderWarnings();
    await openBell("Warnings");
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(bellButton().getAttribute("aria-label")).toBe("Warnings");
    expect(bellBadge()).toBeNull();
    expect(popoverTitle()).toBe("Warnings");
    expect(listed()).toEqual([]);
  });

  it("shows no badge while the bell loads", async () => {
    me = ADMIN_AND_READER;
    items = [release("v0.6.0")];
    let answer = () => {};
    envGate = new Promise<void>((resolve) => {
      answer = resolve;
    });
    renderWarnings();
    await waitFor(() => expect(queryClient.getQueryData(["warnings"])).toBeTruthy());
    expect(bellButton().getAttribute("aria-label")).toBe("Warnings");
    expect(bellBadge()).toBeNull();
    answer();
    await screen.findByRole("button", { name: NOTICE });
    expect(bellBadge()?.textContent).toBe("1");
  });
});

// The outcome of the last one-click update (plan 52-27, D-40, D-63, D-71): a success is information, every other end is a
// warning, and there is at most one. The server alone says who is told of it.
const outcome = (over: Record<string, unknown> = {}) => ({
  id: "update_outcome",
  update: {
    updateId: "update-1",
    outcome: "updated",
    nothingChanged: false,
    dataRestored: false,
    from: "v0.5.0",
    to: "v0.5.1",
    startedBy: "Ada",
    finishedAt: "2026-12-27T09:00:00Z",
    ...over,
  },
});
const wentBack = () => outcome({ outcome: "rolled_back", dataRestored: true });

const UPDATED = "Notices, TierPlan was updated";
const UPDATED_AND_RELEASE = "Notices, TierPlan was updated and a new release is available";

describe("HealthBell update outcome", () => {
  const clock = (node: string, since: string) =>
    ({
      id: "clock_skew",
      severity: "warning",
      envId: "e1",
      envName: "prod",
      node,
      offsetSeconds: 400,
      since,
    }) as Parameters<typeof bellEntries>[0][number];
  const order = (update: ReturnType<typeof outcome>) =>
    bellEntries([clock("older", "2026-12-27T08:00:00Z"), clock("newer", "2026-12-27T10:00:00Z")], {
      keyBackup: false,
      proxy: [],
      unknownAgents: [{ id: "unknown_agents" }] as never,
      release: [release("v0.6.0")] as never,
      updateOutcome: [update] as never,
    }).map((e) => (e.kind === "env" ? e.w.node : e.kind));

  it("sorts a warning by its finish time among the dated ones", () => {
    expect(order(wentBack())).toEqual([
      "newer",
      "update_outcome",
      "older",
      "unknownAgents",
      "release",
    ]);
  });

  it("lists a success after every warning and before the release, which stays last", () => {
    expect(order(outcome())).toEqual([
      "newer",
      "older",
      "unknownAgents",
      "update_outcome",
      "release",
    ]);
  });

  it("draws it in its place", async () => {
    items = [release("v0.6.0"), outcome(), { id: "unknown_agents", count: 1 }];
    renderWarnings();
    await openBell("Warnings, 1 item, a TierPlan update notice and a new TierPlan release");
    expect(listed().map(([id]) => id)).toEqual([
      "unknown_agents",
      "update_outcome",
      "release_available",
    ]);
  });

  const AMBER = "bg-status-warning";
  const NEUTRAL = "bg-muted-foreground";
  it.each([
    {
      listed: "a success alone",
      list: [outcome()],
      name: UPDATED,
      title: "Notices",
      number: "1",
      colour: NEUTRAL,
    },
    {
      listed: "a success and the release",
      list: [outcome(), release("v0.6.0")],
      name: UPDATED_AND_RELEASE,
      title: "Notices",
      number: "2",
      colour: NEUTRAL,
    },
    {
      listed: "a warning and a success",
      list: [...faults(1), outcome()],
      name: "Warnings, 1 item, and a TierPlan update notice",
      title: "Warnings",
      number: "1",
      colour: AMBER,
    },
    {
      listed: "two warnings, a success and the release",
      list: [...faults(2), outcome(), release("v0.6.0")],
      // D-IN-03: the new release is named too.
      name: "Warnings, 2 items, a TierPlan update notice and a new TierPlan release",
      title: "Warnings",
      number: "2",
      colour: AMBER,
    },
    {
      listed: "a rollback alone",
      list: [wentBack()],
      name: "Warnings, 1 item",
      title: "Warnings",
      number: "1",
      colour: AMBER,
    },
    {
      listed: "a failure and the release",
      list: [outcome({ outcome: "failed" }), release("v0.6.0")],
      name: "Warnings, 1 item, and a new TierPlan release",
      title: "Warnings",
      number: "1",
      colour: AMBER,
    },
  ])("badge and names with $listed", async ({ list, name, title, number, colour }) => {
    items = list;
    renderWarnings();
    await openBell(name);
    await waitFor(() => expect(document.querySelector("[data-loading]")).toBeNull());
    expect(bellButton().getAttribute("aria-label")).toBe(name);
    expect(popoverTitle()).toBe(title);
    expect(bellBadge()?.textContent).toBe(number);
    expect(bellBadge()?.classList.contains(colour)).toBe(true);
    expect(bellBadge()?.classList.contains(colour === AMBER ? NEUTRAL : AMBER)).toBe(false);
  });

  it("goes by Dismiss, and the focus stays in the list", async () => {
    items = [outcome()];
    renderWarnings();
    await openBell(UPDATED);
    const button = await screen.findByRole("button", {
      name: "Dismiss the TierPlan update notice",
    });
    button.focus();
    fireEvent.click(button);
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(listed()).toEqual([]);
    expect(document.activeElement).toBe(document.querySelector("[data-slot=popover-content]"));
    expect(bellButton().getAttribute("aria-label")).toBe("Warnings");
    expect(bellBadge()).toBeNull();
    const posts = sent.filter((s) => s.path === "/api/settings/self-update/dismiss");
    expect(posts.map((s) => [s.method, s.csrf])).toEqual([["POST", "csrf-1"]]);
  });

  // C-WR-01: the rollback of an update can turn into a failure while the list is open. The press on
  // the older entry puts nothing away, and the failure is then shown and can be put away itself.
  it("shows the later outcome of an update instead of putting it away with the first", async () => {
    items = [wentBack()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    const press = () =>
      fireEvent.click(screen.getByRole("button", { name: "Dismiss the TierPlan update notice" }));
    await screen.findByText("TierPlan went back to v0.5.0");
    items = [outcome({ outcome: "failed" })];
    press();
    expect(await screen.findByText("The TierPlan update failed")).toBeTruthy();
    expect(screen.queryByText("TierPlan went back to v0.5.0")).toBeNull();
    expect(document.activeElement).toBe(document.querySelector("[data-slot=popover-content]"));
    press();
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(dismissals).toEqual([
      { updateId: "update-1", outcome: "rolled_back" },
      { updateId: "update-1", outcome: "failed" },
    ]);
  });

  it("closes the list when the link to About is followed", async () => {
    items = [wentBack()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "View in About" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/about"));
    expect(router.state.location.hash).toBe("last-update");
    await waitFor(() => expect(screen.queryByText("TierPlan went back to v0.5.0")).toBeNull());
    expect(document.activeElement).not.toBe(bellButton());
  });

  it("neither lists nor counts a warning without its facts", async () => {
    items = [{ id: "update_outcome" }];
    renderWarnings();
    await openBell("Warnings");
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(bellBadge()).toBeNull();
    expect(listed()).toEqual([]);
  });

  it("shows nothing to a person who is told nothing", async () => {
    me = VIEWER;
    items = [wentBack()];
    renderWarnings();
    await openBell("Warnings");
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(warningsCalls()).toHaveLength(0);
  });
});

// The entry about a compose or stack file that names an older or another TierPlan (plan 53-20, D-30).
// The server alone says who is told of it, and there is no way to put it away.
const fileOutdated = (over: object = {}) => ({
  id: "file_outdated",
  file: { kind: "compose", state: "older", named: "0.5.0", ...over },
});
const FILE_TITLE = "Your compose file named TierPlan v0.5.0";

describe("HealthBell file entry", () => {
  const clock = (node: string, since: string) =>
    ({
      id: "clock_skew",
      severity: "warning",
      envId: "e1",
      envName: "prod",
      node,
      offsetSeconds: 400,
      since,
    }) as Parameters<typeof bellEntries>[0][number];
  const stopped = () =>
    ({
      id: "env_offline",
      severity: "error",
      envId: "e2",
      envName: "lab",
      reason: "timeout",
      since: "2026-12-27T07:00:00Z",
    }) as Parameters<typeof bellEntries>[0][number];
  const order = (file: object[], update = wentBack()) =>
    bellEntries([clock("dated", "2026-12-27T08:00:00Z"), stopped()], {
      keyBackup: true,
      proxy: [],
      updateOutcome: [update] as never,
      file: file as never,
      release: [release("v0.6.0")] as never,
    }).map((e) => (e.kind === "env" ? e.w.id : e.kind));

  it("is the last of the warnings", () => {
    expect(order([fileOutdated()]).join(" ")).toBe(
      "env_offline update_outcome clock_skew keyBackup file release",
    );
  });

  it("stands before the notices of a good update and of a release", () => {
    expect(order([fileOutdated()], outcome()).join(" ")).toBe(
      "env_offline clock_skew keyBackup file update_outcome release",
    );
  });

  it("is listed once, however often the server says it", () => {
    const listedKinds = order([fileOutdated(), fileOutdated({ state: "other_image", named: "" })]);
    expect(listedKinds.filter((kind) => kind === "file")).toHaveLength(1);
  });

  it.each([
    ["a state the page does not know", [fileOutdated({ state: "gone" })]],
    ["a kind the page does not know", [fileOutdated({ kind: "helm" })]],
    ["no facts", [{ id: "file_outdated" }]],
    ["nothing", []],
  ])("has no entry for %s", (_name, file) => {
    expect(order(file)).not.toContain("file");
  });

  it("is drawn and counted as a warning, with one link and no button", async () => {
    items = [fileOutdated()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    expect(await screen.findByText(FILE_TITLE)).toBeTruthy();
    expect(popoverTitle()).toBe("Warnings");
    expect(bellBadge()?.textContent).toBe("1");
    expect(bellBadge()?.classList.contains("bg-status-warning")).toBe(true);
    const popover = document.querySelector("[data-slot=popover-content]");
    expect(popover?.classList.contains("w-80")).toBe(true);
    const item = itemOf("file_outdated");
    expect(within(item).queryAllByRole("button")).toHaveLength(0);
    expect(within(item).getByRole("link").getAttribute("href")).toBe(
      "/settings/about#file-version",
    );
  });

  it("closes the list when the link to About is followed", async () => {
    items = [fileOutdated()];
    renderWarnings();
    await openBell("Warnings, 1 item");
    fireEvent.click(await screen.findByRole("link", { name: "View in About" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/settings/about"));
    expect(router.state.location.hash).toBe("file-version");
    await waitFor(() => expect(screen.queryByText(FILE_TITLE)).toBeNull());
    expect(document.activeElement).not.toBe(bellButton());
  });

  it("neither lists nor counts one the page does not know", async () => {
    items = [fileOutdated({ state: "gone" })];
    renderWarnings();
    await openBell("Warnings");
    expect(await screen.findByText("No warnings")).toBeTruthy();
    expect(bellBadge()).toBeNull();
    expect(listed()).toEqual([]);
  });
});
