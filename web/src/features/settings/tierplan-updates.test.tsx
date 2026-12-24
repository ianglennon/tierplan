// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The "TierPlan updates" section of Settings > About (REL-04; D-01, D-22, D-25).

const toastError = vi.hoisted(() => vi.fn());
vi.mock("@/lib/toast", () => ({ toastError, toastInfo: vi.fn(), toastSuccess: vi.fn() }));

const ADMIN = makeMe({
  instanceAdmin: true,
  permissions: { global: ["settings.read", "settings.write"], environments: {} },
});
// Only an instance admin holds either permission, so this set exists only as a mock.
const READER = { ...ADMIN, permissions: { global: ["settings.read"], environments: {} } };

// The answers are plain bodies of their own, so that a field added to the route changes nothing here.
const CHECKED_AT = "2026-12-20T10:00:00Z";
const NEVER = {
  running: "v0.3.0",
  unavailableReason: "",
  offer: null,
  lastErrorCode: "",
  checking: false,
};
const UP_TO_DATE = { ...NEVER, lastCheckAt: CHECKED_AT, lastOkAt: CHECKED_AT };
const OFFERED = { ...UP_TO_DATE, offer: { version: "v0.4.0" } };

let me: typeof ADMIN;
let calls: { method: string; path: string; csrf: string | null }[];
let stateAnswer: () => Response | Promise<Response>;
let checkAnswer: () => Response | Promise<Response>;

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });

beforeEach(() => {
  me = ADMIN;
  calls = [];
  stateAnswer = answer(NEVER);
  checkAnswer = answer({ ...NEVER, checking: true }, 202);
  toastError.mockClear();
  setCsrfToken(null);
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path, csrf: req.headers.get("X-CSRF-Token") });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/settings/releases") return stateAnswer();
      if (path === "/api/settings/releases/check") return checkAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
});

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TierPlanUpdates />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const section = () => within(screen.getByRole("region", { name: "TierPlan updates" }));
const reads = () => calls.filter((c) => c.path === "/api/settings/releases").length;
const posts = () => calls.filter((c) => c.method === "POST");
const facts = () =>
  Array.from(document.querySelectorAll("dt"), (dt) => [
    dt.textContent,
    dt.nextElementSibling?.textContent,
  ]);
const factNames = () => facts().map(([name]) => name);
// Check now is drawn for a person who may write, so wait for both answers.
async function loaded() {
  await screen.findByText("Running version");
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(() => settled(queryClient));
}
const checkButton = () => screen.queryByRole("button", { name: /^(Check now|Checking…)$/ });

describe("the TierPlan updates section", () => {
  it("shows the heading and the description before any answer", () => {
    stateAnswer = () => new Promise<Response>(() => {});
    renderSection();
    expect(screen.getByRole("heading", { name: "TierPlan updates" }).tagName).toBe("H2");
    expect(
      section().getByText(
        "A release is offered when all its images are on ghcr.io and their signatures verify. Nothing is installed for you.",
      ),
    ).toBeTruthy();
    expect(section().getByText("Loading the release check…")).toBeTruthy();
    expect(checkButton()).toBeNull();
    expect(screen.getByRole("region", { name: "TierPlan updates" }).id).toBe("tierplan-updates");
  });

  it("says a newer release is available, with what runs, the latest and the last check", async () => {
    stateAnswer = answer(OFFERED);
    renderSection();
    expect(await screen.findByText("TierPlan v0.4.0 is available.")).toBeTruthy();
    expect(factNames()).toEqual(["Running version", "Latest version", "Last checked"]);
    expect(facts()[0]?.[1]).toBe("v0.3.0");
    expect(facts()[1]?.[1]).toBe("v0.4.0");
    expect(document.querySelector("time")?.getAttribute("dateTime")).toBe(CHECKED_AT);
    await loaded();
    expect(checkButton()?.textContent).toBe("Check now");
  });

  it("says it has not checked yet, and offers the check", async () => {
    renderSection();
    await loaded();
    expect(section().getByText("TierPlan hasn't checked for new releases yet.")).toBeTruthy();
    expect(
      section().getByText("The first check runs soon after TierPlan starts, or choose Check now."),
    ).toBeTruthy();
    expect(facts()).toEqual([
      ["Running version", "v0.3.0"],
      ["Last checked", "Never"],
    ]);
    expect(checkButton()?.textContent).toBe("Check now");
  });

  it("says it is checking when the first check is already running", async () => {
    stateAnswer = answer({ ...NEVER, checking: true });
    renderSection();
    expect(await screen.findByText("Checking for new releases…")).toBeTruthy();
    const button = await screen.findByRole("button", { name: "Checking…" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    fireEvent.click(button);
    expect(posts()).toHaveLength(0);
  });

  it("says TierPlan is up to date, with the running version as the latest", async () => {
    stateAnswer = answer(UP_TO_DATE);
    renderSection();
    expect(await screen.findByText("TierPlan is up to date.")).toBeTruthy();
    expect(facts().slice(0, 2)).toEqual([
      ["Running version", "v0.3.0"],
      ["Latest version", "v0.3.0"],
    ]);
  });

  it.each([
    [
      "has never succeeded",
      { ...NEVER, lastCheckAt: CHECKED_AT, lastErrorCode: "unexpected_answer" },
      "TierPlan hasn't been able to check for new releases.",
    ],
    [
      "failed after a success",
      { ...UP_TO_DATE, lastErrorCode: "unexpected_answer" },
      "TierPlan was up to date at the last successful check.",
    ],
  ])("does not say up to date when the check %s", async (_name, body, sentence) => {
    stateAnswer = answer(body);
    renderSection();
    expect(await screen.findByText(sentence)).toBeTruthy();
    expect(screen.queryByText("TierPlan is up to date.")).toBeNull();
    expect(factNames()).toEqual(["Running version", "Last checked"]);
  });

  it.each([
    [
      "not_release",
      "It isn't a TierPlan release. Development, snapshot and edge builds don't check.",
    ],
    [
      "other_source",
      "Its source isn't the TierPlan repository, so TierPlan releases don't apply to it.",
    ],
  ])("says why a build that never checks (%s) does not, with no button", async (reason, why) => {
    stateAnswer = answer({ ...NEVER, running: "dev", unavailableReason: reason });
    renderSection();
    await loaded();
    expect(section().getByText("This build doesn't check for new releases.")).toBeTruthy();
    expect(section().getByText(why)).toBeTruthy();
    expect(facts()).toEqual([["Running version", "dev"]]);
    expect(checkButton()).toBeNull();
  });

  it("has no Check now for someone without settings.write", async () => {
    me = READER;
    renderSection();
    await loaded();
    expect(section().getByText("TierPlan hasn't checked for new releases yet.")).toBeTruthy();
    expect(section().getByText("The first check runs soon after TierPlan starts.")).toBeTruthy();
    expect(screen.queryByText(/choose Check now/)).toBeNull();
    expect(checkButton()).toBeNull();
  });

  it("says so, with Try again, when the state cannot be read", async () => {
    stateAnswer = answer({}, 500);
    renderSection();
    expect(await screen.findByText("Couldn't load the release check.")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "TierPlan updates" })).toBeTruthy();
    expect(checkButton()).toBeNull();
    stateAnswer = answer(OFFERED);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("TierPlan v0.4.0 is available.")).toBeTruthy();
    expect(screen.queryByText("Couldn't load the release check.")).toBeNull();
  });
});

describe("Check now", () => {
  const fakeClock = () =>
    vi.useFakeTimers({ toFake: ["setTimeout", "setInterval", "clearTimeout", "clearInterval"] });
  const press = async () => {
    const button = screen.getByRole("button", { name: "Check now" });
    button.focus();
    fireEvent.click(button);
    await waitUnderFakeClock(() => expect(checkButton()?.textContent).toBe("Checking…"));
    return button;
  };
  const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

  it("asks for a check and reads the state every 2 seconds until it is over", async () => {
    renderSection();
    await loaded();
    stateAnswer = answer({ ...NEVER, checking: true });
    fakeClock();
    const button = await press();

    expect(posts()).toEqual([
      { method: "POST", path: "/api/settings/releases/check", csrf: "csrf-1" },
    ]);
    // The button keeps the focus: it is not disabled, it says it is.
    expect(document.activeElement).toBe(button);
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(section().getByText("Checking for new releases…")).toBeTruthy();

    let before = reads();
    await advance(2000);
    expect(reads()).toBe(before + 1);

    stateAnswer = answer(OFFERED);
    before = reads();
    await advance(2000);
    expect(reads()).toBe(before + 1);
    await waitUnderFakeClock(() =>
      expect(section().getByText("TierPlan v0.4.0 is available.")).toBeTruthy(),
    );
    expect(checkButton()?.textContent).toBe("Check now");
    expect(button.getAttribute("aria-disabled")).toBeNull();

    // The check is over: nothing reads the state again.
    before = reads();
    await advance(20_000);
    expect(reads()).toBe(before);
  });

  it("stops reading when the section is left", async () => {
    renderSection();
    await loaded();
    stateAnswer = answer({ ...NEVER, checking: true });
    fakeClock();
    await press();
    cleanup();
    const before = reads();
    await advance(20_000);
    expect(reads()).toBe(before);
  });

  it("sends one request for a double click", async () => {
    let release: (r: Response) => void = () => {};
    checkAnswer = () => new Promise<Response>((resolve) => (release = resolve));
    renderSection();
    await loaded();
    const button = screen.getByRole("button", { name: "Check now" });
    fireEvent.click(button);
    fireEvent.click(button);
    await screen.findByRole("button", { name: "Checking…" });
    fireEvent.click(button);
    await act(async () => release(Response.json(OFFERED, { status: 202 })));
    expect(await screen.findByText("TierPlan v0.4.0 is available.")).toBeTruthy();
    expect(posts()).toHaveLength(1);
  });

  it.each([
    ["is refused", () => Response.json({ status: 409 }, { status: 409 })],
    ["gets no answer", () => Promise.reject(new TypeError("offline"))],
  ])("says so and reads the state again when the request %s", async (_name, failed) => {
    checkAnswer = failed;
    renderSection();
    await loaded();
    const before = reads();
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith("Couldn't start the check. Try again."),
    );
    await waitFor(() => expect(reads()).toBe(before + 1));
    await waitFor(() => expect(checkButton()?.textContent).toBe("Check now"));
    expect(checkButton()?.getAttribute("aria-disabled")).toBeNull();
  });
});
