// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { components } from "@/api/schema";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { ServiceEditorPage } from "@/features/service-editor/editor-page";
import { ServiceList } from "@/features/services/service-list";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { specBody } from "@/test-service";

// The services list and TierPlan's own service (D-55): the mark, the one reason on every write item,
// the note of the bulk scale dialog and the words for a refusal the server makes all the same. The
// edit page, which is also reached by its address, explains instead of offering a form.

const ENV = "e1";
const REASON = "TierPlan runs in this service. Update it in Settings > About.";
const REFUSED =
  "TierPlan runs in this service, so it isn't changed from here. Nothing was changed.";
const MARK = "TierPlan (this instance)";

type ServiceItem = components["schemas"]["ServiceItem"];
type Role = "viewer" | "operator" | "admin";

const svc = (extra: Partial<ServiceItem> = {}): ServiceItem => ({
  id: "id-web",
  name: "web",
  mode: "replicated",
  running: 2,
  desired: 2,
  updateState: "",
  image: "registry.example.com/acme/web:1.4",
  stack: "",
  tierplanStackId: "",
  agent: false,
  ingress: false,
  own: false,
  updatedAt: "2026-10-01T10:00:00Z",
  ports: [],
  updateMessage: "",
  hasPreviousSpec: true,
  createdAt: "2026-09-01T10:00:00Z",
  ...extra,
});

// An update on offer for the own service, with the refusal the server marks it with.
const ownUpdate = {
  state: "update_available" as const,
  reason: "" as const,
  registry: "ghcr.io",
  repository: "ianglennon/tierplan",
  tag: "0.5",
  runningDigest: `sha256:${"a".repeat(64)}`,
  remoteDigest: `sha256:${"b".repeat(64)}`,
  changedPlatforms: [],
  checkedAt: "2026-11-04T10:00:00Z",
  successAt: "2026-11-04T10:00:00Z",
  note: "" as const,
  task: false,
  refusal: "own_service" as const,
};

// The own service of a stack, so that the own reason has to win over the stack's.
const own = () =>
  svc({
    id: "id-own",
    name: "tierplan_server",
    running: 1,
    desired: 1,
    stack: "tierplan",
    own: true,
    update: ownUpdate,
  });

let client: QueryClient;
let items: ServiceItem[];
let role: Role;
let sent: { method: string; path: string; body: unknown }[];
// What the server answers the edit page of the own service.
let editorSpec: components["schemas"]["ServiceSpecBody"];
// What the server answers a write with.
let write: (method: string, path: string) => Response;

const problem = () =>
  new Response(JSON.stringify({ status: 409, type: "own_service", detail: "Server words." }), {
    status: 409,
    headers: { "Content-Type": "application/problem+json" },
  });

const scaled = (serviceId: string, result: "done" | "skipped", replicas: number) => ({
  serviceId,
  result,
  replicas,
  changed: result === "done",
  ...(result === "skipped" ? { code: "own_service", detail: "Server words." } : {}),
});

beforeEach(() => {
  items = [svc(), own()];
  role = "admin";
  sent = [];
  editorSpec = specBody({ name: "tierplan_server", own: true });
  write = () => Response.json({}, { status: 404 });
  client = new QueryClient({ defaultOptions: { queries: { retry: false, retryDelay: 1 } } });
  setCsrfToken(null);
  vi.stubGlobal("EventSource", FakeEventSource);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(makeMe({ envs: { [ENV]: role } }));
      if (path === `/api/env/${ENV}/services/id-own/spec`) return Response.json(editorSpec);
      if (path === `/api/env/${ENV}/services`) {
        return Response.json({
          items,
          total: items.length,
          unfilteredTotal: items.length,
          capped: false,
          statusCounts: { degraded: 0, updating: 0, problem: 0, loop: 0 },
          noManager: false,
          fetchedAt: "2026-10-14T09:00:00Z",
        });
      }
      if (req.method !== "GET" && !path.startsWith("/api/me/")) {
        const body = await req.text();
        sent.push({ method: req.method, path, body: body ? JSON.parse(body) : undefined });
        return write(req.method, path);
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
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <ServiceList envId={ENV} search={{}} onSearchChange={() => {}} />
          <Toaster />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

async function ready(name: string) {
  await screen.findByText(name);
  await waitFor(() => expect(vi.mocked(fetch).mock.calls.length).toBeGreaterThan(1));
  await act(async () => {});
}

async function openMenu(name: string) {
  await ready(name);
  const trigger = screen.getByRole("button", { name: `Actions for ${name}` });
  await act(async () => {
    fireEvent.keyDown(trigger, { key: "Enter" });
  });
}

const WRITES = ["Scale…", "Force update…", /^Roll back…/, "Update…", "Remove…"];

describe("the services list: the own service is marked", () => {
  it("carries the mark on its row once, and no other row does", async () => {
    mount();
    await ready("tierplan_server");
    const row = screen.getByRole("row", { name: /^Select tierplan_server/ });
    expect(within(row).getAllByText(MARK)).toHaveLength(1);
    expect(screen.getAllByText(MARK)).toHaveLength(1);
  });
});

describe("the services list: the own service is not changed from here", () => {
  it.each(["admin", "operator", "viewer"] as const)(
    "offers no write item to %s, with the one reason",
    async (as) => {
      role = as;
      mount();
      await openMenu("tierplan_server");
      expect(
        (await screen.findByRole("menuitem", { name: "Open" })).getAttribute("aria-disabled"),
      ).toBeNull();
      for (const name of WRITES) {
        const item = await screen.findByRole("menuitem", { name });
        expect(item.getAttribute("aria-disabled"), String(name)).toBe("true");
        const described = item.getAttribute("aria-describedby") ?? "";
        expect(document.getElementById(described)?.textContent, String(name)).toBe(REASON);
      }
    },
  );

  it("opens nothing and sends nothing when an item is pressed", async () => {
    mount();
    await openMenu("tierplan_server");
    for (const name of WRITES) {
      fireEvent.click(await screen.findByRole("menuitem", { name }));
      expect(screen.queryByRole("dialog")).toBeNull();
      expect(screen.queryByRole("alertdialog")).toBeNull();
    }
    expect(sent).toEqual([]);
  });

  it("leaves a plain row's menu enabled", async () => {
    mount();
    await openMenu("web");
    for (const name of ["Scale…", "Force update…", /^Roll back…/, "Remove…"]) {
      const item = await screen.findByRole("menuitem", { name });
      expect(item.getAttribute("aria-disabled"), String(name)).toBeNull();
    }
    expect(screen.queryByText(REASON)).toBeNull();
  });
});

async function chooseAll() {
  await ready("tierplan_server");
  fireEvent.click(screen.getByRole("checkbox", { name: "Select all services" }));
  fireEvent.click(
    within(screen.getByRole("toolbar", { name: "Bulk actions" })).getByRole("button", {
      name: "Scale…",
    }),
  );
}

describe("the services list: a bulk scale", () => {
  it("skips the own service with its own note and sends the others", async () => {
    write = () => Response.json({ results: [scaled("id-web", "done", 2)] });
    mount();
    await chooseAll();
    const dialog = await screen.findByRole("dialog", { name: "Scale 2 services" });
    expect(within(dialog).getByText("TierPlan runs in this service")).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Scale 1 service" }));
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0]?.body).toMatchObject({ targets: [{ serviceId: "id-web", replicas: 2 }] });
    expect(sent[0]?.body).toHaveProperty("targets.length", 1);
  });

  it("words a service the server skipped all the same in the results", async () => {
    items = [svc(), svc({ id: "id-api", name: "api" }), svc({ id: "id-db", name: "db" })];
    write = () =>
      Response.json({
        results: [
          scaled("id-web", "done", 2),
          scaled("id-api", "skipped", 2),
          { serviceId: "id-db", result: "failed", replicas: 2, changed: false, code: "no_quorum" },
        ],
      });
    mount();
    await ready("api");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all services" }));
    fireEvent.click(
      within(screen.getByRole("toolbar", { name: "Bulk actions" })).getByRole("button", {
        name: "Scale…",
      }),
    );
    const dialog = await screen.findByRole("dialog", { name: "Scale 3 services" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Scale 3 services" }));
    fireEvent.click(await screen.findByRole("button", { name: "Details" }));
    const results = await screen.findByRole("dialog", { name: "Scale results" });
    const row = within(results).getByRole("row", { name: /^api/ });
    expect(within(row).getByText("Skipped")).toBeTruthy();
    expect(within(row).getByText(REFUSED)).toBeTruthy();
  });
});

describe("the services list: the server refuses all the same", () => {
  // The page is stale: the row does not yet say that the service is the own one.
  async function choose(item: string | RegExp) {
    mount();
    await openMenu("web");
    fireEvent.click(await screen.findByRole("menuitem", { name: item }));
  }

  it("words a scale the server skipped", async () => {
    write = () => Response.json({ results: [scaled("id-web", "skipped", 3)] });
    await choose("Scale…");
    const dialog = await screen.findByRole("dialog", { name: "Scale web" });
    fireEvent.change(within(dialog).getByLabelText("Replicas"), { target: { value: "3" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Scale service" }));
    expect(await within(dialog).findByText(REFUSED)).toBeTruthy();
    expect(within(dialog).queryByText("Server words.")).toBeNull();
  });

  it("words a refused force update", async () => {
    write = problem;
    await choose("Force update…");
    const dialog = await screen.findByRole("dialog", { name: "Force update web?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Force update" }));
    expect(await within(dialog).findByText(REFUSED)).toBeTruthy();
  });

  it("words a refused removal", async () => {
    write = problem;
    await choose("Remove…");
    const dialog = await screen.findByRole("alertdialog", { name: "Remove web?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove service" }));
    expect(await within(dialog).findByText(REFUSED)).toBeTruthy();
    expect(within(dialog).queryByText(/Something went wrong/)).toBeNull();
  });
});

describe("the edit page of the own service", () => {
  function openEditor() {
    return render(
      <QueryClientProvider client={client}>
        <TestRouter>
          <TooltipProvider>
            <ServiceEditorPage envId={ENV} serviceId="id-own" />
          </TooltipProvider>
        </TestRouter>
      </QueryClientProvider>,
    );
  }

  // In a stack and in none: the own reason wins over the stack's page.
  it.each(["tierplan", ""])(
    "offers no form, only About and the way back, for a service in the stack %j",
    async (stack) => {
      editorSpec = specBody({ name: "tierplan_server", own: true, stack });
      openEditor();
      expect(
        await screen.findByRole("heading", {
          name: "TierPlan's own service can't be edited here",
          level: 2,
        }),
      ).toBeTruthy();
      expect(
        screen.getByText(
          "It isn't changed from here. To update TierPlan, open Settings > About. You can still read its logs and inspect it.",
        ),
      ).toBeTruthy();
      const links = screen
        .getAllByRole("link")
        .filter((l) => /^(Open About|Back to service)$/.test(l.textContent ?? ""));
      expect(links.map((l) => [l.textContent, l.getAttribute("href")])).toEqual([
        ["Open About", "/settings/about"],
        ["Back to service", `/env/${ENV}/services/id-own`],
      ]);
      expect(screen.queryByRole("tab")).toBeNull();
      expect(screen.queryByRole("textbox")).toBeNull();
      expect(screen.queryByRole("button", { name: "Review changes" })).toBeNull();
      expect(sent).toEqual([]);
    },
  );
});
