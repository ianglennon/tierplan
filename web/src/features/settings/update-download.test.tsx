// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import {
  downloadJobKey,
  type JobInfo,
  type ReadinessInfo,
  type SelfUpdateInfo,
  selfUpdateQuery,
} from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TierPlanUpdates } from "@/features/settings/tierplan-updates";
import "@/i18n";
import { resetUpdatingForTests } from "@/lib/updating";
import { makeMe } from "@/test-me";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The download inside the update dialog (SELF-03; D-07, D-09; the UI spec's stages 6 and 8 and its
// "Download block"). The image is downloaded on a press, followed and cancelled, and its end starts
// nothing. Its sentences are written out in full.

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

type Check = ReadinessInfo["checks"][number];
type Id = "socket" | "space" | "idle" | "verified" | "pulled";

const passed = (id: Id): Check => ({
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
});
const IMAGE = `ghcr.io/ianglennon/tierplan:0.5.1@sha256:${"a1".repeat(32)}`;
const PULL = `docker pull ${IMAGE}`;
const NOT_PULLED: Check = {
  ...passed("pulled"),
  state: "failed",
  reason: "not_pulled",
  command: PULL,
};
const BUSY: Check = {
  ...passed("idle"),
  state: "failed",
  reason: "busy",
  busy: [{ kind: "job", count: 1 }],
};
const IDS: Id[] = ["socket", "space", "idle", "verified", "pulled"];
const checks = (...other: Check[]) => IDS.map((id) => other.find((c) => c.id === id) ?? passed(id));

const READY: ReadinessInfo = {
  capability: "yes",
  target: { version: "v0.5.1", skipped: false, image: IMAGE, rolledBack: null },
  noTarget: "",
  checks: checks(),
  confirmation: "confirm-v0.5.1",
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
};
const MISSING: ReadinessInfo = { ...READY, checks: checks(NOT_PULLED) };

const IDLE: SelfUpdateInfo = { button: "show", inProgress: null, download: null, last: null };
type State = NonNullable<SelfUpdateInfo["download"]>["state"];
const downloadIs = (state: State, jobId = "job-1"): SelfUpdateInfo => ({
  ...IDLE,
  download: { jobId, version: "v0.5.1", state },
});

interface Item {
  state?: string;
  code?: string;
  phase?: string;
  current?: number;
  total?: number;
}

const job = (state: State, item: Item = {}, jobId = "job-1"): JobInfo => ({
  id: jobId,
  kind: "self_update_download",
  envId: "",
  state,
  createdAt: CHECKED_AT,
  finishedAt: state === "running" ? "" : CHECKED_AT,
  items: [
    {
      id: "v0.5.1",
      label: "TierPlan 0.5.1",
      parent: "",
      kind: "",
      state: (item.state ?? (state === "running" ? "running" : state)) as "running",
      code: item.code ?? "",
      message: "",
      detail: "",
      current: item.current ?? 0,
      total: item.total ?? 0,
      unit: item.total ? "bytes" : "",
      done: 0,
      count: 0,
      result: item.phase ? { phase: item.phase } : {},
    },
  ],
});

type Answer = () => Response | Promise<Response>;

let stateAnswer: Answer;
let readinessAnswer: Answer;
let jobAnswer: Answer;
let startAnswer: Answer;
let cancelAnswer: Answer;
let calls: { method: string; path: string; body: string }[];

const answer =
  (body: unknown, status = 200): Answer =>
  () =>
    Response.json(body, { status });
const problem = (status: number, type: string): Answer => answer({ status, type }, status);
const dropped: Answer = () => Promise.reject(new TypeError("connection dropped"));
const never: Answer = () => new Promise<Response>(() => {});

// What the server holds from now on: the state route and the job route tell the same.
function serverHas(state: State, item: Item = {}, jobId = "job-1") {
  stateAnswer = answer(downloadIs(state, jobId));
  jobAnswer = answer(job(state, item, jobId));
}

beforeEach(() => {
  stateAnswer = answer(IDLE);
  readinessAnswer = answer(MISSING);
  jobAnswer = answer(job("running", { phase: "signature" }));
  startAnswer = () => {
    serverHas("running", { phase: "signature" });
    return Response.json({ jobId: "job-1", statusUrl: "/api/jobs/job-1" }, { status: 202 });
  };
  cancelAnswer = () => {
    serverHas("cancelled", { code: "cancelled" });
    return Response.json(job("cancelled", { code: "cancelled" }));
  };
  calls = [];
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      // Recorded at once, so that a count made right after the clock moved has it.
      const call = { method: req.method, path, body: "" };
      calls.push(call);
      call.body = await req.clone().text();
      if (path === "/api/me") return Response.json(ADMIN);
      if (path === "/api/settings/releases") return Response.json(RELEASES);
      if (path === "/api/settings/releases/notes") {
        return Response.json({ releases: [], olderOmitted: false });
      }
      if (path === "/api/settings/self-update") return stateAnswer();
      if (path === "/api/settings/update-readiness") return readinessAnswer();
      // Nothing else to update: what the list says is update-rest.test.tsx's.
      if (path === "/api/settings/self-update/rollout/plan") {
        return Response.json({ environments: [], skipped: [], manual: [] });
      }
      if (path === "/api/settings/self-update/download") return startAnswer();
      if (path.endsWith("/cancel")) return cancelAnswer();
      if (path.startsWith("/api/jobs/")) return jobAnswer();
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  queryClient.clear();
  resetUpdatingForTests();
});

const renderPage = () =>
  render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TierPlanUpdates />
      </TooltipProvider>
    </QueryClientProvider>,
  );

const dialog = () => screen.getByRole("dialog");
const idle = () => act(() => settled(queryClient));

async function press() {
  fireEvent.click(await screen.findByRole("button", { name: "Update to v0.5.1" }));
  await screen.findByRole("dialog");
}

async function open() {
  const view = renderPage();
  await press();
  await idle();
  return view;
}

async function close(name: string) {
  fireEvent.click(within(dialog()).getByRole("button", { name }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
}

const button = (name: string) => within(dialog()).getByRole("button", { name });
const footer = () =>
  Array.from(dialog().querySelectorAll('[data-slot="dialog-footer"] button'), (b) => b.textContent);
const block = () => dialog().querySelector('[data-slot="update-download"]') as HTMLElement | null;
const said = () => dialog().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const alerts = () =>
  within(dialog())
    .queryAllByRole("alert")
    .map((a) => a.textContent);
const bar = () => within(dialog()).queryByRole("progressbar");
const passwordField = () => dialog().querySelector('input[autocomplete="current-password"]');
const inDialog = (text: string) => within(dialog()).queryByText(text);
const sent = () => calls.filter((c) => c.method !== "GET").map((c) => `${c.method} ${c.path}`);
const reads = (path: string) => calls.filter((c) => c.method === "GET" && c.path === path).length;
const jobReads = () => reads("/api/jobs/job-1");

const readState = () =>
  act(() => queryClient.refetchQueries({ queryKey: selfUpdateQuery.queryKey }));
const readJob = () => act(() => queryClient.refetchQueries({ queryKey: downloadJobKey("job-1") }));

const NEEDED =
  "TierPlan needs to download the image first. Nothing changes until you start the update.";
const SIGNATURE = "Checking the signature…";
const DOWNLOADING = "Downloading v0.5.1…";
const CANCELLED = "Download cancelled.";
const FINISHED = "Download finished.";
const FINISHED_PASSWORD = "Download finished. Enter your password to start the update.";
const LOST = "Lost touch with TierPlan. Checking again…";
const UNCONFIRMED = "TierPlan didn't confirm the cancel. Choose Cancel download to send it again.";

const why = (sentence: string) => `Couldn't download v0.5.1. ${sentence}`;

const ROW_8 = ["Keep v0.5.0", "Download v0.5.1"];
const ROW_8_AGAIN = ["Keep v0.5.0", "Download again"];
const ROW_6 = ["Close", "Cancel download"];
const START = "POST /api/settings/self-update/download";
const CANCEL = "POST /api/settings/self-update/download/job-1/cancel";

// Presses Download and waits for the row of a running download.
async function download() {
  fireEvent.click(button("Download v0.5.1"));
  await waitFor(() => expect(footer()).toEqual(ROW_6));
  await idle();
}

describe("the image is not on the host", () => {
  it("offers the download, without a password and without the check that says the same", async () => {
    await open();
    expect(inDialog(NEEDED)).not.toBeNull();
    expect(footer()).toEqual(ROW_8);
    expect(button("Download v0.5.1").dataset.variant).toBe("default");
    expect(passwordField()).toBeNull();
    expect(inDialog(PULL)).toBeNull();
    // Nothing else is listed, and it can't be said that all passed.
    expect(dialog().querySelector('[data-slot="update-checks"]')).toBeNull();
    expect(inDialog("All checks passed.")).toBeNull();
    expect(bar()).toBeNull();
    expect(sent()).toEqual([]);
  });

  it("still lists the other checks that did not pass", async () => {
    readinessAnswer = answer({ ...READY, checks: checks(NOT_PULLED, BUSY) });
    await open();
    expect(footer()).toEqual(ROW_8);
    const listed = dialog().querySelectorAll('[data-slot="update-checks"] > ul > li');
    expect(listed).toHaveLength(1);
    expect(listed[0]?.textContent).toContain("Something is in progress.");
  });

  it("stacks the footer's buttons on a narrow screen", async () => {
    await open();
    const classes = dialog().querySelector('[data-slot="dialog-footer"]')?.className.split(" ");
    expect(classes).toContain("flex-col-reverse");
    expect(classes).toContain("sm:flex-row");
  });

  it("is offered again when a download ended well and the image is gone", async () => {
    serverHas("done", { phase: "download" });
    await open();
    expect(footer()).toEqual(ROW_8);
    expect(alerts()).toEqual([]);
    expect(inDialog(CANCELLED)).toBeNull();
    expect(said()).not.toContain(FINISHED);
  });
});

describe("a download", () => {
  it("is started by one POST without a body, and shows its row", async () => {
    await open();
    let release = () => {};
    const answered = startAnswer;
    startAnswer = () =>
      new Promise<Response>((resolve) => {
        release = () => resolve(answered());
      });
    const main = button("Download v0.5.1");
    act(() => main.focus());
    fireEvent.click(main);
    fireEvent.click(main);
    await waitFor(() => expect(main.getAttribute("aria-disabled")).toBe("true"));
    expect(document.activeElement).toBe(main);
    await act(async () => release());
    await waitFor(() => expect(footer()).toEqual(ROW_6));
    await idle();
    expect(sent()).toEqual([START]);
    expect(calls.find((c) => c.method === "POST")?.body).toBe("");
    expect(inDialog(SIGNATURE)).not.toBeNull();
    expect(inDialog(NEEDED)).toBeNull();
    expect(button("Cancel download").dataset.variant).toBe("outline");
    expect(said()).toBe(DOWNLOADING);
    expect(dialog().contains(document.activeElement)).toBe(true);
  });

  it("brings what a press led to into view, with the count once it is there", async () => {
    // What the block held each time it was scrolled to.
    const held: string[] = [];
    vi.spyOn(Element.prototype, "scrollIntoView").mockImplementation(function (this: Element) {
      held.push(this.textContent ?? "");
    });
    let release = () => {};
    jobAnswer = () =>
      new Promise<Response>((resolve) => {
        release = () =>
          resolve(Response.json(job("running", { phase: "download", current: 1, total: 4 })));
      });
    startAnswer = () => {
      stateAnswer = answer(downloadIs("running"));
      return Response.json({ jobId: "job-1" }, { status: 202 });
    };
    await open();
    // A dialog that was only opened stays at its top.
    expect(held).toEqual([]);

    fireEvent.click(button("Download v0.5.1"));
    await waitFor(() => expect(held.at(-1)).toContain(SIGNATURE));
    await act(async () => release());
    await waitFor(() => expect(held.at(-1)).toContain("1 B of 4 B"));
  });

  it("reads the state again, so that the page goes on asking", async () => {
    await open();
    const before = reads("/api/settings/self-update");
    await download();
    expect(reads("/api/settings/self-update")).toBeGreaterThan(before);
  });

  it("is shown to a page that read the state before it began", async () => {
    renderPage();
    await screen.findByRole("button", { name: "Update to v0.5.1" });
    await idle();
    serverHas("running", { phase: "download", current: 1048576, total: 4194304 });
    await press();
    await waitFor(() => expect(footer()).toEqual(ROW_6));
    await idle();
    expect(inDialog("1 MiB of 4 MiB")).not.toBeNull();
    expect(sent()).toEqual([]);
  });

  it("goes on after the dialog was closed and opened again", async () => {
    await open();
    await download();
    await close("Close");
    serverHas("running", { phase: "download", current: 2097152, total: 4194304 });
    await press();
    await idle();
    await waitFor(() => expect(inDialog("2 MiB of 4 MiB")).not.toBeNull());
    expect(footer()).toEqual(ROW_6);
    expect(sent()).toEqual([START]);
  });

  it.each([
    ["while the signature is checked", { phase: "signature" }, SIGNATURE, null, null],
    ["with no total known", { phase: "download", current: 0, total: 0 }, DOWNLOADING, null, null],
    [
      "with a total",
      { phase: "download", current: 1048576, total: 4194304 },
      DOWNLOADING,
      "25",
      "1 MiB of 4 MiB",
    ],
    [
      "in a phase the page does not know",
      { phase: "unpacking", current: 1048576, total: 4194304 },
      DOWNLOADING,
      "25",
      "1 MiB of 4 MiB",
    ],
  ])("shows its phase, bar and count %s", async (_name, item, sentence, value, count) => {
    serverHas("running", item);
    await open();
    expect(footer()).toEqual(ROW_6);
    expect(within(block() as HTMLElement).getByText(sentence)).not.toBeNull();
    expect(bar()?.getAttribute("aria-label")).toBe("Download of v0.5.1");
    expect(bar()?.getAttribute("aria-valuenow")).toBe(value);
    if (count) expect(inDialog(count)).not.toBeNull();
    else expect(block()?.textContent).not.toMatch(/ of /);
  });

  it("is asked for every second while it runs, and not after its end", async () => {
    vi.useFakeTimers();
    serverHas("running", { phase: "download" });
    renderPage();
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("button", { name: "Update to v0.5.1" })),
    );
    await waitUnderFakeClock(() => expect(jobReads()).toBeGreaterThan(0));
    await act(() => vi.advanceTimersByTimeAsync(100));
    const before = jobReads();
    await act(() => vi.advanceTimersByTimeAsync(1000));
    expect(jobReads()).toBe(before + 1);

    readinessAnswer = answer(READY);
    serverHas("done", { phase: "download" });
    await waitUnderFakeClock(() => expect(passwordField()).not.toBeNull());
    const after = jobReads();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(jobReads()).toBe(after);
  });

  it("says when an answer is missing, and goes on asking", async () => {
    vi.useFakeTimers();
    serverHas("running", { phase: "download" });
    renderPage();
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("button", { name: "Update to v0.5.1" })),
    );
    await waitUnderFakeClock(() => expect(jobReads()).toBeGreaterThan(0));
    expect(inDialog(LOST)).toBeNull();

    // Also when no answer has ever come.
    for (const lost of [dropped, problem(503, "jobs_unavailable")]) {
      jobAnswer = lost;
      await act(() => vi.advanceTimersByTimeAsync(1000));
      await waitUnderFakeClock(() => expect(inDialog(LOST)).not.toBeNull());
      expect(footer()).toEqual(ROW_6);
      expect(alerts()).toEqual([]);
      const before = jobReads();
      await act(() => vi.advanceTimersByTimeAsync(1000));
      expect(jobReads()).toBeGreaterThan(before);
      expect(inDialog(LOST)).not.toBeNull();
    }

    serverHas("running", { phase: "download", current: 1048576, total: 4194304 });
    await act(() => vi.advanceTimersByTimeAsync(1000));
    await waitUnderFakeClock(() => expect(inDialog("1 MiB of 4 MiB")).not.toBeNull());
    expect(inDialog(LOST)).toBeNull();
  });

  it("says nothing more while the bytes are counted", async () => {
    serverHas("running", { phase: "download", current: 1048576, total: 4194304 });
    await open();
    const start = said();
    expect(start).toBe(DOWNLOADING);
    serverHas("running", { phase: "download", current: 2097152, total: 4194304 });
    await readJob();
    await waitFor(() => expect(inDialog("2 MiB of 4 MiB")).not.toBeNull());
    expect(said()).toBe(start);
  });
});

describe("cancel", () => {
  it("is sent once, and leads back to the download", async () => {
    await open();
    await download();
    let release = () => {};
    const answered = cancelAnswer;
    cancelAnswer = () =>
      new Promise<Response>((resolve) => {
        release = () => resolve(answered());
      });
    const cancel = button("Cancel download");
    act(() => cancel.focus());
    fireEvent.click(cancel);
    fireEvent.click(cancel);
    await waitFor(() => expect(cancel.getAttribute("aria-disabled")).toBe("true"));
    expect(document.activeElement).toBe(cancel);
    await act(async () => release());
    await waitFor(() => expect(footer()).toEqual(ROW_8));
    await idle();
    expect(sent()).toEqual([START, CANCEL]);
    expect(within(block() as HTMLElement).queryByText(CANCELLED)).not.toBeNull();
    expect(alerts()).toEqual([]);
    expect(said()).toBe(CANCELLED);
    // Not on the button that would start it again.
    await waitFor(() => expect(document.activeElement).toBe(dialog()));
  });

  it("of an ended download says how it ended", async () => {
    await open();
    await download();
    cancelAnswer = () => {
      serverHas("cancelled", { code: "cancelled" });
      return problem(409, "download_finished")();
    };
    fireEvent.click(button("Cancel download"));
    await waitFor(() => expect(footer()).toEqual(ROW_8));
    await idle();
    expect(within(block() as HTMLElement).queryByText(CANCELLED)).not.toBeNull();
    expect(alerts()).toEqual([]);
  });

  it.each([
    ["no answer", dropped],
    ["a server that holds changes", problem(503, "updating")],
    ["an error", problem(500, "")],
  ])("can be sent again after %s", async (_name, lost) => {
    await open();
    await download();
    cancelAnswer = lost;
    fireEvent.click(button("Cancel download"));
    await waitFor(() => expect(alerts()).toEqual([UNCONFIRMED]));
    await idle();
    expect(footer()).toEqual(ROW_6);
    expect(button("Cancel download").getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(button("Cancel download"));
    await waitFor(() => expect(sent()).toEqual([START, CANCEL, CANCEL]));
  });

  it("works on a download that another admin started", async () => {
    serverHas("running", { phase: "download" });
    await open();
    fireEvent.click(button("Cancel download"));
    await waitFor(() => expect(footer()).toEqual(ROW_8));
    expect(sent()).toEqual([CANCEL]);
  });

  it("by another admin is told", async () => {
    await open();
    await download();
    serverHas("cancelled", { code: "cancelled" });
    await readJob();
    await waitFor(() => expect(footer()).toEqual(ROW_8));
    expect(within(block() as HTMLElement).queryByText(CANCELLED)).not.toBeNull();
    expect(sent()).toEqual([START]);
  });
});

describe("the end of a download", () => {
  async function finish(readiness: ReadinessInfo) {
    readinessAnswer = answer(readiness);
    serverHas("done", { phase: "download", current: 4194304, total: 4194304 });
    await readJob();
    await idle();
  }

  it("asks for the password, and sends nothing", async () => {
    await open();
    await download();
    await finish(READY);
    await waitFor(() => expect(passwordField()).not.toBeNull());
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    expect(document.activeElement).toBe(passwordField());
    expect(said()).toBe(FINISHED_PASSWORD);
    await idle();
    expect(sent()).toEqual([START]);
  });

  it("stays on the download's row until readiness was read again", async () => {
    await open();
    await download();
    let release = () => {};
    readinessAnswer = () =>
      new Promise<Response>((resolve) => {
        release = () => resolve(Response.json(READY));
      });
    const before = reads("/api/settings/update-readiness");
    serverHas("done", { phase: "download" });
    await readJob();
    await waitFor(() => expect(reads("/api/settings/update-readiness")).toBe(before + 1));
    // No button that would download it once more.
    expect(footer()).toEqual(ROW_6);
    expect(button("Cancel download").getAttribute("aria-disabled")).toBe("true");
    expect(said()).not.toContain(FINISHED);
    await act(async () => release());
    await waitFor(() => expect(footer()).toEqual(["Keep v0.5.0", "Update now"]));
  });

  it("puts the focus on the dialog when a check still fails", async () => {
    await open();
    await download();
    act(() => button("Cancel download").focus());
    await finish({ ...READY, checks: checks(BUSY) });
    await waitFor(() => expect(footer()).toEqual(["Close"]));
    await waitFor(() => expect(document.activeElement).toBe(dialog()));
    expect(said()).toBe(FINISHED);
    expect(sent()).toEqual([START]);
  });

  it("with the dialog closed starts nothing, and opening it again asks for the password", async () => {
    await open();
    await download();
    await close("Close");
    readinessAnswer = answer(READY);
    serverHas("done", { phase: "download" });
    await readState();
    await idle();
    await press();
    await idle();
    expect(footer()).toEqual(["Keep v0.5.0", "Update now"]);
    expect(sent()).toEqual([START]);
  });
});

describe("a failed download", () => {
  it("says so, offers it again and starts nothing", async () => {
    await open();
    await download();
    serverHas("failed", { code: "pull_failed", phase: "download" });
    await readJob();
    await waitFor(() => expect(footer()).toEqual(ROW_8_AGAIN));
    await idle();
    expect(alerts()).toEqual(["Couldn't download v0.5.1. The server log has the error."]);
    expect(inDialog(NEEDED)).not.toBeNull();
    expect(said()).not.toContain(FINISHED);
    expect(dialog().contains(document.activeElement)).toBe(true);
    expect(sent()).toEqual([START]);

    fireEvent.click(button("Download again"));
    await waitFor(() => expect(footer()).toEqual(ROW_6));
    await idle();
    expect(alerts()).toEqual([]);
    expect(sent()).toEqual([START, START]);
  });

  it("is told when the dialog is opened after it", async () => {
    serverHas("failed", { code: "pull_failed", phase: "download" });
    await open();
    await waitFor(() => expect(alerts()).toHaveLength(1));
    expect(footer()).toEqual(ROW_8_AGAIN);
    expect(sent()).toEqual([]);
  });

  it("that a restart interrupted offers it again", async () => {
    stateAnswer = answer(downloadIs("interrupted"));
    // An item that was running when TierPlan stopped has no phase.
    jobAnswer = never;
    renderPage();
    await press();
    await waitFor(() => expect(footer()).toEqual(ROW_8_AGAIN));
    expect(alerts()).toEqual([why("TierPlan restarted during the download.")]);
  });

  it.each([
    ["not_verified", "Its signature couldn't be verified, so TierPlan won't install it."],
    [
      "signature_unavailable",
      "TierPlan couldn't get its signature from the registry. Try again in a moment.",
    ],
    ["offer_changed", "It's no longer the release on offer."],
    ["image_not_found", "The registry doesn't have the image."],
    ["rate_limited", "The registry is limiting downloads. Try again later."],
    ["registry_unreachable", "The host couldn't reach the registry. Check its network."],
    ["registry_tls", "The host couldn't make a secure connection to the registry."],
    ["pull_denied", "The registry refused the download."],
    ["pull_unauthorized", "The registry refused the download."],
    ["no_space", "The host doesn't have enough free space for the image."],
    ["engine_unreachable", "Docker didn't answer."],
    ["interrupted", "TierPlan restarted during the download."],
    ["a_new_code", "The server log has the error."],
  ])("that ended with %s says why", async (code, sentence) => {
    serverHas("failed", { code });
    await open();
    await waitFor(() => expect(alerts()).toEqual([why(sentence)]));
    expect(footer()).toEqual(ROW_8_AGAIN);
    expect(dialog().textContent).not.toContain(code);
    expect(sent()).toEqual([]);
  });

  it.each([
    [409, "shape_unsupported", "This install can't be updated in one click."],
    [409, "offer_changed", "It's no longer the release on offer."],
    [409, "update_in_progress", "An update is running."],
    [409, "self_update_unavailable", "This server can't update itself."],
    [
      429,
      "too_many_jobs",
      "You have too many jobs running. Wait for one to finish, then try again.",
    ],
    [503, "jobs_unavailable", "TierPlan can't start a job right now. Try again in a moment."],
    [503, "updating", "An update is running."],
    [403, "forbidden", "You don't have permission to download it."],
    [500, "", "The server log has the error."],
  ])("that did not start, %i %s, says why and offers it again", async (status, type, sentence) => {
    await open();
    startAnswer = problem(status, type);
    fireEvent.click(button("Download v0.5.1"));
    await waitFor(() => expect(alerts()).toEqual([why(sentence)]));
    await idle();
    expect(footer()).toEqual(ROW_8_AGAIN);
    expect(button("Download again").getAttribute("aria-disabled")).toBeNull();
    expect(sent()).toEqual([START]);
  });

  // C-WR-03: readiness read now would find Docker away too, and take the button away.
  it("keeps its button when Docker did not answer, and does not read readiness again", async () => {
    await open();
    startAnswer = problem(409, "install_unreadable");
    const before = reads("/api/settings/update-readiness");
    fireEvent.click(button("Download v0.5.1"));
    await waitFor(() =>
      expect(alerts()).toEqual([
        why("Docker didn't answer, so TierPlan couldn't read how it's installed. Try again."),
      ]),
    );
    await idle();
    expect(reads("/api/settings/update-readiness")).toBe(before);
    expect(footer()).toEqual(ROW_8_AGAIN);
  });

  it.each([
    ["the connection dropped", dropped],
    // D-WR-02: a proxy can word its timeout as a problem, which is not TierPlan's refusal.
    [
      "a proxy words its timeout as a problem",
      answer({ title: "Gateway Timeout", status: 504 }, 504),
    ],
  ])("is not claimed when %s", async (_name, got) => {
    await open();
    startAnswer = got;
    const before = reads("/api/settings/self-update");
    fireEvent.click(button("Download v0.5.1"));
    await waitFor(() =>
      expect(alerts()).toEqual(["TierPlan didn't answer. Choose Download again."]),
    );
    await idle();
    expect(reads("/api/settings/self-update")).toBeGreaterThan(before);
    expect(footer()).toEqual(ROW_8_AGAIN);
  });
});
