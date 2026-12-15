// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import type { APITokenSettings } from "@/api/tokens";
import { ApiTokensCard } from "@/features/settings/api-tokens-card";
import "@/i18n";
import { makeMe } from "@/test-me";

// The "API tokens" card on Settings > General (plan 40-14, D-11, D-17, AM-01).

const toastSuccess = vi.hoisted(() => vi.fn());
vi.mock("@/lib/toast", () => ({ toastSuccess, toastError: vi.fn() }));

interface Sent {
  method: string;
  path: string;
  body?: unknown;
}
let sent: Sent[];
let held: APITokenSettings;
let me: ReturnType<typeof makeMe>;
let getAnswer: () => Response | Promise<Response>;
let putAnswer: (body: { enabled: boolean }) => Response | Promise<Response>;

beforeEach(() => {
  sent = [];
  held = { enabled: false, storedEnabled: false, locked: false };
  me = makeMe({ instanceAdmin: true });
  getAnswer = () => Response.json(held);
  putAnswer = (body) => {
    held = { ...held, enabled: body.enabled, storedEnabled: body.enabled };
    return Response.json(held);
  };
  toastSuccess.mockClear();
  setCsrfToken(null);
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      const body =
        req.method === "PUT"
          ? await req
              .clone()
              .json()
              .catch(() => undefined)
          : undefined;
      sent.push({ method: req.method, path: url.pathname, body });
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/settings/api-tokens") {
        return req.method === "PUT" ? putAnswer(body as { enabled: boolean }) : getAnswer();
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  queryClient.clear();
});

function renderCard() {
  return render(
    <QueryClientProvider client={queryClient}>
      <ApiTokensCard />
    </QueryClientProvider>,
  );
}

const puts = () => sent.filter((s) => s.method === "PUT");

async function loaded() {
  const toggle = await screen.findByRole("switch", { name: "Allow API tokens" });
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(async () => {});
  return toggle;
}

const save = () => screen.getByRole("button", { name: "Save API token setting" });

describe("ApiTokensCard", () => {
  it("turns tokens on and saves", async () => {
    renderCard();
    const toggle = await loaded();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(document.getElementById("api-tokens")).not.toBeNull();

    fireEvent.click(toggle);
    expect(screen.getByText("Saving turns API tokens on.")).toBeTruthy();
    fireEvent.click(save());

    await waitFor(() => expect(puts()).toHaveLength(1));
    expect(puts()[0]?.body).toEqual({ enabled: true });
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith("API tokens turned on."));
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Allow API tokens" }).getAttribute("aria-checked"),
      ).toBe("true"),
    );
  });
});
