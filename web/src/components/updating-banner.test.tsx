// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, setCsrfToken } from "@/api/client";
import { Toaster } from "@/components/ui/sonner";
import {
  ASK_EVERY_MS,
  hideUpdatingBanner,
  SILENT_AFTER_MS,
  UpdatingBanner,
} from "@/components/updating-banner";
import "@/i18n";
import common from "@/i18n/en/common.json";
import { useT } from "@/i18n/use-t";
import { toastError, toastErrorWithAction } from "@/lib/toast";
import { resetUpdatingForTests } from "@/lib/updating";
import { waitUnderFakeClock } from "@/test-settle";

const PAUSED = "TierPlan is being updated, changes are paused.";
const SILENT = "TierPlan isn't answering.";
const TOAST = "Changes are paused while TierPlan is updated. This change was refused.";
// What a general failure reads as while changes are paused: it may be of an earlier request.
const FAILURE = "TierPlan is being updated, so changes are paused.";
const OVER = "Changes are no longer paused.";
const GENERAL = "Something went wrong. Try again.";

let server: { version: string; held: boolean; down: boolean };
let versionReads: number;
let client: QueryClient;

function answer(req: Request): Response {
  if (server.down) throw new TypeError("Failed to fetch");
  const headers: Record<string, string> = server.held ? { "X-TierPlan-Updating": "1" } : {};
  if (new URL(req.url).pathname === "/api/version") {
    versionReads += 1;
    return Response.json(
      {
        version: server.version,
        display: `${server.version} (abc1234)`,
        commit: "abc1234",
        sourceTreeUrl: "https://example.test/tree",
        sourceUrl: "https://example.test",
      },
      { headers },
    );
  }
  if (server.held && req.method !== "GET") {
    return Response.json(
      { type: "updating", title: "Service Unavailable", status: 503 },
      { status: 503, headers },
    );
  }
  return Response.json({}, { headers });
}

// A form that draws its failure inside itself, as many do.
function Form() {
  const t = useT();
  return <p data-testid="form">{t("common.mutationFailed")}</p>;
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["setTimeout", "setInterval", "clearTimeout", "clearInterval"] });
  resetUpdatingForTests();
  setCsrfToken(null);
  server = { version: "v0.5.0", held: false, down: false };
  versionReads = 0;
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => answer(req)),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  client.clear();
});

const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
const region = () => screen.getByTestId("updating-banner");
const toasts = () => [...document.querySelectorAll("[data-sonner-toast]")];

async function open() {
  render(
    <QueryClientProvider client={client}>
      <input aria-label="Draft" />
      <UpdatingBanner />
      <Form />
      <Toaster />
    </QueryClientProvider>,
  );
  await waitUnderFakeClock(() => expect(versionReads).toBe(1));
  await waitUnderFakeClock(() => expect(client.isFetching()).toBe(0));
}

// The words a caller passes for a general failure, as it takes them.
function general(): string {
  const { result, unmount } = renderHook(() => useT());
  const words = result.current("common.mutationFailed");
  unmount();
  return words;
}

// A change that is refused, and the caller that then reports its own general failure.
async function refusedChange() {
  await act(async () => {
    const { response } = await api.POST("/api/auth/logout");
    expect(response.status).toBe(503);
  });
  // Taken outside act, which would leave the hook unrendered.
  const words = general();
  act(() => toastError(words));
  await advance(50);
}

const toastTexts = () => toasts().map((toast) => toast.textContent);

// A read that any page makes; while held it carries the header.
async function read() {
  await act(async () => {
    await api.GET("/api/me");
  });
}

async function over() {
  server.held = false;
  server.down = false;
  await advance(ASK_EVERY_MS);
  await waitUnderFakeClock(() => expect(region().textContent).not.toContain(PAUSED));
}

describe("the banner", () => {
  it("draws nothing before an answer says TierPlan is being updated, and reads nothing with time", async () => {
    await open();
    expect(region().getAttribute("role")).toBe("status");
    expect(region().textContent).toBe("");
    await advance(10 * ASK_EVERY_MS);
    expect(versionReads).toBe(1);
  });

  it("says that changes are paused on the first such answer, and takes no focus", async () => {
    await open();
    const draft = screen.getByRole("textbox", { name: "Draft" });
    draft.focus();
    const before = region();
    server.held = true;
    await read();
    expect(region()).toBe(before);
    expect(region().textContent).toBe(PAUSED);
    expect(region().className).toContain("sticky top-0 z-40");
    expect(within(region()).queryByRole("button")).toBeNull();
    expect(document.activeElement).toBe(draft);
    // The fixed sidebar is told how much of the top is taken, and no longer once nothing is.
    const taken = () => document.documentElement.style.getPropertyValue("--top-banner");
    expect(taken()).toBe("0px");
    await over();
    expect(taken()).toBe("");
  });

  it("asks for the version every 5 seconds only while it is shown", async () => {
    await open();
    server.held = true;
    await read();
    await advance(ASK_EVERY_MS - 1);
    expect(versionReads).toBe(1);
    await advance(1);
    await waitUnderFakeClock(() => expect(versionReads).toBe(2));
    await advance(ASK_EVERY_MS);
    await waitUnderFakeClock(() => expect(versionReads).toBe(3));
    await over();
    await advance(ASK_EVERY_MS);
    const settled = versionReads;
    await advance(10 * ASK_EVERY_MS);
    expect(versionReads).toBe(settled);
  });

  it("adds that TierPlan isn't answering, with the guide, after 5 minutes without an answer", async () => {
    await open();
    server.held = true;
    await read();
    // Answers, however long it takes, are not silence.
    await advance(2 * SILENT_AFTER_MS);
    expect(region().textContent).toBe(PAUSED);
    server.down = true;
    await advance(SILENT_AFTER_MS - 2 * ASK_EVERY_MS);
    expect(region().textContent).toBe(PAUSED);
    await advance(3 * ASK_EVERY_MS);
    expect(region().textContent).toContain(PAUSED);
    expect(region().textContent).toContain(SILENT);
    const guide = within(region()).getByRole("link", {
      name: "What to do if an update doesn't finish",
    });
    expect(guide.getAttribute("href")).toBe(
      "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md#if-a-one-click-update-does-not-finish",
    );
    expect(guide.getAttribute("target")).toBe("_blank");
    expect(guide.getAttribute("rel")).toBe("noopener noreferrer");
    // It answers again: the sentence goes, and the pause stays.
    server.down = false;
    await advance(ASK_EVERY_MS);
    await waitUnderFakeClock(() => expect(region().textContent).toBe(PAUSED));
  });

  it("goes when the pause is over, reads everything again and says so to a screen reader", async () => {
    await open();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    server.held = true;
    await read();
    expect(invalidate).not.toHaveBeenCalled();
    await over();
    expect(region().textContent).toBe(OVER);
    expect(within(region()).getByText(OVER).className).toBe("sr-only");
    expect(region().className).not.toContain("sticky");
    expect(invalidate).toHaveBeenCalledTimes(1);
    expect(invalidate).toHaveBeenCalledWith();
  });

  it("offers a reload when TierPlan now runs another version, and never reloads by itself", async () => {
    const reload = vi.fn();
    vi.stubGlobal("location", {
      href: window.location.href,
      origin: window.location.origin,
      pathname: "/",
      search: "",
      reload,
    });
    await open();
    server.held = true;
    await read();
    server.version = "v0.6.0";
    await over();
    expect(region().textContent).toContain(
      "TierPlan is now running v0.6.0. Reload this page to match it.",
    );
    const button = within(region()).getByRole("button", { name: "Reload page" });
    expect(button.className).toContain("max-md:h-11");
    await advance(SILENT_AFTER_MS);
    expect(reload).not.toHaveBeenCalled();
    fireEvent.click(button);
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("is kept hidden while the waiting screen asks for it, and comes back after", async () => {
    await open();
    let show: () => void = () => {};
    act(() => {
      show = hideUpdatingBanner();
    });
    server.held = true;
    await read();
    await advance(3 * ASK_EVERY_MS);
    expect(region().textContent).toBe("");
    expect(versionReads).toBe(1);
    act(() => show());
    expect(region().textContent).toBe(PAUSED);
    await advance(ASK_EVERY_MS);
    await waitUnderFakeClock(() => expect(versionReads).toBe(2));
  });
});

describe("a refused change", () => {
  it("gives one toast, although the caller reports its own general failure", async () => {
    await open();
    server.held = true;
    await refusedChange();
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(1));
    expect(toastTexts()).toEqual([FAILURE]);
    expect(screen.queryByText(GENERAL)).toBeNull();
  });

  it("leaves one toast after five refusals, and comes again after it has gone", async () => {
    await open();
    server.held = true;
    for (let i = 0; i < 5; i += 1) await refusedChange();
    await advance(1000);
    expect(toastTexts()).toEqual([FAILURE]);
    await advance(20_000);
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(0));
    await refusedChange();
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(1));
  });

  it("says that the change was refused when the caller says nothing", async () => {
    await open();
    server.held = true;
    await act(async () => {
      await api.POST("/api/auth/logout");
    });
    await advance(50);
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(1));
    expect(toastTexts()).toEqual([TOAST]);
  });

  // D-CR-01: a bulk that the pause cut short, or a job that ended beside it, has something to tell.
  it("keeps a report with its button beside the toast of the refusal", async () => {
    const details = vi.fn();
    await open();
    server.held = true;
    await act(async () => {
      await api.POST("/api/auth/logout");
    });
    act(() => toastErrorWithAction("Deleted 20, 20 failed", "Details", details));
    await advance(50);
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(2));
    expect(screen.getByText("Deleted 20, 20 failed")).toBeTruthy();
    expect(screen.getByText(TOAST)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Details" }));
    expect(details).toHaveBeenCalledTimes(1);
  });

  it("keeps a report without a button, and a failure that names what failed", async () => {
    await open();
    server.held = true;
    await read();
    act(() => toastError("Deleted 2, 1 failed"));
    act(() => toastError("Deploy of shop failed"));
    await advance(50);
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(2));
    expect(screen.getByText("Deleted 2, 1 failed")).toBeTruthy();
    expect(screen.getByText("Deploy of shop failed")).toBeTruthy();
    expect(screen.queryByText(TOAST)).toBeNull();
  });

  it("does not say that a change was refused of a failure that no refusal gave", async () => {
    await open();
    server.held = true;
    await read();
    const words = general();
    act(() => toastError(words));
    await advance(50);
    await waitUnderFakeClock(() => expect(toasts()).toHaveLength(1));
    expect(toastTexts()).toEqual([FAILURE]);
  });

  it("claims in no sentence of the pause that nothing was saved", () => {
    const sentences = Object.values(common.common.updating);
    expect(sentences.length).toBeGreaterThan(5);
    for (const sentence of sentences) expect(sentence).not.toMatch(/nothing was saved/i);
  });

  it("reads as the paused sentence where a form draws the general failure, and only while paused", async () => {
    await open();
    const form = () => screen.getByTestId("form").textContent;
    expect(form()).toBe(GENERAL);
    server.held = true;
    await read();
    expect(form()).toBe(FAILURE);
    await over();
    expect(form()).toBe(GENERAL);
  });
});
