// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, type Mock, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import type { TokenInfo } from "@/api/tokens";
import { type RotatedToken, TokenRotateForm } from "@/features/account/token-rotate-form";
import { formatClock } from "@/lib/format";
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

function renderForm(
  t: TokenInfo = token(),
  writesEnabled = true,
  overlapSeconds?: number,
): Handlers {
  const handlers: Handlers = {
    onRotated: vi.fn<(rotated: RotatedToken) => void>(),
    onDiscard: vi.fn<() => void>(),
    onRefetch: vi.fn<() => void>(),
    onPendingChange: vi.fn<(pending: boolean) => void>(),
  };
  render(
    <QueryClientProvider client={queryClient}>
      <TokenRotateForm
        token={t}
        writesEnabled={writesEnabled}
        {...(overlapSeconds !== undefined ? { overlapSeconds } : {})}
        {...handlers}
      />
    </QueryClientProvider>,
  );
  return handlers;
}

const passwordInput = () => screen.getByLabelText("Current password") as HTMLInputElement;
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

describe("the expiry is always sent", () => {
  it("sends an explicit null for Never, never leaves the field out", async () => {
    const h = renderForm();
    fireEvent.keyDown(screen.getByRole("combobox", { name: "Expires" }), { key: "Enter" });
    const options = await screen.findAllByRole("option");
    fireEvent.click(options.find((o) => o.textContent === "Never") as HTMLElement);
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalledTimes(1));

    expect(posts).toHaveLength(1);
    const body = posts[0]?.body ?? {};
    expect("expiresAt" in body).toBe(true);
    expect(body.expiresAt).toBeNull();
  });
});

const radio = (name: string | RegExp) => screen.getByRole("radio", { name }) as HTMLButtonElement;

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

const write = (over: Partial<TokenInfo> = {}) => token({ mode: "write", ...over });

describe("what the form shows", () => {
  it("shows Name, Access and Environments as text, with no input for them", () => {
    renderForm(
      token({
        mode: "write",
        envScope: "listed",
        envs: [
          { id: "a", name: "Alpha", reachable: true },
          { id: "b", name: "Bravo", reachable: true },
        ],
      }),
    );
    const dl = document.querySelector("dl") as HTMLElement;
    expect(within(dl).getByText("Homepage")).toBeTruthy();
    expect(within(dl).getByText("Read and write")).toBeTruthy();
    expect(within(dl).getByText("Alpha, Bravo")).toBeTruthy();
    expect(dl.querySelector("input, select, button, textarea")).toBeNull();
    expect(screen.queryByLabelText("Name")).toBeNull();
  });

  it("focuses the Expires trigger on mount", () => {
    renderForm();
    expect(document.activeElement).toBe(screen.getByRole("combobox", { name: "Expires" }));
    expect(screen.getByRole("combobox", { name: "Expires" }).textContent).toContain("90 days");
  });

  it("keeps the old secret working for 1 hour by default", () => {
    renderForm();
    expect(radio("Keep the old secret working for 1 hour").getAttribute("aria-checked")).toBe(
      "true",
    );
    expect(radio("Stop the old secret now").getAttribute("aria-checked")).toBe("false");
  });
});

describe("stop now", () => {
  it("sends stopPrevious true with no confirmation", async () => {
    const h = renderForm();
    fireEvent.click(radio("Stop the old secret now"));
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalled());
    expect(posts[0]?.body.stopPrevious).toBe(true);
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });
});

describe("a read-and-write token (UC-41-22)", () => {
  it("asks for the password, shows its field error and sends nothing when it is empty", async () => {
    const h = renderForm(write());
    expect(
      screen.getByText("Enter your password again. The new secret can make changes."),
    ).toBeTruthy();
    fireEvent.click(submitButton());
    expect(await screen.findByText("Enter your current password.")).toBeTruthy();
    expect(posts).toHaveLength(0);
    expect(h.onRotated).not.toHaveBeenCalled();
  });

  it("sends the password with the rotation and clears it", async () => {
    const h = renderForm(write());
    fireEvent.change(passwordInput(), { target: { value: PASSWORD } });
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalled());
    expect(posts[0]?.body.currentPassword).toBe(PASSWORD);
    expect(passwordInput().value).toBe("");
  });

  it("refuses without a request while write tokens are off", async () => {
    const h = renderForm(write(), false);
    fireEvent.change(passwordInput(), { target: { value: PASSWORD } });
    fireEvent.click(submitButton());
    expect(
      await screen.findByText(
        "Write tokens are turned off, so a token that can write can't be rotated now.",
      ),
    ).toBeTruthy();
    expect(posts).toHaveLength(0);
    expect(h.onRotated).not.toHaveBeenCalled();
  });

  it("shows no password field for a read token", () => {
    renderForm();
    expect(screen.queryByLabelText("Current password")).toBeNull();
  });
});

describe("while rotating (UC-41-23)", () => {
  it("disables the fieldset, shows Rotating…, reports pending and ignores a second submit", async () => {
    let release: (r: Response) => void = () => {};
    answer = () => new Promise<Response>((resolve) => (release = resolve));
    const h = renderForm();
    fireEvent.click(submitButton());
    await waitFor(() => expect(submitButton().textContent).toContain("Rotating…"));
    expect(h.onPendingChange).toHaveBeenLastCalledWith(true);
    expect((document.querySelector("fieldset") as HTMLFieldSetElement).disabled).toBe(true);
    fireEvent.submit(document.querySelector("form") as HTMLFormElement);
    fireEvent.click(submitButton());
    expect(posts).toHaveLength(1);
    expect(
      (screen.getByRole("button", { name: "Discard draft" }) as HTMLButtonElement).disabled,
    ).toBe(true);

    release(ok());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalledTimes(1));
    expect(h.onPendingChange).toHaveBeenLastCalledWith(false);
    expect(posts).toHaveLength(1);
  });
});

describe("the answers (UC-41-24)", () => {
  it.each([
    ["404", () => problem(404, "not_found"), "That token is gone. It may have been revoked.", true],
    [
      "409 api_writes_disabled",
      () => problem(409, "api_writes_disabled"),
      "Write tokens are turned off, so a token that can write can't be rotated now.",
      true,
    ],
    [
      "409 api_tokens_disabled",
      () => problem(409, "api_tokens_disabled"),
      "API tokens are turned off, so a token can't be rotated now.",
      true,
    ],
    [
      "409 token_name_taken",
      () => problem(409, "token_name_taken"),
      "Another token already has this name. Revoke one of them, then try again.",
      true,
    ],
    [
      "409 token_limit",
      () => problem(409, "token_limit", "You have 50 tokens. Revoke one."),
      "You have 50 tokens. Revoke one you no longer use, then try again.",
      false,
    ],
    [
      "429",
      () => problem(429, "rate_limited"),
      "Too many attempts. Wait a minute and try again.",
      false,
    ],
    [
      "500",
      () => problem(500, "internal"),
      "Couldn't rotate that token. Try again, and check the TierPlan logs if it keeps happening.",
      false,
    ],
    [
      "422 other",
      () => problem(422, "validation", "", [{ location: "body.expiresAt", message: "bad" }]),
      "Couldn't rotate that token. Try again, and check the TierPlan logs if it keeps happening.",
      false,
    ],
  ])(
    "%s shows its copy and refetches only when the list is stale",
    async (_n, make, copy, refetch) => {
      answer = make;
      const h = renderForm();
      fireEvent.click(submitButton());
      expect(await screen.findByText(copy)).toBeTruthy();
      expect(h.onRotated).not.toHaveBeenCalled();
      expect(h.onRefetch).toHaveBeenCalledTimes(refetch ? 1 : 0);
      expect(h.onPendingChange).toHaveBeenLastCalledWith(false);
    },
  );

  it("a wrong password shows the field error, focuses it and clears it", async () => {
    answer = () =>
      problem(422, "validation", "", [
        { location: "body.currentPassword", message: "current_password_incorrect" },
      ]);
    const h = renderForm(write());
    fireEvent.change(passwordInput(), { target: { value: PASSWORD } });
    fireEvent.click(submitButton());
    expect(await screen.findByText("Your current password is incorrect.")).toBeTruthy();
    expect(passwordInput().value).toBe("");
    await waitFor(() => expect(document.activeElement).toBe(passwordInput()));
    expect(h.onRotated).not.toHaveBeenCalled();
    expect(everythingHeld()).not.toContain(PASSWORD);
  });

  it("a rate limit clears the password", async () => {
    answer = () => problem(429, "rate_limited");
    renderForm(write());
    fireEvent.change(passwordInput(), { target: { value: PASSWORD } });
    fireEvent.click(submitButton());
    await screen.findByRole("alert");
    expect(passwordInput().value).toBe("");
  });

  it("says the server is unreachable when the request fails", async () => {
    answer = () => {
      throw new TypeError("network down");
    };
    renderForm();
    fireEvent.click(submitButton());
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(submitButton().disabled).toBe(false);
  });
});

describe("an expired token or one about to expire (UC-41-25)", () => {
  it("replaces the choice with one sentence and asks for no overlap", async () => {
    const h = renderForm(
      token({ expired: true, expiresAt: new Date(NOW.getTime() - DAY_MS).toISOString() }),
    );
    expect(
      screen.getByText("This token has expired, so the old secret won't work after you rotate it."),
    ).toBeTruthy();
    expect(screen.queryByRole("radio")).toBeNull();
    expect(screen.queryByRole("radiogroup")).toBeNull();
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalled());
    expect(posts[0]?.body).toEqual({
      expiresAt: new Date(NOW.getTime() + 90 * DAY_MS).toISOString(),
      stopPrevious: true,
    });
  });

  it("ends the first option at the old expiry when it comes within the hour", () => {
    const expiresAt = new Date(NOW.getTime() + 20 * 60_000).toISOString();
    renderForm(token({ expiresAt }));
    expect(
      radio(`Keep the old secret working until ${formatClock(expiresAt)}`).getAttribute(
        "aria-checked",
      ),
    ).toBe("true");
    expect(
      screen.getByText("That is when the token expires, so the old secret can't work any longer."),
    ).toBeTruthy();
    expect(screen.queryByText("Keep the old secret working for 1 hour")).toBeNull();
  });

  it("takes the overlap length from the server, not from a constant of its own", () => {
    // A 30 minute overlap and an expiry in 45 minutes: the expiry is not inside the overlap, so
    // the first option does not end at the expiry. The same expiry is inside a 2 hour overlap.
    const expiresAt = new Date(NOW.getTime() + 45 * 60_000).toISOString();
    renderForm(token({ expiresAt }), true, 30 * 60);
    expect(screen.queryByText(/Keep the old secret working until/)).toBeNull();
    expect(screen.getByRole("radio", { name: /^Keep the old secret working/ })).toBeTruthy();
    cleanup();
    renderForm(token({ expiresAt }), true, 2 * 3600);
    expect(
      radio(`Keep the old secret working until ${formatClock(expiresAt)}`).getAttribute(
        "aria-checked",
      ),
    ).toBe("true");
  });

  it("falls back to 1 hour until the list has loaded", () => {
    const expiresAt = new Date(NOW.getTime() + 45 * 60_000).toISOString();
    renderForm(token({ expiresAt }));
    expect(
      radio(`Keep the old secret working until ${formatClock(expiresAt)}`).getAttribute(
        "aria-checked",
      ),
    ).toBe("true");
  });

  it("keeps the 1 hour wording when the expiry is further off", () => {
    renderForm(token({ expiresAt: new Date(NOW.getTime() + 2 * 3600_000).toISOString() }));
    expect(radio("Keep the old secret working for 1 hour")).toBeTruthy();
  });
});

describe("Discard draft", () => {
  it("calls onDiscard without a request", () => {
    const h = renderForm();
    fireEvent.click(screen.getByRole("button", { name: "Discard draft" }));
    expect(h.onDiscard).toHaveBeenCalledTimes(1);
    expect(posts).toHaveLength(0);
  });
});

describe("storage (T-41-57)", () => {
  it("holds neither the secret nor the password after success, and logs neither", async () => {
    const spies = (["log", "error", "warn", "info", "debug"] as const).map((m) =>
      vi.spyOn(console, m).mockImplementation(() => {}),
    );
    const h = renderForm(write());
    fireEvent.change(passwordInput(), { target: { value: PASSWORD } });
    fireEvent.click(submitButton());
    await waitFor(() => expect(h.onRotated).toHaveBeenCalled());

    const held = everythingHeld();
    expect(held).not.toContain(SECRET);
    expect(held).not.toContain(PASSWORD);
    expect(
      queryClient
        .getMutationCache()
        .getAll()
        .every((m) => m.state.status === "idle"),
    ).toBe(true);
    for (const spy of spies) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(SECRET);
        expect(JSON.stringify(call)).not.toContain(PASSWORD);
      }
    }
  });

  it("clears the typed password when the form unmounts", () => {
    renderForm(write());
    const input = passwordInput();
    fireEvent.change(input, { target: { value: PASSWORD } });
    cleanup();
    expect(everythingHeld()).not.toContain(PASSWORD);
  });
});
