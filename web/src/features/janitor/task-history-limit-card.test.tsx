// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { JanitorPage } from "@/features/janitor/janitor-page";
import { TaskHistoryLimitCard } from "@/features/janitor/task-history-limit-card";
import "@/i18n";
import { janitorPolicy, janitorStatus } from "@/test-janitor";
import { makeMe } from "@/test-me";

const ENV = "e1";
const TITLE = "Task history limit";

const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
}));

const problem = (type: string, status: number) =>
  new Response(JSON.stringify({ type, title: "Error", status }), {
    status,
    headers: { "Content-Type": "application/problem+json" },
  });

let me: ReturnType<typeof makeMe>;
let limit: number;
let reads: number;
let puts: Record<string, unknown>[];
// What the stubbed server answers instead of the usual, when a test needs it to.
let readAnswer: (() => Response) | undefined;
let putAnswer: (() => Response) | undefined;
let policyAnswer: (() => Response | Promise<Response>) | undefined;
// Every request that was not a read.
let writes: string[];
let envBody: Record<string, unknown>;
let client: QueryClient;

beforeEach(() => {
  setCsrfToken(null);
  me = makeMe({ envs: { [ENV]: "admin" } });
  limit = 5;
  reads = 0;
  puts = [];
  readAnswer = undefined;
  putAnswer = undefined;
  policyAnswer = undefined;
  writes = [];
  envBody = { id: ENV, name: "Prod", envType: "swarm", nodes: { ready: 2, total: 2 } };
  toasts.success.mockReset();
  toasts.error.mockReset();
  toasts.info.mockReset();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      if (req.method !== "GET") writes.push(`${req.method} ${url.pathname}`);
      if (url.pathname === "/api/me") return Response.json(me);
      if (url.pathname === "/api/environments") return Response.json({ items: [envBody] });
      if (url.pathname === `/api/env/${ENV}/janitor/task-history` && req.method === "GET") {
        reads++;
        if (readAnswer) return readAnswer();
        return Response.json({ limit, dockerDefault: 5, keepsAll: limit < 0 });
      }
      if (url.pathname === `/api/env/${ENV}/janitor/task-history` && req.method === "PUT") {
        const body = (await req.json()) as Record<string, unknown>;
        puts.push(body);
        if (putAnswer) return putAnswer();
        const asked = body.limit as number;
        const changed = asked !== limit;
        limit = asked;
        return Response.json({ changed, limit, dockerDefault: 5, keepsAll: false });
      }
      if (url.pathname === `/api/env/${ENV}/janitor`) return Response.json(janitorStatus());
      if (url.pathname === `/api/env/${ENV}/janitor/policy`) {
        return policyAnswer ? policyAnswer() : Response.json(janitorPolicy());
      }
      if (url.pathname === `/api/env/${ENV}/janitor/runs`) {
        return Response.json({ runs: [], total: 0 });
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function mountCard() {
  const root = createRootRoute();
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({
        getParentRoute: () => root,
        path: "/",
        component: () => <TaskHistoryLimitCard envId={ENV} envName="Prod" />,
      }),
    ]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

function mountPage() {
  const root = createRootRoute();
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({
        getParentRoute: () => root,
        path: "/env/$envId/janitor",
        component: () => <JanitorPage envId={ENV} />,
      }),
    ]),
    history: createMemoryHistory({ initialEntries: [`/env/${ENV}/janitor`] }),
  });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
}

const field = () => screen.findByRole("spinbutton", { name: "Tasks kept per slot" });
const saveButton = () => screen.getByRole("button", { name: "Save task history limit" });
const type = (el: HTMLElement, value: string) => fireEvent.change(el, { target: { value } });

describe("TaskHistorySave", () => {
  it("shows the live value, sends the new limit and reads Currently 10 afterwards", async () => {
    mountCard();
    expect(await screen.findByRole("region", { name: TITLE })).toBeTruthy();
    const input = (await field()) as HTMLInputElement;
    expect(input.value).toBe("5");
    expect(screen.getByRole("status").textContent).toBe("Currently 5.");
    expect(screen.getByText(/^Docker's default is 5\./)).toBeTruthy();
    // Nothing changed yet: Save is off.
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");

    type(input, "10");
    expect(saveButton().getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(saveButton());

    await waitFor(() => expect(puts).toEqual([{ limit: 10 }]));
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe("Currently 10."));
    expect(toasts.success).toHaveBeenCalledWith("Task history limit set to 10.");
    expect(((await field()) as HTMLInputElement).value).toBe("10");
    // Saved: nothing is left to save.
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
  });

  it("refuses a number outside 0 to 1000 and sends nothing", async () => {
    mountCard();
    const input = await field();
    type(input, "1001");
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Use a whole number from 0 to 1000.",
    );
    expect(input.getAttribute("aria-invalid")).toBe("true");
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(saveButton());
    type(input, "2.5");
    expect(screen.getByRole("alert").textContent).toBe("Use a whole number from 0 to 1000.");
    expect(puts).toHaveLength(0);

    // 0 and 1000 are both allowed.
    type(input, "0");
    expect(screen.queryByRole("alert")).toBeNull();
    type(input, "1000");
    expect(screen.queryByRole("alert")).toBeNull();
    expect(saveButton().getAttribute("aria-disabled")).toBeNull();
  });

  it("treats typing the swarm's own number back as no change", async () => {
    mountCard();
    const input = await field();
    type(input, "7");
    expect(saveButton().getAttribute("aria-disabled")).toBeNull();
    type(input, "5");
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
  });

  it("words a swarm that changed under the save and keeps what was typed", async () => {
    putAnswer = () => problem("swarm_changed", 409);
    mountCard();
    const input = (await field()) as HTMLInputElement;
    type(input, "10");
    fireEvent.click(saveButton());
    expect(
      (
        await screen.findByText("The swarm changed while TierPlan was saving. Try again.")
      ).getAttribute("role"),
    ).toBe("alert");
    expect(input.value).toBe("10");
    expect(toasts.success).not.toHaveBeenCalled();
  });

  it("words an agent that refuses the change by its own policy", async () => {
    putAnswer = () => problem("agent_policy_denied", 502);
    mountCard();
    type(await field(), "10");
    fireEvent.click(saveButton());
    expect(
      await screen.findByText("Update the agent on a manager to change this limit."),
    ).toBeTruthy();
  });

  it("words any other failed save with the generic line", async () => {
    putAnswer = () => problem("task_history_failed", 502);
    mountCard();
    type(await field(), "10");
    fireEvent.click(saveButton());
    const alert = await screen.findByText(/^Couldn't change the task history limit\./);
    expect(alert.textContent).toBe("Couldn't change the task history limit. Try again.");
    expect(alert.getAttribute("role")).toBe("alert");
  });

  it("says the limit could not be read, and reads it again on Retry", async () => {
    readAnswer = () => problem("internal", 500);
    mountCard();
    expect(await screen.findByText("Couldn't read the task history limit.")).toBeTruthy();
    readAnswer = undefined;
    fireEvent.click(screen.getByRole("button", { name: "Retry reading the limit" }));
    expect(((await field()) as HTMLInputElement).value).toBe("5");
    expect(reads).toBe(2);
  });
});

describe("TaskHistoryKeepsAll", () => {
  it("reads a live -1 as Docker keeping every task, read-only and not savable", async () => {
    limit = -1;
    mountCard();
    const input = (await screen.findByLabelText("Tasks kept per slot")) as HTMLInputElement;
    expect(input.value).toBe("Docker keeps every task (-1)");
    expect(input.readOnly).toBe(true);
    expect(screen.getByRole("status").textContent).toBe("Currently -1.");
    type(input, "10");
    expect(input.value).toBe("Docker keeps every task (-1)");
    fireEvent.click(saveButton());
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
    expect(puts).toHaveLength(0);
  });
});

describe("TaskHistoryNoManager", () => {
  it("shows Not measured with the reason and cannot be saved when no manager is connected", async () => {
    readAnswer = () => problem("no_manager", 503);
    mountCard();
    const input = (await screen.findByLabelText("Tasks kept per slot")) as HTMLInputElement;
    expect(input.value).toBe("Not measured");
    expect(input.readOnly).toBe(true);
    expect(input.getAttribute("aria-disabled")).toBe("true");
    // The reason sits under the field and, for a screen reader, on the disabled button too.
    expect(
      screen.getAllByText("No manager is connected, so TierPlan can't read or change the limit.")
        .length,
    ).toBeGreaterThan(0);
    expect(saveButton().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(saveButton());
    expect(toasts.info).toHaveBeenCalledWith(
      "No manager is connected, so TierPlan can't read or change the limit.",
    );
    expect(puts).toHaveLength(0);
  });

  it("words an agent too old to read the limit the same way", async () => {
    readAnswer = () => problem("agent_policy_denied", 502);
    mountCard();
    const input = (await screen.findByLabelText("Tasks kept per slot")) as HTMLInputElement;
    expect(input.value).toBe("Not measured");
    expect(screen.getByText("Update the agent on a manager to change this limit.")).toBeTruthy();
  });
});

describe("TaskHistoryNotAdmin", () => {
  it("shows the number read-only and disables Save with what it needs", async () => {
    me = makeMe({ envs: { [ENV]: "operator" } });
    mountCard();
    const input = (await field()) as HTMLInputElement;
    expect(input.value).toBe("5");
    expect(input.readOnly).toBe(true);
    type(input, "10");
    expect(input.value).toBe("5");
    const button = saveButton();
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getAllByText("Needs Admin on Prod").length).toBeGreaterThan(0);
    fireEvent.click(button);
    expect(toasts.info).toHaveBeenCalledWith("Needs Admin on Prod");
    expect(puts).toHaveLength(0);
  });
});

describe("TaskHistoryStandaloneHidden", () => {
  it("draws no card, and asks the server nothing, on a standalone environment", async () => {
    envBody = { id: ENV, name: "Prod", envType: "standalone", nodes: { ready: 1, total: 1 } };
    mountPage();
    expect(await screen.findByRole("heading", { level: 1, name: "Janitor" })).toBeTruthy();
    // Wait for the environment to be read: the Policy card is on the page by then.
    expect(await screen.findByRole("region", { name: "Policy" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: TITLE })).toBeNull();
    expect(document.getElementById("task-history")).toBeNull();
    expect(reads).toBe(0);
  });

  it("draws the card between Policy and Run history on a swarm", async () => {
    mountPage();
    expect(await screen.findByRole("region", { name: TITLE })).toBeTruthy();
    const ids = Array.from(document.querySelectorAll("section[id]")).map((s) => s.id);
    expect(ids.indexOf("policy")).toBeLessThan(ids.indexOf("task-history"));
    expect(ids.indexOf("task-history")).toBeLessThan(ids.indexOf("history"));
  });
});

const RULE_HEADING = "Which exited task containers stay";

// The block's own element, under the heading the policy card links to.
async function rule() {
  const heading = await screen.findByRole("heading", { level: 3, name: RULE_HEADING });
  return { heading, block: heading.parentElement as HTMLElement };
}

// The lead, the explanation and the "keep count is larger" sentence, then the exceptions.
const paragraphs = (block: HTMLElement) =>
  Array.from(block.querySelectorAll("p"), (p) => p.textContent);
const exceptions = (block: HTMLElement) =>
  Array.from(block.querySelectorAll("li"), (li) => li.textContent);
const skeletons = (block: HTMLElement) => block.querySelectorAll('[data-slot="skeleton"]');

// Waits for both reads: until then the block is two skeletons.
async function sentences() {
  const found = await rule();
  await waitFor(() => expect(found.block.querySelector("p")).not.toBeNull());
  return found;
}

const NO_NUMBERS = [
  "Docker's limit and the janitor's keep count both decide this. Whichever leaves fewer old containers wins.",
  "Docker keeps a set number of task records per slot (per node for a global service), counting the current one, and removes older ones with their containers. The janitor, when on, removes exited containers beyond its keep count once the grace period has passed.",
];

const NO_NUMBER_EXCEPTIONS = [
  "Within the grace period, more can be present.",
  "A service with a restart max_attempts keeps max_attempts + 1 records, whatever the limit is, even -1.",
  "A node can set its own keep count or be switched off, under Policy.",
  "The label tierplan.keep=true and Keep stop only the janitor. Docker still removes a container when it removes its task record.",
  "A removed service's containers go, whatever either number says.",
];

describe("TaskHistoryRule", () => {
  it("explains a limit of 5 and a keep count of 2 with the saved numbers, and changes nothing", async () => {
    mountCard();
    const { heading, block } = await sentences();
    expect(heading.id).toBe("task-history-rule");
    expect(heading.getAttribute("tabindex")).toBe("-1");
    expect(paragraphs(block)).toEqual([
      "Up to 2 exited task containers stay per slot (per node for a global service).",
      "Docker keeps 5 task records, counting the current one, so at most 4 old. The janitor keeps the newest 2. The smaller number wins.",
    ]);
    expect(exceptions(block)).toEqual([
      "Within the grace period of 24 hours, more can be present.",
      ...NO_NUMBER_EXCEPTIONS.slice(1),
    ]);
    expect(Array.from(block.querySelectorAll("code"), (c) => c.textContent)).toEqual([
      "max_attempts",
      "max_attempts",
      "tierplan.keep=true",
    ]);
    expect(block.querySelector("button, a, input")).toBeNull();
    expect(writes).toEqual([]);
  });

  it("counts the current task, warns about a larger keep count and counts the nodes", async () => {
    limit = 2;
    policyAnswer = () =>
      Response.json(
        janitorPolicy({
          nodes: [
            {
              nodeId: "n1",
              name: "node-1",
              reporting: true,
              enabled: { value: true, overridden: false },
              keepN: { value: 9, overridden: true },
            },
            {
              nodeId: "n2",
              name: "node-2",
              reporting: true,
              enabled: { value: false, overridden: true },
              keepN: { value: 2, overridden: false },
            },
            {
              nodeId: "n3",
              name: "node-3",
              reporting: true,
              enabled: { value: true, overridden: false },
              keepN: { value: 2, overridden: false },
            },
          ],
        }),
      );
    mountCard();
    const { block } = await sentences();
    expect(paragraphs(block)).toEqual([
      "Up to 1 exited task container stays per slot (per node for a global service).",
      "Docker keeps 2 task records, counting the current one, so at most 1 old. The janitor keeps the newest 2. The smaller number wins.",
      "A keep count of 2 is more than Docker keeps. It has no effect unless the limit is raised to 3 or more.",
    ]);
    // Docker's limit is what binds here, so nothing more can be present within the grace period.
    expect(exceptions(block)).toEqual([
      NO_NUMBER_EXCEPTIONS[1],
      "2 nodes use their own settings. See Nodes under Policy.",
      ...NO_NUMBER_EXCEPTIONS.slice(3),
    ]);
  });

  it("words a grace period of one hour", async () => {
    policyAnswer = () =>
      Response.json(janitorPolicy({ graceHours: { value: 1, overridden: true } }));
    mountCard();
    const { block } = await sentences();
    expect(exceptions(block)[0]).toBe("Within the grace period of 1 hour, more can be present.");
  });

  it("uses the saved limit while another number is typed in the field", async () => {
    mountCard();
    const { block } = await sentences();
    type(await field(), "100");
    expect(paragraphs(block)[1]).toMatch(/^Docker keeps 5 task records/);
    expect(writes).toEqual([]);
  });

  it("explains a swarm that keeps every task", async () => {
    limit = -1;
    mountCard();
    const { block } = await sentences();
    expect(paragraphs(block)).toEqual([
      "Up to 2 exited task containers stay per slot (per node for a global service).",
      "Docker keeps every task record (the limit is -1), so only the janitor's keep count applies.",
    ]);
  });

  it("leaves only Docker's limit when the janitor is off", async () => {
    policyAnswer = () =>
      Response.json(janitorPolicy({ enabled: { value: false, overridden: true } }));
    mountCard();
    const { block } = await sentences();
    expect(paragraphs(block)).toEqual([
      "The janitor is off here, so only Docker's limit applies.",
      "Up to 4 old task containers stay per slot. Clean now still keeps the newest 2.",
    ]);
  });

  it.each([
    ["no manager is connected", () => (readAnswer = () => problem("no_manager", 503))],
    ["the limit cannot be read", () => (readAnswer = () => problem("internal", 500))],
    ["the policy cannot be read", () => (policyAnswer = () => problem("internal", 500))],
  ])("explains the rule without numbers when %s", async (_, arrange) => {
    arrange();
    me = makeMe({ envs: { [ENV]: "viewer" } });
    mountCard();
    const { block } = await sentences();
    expect(paragraphs(block)).toEqual(NO_NUMBERS);
    expect(exceptions(block)).toEqual(NO_NUMBER_EXCEPTIONS);
    // The only digits are the ones the rule itself has.
    expect(block.textContent?.replace("+ 1 records", "").replace("-1", "")).not.toMatch(/\d/);
    expect(writes).toEqual([]);
  });

  it.each([
    [
      "limit",
      () => {
        const fetched = vi.mocked(fetch).getMockImplementation() as typeof fetch;
        vi.mocked(fetch).mockImplementation((req, init) =>
          (req as Request).url.endsWith("/task-history")
            ? new Promise<Response>(() => {})
            : fetched(req, init),
        );
      },
    ],
    ["policy", () => (policyAnswer = () => new Promise<Response>(() => {}))],
  ])("shows two skeleton lines while the %s is being read", async (_, arrange) => {
    arrange();
    mountCard();
    const { block } = await rule();
    expect(skeletons(block)).toHaveLength(2);
    expect(block.querySelector("p, li")).toBeNull();
  });
});
