// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { focusManager, onlineManager, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { queryClient } from "@/api/query-client";
import { releasesQuery } from "@/api/releases";
import { installQuery, type ReadinessInfo } from "@/api/selfupdate";
import { TooltipProvider } from "@/components/ui/tooltip";
import { UpdateReadiness } from "@/features/settings/update-readiness";
import { useSelfUpdateRefresh } from "@/features/settings/use-self-update-refresh";
import "@/i18n";
import { settled, waitUnderFakeClock } from "@/test-settle";

// The section "Update readiness" of Settings > About (SELF-02; D-09, D-16, D-21, D-25, D-26, D-49).
// The sentences are the UI spec's, written out in full.

const toast = vi.hoisted(() => ({
  toastError: vi.fn(),
  toastInfo: vi.fn(),
  toastSuccess: vi.fn(),
}));
vi.mock("@/lib/toast", () => toast);

type Check = ReadinessInfo["checks"][number];

const PULL = `docker pull ghcr.io/ianglennon/tierplan:0.5.0@sha256:${"0123456789abcdef".repeat(4)}`;

const check = (id: string, over: Partial<Check> = {}): Check => ({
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
  ...over,
});

const PASSED: Check[] = ["socket", "space", "idle", "verified", "pulled"].map((id) => check(id));
const READY: ReadinessInfo = {
  capability: "yes",
  target: { version: "v0.5.0", skipped: false, image: "", rolledBack: null },
  noTarget: "",
  confirmation: "",
  checks: PASSED,
  shape: "docker_run",
  fileAfter: { state: "none", tag: "" },
};

const NOT_PULLED = check("pulled", { state: "failed", reason: "not_pulled", command: PULL });
const BUSY = check("idle", {
  state: "failed",
  reason: "busy",
  busy: [
    { kind: "job", count: 2 },
    { kind: "operation_lock", count: 1 },
  ],
});
const UNREAD_SPACE = check("space", { state: "unknown", reason: "unreadable" });

const withChecks = (...changed: Check[]): ReadinessInfo => ({
  ...READY,
  checks: PASSED.map((c) => changed.find((other) => other.id === c.id) ?? c),
});

const CHECKED_AT = "2026-12-20T15:00:00Z";
const RELEASES = {
  enabled: true,
  storedEnabled: true,
  locked: false,
  running: "v0.4.0",
  unavailableReason: "",
  offer: { version: "v0.5.0" } as { version: string } | null,
  skip: null as { version: string; userName: string; at: string } | null,
  blocked: null,
  lastErrorCode: "",
  lastCheckAt: CHECKED_AT,
  lastOkAt: CHECKED_AT,
  checking: false,
};

let readinessAnswer: () => Response | Promise<Response>;
let releases: typeof RELEASES;
let calls: string[];
// Where an update stands, and whether the person may start one.
let stateAnswer: () => Response;
let permissions: string[];
const state = (button: string) => () =>
  Response.json({ button, inProgress: null, download: null, last: null });
const stateReads = () => calls.filter((c) => c === "GET /api/settings/self-update").length;

const reads = (path: string) => calls.filter((c) => c === `GET /api/settings/${path}`).length;

beforeEach(() => {
  calls = [];
  releases = RELEASES;
  readinessAnswer = () => Response.json(READY);
  stateAnswer = state("show");
  permissions = ["settings.read", "self_update.manage"];
  toast.toastError.mockClear();
  toast.toastInfo.mockClear();
  toast.toastSuccess.mockClear();
  queryClient.setDefaultOptions({ queries: { retry: false } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      calls.push(`${req.method} ${path}`);
      if (path === "/api/settings/update-readiness") return readinessAnswer();
      // Only that the install was read matters here: the section does not draw it.
      if (path === "/api/settings/install") return Response.json({ shape: "docker_run" });
      if (path === "/api/settings/releases") return Response.json(releases);
      if (path === "/api/settings/self-update") return stateAnswer();
      if (path === "/api/me") {
        return Response.json({
          csrfToken: "csrf",
          user: { instanceAdmin: permissions.includes("self_update.manage") },
          permissions: { global: permissions, environments: {} },
        });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
});

// The section beside the two other reads of About: the install, which its section makes, and the
// release check, which TierPlan updates makes.
function Page() {
  useSelfUpdateRefresh();
  useQuery(installQuery);
  useQuery(releasesQuery);
  return <UpdateReadiness />;
}

function renderPage() {
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <Page />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const section = () => screen.getByRole("region", { name: "Update readiness" });
const heading = () => screen.getByRole("heading", { name: "Update readiness" });
const button = () => within(section()).getByRole("button", { name: /^(Check again|Checking)/ });
const announced = () => section().querySelector('[role="status"][aria-live="polite"]')?.textContent;
const items = () =>
  Array.from(section().querySelectorAll<HTMLLIElement>(":scope > ul > li"), (li) => li);
const firstLines = () => items().map((li) => li.querySelector("p")?.textContent);
const text = () => section().textContent ?? "";

const failing = () => Response.json({}, { status: 500 });
const LOAD_FAILED = "Couldn't load the readiness checks. Choose Check again.";
const READY_SENTENCE = "Ready to update to v0.5.0.";

// Draws the page for an answer and waits until everything has been read.
async function opened(body: ReadinessInfo = READY) {
  readinessAnswer = () => Response.json(body);
  renderPage();
  await screen.findByText(/^Checked/);
  await act(() => settled(queryClient));
}

// An answer the test gives when it chooses to.
function held() {
  let give: (response: Response) => void = () => {};
  const promise = new Promise<Response>((resolve) => {
    give = resolve;
  });
  return { answer: () => promise, give: (response: Response) => act(async () => give(response)) };
}

// The release on offer becomes what a check, a skip, an undo or the switch left behind.
async function told(over: Partial<typeof RELEASES>) {
  releases = { ...releases, ...over };
  await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
  await act(() => settled(queryClient));
}

async function press() {
  const it = button();
  it.focus();
  fireEvent.click(it);
  return it;
}

describe("Update readiness: loading", () => {
  it("has its heading, skeleton lines, a status text and a button that can't be pressed", async () => {
    const first = held();
    readinessAnswer = first.answer;
    renderPage();
    expect(heading().tagName).toBe("H2");
    expect(section().id).toBe("update-readiness");
    expect(text()).toContain(
      "What would stop an update right now. An update runs these checks again before it starts.",
    );
    expect(screen.getByText("Loading the readiness checks…").getAttribute("role")).toBe("status");
    const [summary, list] = Array.from(section().querySelectorAll('[aria-busy="true"]'));
    expect(summary?.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(2);
    expect(list?.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(5);
    expect(button().getAttribute("aria-disabled")).toBe("true");
    expect((button() as HTMLButtonElement).disabled).toBe(false);
    expect(text()).not.toContain("Checked ");
    await waitFor(() => expect(reads("update-readiness")).toBe(1));
    // A press while the first read is out sends nothing.
    fireEvent.click(button());
    await first.give(Response.json(READY));
    await screen.findByText(READY_SENTENCE);
    await act(() => settled(queryClient));
    expect(reads("update-readiness")).toBe(1);
    expect(announced()).toBe("");
    expect(section().querySelector('[aria-busy="true"]')).toBeNull();
  });
});

describe("Update readiness: an answer", () => {
  it("shows the summary, the time and every check, passed ones quiet", async () => {
    await opened();
    expect(screen.getByText(READY_SENTENCE).className).toContain("font-semibold");
    expect(screen.getByText(/^Checked/).textContent).toBe("Checked just now");
    expect(button().getAttribute("aria-label")).toBe("Check again: update readiness");
    expect(button().textContent).toBe("Check again");
    expect(button().getAttribute("aria-disabled")).toBeNull();
    expect(button().className).toContain("h-11");
    expect(firstLines()).toEqual([
      "Passed: TierPlan can write to the Docker socket.",
      "Passed: There's enough free space for a snapshot.",
      "Passed: Nothing is in progress that an update would interrupt.",
      "Passed: TierPlan v0.5.0 is verified.",
      "Passed: The TierPlan v0.5.0 image is on this host.",
    ]);
    for (const li of items()) {
      expect(li.querySelector("p")?.className).toContain("text-muted-foreground");
      expect(li.querySelector("p")?.className).not.toContain("font-semibold");
      expect(li.querySelector("p .sr-only")?.textContent).toBe("Passed: ");
    }
    // The summary comes before the button, and the button before the list.
    const order = [screen.getByText(READY_SENTENCE), button(), items()[0] as Node];
    expect(order[0]?.compareDocumentPosition(order[1] as Node)).toBe(4);
    expect(order[1]?.compareDocumentPosition(order[2] as Node)).toBe(4);
    expect(within(section()).getAllByRole("button")).toHaveLength(1);
  });

  it("lists the failed first, each state with its own icon and prefix, and no green", async () => {
    await opened(withChecks(UNREAD_SPACE, BUSY, NOT_PULLED));
    expect(screen.getByText("Not ready. 2 failed, 1 couldn't be checked.")).toBeTruthy();
    expect(firstLines()).toEqual([
      "Failed: Something is in progress.",
      "Failed: The TierPlan v0.5.0 image isn't on this host yet.",
      "Not checked: TierPlan couldn't measure the free space.",
      "Passed: TierPlan can write to the Docker socket.",
      "Passed: TierPlan v0.5.0 is verified.",
    ]);
    const icons = items().map((li) => li.querySelector(":scope > svg"));
    expect(icons.every((icon) => icon?.getAttribute("aria-hidden") === "true")).toBe(true);
    const classes = icons.map((icon) => icon?.getAttribute("class") ?? "");
    expect(classes[0]).toContain("lucide-circle-x");
    expect(classes[0]).toContain("text-status-offline-text");
    expect(classes[2]).toContain("lucide-circle-question-mark");
    expect(classes[2]).toContain("text-status-warning-text");
    expect(classes[3]).toContain("lucide-circle-check");
    expect(classes[3]).toContain("text-muted-foreground");
    expect(section().innerHTML).not.toContain("status-online");
    expect(items()[0]?.querySelector("p")?.className).toContain("font-semibold");
    expect(items()[2]?.querySelector("p")?.className).toContain("font-semibold");
  });

  it("puts the work in progress in a list of its own, and what to do under it", async () => {
    await opened(withChecks(BUSY));
    const [busy] = items();
    const lines = Array.from(busy?.querySelectorAll("li") ?? [], (li) => li.textContent);
    expect(lines).toEqual(["2 running jobs", "1 change to a stack or environment"]);
    expect(Array.from(busy?.querySelectorAll("p") ?? [], (p) => p.textContent)).toEqual([
      "Failed: Something is in progress.",
      "One task can be counted in both.",
      "Wait for it to finish, then choose Check again.",
    ]);
  });

  it("shows the command that downloads the image, with a copy button of its own", async () => {
    await opened(withChecks(NOT_PULLED));
    const [pulled] = items();
    expect(pulled?.querySelector("pre")?.textContent).toBe(PULL);
    expect(
      within(pulled as HTMLElement).getByRole("button", { name: "Copy the download command" }),
    ).toBeTruthy();
    expect(within(section()).queryByRole("alert")).toBeNull();
  });

  it("says when a ready version was skipped", async () => {
    await opened({
      ...READY,
      target: { version: "v0.5.0", skipped: true, image: "", rolledBack: null },
    });
    expect(screen.getByText("You skipped this version.").className).toContain(
      "text-muted-foreground",
    );
  });

  it("points to the install section and lists no reason of the capability", async () => {
    await opened({ ...READY, capability: "no" });
    expect(
      screen.getByText("Every check passed, but this install doesn't support one-click updates."),
    ).toBeTruthy();
    expect(screen.getByText("See How TierPlan was installed.")).toBeTruthy();
    expect(items()).toHaveLength(5);
    expect(within(section()).queryByRole("link")).toBeNull();
  });

  it("lists all five checks with no release on offer (D-16)", async () => {
    const none = (id: string) => check(id, { state: "unknown", reason: "no_release" });
    await opened({
      ...withChecks(none("verified"), none("pulled")),
      target: null,
      noTarget: "up_to_date",
    });
    expect(screen.getByText("There's nothing to update to.")).toBeTruthy();
    expect(items()).toHaveLength(5);
    expect(section().querySelector("pre")).toBeNull();
  });
});

describe("Update readiness: Check again", () => {
  it("reads readiness and the install once each, keeps the focus and sends once", async () => {
    await opened();
    expect([reads("update-readiness"), reads("install")]).toEqual([1, 1]);
    const next = held();
    readinessAnswer = next.answer;
    const it = await press();
    fireEvent.click(it);
    await waitFor(() => expect(it.textContent).toBe("Checking…"));
    expect(it.getAttribute("aria-disabled")).toBe("true");
    // While it reads, its name is the words on it.
    expect(it.getAttribute("aria-label")).toBeNull();
    expect(it.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
    expect(document.activeElement).toBe(it);
    expect(announced()).toBe("Checking readiness…");
    // The old results stay while the read is out.
    expect(screen.getByText(READY_SENTENCE)).toBeTruthy();
    fireEvent.click(it);

    await next.give(Response.json(withChecks(NOT_PULLED)));
    await screen.findByText("Not ready. 1 check failed.");
    await act(() => settled(queryClient));
    await waitFor(() => expect(announced()).toBe("Readiness checked. Not ready. 1 check failed."));
    expect([reads("update-readiness"), reads("install")]).toEqual([2, 2]);
    expect(button()).toBe(it);
    expect(document.activeElement).toBe(it);
    expect(it.textContent).toBe("Check again");
  });

  it("announces an answer that is the same as before", async () => {
    await opened();
    const next = held();
    readinessAnswer = next.answer;
    await press();
    expect(announced()).toBe("Checking readiness…");
    await next.give(Response.json(READY));
    await waitFor(() => expect(announced()).toBe(`Readiness checked. ${READY_SENTENCE}`));

    const again = held();
    readinessAnswer = again.answer;
    await press();
    expect(announced()).toBe("Checking readiness…");
    await again.give(Response.json(READY));
    await waitFor(() => expect(announced()).toBe(`Readiness checked. ${READY_SENTENCE}`));
    expect(reads("update-readiness")).toBe(3);
  });

  it("changes nothing and asks for no release check (D-21)", async () => {
    await opened(withChecks(NOT_PULLED));
    await press();
    await waitFor(() => expect(reads("update-readiness")).toBe(2));
    await act(() => settled(queryClient));
    expect(calls.filter((c) => !c.startsWith("GET "))).toEqual([]);
    expect(calls.filter((c) => c.includes("/releases/"))).toEqual([]);
  });
});

describe("Update readiness: a read that fails", () => {
  it("shows the alert in place of the results, and Check again reads again", async () => {
    readinessAnswer = failing;
    renderPage();
    await screen.findByText(LOAD_FAILED);
    await act(() => settled(queryClient));
    expect(within(section()).getByRole("alert").textContent).toBe(LOAD_FAILED);
    expect(section().querySelector("ul, pre")).toBeNull();
    expect(text()).not.toContain("Checked ");
    expect(announced()).toBe("");

    const next = held();
    readinessAnswer = next.answer;
    const it = await press();
    await waitFor(() => expect(it.textContent).toBe("Checking…"));
    // The alert stays while the read is out, and the button with it.
    expect(screen.getByText(LOAD_FAILED)).toBeTruthy();
    expect(button()).toBe(it);
    expect(document.activeElement).toBe(it);
    await next.give(Response.json(READY));
    await screen.findByText(READY_SENTENCE);
    expect(screen.queryByText(LOAD_FAILED)).toBeNull();
    expect(document.activeElement).toBe(it);
    await waitFor(() => expect(announced()).toBe(`Readiness checked. ${READY_SENTENCE}`));
  });

  it("leaves no old Ready beside the alert, and no toast (T-51-28)", async () => {
    await opened();
    readinessAnswer = failing;
    const it = await press();
    await screen.findByText(LOAD_FAILED);
    await act(() => settled(queryClient));
    expect(screen.queryByText(READY_SENTENCE)).toBeNull();
    expect(section().querySelector("ul")).toBeNull();
    expect(text()).not.toContain("Passed");
    expect(text()).not.toContain("Checked ");
    expect(button()).toBe(it);
    expect(document.activeElement).toBe(it);
    await waitFor(() => expect(announced()).toBe(""));
    expect(toast.toastError).not.toHaveBeenCalled();
    expect(toast.toastInfo).not.toHaveBeenCalled();
    expect(toast.toastSuccess).not.toHaveBeenCalled();
  });
});

describe("Update readiness: when it is read", () => {
  it.each([
    ["the version is skipped", { skip: { version: "v0.5.0", userName: "Ada", at: CHECKED_AT } }],
    ["a check finds a newer release", { offer: { version: "v0.6.0" } }],
  ])("reads it once again, silently, when %s (D-49)", async (_what, over) => {
    await opened();
    readinessAnswer = () =>
      Response.json({
        ...READY,
        target: { version: "v0.5.0", skipped: true, image: "", rolledBack: null },
      });
    await told(over);
    await screen.findByText("You skipped this version.");
    expect(reads("update-readiness")).toBe(2);
    expect(announced()).toBe("");
    expect(document.activeElement).toBe(document.body);
  });

  it("leaves no old announcement behind when it reads again on its own", async () => {
    await opened();
    await press();
    await waitFor(() => expect(announced()).toBe(`Readiness checked. ${READY_SENTENCE}`));
    await act(() => settled(queryClient));
    // The answer is held back, as one from a server is for a moment.
    const next = held();
    readinessAnswer = next.answer;
    releases = { ...releases, offer: { version: "v0.6.0" } };
    await act(() => queryClient.refetchQueries({ queryKey: releasesQuery.queryKey }));
    await waitFor(() => expect(announced()).toBe(""));
    await next.give(Response.json(withChecks(NOT_PULLED)));
    await screen.findByText("Not ready. 1 check failed.");
    expect(announced()).toBe("");
  });

  it("reads nothing on a window focus, a reconnect or with time", async () => {
    vi.useFakeTimers();
    try {
      renderPage();
      await waitUnderFakeClock(() => screen.getByText(READY_SENTENCE));
      await act(async () => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
        window.dispatchEvent(new Event("visibilitychange"));
        window.dispatchEvent(new Event("focus"));
        onlineManager.setOnline(false);
        onlineManager.setOnline(true);
      });
      for (let minute = 0; minute < 10; minute += 1) {
        await act(() => vi.advanceTimersByTimeAsync(60_000));
      }
      expect(reads("update-readiness")).toBe(1);
    } finally {
      focusManager.setFocused(undefined);
      cleanup();
      vi.useRealTimers();
    }
  });
});

describe("Update readiness: the focus", () => {
  const copy = () => screen.getByRole("button", { name: "Copy the download command" });

  it("goes to the heading when a new answer takes the copy button away", async () => {
    await opened(withChecks(NOT_PULLED));
    const it = copy();
    it.focus();
    readinessAnswer = () => Response.json(READY);
    await told({ offer: { version: "v0.6.0" } });
    await waitFor(() => expect(it.isConnected).toBe(false));
    expect(document.activeElement).toBe(heading());
  });

  it("stays on the copy button when a new answer moves its check down the list", async () => {
    await opened(withChecks(NOT_PULLED));
    const it = copy();
    it.focus();
    const socket = check("socket", { state: "failed", reason: "socket_denied" });
    readinessAnswer = () => Response.json(withChecks(socket, NOT_PULLED));
    await told({ offer: { version: "v0.6.0" } });
    await screen.findByText("Not ready. 2 checks failed.");
    expect(it.isConnected).toBe(true);
    expect(document.activeElement).toBe(it);
  });
});

// Node and service names are chosen by users and can be 255 characters without a space (D-13).
describe("Update readiness: the swarm check", () => {
  const LONG = "n".repeat(255);
  const SERVICE = "s".repeat(255);
  const swarm = (over: Partial<Check>): ReadinessInfo => ({
    ...READY,
    shape: "swarm_stack",
    checks: [...PASSED, check("swarm", { state: "failed", ...over })],
  });

  it("wraps a node's name, drawn as text, and sets the command as code", async () => {
    const node = `<img src=x>${LONG}`;
    await opened(swarm({ reason: "node_not_active", node }));
    const [item] = items() as [HTMLLIElement];
    expect(item.textContent).toContain(`${node} is paused or drained.`);
    expect(item.querySelector("img")).toBeNull();
    expect(item.querySelector("div")?.className).toContain("wrap-anywhere");
    expect(item.querySelector("div")?.className).toContain("min-w-0");
    expect(Array.from(item.querySelectorAll("code"), (c) => c.textContent)).toEqual([
      "docker node update --availability active",
    ]);
  });

  it("lets a long service name break inside the command", async () => {
    await opened(swarm({ reason: "update_running", service: SERVICE }));
    const code = items()[0]?.querySelector("code");
    expect(code?.textContent).toBe(`docker service ps ${SERVICE}`);
    expect(code?.className).toContain("break-all");
    expect(code?.className).toContain("min-w-0");
  });
});

describe("Update readiness: with the state of an update", () => {
  const BUTTON_OR_HOST =
    "Choose Update to v0.5.0 under TierPlan updates to download it, or run this on the host where TierPlan runs, then choose Check again.";
  const HOST = "Run this on the host where TierPlan runs, then choose Check again.";
  const NOT_YET =
    "Every check passed, but TierPlan can't yet update this kind of install in one click.";

  it("names the button that downloads the image, to one who is shown it", async () => {
    await opened(withChecks(NOT_PULLED));
    await screen.findByText(BUTTON_OR_HOST);
    expect(screen.queryByText(HOST)).toBeNull();
    expect(section().querySelector("pre")?.textContent).toBe(PULL);
    // One read of the state, and the section has no button that updates (D-09).
    expect(stateReads()).toBe(1);
    expect(within(section()).queryByRole("button", { name: /^Update to/ })).toBeNull();
  });

  it.each([
    ["the person may not update", () => (permissions = ["settings.read"])],
    ["no button shows", () => (stateAnswer = state("hidden"))],
    ["the state could not be read", () => (stateAnswer = failing)],
  ])("names no button when %s", async (_what, given) => {
    given();
    await opened(withChecks(NOT_PULLED));
    expect(screen.getByText(HOST)).toBeTruthy();
    expect(screen.queryByText(BUTTON_OR_HOST)).toBeNull();
  });

  it("says and announces that this kind of install can't be updated yet", async () => {
    stateAnswer = state("unsupported_shape");
    await opened();
    await screen.findByText(NOT_YET);
    expect(screen.queryByText(READY_SENTENCE)).toBeNull();
    await press();
    await waitFor(() => expect(announced()).toBe(`Readiness checked. ${NOT_YET}`));
    expect(stateReads()).toBe(2);
  });
});
