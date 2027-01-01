// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import {
  type ReadinessInfo,
  readinessQuery,
  type SelfUpdateInfo,
  useWatchedUpdate,
  watchUpdate,
} from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import "@/i18n";
import { resetUpdatingForTests } from "@/lib/updating";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { settled } from "@/test-settle";

// The password, the start and every refusal of it (SELF-03, SELF-09; D-01 to D-04, D-09; the UI
// spec's "Password and start", "Refusals" and "Start refusals"). Its sentences are written out in
// full.

const ADMIN = makeMe({ instanceAdmin: true });
const CHECKED_AT = "2026-12-27T08:00:00Z";
const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.5.0",
  unavailableReason: "",
  offer: { version: "v0.5.1" },
  skip: null,
  blocked: null,
  lastErrorCode: "",
  checking: false,
  lastCheckAt: CHECKED_AT,
  lastOkAt: CHECKED_AT,
};
const IDLE: SelfUpdateInfo = { button: "show", inProgress: null, download: null, last: null };
const NO_PLAN = { environments: [], skipped: [], manual: [] };

type Check = ReadinessInfo["checks"][number];

const CHECKS: Check[] = ["socket", "space", "idle", "verified", "pulled"].map((id) => ({
  id,
  state: "passed",
  reason: "",
  free: 0,
  needed: 0,
  dir: "",
  path: "",
  node: "",
  service: "",
  command: "",
  busy: [],
}));
const BUSY = CHECKS.map((c) =>
  c.id === "idle"
    ? { ...c, state: "failed", reason: "busy", busy: [{ kind: "job", count: 1 }] }
    : c,
);
const IMAGE = `ghcr.io/ianglennon/tierplan:0.5.1@sha256:${"a1".repeat(32)}`;
const READY: ReadinessInfo = {
  capability: "yes",
  target: { version: "v0.5.1", skipped: false, image: IMAGE, rolledBack: null },
  noTarget: "",
  checks: CHECKS,
  confirmation: "confirm-1",
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
};

// A made-up password that would be noticed wherever it was kept. No assertion prints it.
const CANARY = "canary-7Qm2-never-kept";

let releases: typeof RELEASES;
let readinessAnswer: () => Response | Promise<Response>;
let startAnswer: () => Response | Promise<Response>;
let calls: { method: string; path: string }[];
let sent: Record<string, unknown>[];

const problem =
  (status: number, type?: string, more: object = {}) =>
  () =>
    Response.json(
      { status, title: "Refused", ...(type ? { type } : {}), ...more },
      { status, headers: { "Content-Type": "application/problem+json" } },
    );
const STARTED = () =>
  Response.json(
    { updateId: "up-1", jobId: "job-1", statusUrl: "/api/jobs/job-1", giveUpAfterSeconds: 900 },
    { status: 202 },
  );
const WRONG_PASSWORD = problem(422, "validation_failed", {
  errors: [{ location: "body.currentPassword", message: "current_password_incorrect" }],
});

function held() {
  let release = (_: Response) => {};
  const answer = () =>
    new Promise<Response>((resolve) => {
      release = resolve;
    });
  return { answer, release: (response: Response) => act(async () => release(response)) };
}

beforeEach(() => {
  releases = RELEASES;
  readinessAnswer = () => Response.json(READY);
  startAnswer = STARTED;
  calls = [];
  sent = [];
  watchUpdate(null);
  setCsrfToken("csrf");
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push({ method: req.method, path });
      if (path === "/api/me") return Response.json(ADMIN);
      if (path === "/api/settings/releases") return Response.json(releases);
      if (path === "/api/settings/releases/notes") {
        return Response.json({ releases: [], olderOmitted: false });
      }
      if (path === "/api/settings/self-update") return Response.json(IDLE);
      if (path === "/api/settings/update-readiness") return readinessAnswer();
      // Nothing else to update: what the list says is update-rest.test.tsx's.
      if (path === "/api/settings/self-update/rollout/plan") return Response.json(NO_PLAN);
      if (path === "/api/settings/self-update/start") {
        sent.push(await req.clone().json());
        return startAnswer();
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  queryClient.clear();
  setCsrfToken(null);
  resetUpdatingForTests();
});

const WATCHED = { updateId: "up-1", version: "v0.5.1", giveUpAfterSeconds: 900 };

let watched: unknown;
function Watcher() {
  watched = useWatchedUpdate();
  return null;
}

const dialog = () => screen.getByRole("dialog");
const closed = () => waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
const idle = () => act(() => settled(queryClient));
const count = (path: string) => calls.filter((c) => c.path === path).length;
const readinessReads = () => count("/api/settings/update-readiness");
const stateReads = () => count("/api/settings/self-update");
const starts = () => count("/api/settings/self-update/start");

async function open() {
  render(
    <QueryClientProvider client={queryClient}>
      <TestRouter>
        <TooltipProvider>
          <TierPlanUpdates />
          <Watcher />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
  const button = await screen.findByRole("button", { name: "Update to v0.5.1" });
  fireEvent.click(button);
  await screen.findByRole("dialog");
  await idle();
}

const field = () =>
  dialog().querySelector('input[autocomplete="current-password"]') as HTMLInputElement | null;
const password = () => field() as HTMLInputElement;
const type = (value: string) => fireEvent.change(password(), { target: { value } });
const button = (name: string) => within(dialog()).getByRole("button", { name });
const startButton = () => button("Update now") as HTMLButtonElement;
const footer = () =>
  Array.from(dialog().querySelectorAll('[data-slot="dialog-footer"] button'), (b) => b.textContent);
const alerts = () =>
  Array.from(dialog().querySelectorAll('[data-slot="alert"]'), (a) => a.textContent);
const fieldError = () => dialog().querySelector('[data-slot="field-error"]')?.textContent ?? null;
const listed = () =>
  Array.from(
    dialog().querySelectorAll('[data-slot="update-checks"] > ul > li'),
    (li) => li.querySelector("p")?.textContent,
  );
async function start(value = CANARY) {
  type(value);
  fireEvent.click(startButton());
  await waitFor(() => expect(starts()).toBeGreaterThan(0));
  await idle();
}
const unloadAsked = () => {
  const event = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(event);
  return event.defaultPrevented;
};

const OFFER_CHANGED =
  "The release on offer changed while this window was open. Nothing was started. Check the new version, then try again.";
const RUNNING = "An update is already running. Nothing more was started.";
const NOT_ALLOWED = "You don't have permission to update TierPlan. Nothing was started.";
const OTHER =
  "TierPlan couldn't start the update. Nothing was started. The server log has the error.";

describe("the password and the start", () => {
  it("asks for the password with Keep and Update now once all checks passed", async () => {
    await open();
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    expect(startButton().dataset.variant).toBe("default");
    expect(within(dialog()).getByLabelText("Your password")).toBe(password());
    expect(
      within(dialog()).getByText("Enter your current password to start the update."),
    ).toBeTruthy();
    expect(within(dialog()).getByRole("button", { name: "Show password" })).toBeTruthy();
    // Enter in the field submits the form that the footer's button belongs to.
    expect(password().form).not.toBeNull();
    expect(startButton().form).toBe(password().form);
    expect(startButton().type).toBe("submit");
    expect(unloadAsked()).toBe(false);
  });

  it("says that the field is empty and sends nothing", async () => {
    await open();
    fireEvent.click(startButton());
    expect(fieldError()).toBe("Enter your password.");
    expect(document.activeElement).toBe(password());
    expect(password().getAttribute("aria-invalid")).toBe("true");
    await idle();
    expect(starts()).toBe(0);
  });

  it("sends one request for two presses, with the password and the confirmation alone", async () => {
    const out = held();
    startAnswer = out.answer;
    await open();
    type(CANARY);
    fireEvent.click(startButton());
    fireEvent.submit(password().form as HTMLFormElement);
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(Object.keys(sent[0] ?? {}).sort()).toEqual(["confirmation", "currentPassword"]);
    expect(sent[0]?.currentPassword === CANARY).toBe(true);
    expect(sent[0]?.confirmation).toBe("confirm-1");
    await out.release(STARTED());
    await closed();
    expect(starts()).toBe(1);
  });

  it("holds the dialog while the request is out", async () => {
    const out = held();
    startAnswer = out.answer;
    await open();
    type(CANARY);
    fireEvent.submit(password().form as HTMLFormElement);
    await waitFor(() => expect(starts()).toBe(1));

    expect(footer()).toEqual(["Keep v0.5.0", "Starting…"]);
    expect((button("Keep v0.5.0") as HTMLButtonElement).disabled).toBe(true);
    const busy = button("Starting…") as HTMLButtonElement;
    expect(busy.disabled).toBe(false);
    expect(busy.getAttribute("aria-disabled")).toBe("true");
    expect((password().closest("fieldset") as HTMLFieldSetElement).disabled).toBe(true);
    expect(
      within(dialog()).getByText(
        "Waiting for running requests to finish, then checking once more.",
      ),
    ).toBeTruthy();
    expect(unloadAsked()).toBe(true);

    fireEvent.keyDown(dialog(), { key: "Escape" });
    const overlay = document.querySelector('[data-slot="dialog-overlay"]') as HTMLElement;
    fireEvent.pointerDown(overlay, { button: 0 });
    fireEvent.click(overlay);
    expect(screen.queryByRole("dialog")).not.toBeNull();

    // A read that says that changes are held does not take the form away.
    readinessAnswer = problem(503, "updating");
    await act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));
    expect(footer()).toEqual(["Keep v0.5.0", "Starting…"]);

    // Nor does another release, and nothing says that nothing was started while that is not known.
    readinessAnswer = () => Response.json({ ...READY, confirmation: "confirm-2" });
    await act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));
    await idle();
    expect(alerts()).toEqual([]);
    expect(footer()).toEqual(["Keep v0.5.0", "Starting…"]);

    await out.release(STARTED());
    await closed();
    expect(unloadAsked()).toBe(false);
  });
});

interface Refused {
  name: string;
  answer: () => Response;
  alert?: string;
  error?: string;
  focus: "field" | "alert" | "Close" | "Update now";
}

describe("a refusal", () => {
  it.each<Refused>([
    {
      name: "a wrong password",
      answer: WRONG_PASSWORD,
      error: "That password isn't right.",
      focus: "field",
    },
    {
      name: "429 rate_limited",
      answer: problem(429, "rate_limited", { detail: "Too many attempts." }),
      alert: "Too many password attempts. Wait a minute and try again.",
      focus: "field",
    },
    {
      name: "409 busy",
      answer: problem(409, "busy"),
      alert:
        "Some work didn't finish in time, so the update didn't start. Nothing was changed. Wait a moment and try again.",
      focus: "Update now",
    },
    {
      name: "409 release_not_verified",
      answer: problem(409, "release_not_verified"),
      alert:
        "TierPlan couldn't verify the signature of v0.5.1, so it won't install it. Nothing was started.",
      focus: "alert",
    },
    {
      name: "409 image_settings_unreadable",
      answer: problem(409, "image_settings_unreadable"),
      alert:
        "TierPlan couldn't read the settings of the image it runs from, so it can't copy your container safely. Nothing was started. Update by hand with the steps in About.",
      focus: "alert",
    },
    {
      name: "409 data_volume_unsupported",
      answer: problem(409, "data_volume_unsupported"),
      alert:
        "The volume that holds TierPlan's data doesn't support something a one-click update needs. Nothing was started. Update by hand with the steps in About.",
      focus: "alert",
    },
    {
      name: "409 self_update_unavailable",
      answer: problem(409, "self_update_unavailable"),
      alert: OTHER,
      focus: "alert",
    },
    {
      name: "422 without the password's field",
      answer: problem(422, "validation_failed", {
        errors: [{ location: "body.currentPassword", message: "too_long" }],
      }),
      alert: OTHER,
      focus: "alert",
    },
    { name: "500 without a type", answer: problem(500), alert: OTHER, focus: "alert" },
  ])("of $name is told in its own words and leaves no password", async (row) => {
    startAnswer = row.answer;
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual(row.alert ? [row.alert] : []);
    expect(fieldError()).toBe(row.error ?? null);
    expect(password().value === "").toBe(true);
    expect(readinessReads()).toBe(before + 1);
    expect(starts()).toBe(1);
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    const at = {
      field: () => password(),
      alert: () => dialog().querySelector('[data-slot="alert"]'),
      Close: () => button("Close"),
      "Update now": () => startButton(),
    }[row.focus]();
    expect(document.activeElement === at).toBe(true);
    // The dialog is free again.
    expect(unloadAsked()).toBe(false);
  });

  it("of 409 offer_changed shows the new target and puts the focus on the alert", async () => {
    startAnswer = () => {
      readinessAnswer = () =>
        Response.json({
          ...READY,
          target: { ...READY.target, version: "v0.5.2" },
          confirmation: "confirm-2",
        });
      releases = { ...RELEASES, offer: { version: "v0.5.2" } };
      return problem(409, "offer_changed")();
    };
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual([OFFER_CHANGED]);
    expect(dialog().querySelector('[data-slot="dialog-title"]')?.textContent).toBe(
      "Update TierPlan to v0.5.2",
    );
    expect(password().value === "").toBe(true);
    expect(readinessReads()).toBe(before + 1);
    expect(document.activeElement).toBe(dialog().querySelector('[data-slot="alert"]'));
  });

  it.each([
    ["409 update_in_progress", problem(409, "update_in_progress")],
    ["503 updating", problem(503, "updating")],
  ])("of %s ends in the running stage with the focus on Close", async (_name, answer) => {
    startAnswer = () => {
      // What a held server says of readiness from then on.
      readinessAnswer = problem(503, "updating");
      return answer();
    };
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual([RUNNING]);
    expect(within(dialog()).queryByText("Couldn't check whether TierPlan is ready.")).toBeNull();
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(readinessReads()).toBe(before + 1);
    expect(document.activeElement).toBe(button("Close"));
  });

  it("of 409 not_ready lists the checks it carries", async () => {
    startAnswer = problem(409, "not_ready", { checks: BUSY });
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual(["TierPlan isn't ready to update. Nothing was started."]);
    // The read after it passes again; the checks of the refusal stay until a person asks.
    expect(readinessReads()).toBe(before + 1);
    expect(listed()).toEqual(["Failed: Something is in progress."]);
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(document.activeElement).toBe(dialog().querySelector('[data-slot="alert"]'));

    fireEvent.click(button("Check again"));
    await idle();
    expect(alerts()).toEqual([]);
    expect(listed()).toEqual([]);
    expect(password().value === "").toBe(true);
  });

  // A node demoted while the start waits for running requests answers not_ready with every check
  // passed: the capability is the reason, and the read after the refusal says so.
  it("of 409 not_ready without a failed check ends at what the install can't do", async () => {
    startAnswer = () => {
      readinessAnswer = () => Response.json({ ...READY, capability: "no" });
      return problem(409, "not_ready", { checks: CHECKS })();
    };
    await open();
    await start();
    expect(alerts()).toEqual(["TierPlan isn't ready to update. Nothing was started."]);
    expect(dialog().textContent).toContain(
      "This install can't be updated in one click. See How TierPlan was installed.",
    );
    expect(listed()).toEqual([]);
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
  });

  // C-WR-03: a Docker that did not answer is a passing fault. The dialog stays as it was, so that the
  // person can try again, also while Docker is still away.
  it("of 409 install_unreadable keeps the password field and the button", async () => {
    startAnswer = () => {
      readinessAnswer = () =>
        Response.json({
          ...READY,
          capability: "unknown",
          checks: CHECKS.map((c) =>
            c.id === "socket" ? { ...c, state: "unknown", reason: "engine_no_answer" } : c,
          ),
        });
      return problem(409, "install_unreadable")();
    };
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual([
      "Docker didn't answer, so TierPlan couldn't read how it's installed. Nothing was started. Try again.",
    ]);
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    expect(password().value === "").toBe(true);
    expect(document.activeElement).toBe(password());
    // Reading readiness now would take the field away.
    expect(readinessReads()).toBe(before);

    startAnswer = STARTED;
    await start();
    expect(starts()).toBe(2);
  });

  it("of 409 shape_unsupported takes the password field away", async () => {
    startAnswer = problem(409, "shape_unsupported");
    await open();
    await start();
    expect(alerts()).toEqual([
      "This install can't be updated in one click. Nothing was started. How TierPlan was installed says why.",
    ]);
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(document.activeElement).toBe(button("Close"));
  });

  it.each([
    ["with a type", problem(403, "forbidden")],
    ["with none", problem(403)],
    ["of the CSRF check", problem(403, "csrf_failed")],
  ])("of 403 %s puts the focus on Close", async (_name, answer) => {
    startAnswer = answer;
    await open();
    const before = readinessReads();
    await start();
    expect(alerts()).toEqual([NOT_ALLOWED]);
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
    expect(readinessReads()).toBe(before + 1);
    expect(document.activeElement).toBe(button("Close"));
  });
});

describe("a start refused while the last update still runs", () => {
  const SAYS =
    "The last update is still running on your proxies and agents. Nothing was started. You can update again when it has finished.";

  it("is told with its link, without a password, and leaves only Close", async () => {
    startAnswer = problem(409, "rollout_running");
    await open();
    await start();
    const alert = dialog().querySelector('[data-slot="alert"]') as HTMLElement;
    expect(alert.querySelector('[data-slot="alert-description"]')?.textContent).toBe(
      `${SAYS}View update progress`,
    );
    expect(alerts()).toHaveLength(1);
    expect(document.activeElement).toBe(alert);
    expect(field()).toBeNull();
    expect(footer()).toEqual(["Close"]);
    // Nothing else of the dialog speaks of a start.
    expect(within(dialog()).queryByText("An update is already running.")).toBeNull();
    expect(dialog().querySelector('[data-slot="update-rest"]')).toBeNull();
    expect(dialog().querySelector('[data-slot="update-checks"]')).toBeNull();
    expect(starts()).toBe(1);
  });

  it("links to the progress page, and the link closes the dialog", async () => {
    startAnswer = problem(409, "rollout_running");
    await open();
    await start();
    const link = within(dialog()).getByRole("link", { name: "View update progress" });
    expect(link.getAttribute("href")).toBe("/settings/about/update-progress#update-progress");
    fireEvent.click(link);
    await closed();
  });

  it("has no such link after another refusal", async () => {
    startAnswer = problem(409, "busy");
    await open();
    await start();
    expect(within(dialog()).queryByRole("link", { name: "View update progress" })).toBeNull();
  });
});

describe("an offer that changes while a password is typed", () => {
  it.each([
    ["another version", { version: "v0.5.2", image: IMAGE.replace("0.5.1", "0.5.2") }],
    ["another digest", { version: "v0.5.1", image: IMAGE.replace(/a1/g, "b2") }],
  ])("to %s empties the field before anything can be sent", async (_name, over) => {
    await open();
    type(CANARY);
    readinessAnswer = () =>
      Response.json({
        ...READY,
        target: { ...READY.target, ...over },
        confirmation: "confirm-2",
      });
    await act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));
    await waitFor(() => expect(alerts()).toEqual([OFFER_CHANGED]));
    // The field is back once what else gets updated has been read for that release.
    await idle();
    expect(password().value === "").toBe(true);
    await start("another one");
    await closed();
    expect(sent).toHaveLength(1);
    expect(sent[0]?.confirmation).toBe("confirm-2");
    expect(sent[0]?.currentPassword).toBe("another one");
  });

  it("is no longer told once the start was pressed again", async () => {
    await open();
    readinessAnswer = () => Response.json({ ...READY, confirmation: "confirm-2" });
    await act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));
    await waitFor(() => expect(alerts()).toEqual([OFFER_CHANGED]));
    await idle();
    startAnswer = WRONG_PASSWORD;
    await start("wrong");
    expect(alerts()).toEqual([]);
    expect(fieldError()).toBe("That password isn't right.");
  });
});

describe("what follows the start", () => {
  it("closes the dialog on 202 and watches the update", async () => {
    await open();
    expect(watched).toBeNull();
    const before = stateReads();
    await start();
    await closed();
    expect(watched).toEqual({ ...WATCHED, shape: "docker_run" });
    // The state is read again, so that the page follows.
    expect(stateReads()).toBe(before + 1);
  });

  it.each([
    ["the connection dropped", () => Promise.reject(new TypeError("offline"))],
    ["a proxy stopped waiting", () => new Response("", { status: 504 })],
    // D-WR-02: a proxy can word its timeout as a problem, which is not TierPlan's refusal.
    [
      "a proxy words its timeout as a problem",
      problem(504, undefined, { title: "Gateway Timeout" }),
    ],
    ["a proxy had no server", () => new Response("<h1>Bad gateway</h1>", { status: 502 })],
    ["a proxy failed by itself", () => new Response("<h1>Error</h1>", { status: 500 })],
    ["a proxy answered 202 by itself", () => new Response("<p>ok</p>", { status: 202 })],
  ])("never says that it failed when %s", async (_name, answer) => {
    startAnswer = answer as () => Response | Promise<Response>;
    await open();
    const before = stateReads();
    await start();
    await closed();
    expect(watched).toEqual({ unknown: true, version: "v0.5.1", shape: "docker_run" });
    expect(document.body.textContent).not.toContain("Nothing was started");
    expect(screen.queryByRole("alert")).toBeNull();
    expect(stateReads()).toBe(before + 1);
  });

  // The shape that goes with the confirmation is the one the waiting screen is given.
  it.each(["compose", "swarm_stack", "swarm_service"])(
    "hands the shape %s to the watch",
    async (shape) => {
      readinessAnswer = () => Response.json({ ...READY, shape });
      await open();
      await start();
      await closed();
      expect(watched).toEqual({ ...WATCHED, shape });
    },
  );

  it("hands over the shape of the press, whatever is read while the start is out", async () => {
    const out = held();
    startAnswer = out.answer;
    readinessAnswer = () => Response.json({ ...READY, shape: "swarm_stack" });
    await open();
    type(CANARY);
    fireEvent.click(startButton());
    await waitFor(() => expect(starts()).toBe(1));
    readinessAnswer = () => Response.json({ ...READY, shape: "compose" });
    await act(() => queryClient.refetchQueries({ queryKey: readinessQuery.queryKey }));
    await out.release(STARTED());
    expect(watched).toEqual({ ...WATCHED, shape: "swarm_stack" });
  });

  it("watches the update although the page was left while the request was out", async () => {
    const out = held();
    startAnswer = out.answer;
    await open();
    type(CANARY);
    fireEvent.click(startButton());
    await waitFor(() => expect(starts()).toBe(1));
    cleanup();
    await out.release(STARTED());
    render(<Watcher />);
    expect(watched).toEqual({ ...WATCHED, shape: "docker_run" });
  });
});

describe("the password", () => {
  // Every place a page can keep a string, as one text.
  const kept = () =>
    [
      JSON.stringify(
        queryClient
          .getQueryCache()
          .getAll()
          .map((query) => [query.queryKey, query.state.data, String(query.state.error)]),
      ),
      JSON.stringify(
        queryClient
          .getMutationCache()
          .getAll()
          .map((mutation) => mutation.state),
      ),
      JSON.stringify(window.localStorage),
      JSON.stringify(window.sessionStorage),
      JSON.stringify(watched),
      window.location.href,
      document.cookie,
      document.documentElement.outerHTML,
      ...Array.from(document.querySelectorAll("input"), (input) => input.value),
    ].join("\n");
  const nowhere = () => expect(kept().includes(CANARY), "the password was kept").toBe(false);

  it.each([
    ["a start", STARTED],
    ["a refusal", WRONG_PASSWORD],
    ["no answer", () => new Response("", { status: 504 })],
  ])("is nowhere after %s and after closing", async (_name, answer) => {
    const logs = (["log", "info", "warn", "error", "debug"] as const).map((level) =>
      vi.spyOn(console, level),
    );
    startAnswer = answer;
    await open();
    await start();
    nowhere();
    const still = screen.queryByRole("dialog");
    if (still) {
      fireEvent.click(within(still).getByRole("button", { name: "Keep v0.5.0" }));
      await closed();
      nowhere();
    }
    const logged = logs.flatMap((spy) => spy.mock.calls).map((args) => args.join(" "));
    expect(
      logged.some((line) => line.includes(CANARY)),
      "the password was logged",
    ).toBe(false);
  });

  it("is dropped with the form when the dialog is closed", async () => {
    await open();
    type(CANARY);
    nowhereButTheField();
    fireEvent.click(button("Keep v0.5.0"));
    await closed();
    nowhere();
    fireEvent.click(screen.getByRole("button", { name: "Update to v0.5.1" }));
    await screen.findByRole("dialog");
    await idle();
    expect(password().value === "").toBe(true);
  });

  // While it is typed it is in the field and not in the markup.
  function nowhereButTheField() {
    expect(document.documentElement.outerHTML.includes(CANARY), "in the markup").toBe(false);
  }
});
