// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { RELEASE_NOTES_KEY, releasesQuery } from "@/api/releases";
import { WARNINGS_KEY } from "@/api/warnings";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import "@/i18n";
import { makeMe } from "@/test-me";
import { settled } from "@/test-settle";

// The release check's switch, in the section it belongs to (REL-02; D-01, D-18 to D-20). The
// sentences are the UI spec's, written out in full.

const { toastError, toastInfo, toastSuccess } = vi.hoisted(() => ({
  toastError: vi.fn(),
  toastInfo: vi.fn(),
  toastSuccess: vi.fn(),
}));
vi.mock("@/lib/toast", () => ({ toastError, toastInfo, toastSuccess }));

const ADMIN = makeMe({
  instanceAdmin: true,
  permissions: { global: ["settings.read", "settings.write"], environments: {} },
});
// Only an instance admin holds either permission, so this set exists only as a mock.
const READER = { ...ADMIN, permissions: { global: ["settings.read"], environments: {} } };

const LABEL = "Check for new TierPlan releases";
// Who is contacted, and that they see the address, is never left out.
const HELPER =
  "On by default. TierPlan asks GitHub and Sigstore about every 6 hours and sends only its name and version. They can see this server's IP address. When off, neither is contacted for this.";
const VAR = "TIERPLAN_RELEASE_CHECK";
const SET_BY = `Set by the ${VAR} environment variable.`;
const storedLine = (value: string) => `Stored value: ${value}, used if ${VAR} is removed.`;
const OFF_SENTENCE = "Checking for new TierPlan releases is off.";

const NEVER = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.3.0",
  unavailableReason: "",
  offer: null,
  skip: null,
  blocked: null,
  lastErrorCode: "",
  checking: false,
};
const CHECKED_AT = "2026-12-20T10:00:00Z";
const ON = { ...NEVER, lastCheckAt: CHECKED_AT, lastOkAt: CHECKED_AT };
const OFF = { ...NEVER, enabled: false, storedEnabled: false };
const LOCKED_ON = { ...ON, storedEnabled: false, locked: true, lockVar: VAR };
const LOCKED_OFF = { ...NEVER, enabled: false, locked: true, lockVar: VAR };

let me: typeof ADMIN;
let reads: number;
// The writes of the switch, as they were sent.
let puts: { csrf: string | null; body: unknown }[];
let stateAnswer: () => Response | Promise<Response>;
let putAnswer: () => Response | Promise<Response>;
let checkAnswer: () => Response | Promise<Response>;

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });
const problem = (status: number, type?: string) => () =>
  Response.json(type ? { status, type } : { status }, {
    status,
    headers: { "Content-Type": "application/problem+json" },
  });
const offline = () => Promise.reject(new TypeError("offline"));

beforeEach(() => {
  me = ADMIN;
  reads = 0;
  puts = [];
  stateAnswer = answer(ON);
  putAnswer = answer(OFF);
  checkAnswer = answer({ ...ON, checking: true }, 202);
  toastError.mockClear();
  toastInfo.mockClear();
  toastSuccess.mockClear();
  setCsrfToken(null);
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/settings/releases/check") return checkAnswer();
      if (path === "/api/settings/releases") {
        if (req.method === "PUT") {
          puts.push({ csrf: req.headers.get("X-CSRF-Token"), body: await req.clone().json() });
          return putAnswer();
        }
        reads += 1;
        return stateAnswer();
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

function renderSection() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TierPlanUpdates />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

async function loaded() {
  await screen.findByText("Running version");
  await waitFor(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
  await act(() => settled(queryClient));
}

const sectionElement = () => screen.getByRole("region", { name: "TierPlan updates" });
const heading = () => screen.getByRole("heading", { name: "TierPlan updates" });
const toggle = () => screen.getByRole("switch", { name: LABEL });
const isDisabled = (el: HTMLElement) => el.hasAttribute("disabled");
const save = () => screen.queryByRole("button", { name: /^(Save release check setting|Saving…)$/ });
const saveButton = () => screen.getByRole("button", { name: "Save release check setting" });
const block = () => screen.getByRole("group", { name: LABEL });
const under = () => Array.from(block().querySelectorAll("p"), (p) => p.textContent);
const described = () =>
  (toggle().getAttribute("aria-describedby") ?? "")
    .split(" ")
    .filter(Boolean)
    .map((id) => document.getElementById(id)?.textContent);
const announced = () =>
  sectionElement().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const seedNews = () => {
  queryClient.setQueryData(WARNINGS_KEY, { items: [] });
  queryClient.setQueryData(RELEASE_NOTES_KEY, { releases: [] });
};
const stale = () => [
  queryClient.getQueryState(WARNINGS_KEY)?.isInvalidated,
  queryClient.getQueryState(RELEASE_NOTES_KEY)?.isInvalidated,
];
const STALE = [true, true];

async function open(body: object) {
  stateAnswer = answer(body);
  renderSection();
  await loaded();
  seedNews();
}
// Changes the draft and saves it, with the focus on Save as a click in a browser leaves it.
function flipAndSave() {
  fireEvent.click(toggle());
  saveButton().focus();
  fireEvent.click(saveButton());
}

interface Row {
  name: string;
  who: typeof ADMIN;
  body: object;
  checked: boolean;
  disabled: boolean;
  lines: string[];
  save: boolean;
}

const ROWS: Row[] = [
  {
    name: "stored on, unlocked",
    who: ADMIN,
    body: ON,
    checked: true,
    disabled: false,
    lines: [HELPER],
    save: true,
  },
  {
    name: "stored off, unlocked",
    who: ADMIN,
    body: OFF,
    checked: false,
    disabled: false,
    lines: [HELPER],
    save: true,
  },
  {
    name: "locked on",
    who: ADMIN,
    body: LOCKED_ON,
    checked: true,
    disabled: true,
    lines: [HELPER, SET_BY, storedLine("off")],
    save: false,
  },
  {
    name: "locked off",
    who: ADMIN,
    body: LOCKED_OFF,
    checked: false,
    disabled: true,
    lines: [HELPER, SET_BY, storedLine("on")],
    save: false,
  },
  {
    name: "no settings.write",
    who: READER,
    body: ON,
    checked: true,
    disabled: true,
    lines: [HELPER],
    save: false,
  },
  {
    name: "no settings.write and locked",
    who: READER,
    body: LOCKED_OFF,
    checked: false,
    disabled: true,
    lines: [HELPER, SET_BY, storedLine("on")],
    save: false,
  },
];

describe("the release check switch", () => {
  it.each(ROWS)("draws the switch: $name", async (row) => {
    me = row.who;
    await open(row.body);
    expect(toggle().getAttribute("aria-checked")).toBe(String(row.checked));
    expect(isDisabled(toggle())).toBe(row.disabled);
    expect(under()).toEqual(row.lines);
    expect(save() !== null).toBe(row.save);
    // The helper and, when there is one, the lock note describe the switch.
    expect(described()).toEqual(
      row.lines.length === 1 ? [HELPER] : [HELPER, row.lines.slice(1).join("")],
    );
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("links the helper to what the check contacts and sends, in a new tab", async () => {
    await open(ON);
    const link = screen.getByRole("link", {
      name: "What the check contacts and sends (opens in a new tab)",
    });
    expect(link.textContent).toBe("What the check contacts and sends");
    expect(link.getAttribute("href")).toBe(
      "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md#version-checks",
    );
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it("lets the variable's name break, so that the lock lines fit a narrow screen", async () => {
    await open(LOCKED_ON);
    const names = Array.from(block().querySelectorAll("code"));
    expect(names.map((code) => code.textContent)).toEqual([VAR, VAR]);
    for (const code of names) expect(code.classList.contains("break-all")).toBe(true);
  });

  it.each(["not_release", "other_source"])(
    "is not drawn on a build that never checks (%s)",
    async (unavailableReason) => {
      await open({ ...NEVER, running: "dev", unavailableReason });
      expect(screen.queryByRole("switch")).toBeNull();
      expect(save()).toBeNull();
    },
  );

  it("is not drawn when the state cannot be read", async () => {
    stateAnswer = answer({}, 500);
    renderSection();
    expect(await screen.findByText("Couldn't load the release check.")).toBeTruthy();
    expect(screen.queryByRole("switch")).toBeNull();
    expect(save()).toBeNull();
  });

  it("is drawn disabled, with its label, while the state is read", () => {
    stateAnswer = () => new Promise<Response>(() => {});
    renderSection();
    expect(isDisabled(toggle())).toBe(true);
    expect(save()).toBeNull();
  });
});

describe("saving the release check switch", () => {
  it("turns the check off: a draft, Save, the off sentence and the news read again", async () => {
    await open(ON);
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(saveButton());
    fireEvent.click(toggle());
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    expect(under()).toEqual([HELPER, "Saving turns the release check off."]);
    expect(saveButton().getAttribute("aria-disabled")).toBe("false");
    // Neither the switch nor a Save with nothing to save sends anything.
    expect(puts).toEqual([]);

    saveButton().focus();
    fireEvent.click(saveButton());
    expect(await screen.findByText(OFF_SENTENCE)).toBeTruthy();
    await waitFor(() => expect(under()).toEqual([HELPER]));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(puts).toEqual([{ csrf: "csrf-1", body: { enabled: false } }]);
    expect(toastSuccess).toHaveBeenCalledWith("Release check turned off.");
    expect(queryClient.getQueryData(releasesQuery.queryKey)).toMatchObject({ enabled: false });
    expect(stale()).toEqual(STALE);
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
    expect(document.activeElement).toBe(saveButton());
  });

  it("turns the check on: the section says it is checking, and announces nothing", async () => {
    putAnswer = () => {
      stateAnswer = answer({ ...NEVER, checking: true });
      return Response.json({ ...NEVER, checking: true });
    };
    await open(OFF);
    fireEvent.click(toggle());
    expect(under()).toEqual([HELPER, "Saving turns the release check on."]);
    fireEvent.click(saveButton());
    expect(await screen.findByText("Checking for new releases…")).toBeTruthy();
    expect(screen.queryByText(OFF_SENTENCE)).toBeNull();
    expect(puts.map((p) => p.body)).toEqual([{ enabled: true }]);
    expect(toastSuccess).toHaveBeenCalledWith("Release check turned on.");
    expect(stale()).toEqual(STALE);
    expect(announced()).toBe("");

    // The check the server started ends: still nothing to announce.
    stateAnswer = answer(ON);
    seedNews();
    await act(() => queryClient.invalidateQueries({ queryKey: releasesQuery.queryKey }));
    expect(await screen.findByText("TierPlan is up to date.")).toBeTruthy();
    await waitFor(() => expect(stale()).toEqual(STALE));
    expect(announced()).toBe("");
  });

  it("announces no end of a person's check that turning the check off cut short", async () => {
    await open(ON);
    stateAnswer = answer({ ...ON, checking: true });
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    // The check's answer is on the page, not only its request out.
    await waitFor(() =>
      expect(queryClient.getQueryData(releasesQuery.queryKey)).toMatchObject({ checking: true }),
    );
    await act(() => settled(queryClient));
    expect(announced()).toBe("Checking for new releases…");
    putAnswer = () => {
      stateAnswer = answer(OFF);
      return Response.json(OFF);
    };
    flipAndSave();
    expect(await screen.findByText(OFF_SENTENCE)).toBeTruthy();
    await waitFor(() => expect(announced()).toBe(""));
  });

  it("drops the draft and redraws locked, with no alert, on 409 release_check_locked", async () => {
    await open(ON);
    putAnswer = () => {
      stateAnswer = answer(LOCKED_ON);
      return problem(409, "release_check_locked")();
    };
    const before = reads;
    flipAndSave();
    await waitFor(() => expect(under()).toEqual([HELPER, SET_BY, storedLine("off")]));
    expect(reads).toBe(before + 1);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
    expect(toggle().getAttribute("aria-checked")).toBe("true");
    expect(isDisabled(toggle())).toBe(true);
    // Save is gone with the focus on it, so the heading takes it.
    expect(save()).toBeNull();
    expect(document.activeElement).toBe(heading());
  });

  it.each([
    ["the server fails", problem(500), "Something went wrong. Try again."],
    ["there is no answer", offline, "Can't reach TierPlan. Check your connection and try again."],
  ])("keeps the draft under an alert when %s", async (_name, failed, said) => {
    putAnswer = failed;
    await open(ON);
    flipAndSave();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(said);
    expect(block().contains(alert)).toBe(true);
    expect(
      alert.compareDocumentPosition(saveButton()) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    expect(under()).toEqual([HELPER, "Saving turns the release check off."]);
    expect(saveButton().getAttribute("aria-disabled")).toBe("false");
    expect(document.activeElement).toBe(saveButton());
    expect(toastSuccess).not.toHaveBeenCalled();

    // The next Save takes the alert away.
    putAnswer = answer(OFF);
    fireEvent.click(saveButton());
    expect(await screen.findByText(OFF_SENTENCE)).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("shows that the check is off when a save went through and its answer was lost", async () => {
    putAnswer = () => {
      stateAnswer = answer(OFF);
      return offline();
    };
    await open(ON);
    const before = reads;
    flipAndSave();
    expect(await screen.findByText(OFF_SENTENCE)).toBeTruthy();
    expect(reads).toBe(before + 1);
    expect(stale()).toEqual(STALE);
    // What the person was told and what they chose stay.
    expect(screen.getByRole("alert").textContent).toBe(
      "Can't reach TierPlan. Check your connection and try again.",
    );
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    // The draft is what is stored, so there is nothing left to save.
    expect(under()).toEqual([HELPER]);
    expect(document.activeElement).toBe(saveButton());
    expect(toastSuccess).not.toHaveBeenCalled();
  });

  it("says Saving… while the write is out, sends one request and keeps the focus", async () => {
    let release: (r: Response) => void = () => {};
    putAnswer = () => new Promise<Response>((resolve) => (release = resolve));
    await open(ON);
    flipAndSave();
    const button = await screen.findByRole("button", { name: "Saving…" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    expect(button.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
    expect(isDisabled(toggle())).toBe(true);
    expect(document.activeElement).toBe(button);
    fireEvent.click(button);
    await act(async () => release(Response.json(OFF)));
    expect(await screen.findByText(OFF_SENTENCE)).toBeTruthy();
    expect(puts).toHaveLength(1);
  });
});
