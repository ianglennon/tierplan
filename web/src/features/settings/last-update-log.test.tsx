// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { LastUpdateLog } from "@/features/settings/last-update-log";
import { meQueryOptions } from "@/hooks/use-me";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The log of the version that failed, in Last update on Settings > About (SELF-09; D-41; T-52-87; the
// UI spec's screen 6, "Log"). The sentences are the UI spec's, written out in full.

const { toastError } = vi.hoisted(() => ({ toastError: vi.fn() }));
vi.mock("@/lib/toast", async (original) => ({
  ...(await original<typeof import("@/lib/toast")>()),
  toastError,
}));

const ADMIN = makeMe({ instanceAdmin: true });
const READER = makeMe({
  instanceAdmin: true,
  permissions: { global: ["settings.read"], environments: {} },
});

const NOTE =
  "Kept until the next update starts. TierPlan hides the secrets it recognises, but read the lines before you share them.";
const NONE = "No log lines were kept.";
const ADMINS_ONLY = "Only instance admins can see the log.";
const CUT = "Only the last part of the log is shown.";
const LOAD_FAILED = "Couldn't load the log.";
const COPY_FAILED = "Copy failed. Select the text and copy it manually.";

let logAnswer: () => Response | Promise<Response>;
let calls: string[];

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });
const has = (text: string, truncated = false) => answer({ text, truncated });

function later() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give };
}

beforeEach(() => {
  calls = [];
  logAnswer = has("first line\nsecond line\n");
  toastError.mockClear();
  setCsrfToken("csrf");
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push(`${req.method} ${path}`);
      if (path === "/api/settings/self-update/log") return logAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  Reflect.deleteProperty(navigator, "clipboard");
  Reflect.deleteProperty(document, "execCommand");
  window.getSelection()?.removeAllRanges();
  queryClient.clear();
  setCsrfToken(null);
});

function stubClipboard(writeText: (text: string) => Promise<void>) {
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
}

function renderLog({ me = ADMIN, hasLog = true } = {}) {
  queryClient.setQueryData(meQueryOptions.queryKey, me);
  return render(
    <QueryClientProvider client={queryClient}>
      <LastUpdateLog updateId="up-1" to="v0.5.1" hasLog={hasLog} />
    </QueryClientProvider>,
  );
}

const reads = () => calls.filter((c) => c === "GET /api/settings/self-update/log").length;
const block = () => document.querySelector('[data-slot="update-log"]') as HTMLElement;
const heading = () =>
  screen.getByRole("heading", { level: 3, name: "Log of the version that failed" });
const trigger = () => screen.queryByRole("button", { name: /^(Show|Hide) the log$/ });
const region = () => screen.getByRole("region", { name: "Log of v0.5.1" });
const rows = () => Array.from(region().children, (row) => row.textContent);
const status = () => within(block()).getByRole("status").textContent;

async function open() {
  fireEvent.click(screen.getByRole("button", { name: "Show the log" }));
  return screen.findByRole("region", { name: "Log of v0.5.1" });
}

describe("LastUpdateLog", () => {
  it("is closed at first, and reads the log when it is first opened", async () => {
    renderLog();
    expect(heading()).toBeTruthy();
    expect(screen.getByText(NOTE)).toBeTruthy();
    expect(trigger()?.textContent).toBe("Show the log");
    expect(trigger()?.getAttribute("aria-expanded")).toBe("false");
    await act(() => settled(queryClient));
    expect(reads()).toBe(0);

    await open();
    expect(rows()).toEqual(["first line", "second line"]);
    expect(trigger()?.textContent).toBe("Hide the log");
    expect(trigger()?.getAttribute("aria-expanded")).toBe("true");
    expect(region().tabIndex).toBe(0);
    expect(screen.queryByText(CUT)).toBeNull();

    fireEvent.click(trigger() as HTMLElement);
    expect(screen.queryByRole("region")).toBeNull();
    await open();
    expect(rows()).toEqual(["first line", "second line"]);
    expect(reads()).toBe(1);
  });

  it("keeps nothing of the log once the page is left", async () => {
    const view = renderLog();
    await open();
    view.unmount();
    await waitFor(() =>
      expect(
        queryClient.getQueryCache().findAll({ queryKey: ["settings", "self-update"] }),
      ).toHaveLength(0),
    );
    renderLog();
    await open();
    expect(reads()).toBe(2);
  });

  it("says that the log is being read", async () => {
    const held = later();
    logAnswer = held.answer;
    renderLog();
    fireEvent.click(trigger() as HTMLElement);
    const busy = await waitFor(() => {
      const found = block().querySelector("[aria-busy='true']") as HTMLElement;
      expect(found).not.toBeNull();
      return found;
    });
    expect(within(busy).getByRole("status").textContent).toBe("Loading the log…");
    expect(busy.querySelectorAll("[data-slot=skeleton]")).toHaveLength(3);
    await act(async () => held.give(Response.json({ text: "one\n", truncated: false })));
    expect(await screen.findByRole("region", { name: "Log of v0.5.1" })).toBeTruthy();
    expect(block().querySelector("[aria-busy]")).toBeNull();
  });

  it("offers Try again when the log could not be read", async () => {
    logAnswer = answer({}, 500);
    renderLog();
    fireEvent.click(trigger() as HTMLElement);
    expect((await screen.findByRole("alert")).textContent).toContain(LOAD_FAILED);
    const held = later();
    logAnswer = held.answer;
    const retry = screen.getByRole("button", { name: "Try again" });
    retry.focus();
    fireEvent.click(retry);
    await waitFor(() => expect(retry.getAttribute("aria-disabled")).toBe("true"));
    expect(document.activeElement).toBe(retry);
    fireEvent.click(retry);
    expect(reads()).toBe(2);
    await act(async () => held.give(Response.json({ text: "one\n", truncated: false })));
    expect(await screen.findByRole("region", { name: "Log of v0.5.1" })).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("says that only the last part is shown of a log that was cut off", async () => {
    logAnswer = has("one\n", true);
    renderLog();
    await open();
    const cut = screen.getByText(CUT);
    expect(cut.compareDocumentPosition(region()) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("stands in place of the trigger when no lines were kept, and asks for none", async () => {
    renderLog({ hasLog: false });
    expect(screen.getByText(NONE)).toBeTruthy();
    expect(trigger()).toBeNull();
    await act(() => settled(queryClient));
    expect(reads()).toBe(0);
  });

  it.each([
    ["the log is gone since the page was read", answer({ type: "log_not_found" }, 404)],
    ["the log is empty", has("")],
  ])("says that no lines were kept when %s, and keeps the focus", async (_name, given) => {
    logAnswer = given;
    renderLog();
    const button = trigger() as HTMLElement;
    button.focus();
    fireEvent.click(button);
    expect(await screen.findByText(NONE)).toBeTruthy();
    expect(trigger()).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByRole("region")).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it("is for instance admins only, and tells the others so without asking", async () => {
    renderLog({ me: READER });
    expect(heading()).toBeTruthy();
    expect(screen.getByText(ADMINS_ONLY)).toBeTruthy();
    expect(trigger()).toBeNull();
    expect(screen.queryByText(NOTE)).toBeNull();
    await act(() => settled(queryClient));
    expect(reads()).toBe(0);
  });

  it("takes colour codes and control characters out of the lines", async () => {
    logAnswer = has(
      [
        "\u001b[31;1mred\u001b[0m and \u001b[38;5;200mpink\u001b[0m",
        "\u001b[2K\rprogress",
        "a\u0000b\u0007c\rd\u007fe\u009bf\tg",
        "",
        "after a blank line",
        "",
      ].join("\n"),
    );
    renderLog();
    await open();
    expect(rows()).toEqual(["red and pink", "progress", "abcdef\tg", "", "after a blank line"]);
  });

  it("keeps markup and links as plain text", async () => {
    const lines = [
      "<b>bold</b> <img src=x onerror=alert(1)> <script>alert(2)</script>",
      '<a href="https://evil.example/">https://evil.example/</a>',
      "\u001b]8;;https://evil.example/\u0007a link\u001b]8;;\u0007",
    ];
    logAnswer = has(`${lines.join("\n")}\n`);
    renderLog();
    await open();
    expect(rows()).toEqual([lines[0], lines[1], "a link"]);
    expect(region().querySelectorAll("a, b, img, script, span")).toHaveLength(0);
    expect(region().querySelectorAll("*")).toHaveLength(3);
  });

  it("wraps a long line and scrolls down inside itself", async () => {
    const long = "x".repeat(65535);
    logAnswer = has(`${long}\n`);
    renderLog();
    await open();
    expect(rows()).toEqual([long]);
    const row = region().firstElementChild as HTMLElement;
    expect(row.className).toContain("whitespace-pre-wrap");
    expect(row.className).toContain("wrap-anywhere");
    for (const name of ["max-h-96", "min-w-0", "overflow-y-auto"]) {
      expect(region().className).toContain(name);
    }
  });

  it("copies the whole text, and says so for 2 seconds", async () => {
    const writeText = vi.fn(async (_text: string) => {});
    stubClipboard(writeText);
    logAnswer = has("\u001b[32mgreen\u001b[0m\n\nlast\n", true);
    renderLog();
    await open();
    expect(status()).toBe("");
    vi.useFakeTimers();
    const tick = (ms = 0) =>
      act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
      });
    fireEvent.click(screen.getByRole("button", { name: "Copy log" }));
    await tick();
    expect(writeText.mock.calls).toEqual([["green\n\nlast\n"]]);
    expect(screen.getByRole("button", { name: "Copied" })).toBeTruthy();
    expect(status()).toBe("Log copied");
    await tick(1999);
    expect(screen.getByRole("button", { name: "Copied" })).toBeTruthy();
    await tick(1);
    expect(screen.getByRole("button", { name: "Copy log" })).toBeTruthy();
    expect(status()).toBe("");
    expect(toastError).not.toHaveBeenCalled();
  });

  it("selects the lines and says so when the copy fails", async () => {
    stubClipboard(async () => {
      throw new Error("not allowed");
    });
    Object.defineProperty(document, "execCommand", { configurable: true, value: () => false });
    renderLog();
    await open();
    fireEvent.click(screen.getByRole("button", { name: "Copy log" }));
    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
    expect(toastError.mock.calls[0]).toEqual([COPY_FAILED, { asIs: true }]);
    const selected = window.getSelection()?.getRangeAt(0);
    expect(selected?.startContainer).toBe(region());
    expect(selected?.toString()).toContain("second line");
    expect(screen.getByRole("button", { name: "Copy log" })).toBeTruthy();
    expect(status()).toBe("");
  });
});
