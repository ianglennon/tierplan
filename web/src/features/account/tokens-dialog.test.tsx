// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { UserMenu } from "@/components/user-menu";
import "@/i18n";

function token(over: Record<string, unknown> = {}) {
  return {
    id: "t".repeat(32),
    name: "Homepage",
    hint: "tpu_…k2JK",
    mode: "read",
    envScope: "all",
    createdAt: new Date().toISOString(),
    expired: false,
    ...over,
  };
}

let tokens: Array<Record<string, unknown>>;
let enabled: boolean;

beforeEach(() => {
  tokens = [token()];
  enabled = true;
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me/tokens" && req.method === "GET") {
        return Response.json({ apiTokensEnabled: enabled, tokens });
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

function renderMenu() {
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <UserMenu username="ada" instanceAdmin={false} />
        <Toaster />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

describe("the API tokens dialog from the user menu (D-17)", () => {
  it("menu opens the dialog and lists my token", async () => {
    renderMenu();
    fireEvent.keyDown(screen.getByRole("button", { name: "User menu" }), { key: "Enter" });
    const items = (await screen.findAllByRole("menuitem")).map((i) => i.textContent);
    // Between Sessions and Change password.
    expect(items.indexOf("API tokens")).toBe(items.indexOf("Sessions") + 1);
    expect(items.indexOf("Change password")).toBe(items.indexOf("API tokens") + 1);

    fireEvent.click(screen.getByRole("menuitem", { name: "API tokens" }));

    const d = await screen.findByRole("dialog", { name: "API tokens" });
    expect(await within(d).findByText("Homepage")).toBeTruthy();
    expect(within(d).getByText("tpu_…k2JK")).toBeTruthy();
    expect(within(d).getByText("Read-only")).toBeTruthy();
    await waitFor(() => expect(within(d).getByText("Never used")).toBeTruthy());
  });
});
