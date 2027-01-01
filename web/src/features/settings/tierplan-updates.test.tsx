// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { IDLE_POLL_MS, RELEASE_NOTES_KEY } from "@/api/releases";
import { WARNINGS_KEY } from "@/api/warnings";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The "TierPlan updates" section of Settings > About (REL-04; D-01, D-20, D-22 to D-25, D-29).
// The sentences are the UI spec's, written out in full.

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

// The answers are plain bodies of their own, so that a field added to the route changes nothing here.
const CHECKED_AT = "2026-12-20T10:00:00Z";
const LATER = "2026-12-20T16:00:00Z";
const OK_AT = "2026-12-19T10:00:00Z";
const SKIPPED_AT = "2026-12-18T10:00:00Z";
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
const UP_TO_DATE = { ...NEVER, lastCheckAt: CHECKED_AT, lastOkAt: CHECKED_AT };
const OFFERED = { ...UP_TO_DATE, offer: { version: "v0.4.0" } };
const SKIP = { version: "v0.4.0", userName: "Ada", at: SKIPPED_AT };
const SKIPPED = { ...OFFERED, skip: SKIP };

let me: typeof ADMIN;
let calls: { method: string; path: string; csrf: string | null }[];
let stateAnswer: () => Response | Promise<Response>;
let checkAnswer: () => Response | Promise<Response>;
let skipAnswer: () => Response | Promise<Response>;
let undoAnswer: () => Response | Promise<Response>;
// The state of one-click updates: not read unless a test has one.
let selfUpdateAnswer: () => Response | Promise<Response>;
// The bodies the skip was sent with.
let skipped: unknown[];
// The queries the undo was sent with.
let undone: string[];
let notesAnswer: () => Response | Promise<Response>;
const NOTES_PATH = "/api/settings/releases/notes";
const ONE_NOTE = {
  releases: [{ version: "v0.4.0", body: "Words of v0.4.0.", truncated: false, missing: false }],
  olderOmitted: false,
};

const MISSING_NOTE = {
  releases: [{ version: "v0.4.0", body: "", truncated: false, missing: true }],
  olderOmitted: false,
};
const MISSING = "TierPlan couldn't get these notes from GitHub. It tries again at a later check.";

const answer =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });

beforeEach(() => {
  me = ADMIN;
  calls = [];
  stateAnswer = answer(NEVER);
  checkAnswer = answer({ ...NEVER, checking: true }, 202);
  skipAnswer = answer(SKIPPED);
  undoAnswer = answer(OFFERED);
  selfUpdateAnswer = answer({}, 404);
  skipped = [];
  undone = [];
  notesAnswer = answer(ONE_NOTE);
  toastError.mockClear();
  toastInfo.mockClear();
  toastSuccess.mockClear();
  setCsrfToken(null);
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path, csrf: req.headers.get("X-CSRF-Token") });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/settings/releases") return stateAnswer();
      if (path === "/api/settings/self-update") return selfUpdateAnswer();
      if (path === NOTES_PATH) return notesAnswer();
      if (path === "/api/settings/releases/check") return checkAnswer();
      if (path === "/api/settings/releases/skip") {
        if (req.method === "DELETE") {
          undone.push(new URL(req.url).search);
          return undoAnswer();
        }
        skipped.push(await req.clone().json());
        return skipAnswer();
      }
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

// The text of an element, with each time as <its value>: how long ago is not the point here.
const textOf = (el: Element) => {
  const copy = el.cloneNode(true) as Element;
  for (const time of copy.querySelectorAll("time")) {
    time.textContent = `<${time.getAttribute("dateTime")}>`;
  }
  return copy.textContent;
};
const sectionElement = () => screen.getByRole("region", { name: "TierPlan updates" });
// The switch and the release notes have tests of their own (release-check-switch.test.tsx,
// release-notes.test.tsx).
const notTheSwitch = (el: Element) => el.closest('fieldset, [data-slot="release-notes"]') === null;
const notesReads = () => calls.filter((c) => c.path === NOTES_PATH).length;
const notesBlock = () => sectionElement().querySelector('[data-slot="release-notes"]');
// Every paragraph under the description: the sentence, its detail and the quiet lines, in order.
const lines = () =>
  Array.from(sectionElement().querySelectorAll("p")).filter(notTheSwitch).map(textOf).slice(1);
const controls = (role: "button" | "link") =>
  section()
    .queryAllByRole(role)
    .filter(notTheSwitch)
    .map((el) => el.getAttribute("aria-label") ?? el.textContent);

// What a screen reader is told of a check the person started.
const announced = () =>
  sectionElement().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const heading = () => screen.getByRole("heading", { name: "TierPlan updates" });
// The bell's list and the release notes are read again when what they tell of has changed.
const seedNews = () => {
  queryClient.setQueryData(WARNINGS_KEY, { items: [] });
  queryClient.setQueryData(RELEASE_NOTES_KEY, { releases: [] });
};
const stale = () => [
  queryClient.getQueryState(WARNINGS_KEY)?.isInvalidated,
  queryClient.getQueryState(RELEASE_NOTES_KEY)?.isInvalidated,
];
const FRESH = [false, false];
const STALE = [true, true];
const problem = (status: number, type?: string) => () =>
  Response.json(type ? { status, type } : { status }, {
    status,
    headers: { "Content-Type": "application/problem+json" },
  });
const offline = () => Promise.reject(new TypeError("offline"));

const HOW_TO_UPGRADE = "How to upgrade (opens in a new tab)";
const RATE_LIMITED = `The last check failed. ghcr.io asked TierPlan to wait before trying again. Last successful check <${OK_AT}>.`;
const UNVERIFIED =
  "TierPlan v0.5.0 is published, but its signature couldn't be verified, so it isn't offered.";

// One state for each row of the UI spec's table: everything under the description.
interface Row {
  name: string;
  body: object;
  lines: string[];
  facts: [string, string][];
  buttons: string[];
  links: string[];
}

const RUNNING: [string, string] = ["Running version", "v0.3.0"];
const LATEST: [string, string] = ["Latest version", "v0.4.0"];
const LAST: [string, string] = ["Last checked", `<${CHECKED_AT}>`];

const ROWS: Row[] = [
  {
    name: "3, a build that never checks",
    body: { ...NEVER, running: "dev", unavailableReason: "not_release" },
    lines: [
      "This build doesn't check for new releases.",
      "It isn't a TierPlan release. Development, snapshot and edge builds don't check.",
    ],
    facts: [["Running version", "dev"]],
    buttons: [],
    links: [],
  },
  {
    name: "4, off by a person",
    body: { ...OFFERED, enabled: false, storedEnabled: false },
    lines: [
      "Checking for new TierPlan releases is off.",
      "It was turned off in these settings. Nothing is contacted for it.",
    ],
    facts: [RUNNING],
    buttons: [],
    links: [],
  },
  {
    name: "4, off by the variable",
    body: { ...NEVER, enabled: false, locked: true, lockVar: "TIERPLAN_RELEASE_CHECK" },
    lines: [
      "Checking for new TierPlan releases is off.",
      "The TIERPLAN_RELEASE_CHECK environment variable turns it off. Nothing is contacted for it.",
    ],
    facts: [RUNNING],
    buttons: [],
    links: [],
  },
  {
    name: "5, the first check is running",
    body: { ...NEVER, checking: true },
    lines: ["Checking for new releases…"],
    facts: [RUNNING, ["Last checked", "Never"]],
    buttons: ["Checking…"],
    links: [],
  },
  {
    name: "6, never checked",
    body: NEVER,
    lines: [
      "TierPlan hasn't checked for new releases yet.",
      "The first check runs soon after TierPlan starts, or choose Check now.",
    ],
    facts: [RUNNING, ["Last checked", "Never"]],
    buttons: ["Check now"],
    links: [],
  },
  {
    name: "7, the offered version is skipped",
    body: SKIPPED,
    lines: [
      "TierPlan v0.4.0 is skipped.",
      `Skipped by Ada <${SKIPPED_AT}>. The notice returns when a higher version is released.`,
    ],
    facts: [RUNNING, LATEST, LAST],
    buttons: ["Check now", "Undo skipping v0.4.0"],
    links: [HOW_TO_UPGRADE],
  },
  {
    name: "7, a skip with only a lower release left",
    body: { ...UP_TO_DATE, skip: SKIP },
    lines: [
      "TierPlan v0.4.0 is skipped.",
      `Skipped by Ada <${SKIPPED_AT}>. The notice returns when a higher version is released.`,
    ],
    facts: [RUNNING, LAST],
    buttons: ["Check now", "Undo skipping v0.4.0"],
    links: [HOW_TO_UPGRADE],
  },
  {
    name: "8, a version is offered",
    body: OFFERED,
    lines: ["TierPlan v0.4.0 is available."],
    facts: [RUNNING, LATEST, LAST],
    buttons: ["Check now", "Skip this version"],
    links: [HOW_TO_UPGRADE],
  },
  {
    name: "8, with the failed line and then the not-offered line",
    body: {
      ...OFFERED,
      lastOkAt: OK_AT,
      lastErrorCode: "rate_limited",
      blocked: { version: "v0.5.0", reason: "unverified" },
    },
    lines: ["TierPlan v0.4.0 is available.", RATE_LIMITED, UNVERIFIED],
    facts: [RUNNING, LATEST, LAST],
    buttons: ["Check now", "Skip this version"],
    links: [HOW_TO_UPGRADE],
  },
  {
    name: "9, no check ever succeeded",
    body: { ...NEVER, lastCheckAt: CHECKED_AT, lastErrorCode: "timed_out" },
    lines: [
      "TierPlan hasn't been able to check for new releases.",
      "The last check failed. The check took too long and was stopped.",
    ],
    facts: [RUNNING, LAST],
    buttons: ["Check now"],
    links: [],
  },
  {
    name: "10, a newer version is blocked",
    body: { ...UP_TO_DATE, blocked: { version: "v0.5.0", reason: "incomplete" } },
    lines: [
      "No newer release is offered.",
      "TierPlan v0.5.0 is published, but not all of its images are there yet, so it isn't offered.",
    ],
    facts: [RUNNING, LAST],
    buttons: ["Check now"],
    links: [],
  },
  {
    name: "11, the last check failed",
    body: { ...UP_TO_DATE, lastOkAt: OK_AT, lastErrorCode: "rate_limited" },
    lines: ["TierPlan was up to date at the last successful check.", RATE_LIMITED],
    facts: [RUNNING, LAST],
    buttons: ["Check now"],
    links: [],
  },
  {
    name: "12, up to date",
    body: UP_TO_DATE,
    lines: ["TierPlan is up to date."],
    facts: [RUNNING, ["Latest version", "v0.3.0"], LAST],
    buttons: ["Check now"],
    links: [],
  },
];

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

  it.each(ROWS)("draws row $name", async (row) => {
    stateAnswer = answer(row.body);
    renderSection();
    await loaded();
    expect(lines()).toEqual(row.lines);
    expect(
      Array.from(sectionElement().querySelectorAll("dt"), (dt) => [
        dt.textContent,
        textOf(dt.nextElementSibling as Element),
      ]),
    ).toEqual(row.facts);
    expect(controls("button")).toEqual(row.buttons);
    expect(controls("link")).toEqual(row.links);
    // Every row but a build that never checks has the switch.
    expect(screen.queryByRole("switch") === null).toBe(row.name.startsWith("3,"));
    // Only an offer, skipped or not, has notes; without one they are not even asked for.
    const withNotes = row.name.startsWith("8,") || row.name === "7, the offered version is skipped";
    expect(notesReads()).toBe(withNotes ? 1 : 0);
    expect(notesBlock() !== null).toBe(withNotes);
    expect(sectionElement().querySelector('[role="alert"]')).toBeNull();
    expect(sectionElement().textContent).not.toMatch(/update check|!/i);
  });

  it("draws the release notes after the switch, under a separator", async () => {
    stateAnswer = answer(OFFERED);
    renderSection();
    expect(await screen.findByText("Words of v0.4.0.")).toBeTruthy();
    const block = notesBlock() as HTMLElement;
    const toggle = screen.getByRole("switch");
    expect(toggle.compareDocumentPosition(block) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(block.firstElementChild?.getAttribute("data-slot")).toBe("separator");
  });

  it("keeps the offer, Skip and How to upgrade when the notes cannot be read", async () => {
    stateAnswer = answer(OFFERED);
    notesAnswer = answer({}, 500);
    renderSection();
    expect(await screen.findByText("Couldn't load the release notes.")).toBeTruthy();
    await loaded();
    expect(lines()).toEqual(["TierPlan v0.4.0 is available."]);
    expect(controls("button")).toEqual(["Check now", "Skip this version"]);
    expect(controls("link")).toEqual([HOW_TO_UPGRADE]);
  });

  it("reads the notes again after a check, which may have got the ones that were missing", async () => {
    stateAnswer = answer(OFFERED);
    notesAnswer = answer(MISSING_NOTE);
    checkAnswer = answer(OFFERED, 202);
    renderSection();
    await loaded();
    expect(await screen.findByText(/couldn't get these notes/)).toBeTruthy();
    expect(notesReads()).toBe(1);
    notesAnswer = answer(ONE_NOTE);
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    expect(await screen.findByText("Words of v0.4.0.")).toBeTruthy();
    expect(notesReads()).toBe(2);
  });

  it("links to the upgrade guide on the main branch, in a new tab", async () => {
    stateAnswer = answer(OFFERED);
    renderSection();
    const link = await screen.findByRole("link", { name: HOW_TO_UPGRADE });
    expect(link.textContent).toBe("How to upgrade");
    expect(link.getAttribute("href")).toBe(
      "https://github.com/ianglennon/tierplan/blob/main/docs/upgrade.md",
    );
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  });

  it("tells someone without settings.write that they cannot change it, and shows the rest", async () => {
    me = READER;
    stateAnswer = answer(SKIPPED);
    renderSection();
    await loaded();
    expect(lines()).toEqual([
      "You can view these settings but not change them.",
      "TierPlan v0.4.0 is skipped.",
      `Skipped by Ada <${SKIPPED_AT}>. The notice returns when a higher version is released.`,
    ]);
    expect(controls("button")).toEqual([]);
    expect(controls("link")).toEqual([HOW_TO_UPGRADE]);
  });

  it("has no read-only line for someone who may write", async () => {
    renderSection();
    await loaded();
    expect(screen.queryByText("You can view these settings but not change them.")).toBeNull();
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
  // One read, 2 seconds on, that finds the check over.
  const finish = async (body: object) => {
    stateAnswer = answer(body);
    await advance(2000);
    await waitUnderFakeClock(() => expect(checkButton()?.textContent).toBe("Check now"));
    // The button can be drawn before the effect that announces the end and reads the news again has
    // run. act runs what is left of the render, and so what is asserted next is not a race.
    await advance(0);
  };

  it("asks for a check and reads the state every 2 seconds until it is over", async () => {
    renderSection();
    await loaded();
    seedNews();
    expect(announced()).toBe("");
    stateAnswer = answer({ ...NEVER, checking: true });
    fakeClock();
    const button = await press();
    await waitUnderFakeClock(() => expect(lines()[0]).toBe("Checking for new releases…"));

    expect(posts()).toEqual([
      { method: "POST", path: "/api/settings/releases/check", csrf: "csrf-1" },
    ]);
    // The button keeps the focus: it is not disabled, it says it is.
    expect(document.activeElement).toBe(button);
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(announced()).toBe("Checking for new releases…");

    let before = reads();
    await advance(2000);
    expect(reads()).toBe(before + 1);

    // The offer can be there while the check still runs, its notes not yet.
    stateAnswer = answer({ ...OFFERED, checking: true });
    await advance(2000);
    await waitUnderFakeClock(() => expect(lines()).toEqual(["TierPlan v0.4.0 is available."]));
    expect(announced()).toBe("Checking for new releases…");
    seedNews();

    before = reads();
    await finish(OFFERED);
    expect(reads()).toBe(before + 1);
    expect(button.getAttribute("aria-disabled")).toBeNull();
    expect(document.activeElement).toBe(button);
    await waitUnderFakeClock(() =>
      expect(announced()).toBe("Check finished. TierPlan v0.4.0 is available."),
    );
    expect(stale()).toEqual(STALE);

    // The check is over: the state is not read every 2 seconds any more.
    before = reads();
    await advance(20_000);
    expect(reads()).toBe(before);
  });

  it.each([
    ["shows them once they are there", ONE_NOTE, "Words of v0.4.0."],
    ["says so once they were not to be had", MISSING_NOTE, MISSING],
  ])(
    "says the notes are loading while the check fetches them, and %s",
    async (_name, end, said) => {
      notesAnswer = answer(MISSING_NOTE);
      renderSection();
      await loaded();
      stateAnswer = answer({ ...NEVER, checking: true });
      fakeClock();
      await press();
      // The check stores the offer first and fetches the notes after it.
      stateAnswer = answer({ ...OFFERED, checking: true });
      await advance(2000);
      await waitUnderFakeClock(() => expect(notesBlock()?.querySelector("h3")).toBeTruthy());
      const loading = () =>
        within(notesBlock() as HTMLElement).queryByText("Loading release notes…");
      expect(loading()).toBeTruthy();
      expect(screen.queryByText(MISSING)).toBeNull();

      // The check is over and the notes are being read again: still nothing to say of them.
      let release: (r: Response) => void = () => {};
      notesAnswer = () => new Promise<Response>((resolve) => (release = resolve));
      await finish(OFFERED);
      await waitUnderFakeClock(() => expect(notesReads()).toBe(2));
      expect(loading()).toBeTruthy();
      expect(screen.queryByText(MISSING)).toBeNull();

      await act(async () => release(Response.json(end)));
      await waitUnderFakeClock(() => screen.getByText(said));
      await waitUnderFakeClock(() => expect(loading()).toBeNull());
    },
  );

  it("announces the reason of a check that failed, with no toast", async () => {
    renderSection();
    await loaded();
    stateAnswer = answer({ ...NEVER, checking: true });
    fakeClock();
    await press();
    await finish({ ...UP_TO_DATE, lastOkAt: OK_AT, lastErrorCode: "registry_refused" });
    await waitUnderFakeClock(() =>
      expect(announced()).toBe("Check failed. ghcr.io refused the request."),
    );
    expect(toastError).not.toHaveBeenCalled();
    expect(toastInfo).not.toHaveBeenCalled();
    expect(sectionElement().querySelector('[role="alert"]')).toBeNull();
  });

  it("announces the end of a check that is over in the answer itself", async () => {
    checkAnswer = answer(UP_TO_DATE, 202);
    renderSection();
    await loaded();
    seedNews();
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    await waitFor(() => expect(announced()).toBe("Check finished. TierPlan is up to date."));
    expect(stale()).toEqual(STALE);
  });

  it("announces the end of a check it joined, whose result was there before the answer", async () => {
    stateAnswer = answer(UP_TO_DATE);
    renderSection();
    await loaded();
    // The server's own check, which this page has not seen: only its notes are still to come.
    const found = { ...OFFERED, lastCheckAt: LATER, lastOkAt: LATER };
    checkAnswer = answer({ ...found, checking: true }, 202);
    fakeClock();
    await press();
    await finish(found);
    await waitUnderFakeClock(() =>
      expect(announced()).toBe("Check finished. TierPlan v0.4.0 is available."),
    );
  });

  it.each([
    ["the first check", NEVER],
    ["a check after one that failed", { ...UP_TO_DATE, lastErrorCode: "rate_limited" }],
  ])("announces no end of %s when it ended without a result", async (_name, body) => {
    stateAnswer = answer(body);
    checkAnswer = answer({ ...body, checking: true }, 202);
    renderSection();
    await loaded();
    fakeClock();
    await press();
    expect(announced()).toBe("Checking for new releases…");
    // As after a restart of the server: nothing runs, and nothing was stored.
    await finish(body);
    await waitUnderFakeClock(() => expect(announced()).toBe(""));
  });

  it("shows a check the server started by itself, and announces nothing", async () => {
    stateAnswer = answer({ ...UP_TO_DATE, checking: true });
    fakeClock();
    renderSection();
    await waitUnderFakeClock(() => expect(checkButton()?.textContent).toBe("Checking…"));
    expect(checkButton()?.getAttribute("aria-disabled")).toBe("true");
    seedNews();
    await advance(2000);
    expect(stale()).toEqual(FRESH);
    await finish(OFFERED);
    expect(lines()).toEqual(["TierPlan v0.4.0 is available."]);
    expect(announced()).toBe("");
    expect(stale()).toEqual(STALE);
  });

  it("stops reading when the section is left", async () => {
    renderSection();
    await loaded();
    stateAnswer = answer({ ...NEVER, checking: true });
    fakeClock();
    await press();
    cleanup();
    const before = reads();
    await advance(2 * IDLE_POLL_MS);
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

  it("says a check was started less than a minute ago, and reads what that one found", async () => {
    checkAnswer = () =>
      Response.json(
        { status: 429, type: "too_many_requests" },
        { status: 429, headers: { "Retry-After": "40" } },
      );
    renderSection();
    await loaded();
    const before = reads();
    stateAnswer = answer(OFFERED);
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    await waitFor(() =>
      expect(toastInfo).toHaveBeenCalledWith(
        "A check was started less than a minute ago. Try again in a minute.",
      ),
    );
    expect(await screen.findByText("TierPlan v0.4.0 is available.")).toBeTruthy();
    await waitFor(() => expect(checkButton()?.textContent).toBe("Check now"));
    expect(reads()).toBe(before + 1);
    expect(announced()).toBe("");
    expect(toastError).not.toHaveBeenCalled();
  });

  it("reads the state again when the check was turned off, and keeps the focus in the section", async () => {
    checkAnswer = problem(409, "release_check_off");
    renderSection();
    await loaded();
    const button = screen.getByRole("button", { name: "Check now" });
    button.focus();
    stateAnswer = answer({ ...NEVER, enabled: false, storedEnabled: false });
    fireEvent.click(button);
    expect(await screen.findByText("Checking for new TierPlan releases is off.")).toBeTruthy();
    expect(toastInfo).toHaveBeenCalledWith("The release check is off, so nothing was checked.");
    expect(checkButton()).toBeNull();
    expect(document.activeElement).toBe(heading());
    expect(announced()).toBe("");
  });

  it("moves the focus to the heading when the check is turned off elsewhere", async () => {
    stateAnswer = answer(UP_TO_DATE);
    renderSection();
    await loaded();
    screen.getByRole("button", { name: "Check now" }).focus();
    stateAnswer = answer({ ...NEVER, enabled: false, storedEnabled: false });
    await act(() => queryClient.invalidateQueries({ queryKey: ["settings", "releases"] }));
    await waitFor(() => expect(checkButton()).toBeNull());
    expect(document.activeElement).toBe(heading());
  });

  it("forgets what it announced when the check is turned off", async () => {
    checkAnswer = answer(OFFERED, 202);
    renderSection();
    await loaded();
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
    await waitFor(() => expect(announced()).toBe("Check finished. TierPlan v0.4.0 is available."));
    stateAnswer = answer({ ...NEVER, enabled: false, storedEnabled: false });
    await act(() => queryClient.invalidateQueries({ queryKey: ["settings", "releases"] }));
    await waitFor(() => expect(checkButton()).toBeNull());
    // The off state shows no old offer, to a screen reader either (D-20).
    expect(announced()).toBe("");
  });

  it.each([
    ["the server fails", problem(500)],
    ["there is no answer", offline],
  ])("says so and reads the state again when %s", async (_name, failed) => {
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
    expect(announced()).toBe("");
  });
});

// A check the page did not see start: the server's own, or another admin's.
describe("the state while no check is seen running", () => {
  const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
  // Under a fake clock from the start, so that the slow reads are on it too.
  const open = async (body: object) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "setInterval", "clearTimeout", "clearInterval"] });
    stateAnswer = answer(body);
    renderSection();
    await waitUnderFakeClock(() => expect(facts().length).toBeGreaterThan(0));
    await waitUnderFakeClock(() => expect(queryClient.getQueryData(["me"])).toBeTruthy());
    await waitUnderFakeClock(() => expect(queryClient.isFetching()).toBe(0));
    seedNews();
  };

  it.each([
    ["is on", UP_TO_DATE],
    ["is off", { ...NEVER, enabled: false, storedEnabled: false }],
  ])("is read once a minute while the check %s", async (_name, body) => {
    await open(body);
    const before = reads();
    await advance(IDLE_POLL_MS);
    expect(reads()).toBe(before + 1);
    await advance(IDLE_POLL_MS);
    expect(reads()).toBe(before + 2);
    // Nothing new was found, so nothing else is read.
    expect(stale()).toEqual(FRESH);
  });

  it.each(["not_release", "other_source"])(
    "is not read again on a build that never checks (%s)",
    async (unavailableReason) => {
      await open({ ...NEVER, running: "dev", unavailableReason });
      const before = reads();
      await advance(5 * IDLE_POLL_MS);
      expect(reads()).toBe(before);
    },
  );

  it("shows what a check found that went by between two reads, and says nothing of it", async () => {
    await open(UP_TO_DATE);
    // The change of the switch that is not saved yet, and the focus on it.
    const toggle = screen.getByRole("switch");
    fireEvent.click(toggle);
    toggle.focus();
    stateAnswer = answer({ ...OFFERED, lastCheckAt: LATER, lastOkAt: LATER });
    await advance(IDLE_POLL_MS);
    await waitUnderFakeClock(() => expect(lines()).toEqual(["TierPlan v0.4.0 is available."]));
    expect(stale()).toEqual(STALE);
    expect(announced()).toBe("");
    expect(document.activeElement).toBe(toggle);
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.getByText("Saving turns the release check off.")).toBeTruthy();
  });

  it("reads the notes again after such a check, for the same offer", async () => {
    notesAnswer = answer(MISSING_NOTE);
    await open(OFFERED);
    await waitUnderFakeClock(() => screen.getByText(/couldn't get these notes/));
    notesAnswer = answer(ONE_NOTE);
    stateAnswer = answer({ ...OFFERED, lastCheckAt: LATER, lastOkAt: LATER });
    await advance(IDLE_POLL_MS);
    await waitUnderFakeClock(() => screen.getByText("Words of v0.4.0."));
    expect(announced()).toBe("");
  });
});

describe("Skip this version and Undo", () => {
  const skipButton = () => screen.getByRole("button", { name: "Skip this version" });
  const undoButton = () => screen.getByRole("button", { name: "Undo skipping v0.4.0" });
  const writes = () => calls.filter((c) => c.path === "/api/settings/releases/skip");
  // Focused first, as a click in a browser leaves it.
  const press = (button: HTMLElement) => {
    button.focus();
    fireEvent.click(button);
  };
  const open = async (body: object) => {
    stateAnswer = answer(body);
    renderSection();
    await loaded();
    seedNews();
  };

  it("skips the version on the page and hands the focus to Undo", async () => {
    await open(OFFERED);
    press(skipButton());
    await waitFor(() => expect(undoButton()).toBe(document.activeElement));
    expect(skipped).toEqual([{ version: "v0.4.0" }]);
    expect(writes()).toEqual([
      { method: "PUT", path: "/api/settings/releases/skip", csrf: "csrf-1" },
    ]);
    expect(lines()[0]).toBe("TierPlan v0.4.0 is skipped.");
    expect(undoButton().textContent).toBe("Undo");
    expect(toastSuccess).toHaveBeenCalledWith("Skipped TierPlan v0.4.0.");
    expect(stale()).toEqual(STALE);
  });

  it("takes the skip back and hands the focus to Skip this version", async () => {
    await open(SKIPPED);
    press(undoButton());
    await waitFor(() => expect(skipButton()).toBe(document.activeElement));
    expect(writes()).toEqual([
      { method: "DELETE", path: "/api/settings/releases/skip", csrf: "csrf-1" },
    ]);
    expect(undone).toEqual(["?version=v0.4.0"]);
    expect(lines()).toEqual(["TierPlan v0.4.0 is available."]);
    expect(toastSuccess).toHaveBeenCalledWith("TierPlan v0.4.0 is no longer skipped.");
    expect(stale()).toEqual(STALE);
  });

  it("hands the focus to the heading when undoing leaves nothing to skip", async () => {
    undoAnswer = answer(UP_TO_DATE);
    await open({ ...UP_TO_DATE, skip: SKIP });
    press(undoButton());
    await waitFor(() => expect(document.activeElement).toBe(heading()));
    expect(lines()).toEqual(["TierPlan is up to date."]);
  });

  it.each([
    ["Skip this version", OFFERED, skipButton, SKIPPED],
    ["Undo", SKIPPED, undoButton, OFFERED],
  ])(
    "sends one request while %s is out, and keeps its focus",
    async (_name, body, button, after) => {
      let release: (r: Response) => void = () => {};
      const waiting = () => new Promise<Response>((resolve) => (release = resolve));
      skipAnswer = waiting;
      undoAnswer = waiting;
      await open(body);
      const pressed = button();
      press(pressed);
      fireEvent.click(pressed);
      await waitFor(() => expect(pressed.getAttribute("aria-disabled")).toBe("true"));
      fireEvent.click(pressed);
      expect(pressed.hasAttribute("disabled")).toBe(false);
      expect(pressed.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
      expect(document.activeElement).toBe(pressed);
      await act(async () => release(Response.json(after)));
      await waitFor(() => expect(toastSuccess).toHaveBeenCalledTimes(1));
      expect(writes()).toHaveLength(1);
    },
  );

  it("says the version is not offered any more, and reads the state again", async () => {
    skipAnswer = problem(409, "release_not_offered");
    await open(OFFERED);
    stateAnswer = answer(UP_TO_DATE);
    const before = reads();
    press(skipButton());
    expect(await screen.findByText("TierPlan is up to date.")).toBeTruthy();
    expect(toastInfo).toHaveBeenCalledWith("v0.4.0 is no longer offered, so nothing was skipped.");
    expect(reads()).toBe(before + 1);
    expect(document.activeElement).toBe(heading());
    expect(toastSuccess).not.toHaveBeenCalled();
  });

  it("says another version is skipped now, and reads everything again", async () => {
    undoAnswer = problem(409, "release_not_skipped");
    await open(SKIPPED);
    stateAnswer = answer({
      ...OFFERED,
      offer: { version: "v0.4.1" },
      skip: { ...SKIP, version: "v0.4.1" },
    });
    const before = reads();
    press(undoButton());
    expect(await screen.findByText("TierPlan v0.4.1 is skipped.")).toBeTruthy();
    expect(toastInfo).toHaveBeenCalledWith(
      "Another version is skipped now, so nothing was changed.",
    );
    expect(reads()).toBe(before + 1);
    expect(stale()).toEqual(STALE);
    // The button is the undo of the other version now, and still has the focus.
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Undo skipping v0.4.1" }),
    );
    expect(toastSuccess).not.toHaveBeenCalled();
    expect(toastError).not.toHaveBeenCalled();
  });

  // A read brings a newer release to the page before the answer is there.
  const NEWER = "v0.5.0";
  it.each([
    [
      "a skip",
      OFFERED,
      skipButton,
      { ...OFFERED, offer: { version: NEWER } },
      answer(SKIPPED),
      toastSuccess,
      "Skipped TierPlan v0.4.0.",
    ],
    [
      "a skip that was refused",
      OFFERED,
      skipButton,
      { ...OFFERED, offer: { version: NEWER } },
      problem(409, "release_not_offered"),
      toastInfo,
      "v0.4.0 is no longer offered, so nothing was skipped.",
    ],
    [
      "an undo",
      SKIPPED,
      undoButton,
      { ...SKIPPED, offer: { version: NEWER }, skip: { ...SKIP, version: NEWER } },
      answer(OFFERED),
      toastSuccess,
      "TierPlan v0.4.0 is no longer skipped.",
    ],
  ])(
    "names the version that was pressed in the toast of %s",
    async (_name, body, button, meanwhile, end, toast, said) => {
      let release: (r: Response | Promise<Response>) => void = () => {};
      const waiting = () => new Promise<Response>((resolve) => (release = resolve));
      skipAnswer = waiting;
      undoAnswer = waiting;
      await open(body);
      press(button());
      await waitFor(() => expect(writes()).toHaveLength(1));
      stateAnswer = answer(meanwhile);
      await act(() => queryClient.invalidateQueries({ queryKey: ["settings", "releases"] }));
      await waitFor(() => expect(lines()[0]).toContain(NEWER));
      await act(async () => release(end()));
      await waitFor(() => expect(toast).toHaveBeenCalledTimes(1));
      expect(toast).toHaveBeenCalledWith(said);
    },
  );

  const UNREACHABLE = "Can't reach TierPlan. Check your connection and try again.";
  const FAILED = "Something went wrong. Try again.";

  it.each([
    ["the check was turned off", problem(409, "release_check_off"), FAILED],
    ["the server fails", problem(500), FAILED],
    ["there is no answer", offline, UNREACHABLE],
  ])("says so and reads the state again when a skip meets: %s", async (_name, failed, said) => {
    skipAnswer = failed;
    await open(OFFERED);
    const before = reads();
    press(skipButton());
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(said));
    await waitFor(() => expect(reads()).toBe(before + 1));
    await waitFor(() => expect(skipButton().getAttribute("aria-disabled")).toBeNull());
    // It may have gone through after all, and the bell tells of the same release.
    expect(stale()).toEqual(STALE);
  });

  it.each([
    ["the server fails", problem(500), FAILED],
    ["there is no answer", offline, UNREACHABLE],
  ])("says so and reads the state again when an undo meets: %s", async (_name, failed, said) => {
    undoAnswer = failed;
    await open(SKIPPED);
    const before = reads();
    press(undoButton());
    await waitFor(() => expect(toastError).toHaveBeenCalledWith(said));
    await waitFor(() => expect(reads()).toBe(before + 1));
    await waitFor(() => expect(undoButton().getAttribute("aria-disabled")).toBeNull());
    // It may have gone through after all, and the bell tells of the same release.
    expect(stale()).toEqual(STALE);
  });
});

describe("TierPlanUpdates, while proxies and agents update", () => {
  it("has a line and the way to the progress page instead of the Update button", async () => {
    me = makeMe({
      instanceAdmin: true,
      permissions: {
        global: ["settings.read", "settings.write", "self_update.manage"],
        environments: {},
      },
    });
    stateAnswer = answer(OFFERED);
    selfUpdateAnswer = answer({
      button: "show",
      inProgress: null,
      download: null,
      last: null,
      progress: { state: "running", hasRows: true, to: "v0.3.0" },
    });
    render(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <TestRouter path="/settings/about">
            <TierPlanUpdates />
          </TestRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );
    await loaded();
    const said = section().getByText(
      "TierPlan is still updating proxies and agents. You can update again when that has finished.",
    );
    expect(said.textContent).toContain("View update progress");
    expect(section().getByRole("link", { name: "View update progress" }).getAttribute("href")).toBe(
      "/settings/about/update-progress#update-progress",
    );
    expect(section().queryByRole("button", { name: "Update to v0.4.0" })).toBeNull();
  });
});
