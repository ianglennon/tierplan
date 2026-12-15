// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TokensDialog } from "@/features/account/tokens-dialog";
import "@/i18n";

// An obviously fake 53-character secret: tpu_ and 49 more characters.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
const NOW = new Date(2026, 11, 15, 10, 0, 0);
const DAY_MS = 24 * 60 * 60 * 1000;

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t".repeat(32),
    name: "Existing",
    hint: "tpu_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: NOW.toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let enabled: boolean;
let posts: Array<Record<string, unknown>>;
// How the next create is answered.
let create: (body: Record<string, unknown>) => Response | Promise<Response>;

function created(body: Record<string, unknown>): Response {
  const made = token({
    id: "n".repeat(32),
    name: body.name,
    hint: "tpu_…FAKE",
    ...(body.expiresAt ? { expiresAt: body.expiresAt } : {}),
  });
  tokens = [made, ...tokens];
  return Response.json({ token: made, secret: SECRET }, { status: 201 });
}

const problem = (status: number, type: string, detail = "") =>
  Response.json({ status, type, title: type, detail }, { status });

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW);
  tokens = [token()];
  enabled = true;
  posts = [];
  create = created;
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me/tokens" && req.method === "GET") {
        return Response.json({ apiTokensEnabled: enabled, tokens });
      }
      if (path === "/api/me/tokens" && req.method === "POST") {
        const body = (await req.json()) as Record<string, unknown>;
        posts.push(body);
        return create(body);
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

function renderDialog(onOpenChange = vi.fn()) {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TokensDialog open onOpenChange={onOpenChange} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return onOpenChange;
}

// openCreate opens the dialog and its create view.
async function openCreate() {
  const onOpenChange = renderDialog();
  const list = await screen.findByRole("dialog", { name: "API tokens" });
  await within(list).findByText("Existing");
  const button = within(list).getByRole("button", { name: "Create token" }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  fireEvent.click(button);
  const d = await screen.findByRole("dialog", { name: "Create an API token" });
  return { d, onOpenChange };
}

const nameInput = (d: HTMLElement) => within(d).getByLabelText("Name") as HTMLInputElement;
const submitButton = (d: HTMLElement) =>
  within(d).getByRole("button", { name: /^(Create token|Creating…)$/ }) as HTMLButtonElement;

function type(d: HTMLElement, name: string) {
  fireEvent.change(nameInput(d), { target: { value: name } });
}

async function chooseExpiry(d: HTMLElement, option: string) {
  fireEvent.keyDown(within(d).getByRole("combobox", { name: "Expires" }), { key: "Enter" });
  const options = await screen.findAllByRole("option");
  fireEvent.click(options.find((o) => o.textContent === option) as HTMLElement);
}

// submit sends the form and waits for the show-once panel.
async function createToken(d: HTMLElement, name = "Homepage") {
  type(d, name);
  fireEvent.click(submitButton(d));
  return screen.findByRole("dialog", { name: "Token created" });
}

// everythingHeld is every place the SPA could keep a value, as text.
function everythingHeld(): string {
  const cache = queryClient
    .getQueryCache()
    .getAll()
    .map((q) => JSON.stringify(q.state.data ?? null));
  const mutations = queryClient
    .getMutationCache()
    .getAll()
    .map((m) => JSON.stringify(m.state));
  return [
    ...cache,
    ...mutations,
    JSON.stringify({ ...localStorage }),
    JSON.stringify({ ...sessionStorage }),
    window.location.href,
  ].join("\n");
}

describe("create a token, see it once, Done (the tracer, D-17)", () => {
  it("creates, shows the whole secret once, and Done returns to a list with the new row", async () => {
    const { d } = await openCreate();
    expect(
      within(d).getByText(
        "Give it a name you'll recognise, such as the script or dashboard that will use it.",
      ),
    ).toBeTruthy();
    expect(within(d).getByText("Read-only")).toBeTruthy();
    expect(within(d).getByText("All environments")).toBeTruthy();

    const panel = await createToken(d);

    expect(posts).toHaveLength(1);
    expect(posts[0]?.name).toBe("Homepage");
    expect(within(panel).getByText(SECRET)).toBeTruthy();
    expect(SECRET).toHaveLength(53);
    const copy = within(panel).getByRole("button", { name: "Copy the API token" });
    await waitFor(() => expect(document.activeElement).toBe(copy));
    expect(within(panel).getByText("You won't see this token again")).toBeTruthy();
    expect(within(panel).getByText("Homepage")).toBeTruthy();

    fireEvent.click(within(panel).getByRole("button", { name: "Done" }));

    const list = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(list).findByText("Homepage")).toBeTruthy();
    expect(within(list).queryByText(SECRET)).toBeNull();
    await waitFor(() =>
      expect(document.activeElement).toBe(
        within(list).getByRole("button", { name: "Create token" }),
      ),
    );
  });
});
