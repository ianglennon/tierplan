// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider, useQuery } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { serviceAccountQuery, serviceAccountsQuery } from "@/api/service-accounts";
import { TOKEN_WARNINGS_KEY } from "@/api/warnings";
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
// How many times the account's detail row and the list of accounts were read.
let detailReads: number;
let listReads: number;
// How many times the bell's token warnings were read.
let warningReads: number;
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
  detailReads = 0;
  listReads = 0;
  warningReads = 0;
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
      if (path === `/api/service-accounts/${ID}` && req.method === "GET") {
        detailReads += 1;
        return Response.json({ id: ID, name: NAME, liveTokens: tokens.length });
      }
      if (path === "/api/service-accounts" && req.method === "GET") {
        listReads += 1;
        return Response.json({ items: [] });
      }
      if (path === "/api/me/warnings" && req.method === "GET") {
        warningReads += 1;
        return Response.json({ items: [] });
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

// The page holds the account's detail and list queries; the card must refresh them, not only its
// own token list. This mounts both and waits for their first read.
async function observeAccount() {
  function Observers() {
    useQuery(serviceAccountQuery(ID));
    useQuery(serviceAccountsQuery);
    return null;
  }
  render(
    <QueryClientProvider client={queryClient}>
      <Observers />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(detailReads).toBe(1));
  await waitFor(() => expect(listReads).toBe(1));
}

// The bell holds the token warnings query for as long as the page is open; the card must make it
// read again. This mounts it and waits for its first read.
async function observeWarnings() {
  function Observer() {
    useQuery({
      queryKey: TOKEN_WARNINGS_KEY,
      queryFn: async () => {
        const { data } = await api.GET("/api/me/warnings");
        return data?.items ?? [];
      },
    });
    return null;
  }
  render(
    <QueryClientProvider client={queryClient}>
      <Observer />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(warningReads).toBe(1));
}

const createButton = () => screen.getByRole("button", { name: "Create token" });

// The create button is enabled once the list has loaded.
async function listed(row = "Existing") {
  await screen.findByText(row);
  await waitFor(() => expect(createButton().getAttribute("disabled")).toBeNull());
}

async function openCreate(row?: string) {
  await listed(row);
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
    expect(
      queryClient
        .getMutationCache()
        .getAll()
        .map((m) => m.state.data),
    ).not.toContainEqual(expect.objectContaining({ secret: SECRET }));
    expect(JSON.stringify({ ...localStorage })).not.toContain(SECRET);
    expect(JSON.stringify({ ...sessionStorage })).not.toContain(SECRET);
    expect(window.location.href).not.toContain(SECRET);
  });
});

const rotateBtn = (name: string) =>
  screen.getByRole("button", { name: `Rotate, ${name}` }) as HTMLButtonElement;
const revokeBtn = (name: string) =>
  screen.getByRole("button", { name: `Revoke, ${name}` }) as HTMLButtonElement;

describe("ServiceAccountTokensCard: rotate, revoke and focus", () => {
  beforeEach(() => {
    tokens = [token({ name: "ci" })];
  });

  it("rotates from the row on the service account's route and returns focus to that row's Rotate", async () => {
    renderCard();
    await screen.findByText("ci");
    fireEvent.click(rotateBtn("ci"));
    const d = await screen.findByRole("dialog", { name: "Rotate ci" });
    // One dialog, never a dialog on a dialog.
    expect(screen.getAllByRole("dialog")).toHaveLength(1);

    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
    expect(within(d).getByText(SECRET)).toBeTruthy();
    expect(posts.map((p) => p.path)).toEqual([`${TOKENS}/${"t".repeat(32)}/rotate`]);
    // The old secret works for an hour, as in Phase 41.
    expect(within(d).getByText(/^Works until /)).toBeTruthy();

    fireEvent.click(within(d).getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.queryByText(SECRET)).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(rotateBtn("ci")));
  });

  it("discards a rotate draft back to the same Rotate button", async () => {
    renderCard();
    await screen.findByText("ci");
    fireEvent.click(rotateBtn("ci"));
    const d = await screen.findByRole("dialog", { name: "Rotate ci" });
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(posts).toEqual([]);
    await waitFor(() => expect(document.activeElement).toBe(rotateBtn("ci")));
  });

  it("discards a create draft and focuses Create token", async () => {
    renderCard();
    const d = await openCreate("ci");
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(createButton()));
  });

  it("keeps Esc and an outside click inert while the secret shows", async () => {
    renderCard();
    const d = await openCreate("ci");
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    const done = await screen.findByRole("dialog", { name: "Token created" });
    fireEvent.keyDown(done, { key: "Escape" });
    fireEvent.pointerDown(document.body);
    expect(screen.getByRole("dialog", { name: "Token created" })).toBeTruthy();
    expect(within(done).getByText(SECRET)).toBeTruthy();
  });

  it("keeps Esc inert while a rotation is in flight", async () => {
    let finish: (r: Response) => void = () => {};
    rotate = () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      });
    renderCard();
    await screen.findByText("ci");
    fireEvent.click(rotateBtn("ci"));
    const d = await screen.findByRole("dialog", { name: "Rotate ci" });
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    await within(d).findByRole("button", { name: /Rotating/ });
    fireEvent.keyDown(d, { key: "Escape" });
    fireEvent.click(within(d).getByRole("button", { name: "Discard draft" }));
    expect(screen.getByRole("dialog", { name: "Rotate ci" })).toBeTruthy();
    finish(rotated());
    expect(await within(d).findByText("Token rotated")).toBeTruthy();
  });

  it("reads the account's detail row and the account list again after a revoke, so their live-token count is not stale", async () => {
    await observeAccount();
    renderCard();
    await screen.findByText("ci");
    fireEvent.click(revokeBtn("ci"));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(detailReads).toBe(2));
    await waitFor(() => expect(listReads).toBe(2));
  });

  it("reads the account's detail row and the account list again after a create", async () => {
    await observeAccount();
    renderCard();
    const d = await openCreate("ci");
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    await screen.findByRole("dialog", { name: "Token created" });
    await waitFor(() => expect(detailReads).toBe(2));
    await waitFor(() => expect(listReads).toBe(2));
  });

  it("reads the bell's token warnings again after a revoke, a create and a rotate (D-13)", async () => {
    await observeWarnings();
    renderCard();
    await screen.findByText("ci");

    fireEvent.click(rotateBtn("ci"));
    const rotating = await screen.findByRole("dialog", { name: "Rotate ci" });
    fireEvent.click(within(rotating).getByRole("button", { name: "Rotate token" }));
    expect(await within(rotating).findByText("Token rotated")).toBeTruthy();
    await waitFor(() => expect(warningReads).toBe(2));
    fireEvent.click(within(rotating).getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    const d = await openCreate("ci");
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    await screen.findByRole("dialog", { name: "Token created" });
    await waitFor(() => expect(warningReads).toBe(3));
    fireEvent.click(
      within(screen.getByRole("dialog", { name: "Token created" })).getByRole("button", {
        name: "Done",
      }),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    fireEvent.click(revokeBtn("ci"));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(warningReads).toBe(4));
  });

  it("does not read the bell's token warnings again when a revoke is cancelled", async () => {
    await observeWarnings();
    renderCard();
    await screen.findByText("ci");
    fireEvent.click(revokeBtn("ci"));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual([]);
    expect(warningReads).toBe(1);
  });

  it("revokes on the service account's route, reads the list again and focuses Create token", async () => {
    renderCard();
    await screen.findByText("ci");
    const before = lists;
    fireEvent.click(revokeBtn("ci"));
    const confirm = await screen.findByRole("alertdialog");
    expect(document.activeElement).toBe(within(confirm).getByRole("button", { name: "Cancel" }));
    expect(deletes).toEqual([]);
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes).toEqual([`${TOKENS}/${"t".repeat(32)}`]);
    await waitFor(() => expect(lists).toBeGreaterThan(before));
    expect(await screen.findByText("No API tokens")).toBeTruthy();
    await waitFor(() => expect(document.activeElement).toBe(createButton()));
  });
});

const radio = (d: HTMLElement, name: string) =>
  within(d).getByRole("radio", { name }) as HTMLButtonElement;
const passwordInput = (d: HTMLElement) =>
  within(d).getByLabelText("Your current password") as HTMLInputElement;

describe("ServiceAccountTokensCard: a disabled account", () => {
  beforeEach(() => {
    tokens = [token({ name: "ci" }), token({ id: "u".repeat(32), name: "dash" })];
  });

  it("keeps the list, shows the notice, leaves Create token unavailable but focusable and Rotate disabled", async () => {
    renderCard("disabled");
    await screen.findByText("ci");
    expect(screen.getByText("ci-deploy is disabled")).toBeTruthy();
    expect(
      screen.getByText(
        "Its tokens are refused until you enable it. You can't create or rotate tokens now. You can still revoke them.",
      ),
    ).toBeTruthy();

    // Create token: aria-disabled, in the tab order, with the reason; a click opens nothing.
    await waitFor(() => expect(createButton().getAttribute("aria-disabled")).toBe("true"));
    expect(createButton().hasAttribute("disabled")).toBe(false);
    expect(screen.getAllByText("Enable ci-deploy first.").length).toBeGreaterThan(0);
    fireEvent.click(createButton());
    expect(screen.queryByRole("dialog")).toBeNull();

    // Every Rotate is disabled and points at the notice; Revoke stays enabled.
    const noticeEl = screen.getByText("ci-deploy is disabled").parentElement;
    for (const name of ["ci", "dash"]) {
      expect(rotateBtn(name).disabled).toBe(true);
      expect(rotateBtn(name).getAttribute("aria-describedby")).toBe(noticeEl?.id);
      expect(revokeBtn(name).disabled).toBe(false);
    }
  });

  it("still revokes", async () => {
    renderCard("disabled");
    await screen.findByText("ci");
    fireEvent.click(revokeBtn("ci"));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(deletes).toEqual([`${TOKENS}/${"t".repeat(32)}`]));
  });

  it("shows no disabled notice for an active account and leaves Rotate enabled", async () => {
    renderCard("active");
    await screen.findByText("ci");
    expect(screen.queryByText("ci-deploy is disabled")).toBeNull();
    expect(rotateBtn("ci").disabled).toBe(false);
    expect(rotateBtn("ci").hasAttribute("aria-describedby")).toBe(false);
  });

  it("answers accountDisabled from a create with its copy and asks the page to read the account again", async () => {
    create = () => problem(409, "service_account_disabled");
    const onAccountDisabled = renderCard("active");
    const d = await openCreate("ci");
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    expect(
      await within(d).findByText(
        "ci-deploy is disabled, so a token can't be created or rotated now. Enable it first.",
      ),
    ).toBeTruthy();
    expect(onAccountDisabled).toHaveBeenCalled();
  });

  it("says it can't reach TierPlan when the connection drops during a rotation", async () => {
    rotate = () => {
      throw new TypeError("Failed to fetch");
    };
    renderCard("active");
    await screen.findByText("ci");
    fireEvent.click(rotateBtn("ci"));
    const d = await screen.findByRole("dialog", { name: "Rotate ci" });
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(
      await within(d).findByText("Can't reach TierPlan. Check your connection and try again."),
    ).toBeTruthy();
  });

  it("answers accountDisabled from a rotation the same way", async () => {
    rotate = () => problem(409, "service_account_disabled");
    const onAccountDisabled = renderCard("active");
    await screen.findByText("ci");
    fireEvent.click(rotateBtn("ci"));
    const d = await screen.findByRole("dialog", { name: "Rotate ci" });
    fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));
    expect(await within(d).findByText(/ci-deploy is disabled, so a token can't be/)).toBeTruthy();
    expect(onAccountDisabled).toHaveBeenCalled();
  });

  it("answers accountGone from a create with its copy", async () => {
    create = () => problem(404, "service_account_not_found");
    const d = await (async () => {
      renderCard("active");
      return openCreate("ci");
    })();
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "pipeline" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    expect(await within(d).findByText("ci-deploy no longer exists.")).toBeTruthy();
  });
});

describe("ServiceAccountTokensCard: the list states", () => {
  it("shows the skeleton rows with Create token and Rotate unavailable while loading", async () => {
    let release: (r: Response) => void = () => {};
    const real = globalThis.fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) => {
        if (new URL(req.url).pathname === TOKENS && req.method === "GET") {
          return new Promise<Response>((resolve) => {
            release = resolve;
          });
        }
        return real(req);
      }),
    );
    renderCard();
    expect(await screen.findByRole("status", { name: "" })).toBeTruthy();
    expect(screen.getByText("Loading tokens")).toBeTruthy();
    expect(createButton().hasAttribute("disabled")).toBe(true);
    expect(screen.queryByRole("button", { name: /^Rotate/ })).toBeNull();
    release(Response.json({ apiTokensEnabled: true, apiTokenWritesEnabled: true, tokens: [] }));
    expect(await screen.findByText("No API tokens")).toBeTruthy();
  });

  it("shows No API tokens with its next step, and the no-access note above it when the account has no access", async () => {
    tokens = [];
    access = { environments: [], grants: [] };
    renderCard();
    const empty = await screen.findByText("No API tokens");
    expect(
      screen.getByText("Create a token so a script or pipeline can act as ci-deploy."),
    ).toBeTruthy();
    const note = await screen.findByText(
      "ci-deploy has no access yet, so a token would reach nothing. Give it a role under Access, or add it to a team.",
    );
    expect(note.compareDocumentPosition(empty) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // It does not block Create token.
    await waitFor(() => expect(createButton().hasAttribute("disabled")).toBe(false));
  });

  it("shows no no-access note when the account can see an environment", async () => {
    renderCard();
    await listed();
    await waitFor(() => expect(accountReads).toBeGreaterThan(0));
    expect(screen.queryByText(/has no access yet/)).toBeNull();
  });

  it("shows the load-failure alert in the card with Retry, and Retry reads again", async () => {
    listStatus = 500;
    renderCard();
    expect(await screen.findByText("Couldn't load your tokens.")).toBeTruthy();
    expect(createButton().hasAttribute("disabled")).toBe(true);
    listStatus = 200;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("Existing")).toBeTruthy();
  });

  it("shows the account-gone sentence when the list answers 404 service_account_not_found", async () => {
    listStatus = 404;
    renderCard();
    expect(await screen.findByText("ci-deploy no longer exists.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    expect(createButton().hasAttribute("disabled")).toBe(true);
  });

  it("shows the Phase 40 cap message when the 51st token is refused, with 50 rows listed", async () => {
    tokens = Array.from({ length: 50 }, (_, i) =>
      token({ id: String(i).padStart(32, "0"), name: `tok-${i}` }),
    );
    create = () => problem(409, "token_limit", "You have 50 tokens. Revoke one.");
    renderCard();
    const d = await openCreate("tok-0");
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "one-more" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    expect(
      await within(d).findByText(
        "You have 50 tokens. Revoke one you no longer use, then try again.",
      ),
    ).toBeTruthy();
  });

  it("shows a read-and-write token as Read and write with its environment names", async () => {
    tokens = [
      token({
        name: "deployer",
        mode: "write",
        envScope: "listed",
        envs: [{ id: "env-a", name: "Alpha", reachable: true }],
      }),
    ];
    renderCard();
    await screen.findByText("deployer");
    expect(screen.getByText("Read and write")).toBeTruthy();
    expect(screen.getByText("Alpha")).toBeTruthy();
  });
});

describe("ServiceAccountTokensCard: the switches", () => {
  it("disables Create token and Rotate and shows the Phase 41 notice while API tokens are off", async () => {
    enabled = false;
    tokens = [token({ name: "ci" })];
    renderCard();
    expect(await screen.findByText("API tokens are turned off")).toBeTruthy();
    await screen.findByText("ci");
    expect(createButton().hasAttribute("disabled")).toBe(true);
    expect(rotateBtn("ci").disabled).toBe(true);
    expect(revokeBtn("ci").disabled).toBe(false);
  });

  it("marks a read-and-write row and disables its Rotate while writes are off, and keeps a read row's", async () => {
    writes = false;
    tokens = [token({ name: "w", mode: "write" }), token({ id: "r".repeat(32), name: "r" })];
    renderCard();
    await screen.findByText("w");
    expect(rotateBtn("w").disabled).toBe(true);
    expect(rotateBtn("w").getAttribute("aria-describedby")).toContain("writes-off");
    expect(rotateBtn("r").disabled).toBe(false);
  });
});

describe("ServiceAccountTokensCard: the environments and the admin's password", () => {
  it("lists the environments the service account can see, not the admin's", async () => {
    renderCard();
    const d = await openCreate();
    expect(
      within(d).getByText(
        "It can use every environment ci-deploy can see, including environments added later.",
      ),
    ).toBeTruthy();
    fireEvent.keyDown(within(d).getByRole("combobox", { name: "Environments" }), { key: "Enter" });
    const options = await screen.findAllByRole("option");
    fireEvent.click(options.find((o) => o.textContent === "Chosen environments") as HTMLElement);
    expect(await within(d).findByRole("checkbox", { name: "Alpha" })).toBeTruthy();
    expect(within(d).getByRole("checkbox", { name: "Bravo" })).toBeTruthy();
    expect(within(d).queryByRole("checkbox", { name: "Charlie" })).toBeNull();
  });

  it("says a service account with no environments has nothing to choose", async () => {
    access = { environments: [], grants: [] };
    renderCard();
    const d = await openCreate();
    await waitFor(() =>
      expect(
        within(d).getByText(
          "ci-deploy can't see any environments yet. Give it a role under Access first.",
        ),
      ).toBeTruthy(),
    );
  });

  it("asks for the admin's own password on Read and write, sends it as currentPassword and clears it", async () => {
    renderCard();
    const d = await openCreate();
    expect(
      within(d).getByText(
        "It can view and change what ci-deploy can, such as deploying a stack or scaling a service. Managing users and settings stays in the browser. You'll enter your own password to create it.",
      ),
    ).toBeTruthy();
    fireEvent.click(radio(d, "Read and write"));
    expect(
      within(d).getByText(
        "Enter your own password again to create a token that can make changes. The service account has no password.",
      ),
    ).toBeTruthy();
    fireEvent.change(passwordInput(d), { target: { value: "hunter2-hunter2" } });
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "deployer" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    await screen.findByRole("dialog", { name: "Token created" });
    expect(posts[0]?.body.currentPassword).toBe("hunter2-hunter2");
    expect(posts[0]?.body.mode).toBe("write");
    // The password is in no cache and no storage afterwards.
    const held = JSON.stringify([
      queryClient
        .getQueryCache()
        .getAll()
        .map((q) => q.state.data),
      { ...localStorage },
      { ...sessionStorage },
    ]);
    expect(held).not.toContain("hunter2-hunter2");
    expect(screen.queryByDisplayValue("hunter2-hunter2")).toBeNull();
  });

  it("clears the password and shows the error on a 422 current_password_incorrect", async () => {
    create = () =>
      problem(422, "validation", "", [
        { location: "body.currentPassword", message: "current_password_incorrect" },
      ]);
    renderCard();
    const d = await openCreate();
    fireEvent.click(radio(d, "Read and write"));
    fireEvent.change(passwordInput(d), { target: { value: "wrong-password" } });
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "deployer" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    expect(await within(d).findByText("Your current password is incorrect.")).toBeTruthy();
    expect(passwordInput(d).value).toBe("");
  });

  it("clears the password on a 429", async () => {
    create = () => problem(429, "rate_limited", "Too many attempts.");
    renderCard();
    const d = await openCreate();
    fireEvent.click(radio(d, "Read and write"));
    fireEvent.change(passwordInput(d), { target: { value: "wrong-password" } });
    fireEvent.change(within(d).getByLabelText("Name"), { target: { value: "deployer" } });
    fireEvent.click(within(d).getByRole("button", { name: "Create token" }));
    await waitFor(() => expect(passwordInput(d).value).toBe(""));
  });
});
