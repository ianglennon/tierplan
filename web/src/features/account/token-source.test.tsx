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
