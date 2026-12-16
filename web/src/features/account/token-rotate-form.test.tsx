// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, type Mock, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import type { TokenInfo } from "@/api/tokens";
import { type RotatedToken, TokenRotateForm } from "@/features/account/token-rotate-form";
import "@/i18n";

// An obviously fake 53-character secret: tpu_ and 49 more characters.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
const PASSWORD = "correct horse battery staple";
const NOW = new Date(2026, 11, 15, 10, 0, 0);
const DAY_MS = 24 * 60 * 60 * 1000;
const ID = "t".repeat(32);

function token(over: Partial<TokenInfo> = {}): TokenInfo {
  return {
    id: ID,
    name: "Homepage",
    hint: "tpu_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: NOW.toISOString(),
    expired: false,
    ...over,
  };
}

// What the next rotate is answered with.
let answer: () => Response | Promise<Response>;
let posts: Array<{ path: string; body: Record<string, unknown> }>;

const problem = (status: number, type: string, detail = "", fields: unknown[] = []) =>
  Response.json({ status, type, title: type, detail, errors: fields }, { status });

function ok(previousUntil?: string, over: Partial<TokenInfo> = {}): Response {
  return Response.json({
    token: token(over),
    secret: SECRET,
    ...(previousUntil ? { previousUntil } : {}),
  });
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW);
  posts = [];
  answer = () => ok(new Date(NOW.getTime() + 3600_000).toISOString());
  setCsrfToken("csrf-1");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (req.method === "POST" && path === `/api/me/tokens/${ID}/rotate`) {
        posts.push({ path, body: (await req.json()) as Record<string, unknown> });
        return answer();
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

interface Handlers {
  onRotated: Mock<(rotated: RotatedToken) => void>;
  onDiscard: Mock<() => void>;
  onRefetch: Mock<() => void>;
  onPendingChange: Mock<(pending: boolean) => void>;
}

function renderForm(t: TokenInfo = token(), writesEnabled = true): Handlers {
  const handlers: Handlers = {
    onRotated: vi.fn<(rotated: RotatedToken) => void>(),
    onDiscard: vi.fn<() => void>(),
    onRefetch: vi.fn<() => void>(),
    onPendingChange: vi.fn<(pending: boolean) => void>(),
  };
  render(
    <QueryClientProvider client={queryClient}>
      <TokenRotateForm token={t} writesEnabled={writesEnabled} {...handlers} />
    </QueryClientProvider>,
  );
  return handlers;
}

const submitButton = () =>
  screen.getByRole("button", { name: /^(Rotate token|Rotating…)$/ }) as HTMLButtonElement;

describe("rotate a read token (the tracer)", () => {
  it("sends the default rotation and hands back the new secret and previousUntil", async () => {
    const h = renderForm();
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalledTimes(1));

    expect(posts).toHaveLength(1);
    expect(posts[0]?.body).toEqual({
      expiresAt: new Date(NOW.getTime() + 90 * DAY_MS).toISOString(),
      stopPrevious: false,
    });
    expect(h.onRotated).toHaveBeenCalledWith({
      token: expect.objectContaining({ id: ID }),
      secret: SECRET,
      previousUntil: new Date(NOW.getTime() + 3600_000).toISOString(),
    });
    // A read token never asks for the password.
    expect(screen.queryByLabelText("Current password")).toBeNull();
    expect(within(document.body).queryByText(SECRET)).toBeNull();
  });
});
