// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import type { TokenList } from "@/api/tokens";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { selfTokenSource, type TokenSource } from "@/features/account/token-source";
import { TokensDialog } from "@/features/account/tokens-dialog";
import "@/i18n";

// An obviously fake 53-character secret.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;

function token(over: Record<string, unknown> = {}) {
  return {
    id: "a".repeat(32),
    name: "Pipeline",
    hint: "tpu_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: new Date().toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let lists: number;
let revoked: string[];
let creates: Array<Record<string, unknown>>;
let rotates: Array<{ id: string; body: Record<string, unknown> }>;
let environments: Array<{ id: string; name: string }>;
let disabledCalls: number;

// A source that never touches the network: every call is recorded.
function fakeSource(over: Partial<TokenSource> = {}): TokenSource {
  return {
    listQuery: {
      queryKey: ["tokens", "fake"],
      queryFn: async () => {
        lists += 1;
        return {
          apiTokensEnabled: true,
          apiTokenWritesEnabled: true,
          rotationOverlapSeconds: 3600,
          tokens,
        } as unknown as TokenList;
      },
    },
    create: async (body) => {
      creates.push(body as unknown as Record<string, unknown>);
      return {
        kind: "ok",
        token: token({ id: "n".repeat(32), name: body.name }) as never,
        secret: SECRET,
      };
    },
    rotate: async (id, body) => {
      rotates.push({ id, body: body as unknown as Record<string, unknown> });
      return { kind: "ok", token: token({ id }) as never, secret: SECRET };
    },
    revoke: async (id) => {
      revoked.push(id);
      tokens = tokens.filter((t) => t.id !== id);
      return { kind: "ok" };
    },
    environmentsQuery: {
      queryKey: ["environments", "fake"],
      queryFn: async () => ({ items: environments }),
    },
    onAccountDisabled: () => {
      disabledCalls += 1;
    },
    ...over,
  };
}

beforeEach(() => {
  tokens = [token()];
  lists = 0;
  revoked = [];
  creates = [];
  rotates = [];
  disabledCalls = 0;
  environments = [
    { id: "e1", name: "Production" },
    { id: "e2", name: "Staging" },
  ];
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
});

function renderDialog(source: TokenSource) {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TokensDialog open onOpenChange={vi.fn()} source={source} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

describe("selfTokenSource", () => {
  it("lists the signed-in user's tokens under the same key as before", () => {
    expect(selfTokenSource.listQuery.queryKey).toEqual(["tokens", "mine"]);
    expect(selfTokenSource.environmentsQuery.queryKey).toEqual(["environments"]);
    expect(selfTokenSource.copy).toBeUndefined();
    expect(selfTokenSource.summaryRows).toBeUndefined();
  });
});

describe("a TokenSource drives the tokens dialog (tracer)", () => {
  it("lists through the source, revokes through it and reads the list again", async () => {
    renderDialog(fakeSource());

    const d = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(d).findByText("Pipeline")).toBeTruthy();
    const before = lists;

    fireEvent.click(within(d).getByRole("button", { name: "Revoke, Pipeline" }));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke token" }));

    await waitFor(() => expect(revoked).toEqual(["a".repeat(32)]));
    await waitFor(() => expect(lists).toBeGreaterThan(before));
    expect(await within(d).findByText("No API tokens")).toBeTruthy();
  });

  it("takes the title, description and notes from the source's copy", async () => {
    renderDialog(
      fakeSource({
        copy: {
          title: "Tokens of ci-bot",
          description: "Tokens that act as ci-bot.",
          ownerNote: "An admin owns these tokens.",
          accountNote: "Disabling ci-bot stops them.",
        },
      }),
    );

    const d = await screen.findByRole("dialog", { name: "Tokens of ci-bot" });
    expect(within(d).getByText("Tokens that act as ci-bot.")).toBeTruthy();
    expect(await within(d).findByText("An admin owns these tokens.")).toBeTruthy();
    expect(within(d).getByText("Disabling ci-bot stops them.")).toBeTruthy();
  });
});

const nameInput = (d: HTMLElement) => within(d).getByLabelText("Name") as HTMLInputElement;

// openCreate renders the dialog on a source and opens the create view.
async function openCreate(source: TokenSource) {
  renderDialog(source);
  const list = await screen.findByRole("dialog");
  await within(list).findByText("Pipeline");
  const button = within(list).getByRole("button", { name: "Create token" }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  fireEvent.click(button);
  return screen.findByRole("dialog", { name: "Create an API token" });
}

function submitCreate(d: HTMLElement, name = "Deploys") {
  fireEvent.change(nameInput(d), { target: { value: name } });
  fireEvent.click(within(d).getByRole("button", { name: /^(Create token|Creating…)$/ }));
}

async function chooseEnvScope(d: HTMLElement, option: string) {
  fireEvent.keyDown(within(d).getByRole("combobox", { name: "Environments" }), { key: "Enter" });
  const options = await screen.findAllByRole("option");
  fireEvent.click(options.find((o) => o.textContent === option) as HTMLElement);
}

describe("create through a TokenSource", () => {
  it("calls source.create and shows the show-once panel with the source's summary rows", async () => {
    const d = await openCreate(
      fakeSource({ summaryRows: [{ label: "Service account", value: "ci-bot" }] }),
    );
    submitCreate(d);

    const panel = await screen.findByRole("dialog", { name: "Token created" });
    expect(creates).toHaveLength(1);
    expect(creates[0]?.name).toBe("Deploys");
    expect(within(panel).getByText("Service account")).toBeTruthy();
    expect(within(panel).getByText("ci-bot")).toBeTruthy();
    // The secret is on screen once, and the source's list was asked to refresh.
    expect(within(panel).getByText(SECRET)).toBeTruthy();
  });

  it("renders no extra rows for the default source", async () => {
    const d = await openCreate(fakeSource());
    submitCreate(d);

    const panel = await screen.findByRole("dialog", { name: "Token created" });
    expect(within(panel).queryByText("Service account")).toBeNull();
    expect(within(panel).getByText("Name")).toBeTruthy();
  });

  it("takes the option descriptions and the environment helper from the source's copy", async () => {
    const d = await openCreate(
      fakeSource({
        copy: {
          readDescription: "Read-only copy.",
          writeDescription: "Write copy.",
          envAll: "Every environment ci-bot can see.",
          passwordLabel: "Your admin password",
          passwordHelpCreate: "Enter your own password.",
        },
      }),
    );

    expect(within(d).getByText("Read-only copy.")).toBeTruthy();
    expect(within(d).getByText("Write copy.")).toBeTruthy();
    expect(within(d).getByText("Every environment ci-bot can see.")).toBeTruthy();

    fireEvent.click(within(d).getByRole("radio", { name: /Read and write/ }));
    expect(await within(d).findByLabelText("Your admin password")).toBeTruthy();
    expect(within(d).getByText("Enter your own password.")).toBeTruthy();
  });

  it("keeps the Phase 40/41 strings when the source gives no copy", async () => {
    const d = await openCreate(fakeSource());

    expect(within(d).getByText(/It can view what you can view/)).toBeTruthy();
    expect(
      within(d).getByText(
        "It can use every environment you can see, including environments added later.",
      ),
    ).toBeTruthy();
  });

  it("shows the account-disabled copy and tells the caller once", async () => {
    const d = await openCreate(
      fakeSource({
        create: async () => ({ kind: "accountDisabled" }),
        copy: { accountDisabled: "ci-bot is disabled. Enable it first." },
      }),
    );
    submitCreate(d);

    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toContain("ci-bot is disabled. Enable it first.");
    expect(disabledCalls).toBe(1);
  });

  it("shows the account-gone copy and does not call the disabled callback", async () => {
    const d = await openCreate(
      fakeSource({
        create: async () => ({ kind: "accountGone" }),
        copy: { accountGone: "ci-bot no longer exists." },
      }),
    );
    submitCreate(d);

    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toContain("ci-bot no longer exists.");
    expect(disabledCalls).toBe(0);
  });

  it("lists the environments from source.environmentsQuery in the checklist", async () => {
    const d = await openCreate(fakeSource());
    await chooseEnvScope(d, "Chosen environments");

    expect(await within(d).findByRole("checkbox", { name: "Production" })).toBeTruthy();
    expect(within(d).getByRole("checkbox", { name: "Staging" })).toBeTruthy();

    fireEvent.click(within(d).getByRole("checkbox", { name: "Staging" }));
    submitCreate(d);
    await screen.findByRole("dialog", { name: "Token created" });
    expect(creates[0]?.envScope).toBe("listed");
    expect(creates[0]?.envIds).toEqual(["e2"]);
  });

  it("takes the checklist load-failure text from the source's copy", async () => {
    const d = await openCreate(
      fakeSource({
        environmentsQuery: {
          queryKey: ["environments", "failing"],
          queryFn: async () => {
            throw new Error("nope");
          },
          retry: false,
        },
        copy: { envLoadFailed: "Couldn't load ci-bot's environments." },
      }),
    );
    await chooseEnvScope(d, "Chosen environments");

    expect(await within(d).findByText("Couldn't load ci-bot's environments.")).toBeTruthy();
  });
});

// openRotate renders the dialog on a source and opens the rotate view of the one token.
async function openRotate(source: TokenSource) {
  renderDialog(source);
  const list = await screen.findByRole("dialog");
  await within(list).findByText("Pipeline");
  fireEvent.click(within(list).getByRole("button", { name: "Rotate, Pipeline" }));
  return screen.findByRole("dialog", { name: "Rotate Pipeline" });
}

const submitRotate = (d: HTMLElement) =>
  fireEvent.click(within(d).getByRole("button", { name: "Rotate token" }));

describe("rotate through a TokenSource", () => {
  it("calls source.rotate with the token's ID and shows the new secret once", async () => {
    const d = await openRotate(fakeSource());
    submitRotate(d);

    const panel = await screen.findByRole("dialog", { name: "Token rotated" });
    expect(rotates).toHaveLength(1);
    expect(rotates[0]?.id).toBe("a".repeat(32));
    expect(rotates[0]?.body.stopPrevious).toBe(false);
    expect(within(panel).getByText(SECRET)).toBeTruthy();
  });

  it("shows the account-disabled copy and tells the caller once", async () => {
    const d = await openRotate(
      fakeSource({
        rotate: async () => ({ kind: "accountDisabled" }),
        copy: { accountDisabled: "ci-bot is disabled. Enable it first." },
      }),
    );
    submitRotate(d);

    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toContain("ci-bot is disabled. Enable it first.");
    expect(disabledCalls).toBe(1);
  });

  it("shows the account-gone copy", async () => {
    const d = await openRotate(
      fakeSource({
        rotate: async () => ({ kind: "accountGone" }),
        copy: { accountGone: "ci-bot no longer exists." },
      }),
    );
    submitRotate(d);

    const alert = await within(d).findByRole("alert");
    expect(alert.textContent).toContain("ci-bot no longer exists.");
    expect(disabledCalls).toBe(0);
  });

  it("takes the password label and helper from the source's copy for a write token", async () => {
    tokens = [token({ mode: "write" })];
    const d = await openRotate(
      fakeSource({
        copy: { passwordLabel: "Your admin password", passwordHelpRotate: "Your own password." },
      }),
    );

    expect(within(d).getByLabelText("Your admin password")).toBeTruthy();
    expect(within(d).getByText("Your own password.")).toBeTruthy();
  });

  it("keeps the Phase 41 password strings when the source gives no copy", async () => {
    tokens = [token({ mode: "write" })];
    const d = await openRotate(fakeSource());

    expect(within(d).getByLabelText("Current password")).toBeTruthy();
    expect(
      within(d).getByText("Enter your password again. The new secret can make changes."),
    ).toBeTruthy();
  });
});
