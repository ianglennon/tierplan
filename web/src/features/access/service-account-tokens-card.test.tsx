// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ServiceAccountTokensCard } from "@/features/access/service-account-tokens-card";
import "@/i18n";

// An obviously fake 53-character secret: tps_ and 49 more characters.
const SECRET = `tps_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
const NOW = new Date(2026, 11, 15, 10, 0, 0);
const ID = "a".repeat(32);
const NAME = "ci-deploy";
const TOKENS = `/api/service-accounts/${ID}/tokens`;

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t".repeat(32),
    name: "Existing",
    hint: "tps_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: NOW.toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let enabled: boolean;
let writes: boolean;
let listStatus: number;
let lists: number;
let posts: Array<{ path: string; body: Record<string, unknown> }>;
let deletes: string[];
let accountReads: number;
// What the account can see now, and the grants made to it.
let access: { environments: Array<{ envId: string; envName: string }>; grants: unknown[] };
// How the next create and rotate are answered.
let create: (body: Record<string, unknown>) => Response | Promise<Response>;
let rotate: (body: Record<string, unknown>) => Response | Promise<Response>;

function created(body: Record<string, unknown>): Response {
  const made = token({ id: "n".repeat(32), name: body.name });
  tokens = [made, ...tokens];
  return Response.json({ token: made, secret: SECRET }, { status: 201 });
}

function rotated(): Response {
  const first = tokens[0] ?? token();
  return Response.json({
    token: first,
    secret: SECRET,
    previousUntil: new Date(NOW.getTime() + 3600_000).toISOString(),
  });
}

const problem = (status: number, type: string, detail = "", errors: unknown[] = []) =>
  Response.json({ status, type, title: type, detail, errors }, { status });

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW);
  tokens = [token()];
  enabled = true;
  writes = true;
  listStatus = 200;
  lists = 0;
  posts = [];
  deletes = [];
  accountReads = 0;
  access = {
    environments: [
      { envId: "env-a", envName: "Alpha" },
      { envId: "env-b", envName: "Bravo" },
    ],
    grants: [],
  };
  create = created;
  rotate = rotated;
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === TOKENS && req.method === "GET") {
        lists += 1;
        if (listStatus !== 200) return problem(listStatus, "service_account_not_found");
        return Response.json({
          apiTokensEnabled: enabled,
          apiTokenWritesEnabled: writes,
          rotationOverlapSeconds: 3600,
          tokens,
        });
      }
      if (path === TOKENS && req.method === "POST") {
        const body = (await req.json()) as Record<string, unknown>;
        posts.push({ path, body });
        return create(body);
      }
      if (path.startsWith(`${TOKENS}/`) && path.endsWith("/rotate") && req.method === "POST") {
        const body = (await req.json()) as Record<string, unknown>;
        posts.push({ path, body });
        return rotate(body);
      }
      if (path.startsWith(`${TOKENS}/`) && req.method === "DELETE") {
        deletes.push(path);
        const tokenId = path.slice(TOKENS.length + 1);
        tokens = tokens.filter((x) => x.id !== tokenId);
        return new Response(null, { status: 204 });
      }
      if (path === `/api/users/${ID}/access` && req.method === "GET") {
        accountReads += 1;
        return Response.json({ ...access, instanceAdmin: false });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  queryClient.clear();
  setCsrfToken(null);
  localStorage.clear();
  sessionStorage.clear();
});

function renderCard(status: "active" | "disabled" = "active", onAccountDisabled = vi.fn()) {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <ServiceAccountTokensCard
          account={{ id: ID, name: NAME, status }}
          onAccountDisabled={onAccountDisabled}
        />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return onAccountDisabled;
}

const createButton = () => screen.getByRole("button", { name: "Create token" });

// The create button is enabled once the list has loaded.
async function listed() {
  await screen.findByText("Existing");
  await waitFor(() => expect(createButton().getAttribute("disabled")).toBeNull());
}

async function openCreate() {
  await listed();
  fireEvent.click(createButton());
  return screen.findByRole("dialog", { name: `Create a token for ${NAME}` });
}

describe("ServiceAccountTokensCard: create", () => {
  it("lists the account's tokens from its own route and names the account", async () => {
    renderCard();
    await listed();
    expect(screen.getByRole("heading", { name: "API tokens" })).toBeTruthy();
    expect(screen.getByText(/A token lets a script use TierPlan as ci-deploy/)).toBeTruthy();
    expect(screen.getByText(/Tokens belong to ci-deploy, not to you/)).toBeTruthy();
    expect(lists).toBeGreaterThan(0);
    expect(queryClient.getQueryData(["service-accounts", ID, "tokens"])).toBeTruthy();
  });

  it("creates a read token on the service account's route and shows the secret once", async () => {
    renderCard();
    const d = await openCreate();
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));

    const done = await screen.findByRole("dialog", { name: "Token created" });
    expect(posts).toHaveLength(1);
    expect(posts[0]?.path).toBe(TOKENS);
    expect(posts[0]?.body.name).toBe("pipeline");
    expect(posts[0]?.body.currentPassword).toBeUndefined();
    expect(within(done).getByText(SECRET)).toBeTruthy();
    // The show-once panel says whose token it is.
    expect(within(done).getByText("Service account")).toBeTruthy();
    expect(within(done).getAllByText(NAME).length).toBeGreaterThan(0);

    fireEvent.click(within(done).getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // The secret is nowhere afterwards: not in the page, any query cache entry or browser storage.
    expect(screen.queryByText(SECRET)).toBeNull();
    const cached = JSON.stringify(
      queryClient
        .getQueryCache()
        .getAll()
        .map((q) => q.state.data),
    );
    expect(cached).not.toContain(SECRET);
    expect(queryClient.getMutationCache().getAll().map((m) => m.state.data)).not.toContainEqual(
      expect.objectContaining({ secret: SECRET }),
    );
    expect(JSON.stringify({ ...localStorage })).not.toContain(SECRET);
    expect(JSON.stringify({ ...sessionStorage })).not.toContain(SECRET);
    expect(window.location.href).not.toContain(SECRET);
  });
});
