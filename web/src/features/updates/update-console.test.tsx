// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
  useParams,
} from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { HealthWait, outcomeOf, UpdateConsole } from "@/features/updates/update-console";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

// The update console (plan 12-17, IMG-06, D-05): an image update's job as the server holds it, read
// once over HTTP and followed over its stream, in the deploy console's parts.

const ENV = "e1";
const A = `sha256:${"a".repeat(64)}`;
const B = `sha256:${"b".repeat(64)}`;

interface Item {
  id: string;
  label: string;
  state: "waiting" | "running" | "done" | "failed" | "skipped" | "cancelled";
  code?: string;
  message?: string;
  current?: number;
  total?: number;
  unit?: string;
  result?: Record<string, string>;
  parent?: string;
}

const item = (over: Item): Record<string, unknown> => ({
  code: "",
  current: 0,
  total: 0,
  unit: "",
  message: "",
  detail: "",
  parent: "",
  kind: "step",
  result: {},
  ...over,
});

const check: Item = { id: "check", label: "Check the new version", state: "done" };
const pull: Item = {
  id: "pull",
  label: "Pull the image",
  state: "done",
  result: { nodes: "2" },
};
const update = (state: Item["state"] = "running"): Item => ({
  id: "update",
  label: "Update web",
  state,
});
const wait = (state: Item["state"] = "waiting", over: Partial<Item> = {}): Item => ({
  id: "wait",
  label: "Wait for the new tasks",
  state,
  ...over,
});

let state: "running" | "done" | "failed" | "cancelled" | "partial";
let kind: "service" | "container" | "bulk";
let workload: string;
let items: Item[];
let status: number;
let role: "viewer" | "operator" | "admin";
let lines: string[];
let from: string;
// How the server says the update's run ended, when it says: absent for a server that does not.
let runState: string | undefined;
let runReason: string | undefined;
let client: QueryClient;
// For the scan gate's refusal (35-21): the permissions beyond the role, the request the job answers, what the
// server answers an update that carries an override with, and the bodies it was sent.
let meExtras: string[];
let jobRequest: Record<string, unknown> | undefined;
let runAnswer: { status: number; type?: string; stackId?: string };
let runBodies: unknown[];
// The job a resend starts (j2): running with no steps unless a test says how it stands.
let resent: { state: string; items: Item[] } | undefined;

function jobBody() {
  return {
    id: "j1",
    runId: "r1",
    kind,
    workload,
    fromDigest: from,
    toDigest: B,
    startedBy: "ada",
    state,
    createdAt: "2026-11-04T12:00:00Z",
    finishedAt: state === "running" ? "" : "2026-11-04T12:00:09Z",
    items: items.map(item),
    output: lines.map((text, i) => ({ seq: i + 1, at: "2026-11-04T12:00:01Z", text })),
    ...(runState ? { runState } : {}),
    ...(runReason ? { runReason } : {}),
    ...(jobRequest ? { request: jobRequest } : {}),
  };
}

beforeEach(() => {
  state = "running";
  kind = "service";
  workload = "web";
  items = [check, pull, update(), wait(), { id: "health", label: "x", state: "waiting" }];
  status = 200;
  role = "viewer";
  lines = ["Pulled nginx on 2 nodes"];
  from = A;
  runState = undefined;
  runReason = undefined;
  meExtras = [];
  jobRequest = undefined;
  runAnswer = { status: 202 };
  runBodies = [];
  resent = undefined;
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, retryDelay: 0 } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") {
        return Response.json(makeMe({ envs: { [ENV]: role }, extras: { [ENV]: meExtras } }));
      }
      if (path === `/api/env/${ENV}/updates/run` && req.method === "POST") {
        runBodies.push(await req.json());
        if (runAnswer.status === 202) {
          return Response.json(
            { jobId: "j2", ...(runAnswer.stackId ? { stackId: runAnswer.stackId } : {}) },
            { status: 202 },
          );
        }
        return Response.json(
          { type: runAnswer.type, title: "x", status: runAnswer.status, detail: "d" },
          { status: runAnswer.status },
        );
      }
      if (path === `/api/env/${ENV}/update-jobs/j2`) {
        const next = resent ?? { state: "running", items: [] };
        return Response.json({
          ...jobBody(),
          id: "j2",
          state: next.state,
          items: next.items.map(item),
        });
      }
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (path === `/api/env/${ENV}/update-jobs/j1`) {
        return status === 200
          ? Response.json(jobBody())
          : Response.json(
              { type: "update_job_not_found", title: "Not found", status: 404 },
              { status: 404 },
            );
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

function mount() {
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <UpdateConsole envId={ENV} jobId="j1" />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const stream = () => FakeEventSource.instances[0];

// The console in a router that can follow the resend to its job, as the app's route does.
function mountRouted() {
  function ConsoleRoute() {
    const { envId, jobId } = useParams({ strict: false }) as { envId: string; jobId: string };
    return <UpdateConsole key={jobId} envId={envId} jobId={jobId} />;
  }
  const root = createRootRoute();
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({
        getParentRoute: () => root,
        path: "/env/$envId/update-jobs/$jobId",
        component: ConsoleRoute,
      }),
      createRoute({ getParentRoute: () => root, path: "/env/$envId/services" }),
      createRoute({
        getParentRoute: () => root,
        path: "/env/$envId/stacks/$stackId/deploys/$jobId",
      }),
    ]),
    history: createMemoryHistory({ initialEntries: [`/env/${ENV}/update-jobs/j1`] }),
  });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return router;
}

describe("UpdateConsole: a running update", () => {
  it("re-attaches to a running job: the title, the breadcrumb and the steps as they stand", async () => {
    mount();
    expect(await screen.findByRole("heading", { name: "Update of web" })).toBeTruthy();
    expect(screen.getByText("Prod")).toBeTruthy();
    expect(screen.getByText("Update of web", { selector: "li" })).toBeTruthy();
    expect(screen.getByText("Started by ada", { exact: false })).toBeTruthy();
    const steps = screen.getByRole("list", { name: "Steps of the deploy" });
    const text = steps.textContent ?? "";
    for (const label of [
      "Check the new version",
      "Pull the image on 2 nodes",
      "Update the service",
      "Wait for the new tasks",
      "Wait for a healthy check",
      "Done",
    ]) {
      expect(text).toContain(label);
    }
    // No result yet, and the stream opens at the update's own address.
    expect(screen.queryByText("Updated", { selector: "[data-slot=alert-title]" })).toBeNull();
    expect(stream()?.url).toContain(`/api/env/${ENV}/update-jobs/j1/stream`);
  });

  it("shows the live chip once the stream is live, and no result", async () => {
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    expect(screen.queryByText("Live")).toBeNull();
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    expect(await screen.findByText("Live")).toBeTruthy();
    expect(screen.queryByText("The update failed")).toBeNull();
  });

  it("follows the steps and ends in the success alert, with no live chip left", async () => {
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    await screen.findByText("Live");
    items = [
      check,
      pull,
      update("done"),
      wait("done"),
      { id: "health", label: "x", state: "done" },
    ];
    state = "done";
    await act(async () => stream()?.sendFrame("done", jobBody(), "9"));
    const title = await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")).toBeTruthy();
    expect(screen.getByText(`web now runs sha256:${"b".repeat(12)}.`)).toBeTruthy();
    expect(screen.queryByText("Live")).toBeNull();
    expect(screen.getByRole("link", { name: "Open web" })).toBeTruthy();
  });
});

describe("UpdateConsole: a finished update", () => {
  it("shows a job that already ended without the live chip, the success alert and the link", async () => {
    state = "done";
    items = [check, pull, update("done"), wait("done")];
    mount();
    expect(
      await screen.findByText("Updated", { selector: "[data-slot=alert-title]" }),
    ).toBeTruthy();
    expect(screen.getByText(`web now runs sha256:${"b".repeat(12)}.`)).toBeTruthy();
    expect(screen.queryByText("Live")).toBeNull();
    expect(screen.getByRole("link", { name: "Open web" }).getAttribute("href")).toContain(
      "/env/e1/services",
    );
    // The health step is listed only when the server added it.
    expect(screen.queryByText("Wait for a healthy check")).toBeNull();
    expect(screen.getByText(/Took/)).toBeTruthy();
  });

  it("says the update failed and why, from the step that stopped", async () => {
    state = "failed";
    items = [
      check,
      pull,
      {
        ...update("failed"),
        code: "service_rejected",
        message: "The swarm refused the new version. Nothing was changed.",
      },
      wait("skipped"),
    ];
    mount();
    const alert = await screen.findByText("The update failed", {
      selector: "[data-slot=alert-title]",
    });
    expect(alert.closest("[role=alert]")).toBeTruthy();
    expect(
      screen.getAllByText(/The swarm refused the new version\. Nothing was changed\./).length,
    ).toBeGreaterThan(0);
    expect(screen.queryByText("Updated", { selector: "[data-slot=alert-title]" })).toBeNull();
    expect(screen.queryByText(/rolled back/)).toBeNull();
  });
});

// The service steps of an update whose new tasks failed, as the server writes them when it also put the
// previous version back (12-22): the failing step, then the two steps it added.
const failingWait = (code: string): Item => ({
  id: "wait",
  label: "Wait for the new tasks",
  state: "failed",
  code,
  message: "The service did not finish updating in time.",
});
const restore = (back: Item["state"] = "done", waited: Item["state"] = "done"): Item[] => [
  { id: "rollback", label: "Roll back to the previous version", state: back },
  { id: "rollback_wait", label: "Wait for the previous version to run", state: waited },
];

describe("UpdateConsole: a cancel after the swarm took the update", () => {
  it("reads as cancelled, not failed, though the job has finished steps", async () => {
    state = "partial";
    items = [
      check,
      pull,
      update("done"),
      wait("cancelled", {
        code: "wait_cancelled",
        message:
          "Cancelled while waiting for the new version to run. The update had been applied and is left as it is; it was not confirmed running.",
      }),
    ];
    mount();
    expect(
      await screen.findByText("The update was cancelled", { selector: "[data-slot=alert-title]" }),
    ).toBeTruthy();
    expect(
      screen.queryByText("The update failed", { selector: "[data-slot=alert-title]" }),
    ).toBeNull();
  });
});

describe("UpdateConsole: a failed update that was rolled back (IMG-07, D-12)", () => {
  beforeEach(() => {
    state = "failed";
  });

  it("adds the two restore steps and says the update failed and was rolled back, with the old digest", async () => {
    items = [check, pull, update("done"), failingWait("timeout"), ...restore()];
    mount();
    const title = await screen.findByText("The update failed and was rolled back", {
      selector: "[data-slot=alert-title]",
    });
    const alert = title.closest("[data-slot=update-result]");
    expect(alert?.getAttribute("role")).toBe("status");
    expect(alert?.textContent).toContain(
      `web didn't finish updating within 10 minutes. TierPlan put sha256:${"a".repeat(12)} back.`,
    );
    expect(alert?.textContent).toContain(
      "The failed version won't be offered again until a newer one appears.",
    );
    const steps = screen.getByRole("list", { name: "Steps of the deploy" }).textContent ?? "";
    expect(steps).toContain("Roll back to the previous version");
    expect(steps).toContain("Wait for the previous version to run");
    // The heading names the outcome, and nothing says the update worked.
    expect(screen.getByRole("heading", { name: /Rolled back/ })).toBeTruthy();
    expect(screen.queryByText("Updated", { selector: "[data-slot=alert-title]" })).toBeNull();
    expect(screen.getByRole("link", { name: "Open web" })).toBeTruthy();
  });

  it.each([
    ["didnt_start", [], "web didn't start."],
    ["unhealthy", [], "web didn't become healthy within 10 minutes."],
    ["converge_timeout", [], "web didn't finish updating within 10 minutes."],
    ["network_full", [], "web didn't start."],
    ["engine_error", [], "web couldn't be updated."],
  ])(
    "words the failed step %s as a reason that ends a sentence about the service",
    async (code, _x, sentence) => {
      items = [check, pull, update("done"), failingWait(code), ...restore()];
      mount();
      await screen.findByText("The update failed and was rolled back");
      expect(screen.getByText(new RegExp(sentence.replaceAll(".", "\\.")))).toBeTruthy();
    },
  );

  it("takes the window of an unhealthy wait from the health step, in seconds", async () => {
    items = [
      check,
      pull,
      update("done"),
      { id: "wait", label: "x", state: "done" },
      {
        id: "health",
        label: "x",
        state: "failed",
        code: "unhealthy",
        unit: "seconds",
        total: 120,
        message: "The new version did not become healthy.",
      },
      ...restore(),
    ];
    mount();
    expect(await screen.findByText(/web didn't become healthy within 2 minutes\./)).toBeTruthy();
  });

  it("says TierPlan restarted when the job only restores (a recovery after a restart)", async () => {
    state = "done";
    items = restore();
    mount();
    await screen.findByText("The update failed and was rolled back");
    expect(
      screen.getByText(/TierPlan restarted during this update\. TierPlan put sha256:a{12} back\./),
    ).toBeTruthy();
    expect(screen.queryByText("Updated", { selector: "[data-slot=alert-title]" })).toBeNull();
  });

  it("does not say rolled back when the recovery found the service as the update had never changed it", async () => {
    state = "partial";
    items = [
      {
        id: "rollback",
        label: "Roll back to the previous version",
        state: "done",
        code: "nothing_to_put_back",
        message: "The update had not changed the service, so nothing was put back.",
      },
      { id: "rollback_wait", label: "Wait for the previous version to run", state: "skipped" },
    ];
    mount();
    await screen.findByText("The update failed", { selector: "[data-slot=alert-title]" });
    expect(screen.queryByText(/rolled back/)).toBeNull();
    expect(screen.queryByText(/put sha256/)).toBeNull();
  });

  it("shows the destructive alert when the rollback itself failed, with why", async () => {
    items = [
      check,
      pull,
      update("done"),
      failingWait("didnt_start"),
      {
        id: "rollback",
        label: "x",
        state: "failed",
        code: "restore_refused",
        message: "The swarm would not take the previous version back.",
      },
      { id: "rollback_wait", label: "x", state: "skipped", code: "not_run" },
    ];
    mount();
    const title = await screen.findByText("The rollback failed", {
      selector: "[data-slot=alert-title]",
    });
    const alert = title.closest("[data-slot=update-result]");
    expect(alert?.getAttribute("role")).toBe("alert");
    expect(alert?.textContent).toContain(
      `web may not be running the version you expect. TierPlan couldn't restore sha256:${"a".repeat(12)}: the swarm wouldn't take it back.`,
    );
    expect(screen.queryByText("The update failed and was rolled back")).toBeNull();
  });

  it("does not call it a rollback when somebody else changed the service meanwhile", async () => {
    items = [
      check,
      pull,
      update("done"),
      failingWait("timeout"),
      {
        id: "rollback",
        label: "x",
        state: "failed",
        code: "restore_service_changed",
        message:
          "The service was changed by someone else, so the previous version was not put back.",
      },
      { id: "rollback_wait", label: "x", state: "skipped", code: "not_run" },
    ];
    mount();
    const title = await screen.findByText("The update failed", {
      selector: "[data-slot=alert-title]",
    });
    expect(title.closest("[role=alert]")).toBeTruthy();
    expect(
      screen.getAllByText(/changed by someone else, so the previous version was not put back/)
        .length,
    ).toBeGreaterThan(0);
    expect(screen.queryByText(/was rolled back/)).toBeNull();
  });

  it("announces the outcome once, and not for a job that had already ended", async () => {
    state = "running";
    items = [check, pull, update("done"), wait("running"), ...restore("waiting", "waiting")];
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    await screen.findByText("Live");
    const spoken = () => document.querySelector("[data-slot=update-announcer]")?.textContent;
    expect(spoken()).toBe("");
    state = "failed";
    items = [check, pull, update("done"), failingWait("timeout"), ...restore()];
    await act(async () => stream()?.sendFrame("done", jobBody(), "9"));
    await screen.findByText("The update failed and was rolled back");
    expect(spoken()).toBe("Update of web failed and was rolled back.");
  });

  it("announces a success as completed", async () => {
    state = "running";
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    await screen.findByText("Live");
    state = "done";
    items = [check, pull, update("done"), wait("done")];
    await act(async () => stream()?.sendFrame("done", jobBody(), "9"));
    await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(document.querySelector("[data-slot=update-announcer]")?.textContent).toBe(
      "Update of web completed.",
    );
  });
});

describe("UpdateConsole: a pull that failed changed nothing (user decision, D-14)", () => {
  beforeEach(() => {
    state = "failed";
    items = [
      check,
      {
        ...pull,
        state: "failed",
        code: "registry_unreachable",
        message: "The image could not be pulled, so nothing was changed.",
      },
      { ...update("skipped"), code: "not_run" },
      wait("skipped"),
    ];
  });

  it("says the image could not be pulled and nothing was changed, and never that it was rolled back", async () => {
    mount();
    const title = await screen.findByText("The image couldn't be pulled", {
      selector: "[data-slot=alert-title]",
    });
    const alert = title.closest("[data-slot=update-result]");
    expect(alert?.getAttribute("role")).toBe("status");
    expect(alert?.textContent).toContain(
      `Nothing was changed: web still runs sha256:${"a".repeat(12)}.`,
    );
    expect(document.body.textContent).not.toMatch(/rolled back/i);
    expect(screen.queryByText("Roll back to the previous version")).toBeNull();
    expect(screen.getByRole("heading", { name: /Not updated/ })).toBeTruthy();
  });

  it("offers Update anyway to an Operator", async () => {
    role = "operator";
    mount();
    const button = await screen.findByRole("button", { name: "Update anyway…" });
    expect(button.getAttribute("aria-disabled")).toBeNull();
  });

  it("shows Update anyway unavailable to a Viewer", async () => {
    mount();
    const button = (await screen.findByRole("button", {
      name: "Update anyway…",
    })) as HTMLButtonElement;
    expect(button.disabled || button.getAttribute("aria-disabled") === "true").toBe(true);
  });

  it("announces that the image could not be pulled", async () => {
    state = "running";
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    await screen.findByText("Live");
    state = "failed";
    items = [{ ...pull, state: "failed", code: "registry_unreachable" }];
    await act(async () => stream()?.sendFrame("done", jobBody(), "9"));
    await screen.findByText("The image couldn't be pulled");
    expect(document.querySelector("[data-slot=update-announcer]")?.textContent).toBe(
      "Update of web failed. The image could not be pulled and nothing was changed.",
    );
  });
});

describe("UpdateConsole: a container that failed after the old one was touched", () => {
  const step = (id: string, state: Item["state"], over: Partial<Item> = {}): Item => ({
    id,
    label: "x",
    state,
    ...over,
  });

  beforeEach(() => {
    kind = "container";
    workload = "cache";
    state = "failed";
    items = [
      step("check", "done"),
      step("pull", "done"),
      step("create", "done"),
      step("swap", "done"),
      step("start", "failed", { code: "didnt_start", message: "The new version did not start." }),
      step("remove_old", "skipped", { code: "not_run" }),
    ];
  });

  it("reads the old container's return as a rollback", async () => {
    lines = ["Create cache", "The new container did not start"];
    mount();
    await screen.findByText("The update failed and was rolled back");
    expect(screen.getByText(/cache didn't start\. TierPlan put sha256:a{12} back\./)).toBeTruthy();
  });

  it("reads a restore that did not work as a failed rollback", async () => {
    lines = [
      "The old container could not be put back. It is cache_old if it was renamed; check cache on the node.",
    ];
    mount();
    await screen.findByText("The rollback failed", { selector: "[data-slot=alert-title]" });
    expect(screen.getByText(/the old container couldn't be put back/)).toBeTruthy();
  });

  it("does not claim a rollback for a failure before the old container was touched", async () => {
    items = [
      step("check", "done"),
      step("pull", "done"),
      step("create", "failed", {
        code: "create_refused",
        message: "The new container could not be created, so nothing was changed.",
      }),
      step("swap", "skipped", { code: "not_run" }),
    ];
    mount();
    await screen.findByText("The update failed", { selector: "[data-slot=alert-title]" });
    expect(screen.queryByText(/rolled back/)).toBeNull();
  });
});

// A recovery after a restart runs one restore step, and that step reads done whether it put the old
// container back or found nothing to put back. The run's record says which (runState).
describe("UpdateConsole: a recovery after a restart reads the run, not the steps", () => {
  const restoreStep = (over: Partial<Item> = {}): Item => ({
    id: "rollback",
    label: "Put the old container back",
    state: "done",
    ...over,
  });

  beforeEach(() => {
    kind = "container";
    workload = "cache";
    state = "done";
    runReason = "server_restarted";
    lines = [
      "TierPlan restarted during this update. Putting cache back to sha256:aaaaaaaaaaaa",
      "cache runs the version it ran before the update",
    ];
  });

  it("does not say rolled back or updated for a container the update never touched", async () => {
    runState = "failed";
    items = [restoreStep()];
    mount();
    await screen.findByText("The update failed", { selector: "[data-slot=alert-title]" });
    expect(screen.getByText(/TierPlan restarted during this update\. Open cache/)).toBeTruthy();
    expect(screen.queryByText(/rolled back/i)).toBeNull();
    expect(screen.queryByText(/put sha256/)).toBeNull();
    expect(screen.queryByText("Updated", { selector: "[data-slot=alert-title]" })).toBeNull();
    // The step list does not call the restore a rollback, nor tick the update's end.
    expect(screen.queryByText("Roll back to the previous version")).toBeNull();
    expect(screen.getByText("Check what the update changed")).toBeTruthy();
    const steps = within(screen.getByRole("list", { name: "Steps of the deploy" })).getAllByRole(
      "listitem",
    );
    expect(steps.at(-1)?.textContent).toBe("DoneSkipped");
  });

  it("says rolled back when the old container really was put back", async () => {
    runState = "rolled_back";
    items = [restoreStep()];
    mount();
    await screen.findByText("The update failed and was rolled back");
    expect(screen.getByText(/TierPlan restarted during this update\. TierPlan put/)).toBeTruthy();
  });

  it("reads a service the update never wrote the same way", async () => {
    kind = "service";
    workload = "web";
    state = "partial";
    runState = "failed";
    items = [
      {
        id: "rollback",
        label: "Roll back to the previous version",
        state: "done",
        code: "nothing_to_put_back",
        message: "The update had not changed the service, so nothing was put back.",
      },
      { id: "rollback_wait", label: "Wait for the previous version to run", state: "skipped" },
    ];
    mount();
    await screen.findByText("The update failed", { selector: "[data-slot=alert-title]" });
    expect(screen.getByText(/TierPlan restarted during this update\. Open web/)).toBeTruthy();
    expect(screen.queryByText(/rolled back/i)).toBeNull();
  });
});

describe("UpdateConsole: a job that is gone", () => {
  it("says finished updates stay only a short while, and offers the services", async () => {
    status = 404;
    mount();
    expect(await screen.findByText("This update is no longer listed")).toBeTruthy();
    await waitFor(() => expect(screen.getByRole("link", { name: "Open services" })).toBeTruthy());
  });
});

describe("UpdateConsole: a container update", () => {
  const step = (id: string, label: string, state: Item["state"]): Item => ({ id, label, state });

  beforeEach(() => {
    kind = "container";
    workload = "cache";
  });

  it("lists the steps of a recreate, in the console's words, with the old container's removal last", async () => {
    items = [
      step("check", "x", "done"),
      step("pull", "x", "done"),
      step("create", "x", "done"),
      step("swap", "x", "done"),
      step("start", "x", "done"),
      step("health", "x", "running"),
      step("remove_old", "x", "waiting"),
    ];
    mount();
    expect(await screen.findByRole("heading", { name: "Update of cache" })).toBeTruthy();
    const steps = screen.getByRole("list", { name: "Steps of the deploy" });
    const labels = Array.from(steps.querySelectorAll("li")).map((li) => li.textContent ?? "");
    const order = [
      "Check the new version",
      "Pull the image",
      "Create the new container",
      "Stop and rename the old container",
      "Start the new container",
      "Wait for a healthy check",
      "Remove the old container",
      "Done",
    ];
    let from = 0;
    for (const label of order) {
      const at = labels.findIndex((text, i) => i >= from && text.includes(label));
      expect(at, label).toBeGreaterThanOrEqual(from);
      from = at + 1;
    }
  });

  it("says how long the new container may still take to be healthy, with a progress bar", async () => {
    items = [
      step("check", "x", "done"),
      step("pull", "x", "done"),
      step("create", "x", "done"),
      step("swap", "x", "done"),
      step("start", "x", "done"),
      step("health", "x", "running"),
      step("remove_old", "x", "waiting"),
    ];
    mount();
    expect(
      await screen.findByText("Waiting for cache to be healthy. Up to 5 minutes left."),
    ).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Time left to become healthy" })).toBeTruthy();
  });

  it("shows no health wait for a container without a health check, nor once the update ended", async () => {
    state = "done";
    items = [
      step("check", "x", "done"),
      step("pull", "x", "done"),
      step("create", "x", "done"),
      step("swap", "x", "done"),
      step("start", "x", "done"),
      step("remove_old", "x", "done"),
    ];
    mount();
    expect(
      await screen.findByText("Updated", { selector: "[data-slot=alert-title]" }),
    ).toBeTruthy();
    expect(screen.queryByText(/to be healthy/)).toBeNull();
    expect(screen.queryByText("Wait for a healthy check")).toBeNull();
    // The link goes to the containers, not the services.
    expect(screen.getByRole("link", { name: "Open cache" }).getAttribute("href")).toContain(
      "/env/e1/containers",
    );
  });
});

describe("UpdateConsole: the scan step of an update (GATE-01, S2)", () => {
  // The server's own label is only a fallback: the console words the step from updates.console.steps.scan.
  const scan = (state: Item["state"], result: Record<string, string> = {}): Item => ({
    id: "scan",
    label: "the server's words",
    state,
    result,
  });
  const scanRow = (over: Partial<Item> = {}): Item => ({
    id: "scan:nginx@sha256:aaa",
    label: "nginx@sha256:aaa",
    state: "running",
    parent: "scan",
    result: {
      phase: "scanning",
      node: "node-a",
      image: "nginx@sha256:aaa",
      repository: "nginx",
      startedAt: "2026-12-09T11:58:45Z",
    },
    ...over,
  });
  const labelsOf = () =>
    Array.from(screen.getByRole("list", { name: "Steps of the deploy" }).children).map(
      (li) => li.textContent ?? "",
    );
  const inOrder = (labels: string[], order: string[]) => {
    let from = 0;
    for (const label of order) {
      const at = labels.findIndex((text, i) => i >= from && text.includes(label));
      expect(at, label).toBeGreaterThanOrEqual(from);
      from = at + 1;
    }
  };

  it("lists Check for vulnerabilities between the pull and the update, with its sub-row inside it", async () => {
    items = [check, pull, scan("running"), scanRow(), update("waiting"), wait("waiting")];
    mount();
    expect(await screen.findByRole("heading", { name: "Update of web" })).toBeTruthy();
    const labels = labelsOf();
    inOrder(labels, [
      "Check the new version",
      "Pull the image on 2 nodes",
      "Check for vulnerabilities",
      "Update the service",
      "Wait for the new tasks",
      "Done",
    ]);
    expect(document.body.textContent).not.toContain("the server's words");
    // The sub-row is drawn inside the scan step, not as a line of its own.
    const line = labels.find((text) => text.includes("Check for vulnerabilities")) ?? "";
    expect(line).toContain("Scanning on node-a");
    expect(labels.filter((text) => text.includes("Scanning on node-a"))).toHaveLength(1);
  });

  it("counts the steps of the list in the progress, not the scan sub-rows inside one", async () => {
    items = [
      check,
      pull,
      scan("running"),
      scanRow({ state: "done", result: { phase: "done", image: "nginx@sha256:aaa" } }),
      scanRow({
        id: "scan:nginx@sha256:aaa|linux/arm64",
        state: "done",
        result: { phase: "done", image: "nginx@sha256:aaa" },
      }),
      update("waiting"),
      wait("waiting"),
    ];
    mount();
    expect(await screen.findByRole("heading", { name: "Update of web" })).toBeTruthy();
    // check, pull, scan, update, wait and the closing Done: six lines, two of them done.
    expect(screen.getByText("2 of 6 steps done")).toBeTruthy();
  });

  it("lists it in a container update between the pull and the create", async () => {
    kind = "container";
    workload = "cache";
    items = [
      check,
      pull,
      scan("done", { skip: "no_image_changes" }),
      { id: "create", label: "x", state: "waiting" },
      { id: "swap", label: "x", state: "waiting" },
      { id: "start", label: "x", state: "waiting" },
    ];
    mount();
    expect(await screen.findByRole("heading", { name: "Update of cache" })).toBeTruthy();
    inOrder(labelsOf(), [
      "Pull the image",
      "Check for vulnerabilities",
      "Create the new container",
      "Stop and rename the old container",
      "Start the new container",
    ]);
  });

  it("reads Skipped with the scanning-off sentence for a skipped scan", async () => {
    state = "done";
    items = [check, pull, scan("done", { skip: "scanning_off" }), update("done"), wait("done")];
    mount();
    await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    const line = labelsOf().find((text) => text.includes("Check for vulnerabilities")) ?? "";
    expect(line).toContain("Skipped");
    expect(line).toContain("Scanning is off in Prod, so images are not checked before the switch.");
  });

  it("draws nothing for a scan the server did not gate", async () => {
    state = "done";
    items = [check, pull, scan("done", { skip: "gate_off" }), update("done"), wait("done")];
    mount();
    await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(document.body.textContent).not.toContain("Check for vulnerabilities");
  });

  it("reads a done update with a warned scan as updated, with the warning on the scan step", async () => {
    state = "done";
    items = [
      check,
      pull,
      scan("done", { outcome: "warned", blockCount: "2", blocking: "off" }),
      update("done"),
      wait("done"),
    ];
    mount();
    const title = await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")).toBeTruthy();
    expect(screen.queryByText("The update failed")).toBeNull();
    const line = screen.getByText("Check for vulnerabilities").closest("li") as HTMLElement;
    expect(line.querySelector("svg.text-status-warning-text")).toBeTruthy();
  });

  it("still maps a failed pull to pull_failed when the scan step never ran", async () => {
    state = "failed";
    items = [
      check,
      { ...pull, state: "failed", code: "registry_unreachable", message: "x" },
      scan("skipped"),
      update("skipped"),
      wait("skipped"),
    ];
    mount();
    expect(
      await screen.findByText("The image couldn't be pulled", {
        selector: "[data-slot=alert-title]",
      }),
    ).toBeTruthy();
  });
});

// The scan gate's refusal of an update (plan 35-21, GATE-02, GATE-03, GATE-04, S2, D-16 b).
describe("UpdateConsole: an update the scan gate refused", () => {
  const KEY = "sha256:aaa linux/amd64";
  const scanStep = (code: string, over: Partial<Item> = {}): Item => ({
    id: "scan",
    label: "the server's words",
    state: "failed",
    code,
    message: "nginx:1.27 has 1 finding at or above 9.0.",
    result: {
      outcome: "refused",
      code,
      image: "nginx:1.27",
      keys: JSON.stringify([KEY]),
      blocking: "true",
      overrideAllowed: "true",
      automatic: "false",
    },
    ...over,
  });
  const blockedRow: Item = {
    id: "scan:nginx:1.27|linux/amd64",
    label: "nginx:1.27",
    state: "done",
    parent: "scan",
    result: {
      phase: "done",
      outcome: "blocked",
      image: "nginx:1.27",
      platform: "linux/amd64",
      key: "aaa_linux_amd64",
      blockCount: "1",
      threshold: "9.0",
      source: "new",
      node: "n1",
    },
  };
  const unverifiedRow: Item = {
    ...blockedRow,
    result: {
      phase: "done",
      outcome: "unverified",
      image: "nginx:1.27",
      platform: "linux/amd64",
      key: "aaa_linux_amd64",
      reasonCode: "timeout",
      threshold: "9.0",
      node: "n1",
    },
  };
  const skippedRest = (): Item[] => [
    { id: "update", label: "Update web", state: "skipped", code: "not_run" },
    { id: "wait", label: "Wait", state: "skipped", code: "not_run" },
  ];
  const request = { kind: "service", name: "web", expect: { web: B } };

  beforeEach(() => {
    state = "failed";
    role = "operator";
    meExtras = ["vulns.override"];
    jobRequest = request;
    runState = "failed";
    items = [check, pull, scanStep("vuln_blocked"), blockedRow, ...skippedRest()];
  });

  it("reads a failed scan step with a vuln code as a refused update, not a failed one", () => {
    const view = (over: Partial<Item>[] = []) =>
      ({
        state: "failed",
        runState: "failed",
        kind: "service",
        workload: "web",
        items: [check, pull, scanStep("vuln_blocked", ...over)].map(item),
      }) as unknown as Parameters<typeof outcomeOf>[0];
    expect(outcomeOf(view())).toBe("vuln_refused");
    expect(outcomeOf({ ...view(), runState: undefined } as Parameters<typeof outcomeOf>[0])).toBe(
      "vuln_refused",
    );
  });

  it("offers no override when the refusal names no key to cover", async () => {
    // An image no node could be found for ends with no key; an override must name one.
    const { key: _key, ...rowResult } = blockedRow.result as Record<string, string>;
    items = [
      check,
      pull,
      scanStep("vuln_unverified", {
        result: { ...scanStep("vuln_unverified").result, keys: "[]", code: "vuln_unverified" },
      }),
      {
        ...blockedRow,
        result: { ...rowResult, outcome: "unverified", reasonCode: "no_capable_holder" },
      },
      ...skippedRest(),
    ];
    mount();
    const alert = await screen.findByRole("alert");
    expect(
      within(alert).getByText("Update stopped: couldn't check for vulnerabilities"),
    ).toBeTruthy();
    // The permission has loaded: the button is still not there, and no other action sentence is made up.
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 100));
    });
    expect(screen.queryByRole("button", { name: "Override and update…" })).toBeNull();
    expect(within(alert).queryByRole("button")).toBeNull();
    expect(within(alert).queryByText(/This ran on its own/)).toBeNull();
    expect(within(alert).queryByText(/You can't override/)).toBeNull();
  });

  it("shows Update blocked by vulnerabilities with the workload, and no Update anyway", async () => {
    mount();
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText("Update blocked by vulnerabilities")).toBeTruthy();
    expect(within(alert).getByText(/stopped before changing web/)).toBeTruthy();
    expect(await within(alert).findByRole("button", { name: "Override and update…" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Update anyway…" })).toBeNull();
    expect(screen.queryByText("The update failed")).toBeNull();
    // The title line reads a refusal, not a failure.
    const heading = screen.getByRole("heading", { name: /Update of web/ });
    expect(within(heading).getByText("Refused")).toBeTruthy();
    expect(within(heading).queryByText("Failed")).toBeNull();
  });

  it("says why a check could not be made when it is unverified", async () => {
    items = [check, pull, scanStep("vuln_unverified"), unverifiedRow, ...skippedRest()];
    mount();
    const alert = await screen.findByRole("alert");
    expect(
      within(alert).getByText("Update stopped: couldn't check for vulnerabilities"),
    ).toBeTruthy();
    expect(within(alert).getByText(/the scan took too long/)).toBeTruthy();
  });

  it("resends the job's request with the override and opens the new job with replace", async () => {
    const router = mountRouted();
    fireEvent.click(await screen.findByRole("button", { name: "Override and update…" }));
    const dialog = await screen.findByRole("dialog", {
      name: "Update with known vulnerabilities?",
    });
    fireEvent.change(within(dialog).getByRole("textbox", { name: "Reason" }), {
      target: { value: "patched next week" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Update anyway" }));
    await waitFor(() => expect(runBodies).toHaveLength(1));
    expect(runBodies[0]).toEqual({
      ...request,
      vulnOverride: { reason: "patched next week", keys: [KEY] },
    });
    await waitFor(() => expect(router.state.location.pathname).toBe("/env/e1/update-jobs/j2"));
    expect(router.history.canGoBack()).toBe(false);
  });

  it("announces the refusal once, by the image", async () => {
    state = "running";
    runState = undefined;
    items = [check, pull, { id: "scan", label: "x", state: "running" }, update("waiting"), wait()];
    mount();
    await screen.findByRole("heading", { name: "Update of web" });
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "1"));
    state = "failed";
    runState = "failed";
    items = [check, pull, scanStep("vuln_blocked"), blockedRow, ...skippedRest()];
    await act(async () => stream()?.sendFrame("snapshot", jobBody(), "2"));
    await screen.findByText("Update blocked by vulnerabilities");
    const spoken = Array.from(document.querySelectorAll('[data-slot="update-announcer"] p')).map(
      (p) => p.textContent,
    );
    expect(spoken).toEqual(["nginx:1.27 is blocked by vulnerabilities"]);
  });

  it("offers no override on an update that nobody started, even to an administrator", async () => {
    role = "admin";
    jobRequest = undefined;
    mount();
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText(/This ran on its own/)).toBeTruthy();
    expect(within(alert).queryByRole("button")).toBeNull();
    // Roles have loaded: the way to the workload is the only action.
    expect(await screen.findByRole("link", { name: "Open web" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Override and update…" })).toBeNull();
  });

  it("says what permission is missing for a person without vulns.override", async () => {
    meExtras = [];
    mount();
    const alert = await screen.findByRole("alert");
    expect(
      await within(alert).findByText(
        /You can't override a vulnerability block\. Ask an administrator/,
      ),
    ).toBeTruthy();
    expect(within(alert).queryByRole("button")).toBeNull();
  });

  it("says overrides are off when the environment does not allow them", async () => {
    items = [
      check,
      pull,
      scanStep("vuln_blocked", {
        result: { ...scanStep("vuln_blocked").result, overrideAllowed: "false" },
      }),
      blockedRow,
      ...skippedRest(),
    ];
    mount();
    const alert = await screen.findByRole("alert");
    expect(await within(alert).findByText(/Overrides are turned off in Prod/)).toBeTruthy();
    expect(within(alert).queryByRole("button")).toBeNull();
  });

  it("keeps the dialog open with the sentence and the typed reason when the server refuses the override", async () => {
    runAnswer = { status: 409, type: "vuln_override_not_allowed" };
    const router = mountRouted();
    fireEvent.click(await screen.findByRole("button", { name: "Override and update…" }));
    const dialog = await screen.findByRole("dialog");
    const reason = within(dialog).getByRole("textbox", { name: "Reason" }) as HTMLTextAreaElement;
    fireEvent.change(reason, { target: { value: "accepted" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Update anyway" }));
    expect(await within(dialog).findByText(/Overrides were turned off in Prod/)).toBeTruthy();
    expect(reason.value).toBe("accepted");
    expect(router.state.location.pathname).toBe("/env/e1/update-jobs/j1");
  });

  it("shows the new refusal when the resend is refused again for a key the override did not name", async () => {
    const other: Item = {
      ...blockedRow,
      id: "scan:redis:7|linux/amd64",
      label: "redis:7",
      result: { ...blockedRow.result, image: "redis:7", key: "bbb_linux_amd64" },
    };
    resent = {
      state: "failed",
      items: [
        check,
        pull,
        scanStep("vuln_blocked", {
          result: {
            ...scanStep("vuln_blocked").result,
            image: "redis:7",
            keys: JSON.stringify(["sha256:bbb linux/amd64"]),
          },
        }),
        other,
        ...skippedRest(),
      ],
    };
    const router = mountRouted();
    fireEvent.click(await screen.findByRole("button", { name: "Override and update…" }));
    const first = await screen.findByRole("dialog");
    fireEvent.change(within(first).getByRole("textbox", { name: "Reason" }), {
      target: { value: "accepted" },
    });
    fireEvent.click(within(first).getByRole("button", { name: "Update anyway" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/env/e1/update-jobs/j2"));
    // The new console's own refusal, with its own key, ready to be overridden in turn.
    fireEvent.click(await screen.findByRole("button", { name: "Override and update…" }));
    const second = await screen.findByRole("dialog");
    expect(within(second).getByText("redis:7")).toBeTruthy();
    fireEvent.change(within(second).getByRole("textbox", { name: "Reason" }), {
      target: { value: "again" },
    });
    fireEvent.click(within(second).getByRole("button", { name: "Update anyway" }));
    await waitFor(() => expect(runBodies).toHaveLength(2));
    expect((runBodies[1] as { vulnOverride: { keys: string[] } }).vulnOverride.keys).toEqual([
      "sha256:bbb linux/amd64",
    ]);
  });

  it("resends a stack's update to the stack's console when the server says a stack runs it", async () => {
    runAnswer = { status: 202, stackId: "s1" };
    const router = mountRouted();
    fireEvent.click(await screen.findByRole("button", { name: "Override and update…" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByRole("textbox", { name: "Reason" }), {
      target: { value: "accepted" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Update anyway" }));
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/env/e1/stacks/s1/deploys/j2"),
    );
    expect(router.history.canGoBack()).toBe(false);
  });

  it("still reads an update whose scan only warned as updated", async () => {
    state = "done";
    runState = undefined;
    items = [
      check,
      pull,
      { id: "scan", label: "x", state: "done", result: { outcome: "warned" } },
      update("done"),
      wait("done"),
      { id: "health", label: "x", state: "done" },
    ];
    mount();
    expect(await screen.findByText("Updated", { selector: "span" })).toBeTruthy();
    expect(screen.queryByText("Refused")).toBeNull();
  });
});

describe("UpdateConsole: the cleanup of images pulled for a stopped update (D-18)", () => {
  const scanItem = (state: Item["state"], result: Record<string, string> = {}): Item => ({
    id: "scan",
    label: "x",
    state,
    result,
  });

  it("says how many pulled images a cancelled update removed again", async () => {
    state = "cancelled";
    items = [
      check,
      pull,
      scanItem("cancelled", { scanPulledRemoved: "1" }),
      update("skipped"),
      wait("skipped"),
    ];
    mount();
    const title = await screen.findByText("The update was cancelled", {
      selector: "[data-slot=alert-title]",
    });
    expect(title.closest("[data-slot=update-result]")?.textContent).toContain(
      "The 1 image pulled only for the scan was removed again.",
    );
  });

  it("says how many in the plural", async () => {
    state = "cancelled";
    items = [check, pull, scanItem("cancelled", { scanPulledRemoved: "3" }), update("skipped")];
    mount();
    expect(
      await screen.findByText("The 3 images pulled only for the scan were removed again."),
    ).toBeTruthy();
  });

  it("names the image a failed pull left on a node, and keeps the pull_failed outcome", async () => {
    state = "failed";
    items = [
      check,
      {
        ...pull,
        state: "failed",
        code: "registry_unreachable",
        message: "x",
        result: { scanPulledLeft: JSON.stringify([{ image: "nginx:1.27", node: "node-a" }]) },
      },
      update("skipped"),
      wait("skipped"),
    ];
    mount();
    const title = await screen.findByText("The image couldn't be pulled", {
      selector: "[data-slot=alert-title]",
    });
    expect(title.closest("[data-slot=update-result]")?.textContent).toContain(
      "TierPlan couldn't remove nginx:1.27 from node-a. Remove it under Images.",
    );
  });

  it("adds it to a failed update's result too", async () => {
    state = "failed";
    items = [
      check,
      pull,
      { ...scanItem("failed", { scanPulledRemoved: "2" }), code: "scan_failed", message: "no" },
      update("skipped"),
    ];
    mount();
    const title = await screen.findByText("The update failed", {
      selector: "[data-slot=alert-title]",
    });
    expect(title.closest("[data-slot=update-result]")?.textContent).toContain(
      "The 2 images pulled only for the scan were removed again.",
    );
  });

  it("draws no cleanup sentence for a done update, nor for bad cleanup data", async () => {
    state = "done";
    items = [
      check,
      pull,
      scanItem("done", { scanPulledRemoved: "1", scanPulledLeft: "{not json" }),
      update("done"),
      wait("done"),
    ];
    mount();
    await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(document.body.textContent).not.toContain("pulled only for the scan");
    expect(document.body.textContent).not.toContain("couldn't remove");
  });

  it("draws an image name from the job as text, not markup", async () => {
    state = "cancelled";
    items = [
      check,
      scanItem("cancelled", {
        scanPulledLeft: JSON.stringify([{ image: "<img src=x onerror=alert(1)>", node: "n" }]),
      }),
    ];
    mount();
    await screen.findByText("The update was cancelled", { selector: "[data-slot=alert-title]" });
    expect(document.querySelector("[data-slot=update-result] img")).toBeNull();
    expect(document.body.textContent).toContain("<img src=x onerror=alert(1)>");
  });
});

describe("HealthWait", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  const bar = () => screen.getByRole("progressbar");
  const polite = () =>
    Array.from(document.querySelectorAll("[aria-live=polite] p")).map((p) => p.textContent);
  const tick = (ms: number) =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(ms);
    });

  it("counts down in the line, but the bar and the polite region change once per quarter", async () => {
    render(<HealthWait name="web" windowSeconds={80} />);
    expect(screen.getByText("Waiting for web to be healthy. Up to 1 minute left.")).toBeTruthy();
    expect(bar().getAttribute("aria-valuetext")).toBe(
      "Waiting for web to be healthy, 1 minute left",
    );

    // Part-way through the first quarter the line has moved on, and nothing was spoken.
    await tick(10_000);
    expect(screen.getByText("Waiting for web to be healthy. Up to 1 minute left.")).toBeTruthy();
    await tick(10_000);
    expect(polite()).toEqual(["Waiting for web to be healthy, 1 minute left"]);
    await tick(10_000);
    expect(screen.getByText("Waiting for web to be healthy. Up to 50 seconds left.")).toBeTruthy();
    // The bar still reads what it read when the quarter began.
    expect(bar().getAttribute("aria-valuetext")).toBe(
      "Waiting for web to be healthy, 1 minute left",
    );
    expect(polite()).toHaveLength(1);

    await tick(10_000);
    expect(bar().getAttribute("aria-valuetext")).toBe(
      "Waiting for web to be healthy, 40 seconds left",
    );
    expect(polite()).toEqual([
      "Waiting for web to be healthy, 1 minute left",
      "Waiting for web to be healthy, 40 seconds left",
    ]);
  });

  it("stops at zero and never speaks more than four times", async () => {
    render(<HealthWait name="web" windowSeconds={80} />);
    for (let i = 0; i < 6; i++) await tick(20_000);
    expect(screen.getByText("Waiting for web to be healthy. Up to 0 seconds left.")).toBeTruthy();
    expect(polite()).toHaveLength(4);
    expect(bar().getAttribute("aria-valuenow")).toBe("100");
  });
});

// A bulk update (plan 12-31, D-11): one job for the environment with a top-level item for each workload,
// the steps of its update under it, and a summary the job ends with.
describe("UpdateConsole: a bulk update", () => {
  const top = (
    id: string,
    label: string,
    state: Item["state"],
    over: Partial<Item> = {},
  ): Item => ({
    id,
    label,
    state,
    ...over,
  });
  const summary = (result: Record<string, string>): Item =>
    top("summary", "Summary", "done", { result });

  function bulk(list: Item[], end: typeof state = "done") {
    kind = "bulk";
    workload = "3 workloads";
    from = "";
    state = end;
    items = list;
    lines = ["Updated 1 of 3. 1 rolled back. 1 skipped."];
  }

  it("ends with Partly done when one was rolled back and one skipped", async () => {
    bulk(
      [
        top("i0", "Update web", "done"),
        top("i0/pull", "Pull the image", "done", { parent: "i0" }),
        top("i1", "Update api", "failed", { code: "unhealthy" }),
        top("i1/rollback", "Roll back", "done", { parent: "i1" }),
        top("i2", "Update cache", "skipped", { code: "moved" }),
        summary({ done: "1", total: "3", rolled_back: "1", skipped: "1" }),
      ],
      "failed",
    );
    mount();
    expect(await screen.findByRole("heading", { name: /Update of 3 items/ })).toBeTruthy();
    const title = await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
    const alert = title.closest("[role=status]") as HTMLElement;
    expect(alert).toBeTruthy();
    expect(alert.textContent).toContain("Updated 1 of 3. 1 was rolled back and 1 was skipped.");
    // Every item says what happened to it, in the console's words.
    const rows = screen.getByRole("list", { name: "Items of the update" });
    const text = rows.textContent ?? "";
    expect(text).toContain("web");
    expect(text).toContain("Updated");
    expect(text).toContain("Rolled back");
    expect(text).toContain("api didn't become healthy");
    expect(text).toContain("Skipped");
    expect(text).toContain("A newer version appeared since you confirmed, so cache was skipped.");
    // The steps of an item are not listed as items of their own.
    expect(within(rows).getAllByRole("listitem")).toHaveLength(3);
    // There is no one workload to update again, and no Update anyway.
    expect(screen.queryByRole("button", { name: /Update anyway/ })).toBeNull();
  });

  it("ends with the success alert when every item was updated", async () => {
    bulk(
      [
        top("i0", "Update web", "done"),
        top("i1", "Update api", "done"),
        summary({ done: "2", total: "2", rolled_back: "0", skipped: "0" }),
      ],
      "done",
    );
    mount();
    const title = await screen.findByText("Updated", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")?.textContent).toContain("All 2 items");
    expect(screen.queryByText("Partly done")).toBeNull();
  });

  it("shows the items that have not run as waiting while the job runs, and no result", async () => {
    bulk(
      [
        top("i0", "Update web", "running"),
        top("i1", "Update api", "waiting"),
        top("summary", "Summary", "waiting"),
      ],
      "running",
    );
    mount();
    await screen.findByRole("heading", { name: /Update of 2 items/ });
    const rows = screen.getByRole("list", { name: "Items of the update" });
    expect(within(rows).getByText("Updating…")).toBeTruthy();
    expect(within(rows).getByText("Waiting")).toBeTruthy();
    expect(screen.queryByText("Partly done")).toBeNull();
  });

  it("says a container refused for a name on more than one node was skipped, not failed", async () => {
    bulk(
      [
        top("i0", "Update web", "done"),
        top("i1", "Update cache", "skipped", { code: "ambiguous_name" }),
        summary({ done: "1", total: "2", rolled_back: "0", skipped: "1" }),
      ],
      "done",
    );
    mount();
    const rows = await screen.findByRole("list", { name: "Items of the update" });
    expect(rows.textContent).toContain(
      "cache is the name of a container on more than one node, so it was skipped and nothing was changed. Rename one of them.",
    );
    expect(rows.textContent).not.toContain("Failed");
  });

  it("lists TierPlan's own service as skipped with its sentence, and counts it", async () => {
    // With no result on the summary, the counts are those of the items.
    bulk(
      [top("i0", "Update web", "failed", { code: "own_service" }), top("i1", "Update api", "done")],
      "done",
    );
    mount();
    const title = await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")?.textContent).toContain(
      "Updated 1 of 2. 1 was skipped.",
    );
    const rows = screen.getByRole("list", { name: "Items of the update" });
    expect(rows.textContent).toContain(
      "TierPlan runs in web or in its stack, so it was skipped. Update TierPlan in Settings > About.",
    );
    expect(rows.textContent).toContain("Skipped");
    expect(rows.textContent).not.toContain("Failed");
  });

  it("counts a failure that was not rolled back and names the one that was cancelled", async () => {
    bulk(
      [
        top("i0", "Update web", "failed", { code: "engine_error" }),
        top("i1", "Update api", "cancelled", { code: "cancelled" }),
        summary({ done: "0", total: "2", rolled_back: "0", skipped: "1" }),
      ],
      "cancelled",
    );
    mount();
    const title = await screen.findByText("Cancelled", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")?.textContent).toContain("Updated 0 of 2.");
  });
});

// A bulk update the scan gate refused one image of (35-23, D-23, S2): the blocked item is told apart, in amber,
// with what stopped and its worst findings, and the other items keep their own outcomes.
describe("UpdateConsole: a bulk update with blocked images (D-23)", () => {
  const top = (id: string, label: string, st: Item["state"], over: Partial<Item> = {}): Item => ({
    id,
    label,
    state: st,
    ...over,
  });
  const KEY = "sha256:aaa linux/amd64";
  const findings = JSON.stringify(
    [9.8, 9.1, 8.7, 7.5, 7.1].map((score, n) => ({
      id: `CVE-2026-000${n}`,
      package: `libx${n}`,
      installed: "1.0",
      score,
    })),
  );
  // The refused item of a bulk job: its own request in its result (plan 15), its scan step and its refused
  // sub-row under it, with the item's id in front.
  const refused = (
    id: string,
    name: string,
    code = "vuln_blocked",
    over: { keys?: string[]; overrideAllowed?: string } = {},
  ): Item[] => [
    top(id, `Update ${name}`, "failed", {
      code,
      result: { kind: "service", name, expect: JSON.stringify({ [name]: B }) },
    }),
    top(`${id}/scan`, "Check for vulnerabilities", "failed", {
      parent: id,
      code,
      result: {
        outcome: "refused",
        image: "nginx:1.27",
        keys: JSON.stringify(over.keys ?? [KEY]),
        blocking: "true",
        overrideAllowed: over.overrideAllowed ?? "true",
        automatic: "false",
      },
    }),
    top(`${id}/scan:nginx:1.27|linux/amd64`, "nginx:1.27", "done", {
      parent: `${id}/scan`,
      result: {
        phase: "done",
        outcome: code === "vuln_blocked" ? "blocked" : "unverified",
        image: "nginx:1.27",
        repository: "nginx",
        platform: "linux/amd64",
        key: "aaa_linux_amd64",
        blockCount: "5",
        threshold: "7.0",
        findings,
        findingsTotal: "5",
        node: "n1",
      },
    }),
  ];

  function bulk(list: Item[], end: typeof state) {
    kind = "bulk";
    workload = "5 workloads";
    from = "";
    state = end;
    items = list;
    lines = [];
  }
  const rowOf = (name: string): HTMLElement => {
    const rows = screen.getByRole("list", { name: "Items of the update" });
    const row = Array.from(rows.querySelectorAll<HTMLElement>("[data-slot=bulk-item]")).find((r) =>
      r.textContent?.startsWith(name),
    );
    if (!row) throw new Error(`no row for ${name}`);
    return row;
  };

  it("puts the blocked clause right after the updated count", async () => {
    bulk(
      [
        ...refused("i0", "web"),
        top("i1", "Update api", "done"),
        top("i2", "Update db", "done"),
        top("i3", "Update cache", "done"),
        top("i4", "Update queue", "failed", { code: "engine_error" }),
        top("summary", "Summary", "done", {
          result: { done: "3", total: "5", blocked: "1", rolled_back: "0", skipped: "0" },
        }),
      ],
      "failed",
    );
    mount();
    const title = await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")?.textContent).toContain(
      "Updated 3 of 5. 1 blocked by vulnerabilities. 1 failed.",
    );
  });

  it("leaves the blocked clause out when nothing was blocked", async () => {
    bulk(
      [
        top("i0", "Update web", "done"),
        top("i1", "Update api", "failed", { code: "engine_error" }),
        top("summary", "Summary", "done", { result: { done: "1", total: "2", blocked: "0" } }),
      ],
      "failed",
    );
    mount();
    const title = await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
    const text = title.closest("[role=status]")?.textContent ?? "";
    expect(text).toContain("Updated 1 of 2. 1 failed.");
    expect(text).not.toContain("blocked");
  });

  it("shows the blocked item in amber with what stopped and its three worst findings", async () => {
    bulk(
      [
        ...refused("i0", "web"),
        top("i1", "Update api", "done"),
        top("summary", "Summary", "done", {
          result: { done: "1", total: "2", blocked: "1" },
        }),
      ],
      "failed",
    );
    mount();
    await screen.findByRole("list", { name: "Items of the update" });
    const row = rowOf("web");
    expect(within(row).getByText("Blocked by vulnerabilities")).toBeTruthy();
    expect(within(row).getByText("TierPlan stopped before changing web.")).toBeTruthy();
    const list = within(row).getByRole("list", { name: "Findings" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(3);
    expect(list.textContent).toContain("CVE-2026-0000");
    expect(list.textContent).toContain("CVE-2026-0002");
    expect(list.textContent).not.toContain("CVE-2026-0003");
    expect(within(row).getByText("and 2 more")).toBeTruthy();
    // The other item keeps its own outcome and has no findings.
    const other = rowOf("api");
    expect(within(other).getByText("Updated")).toBeTruthy();
    expect(within(other).queryByText("Blocked by vulnerabilities")).toBeNull();
    // Amber, not red: the state dot is the degraded tone.
    expect(
      within(row).getByText("Blocked by vulnerabilities").previousElementSibling?.className,
    ).toContain("bg-status-warning");
  });

  it("lists a finding once when the image is blocked on two platforms", async () => {
    const [step, scan, amd64] = refused("i0", "web");
    bulk(
      [
        step as Item,
        scan as Item,
        amd64 as Item,
        {
          ...(amd64 as Item),
          id: "i0/scan:nginx:1.27|linux/arm64",
          result: {
            ...(amd64 as Item).result,
            platform: "linux/arm64",
            key: "aaa_linux_arm64",
          },
        },
        top("summary", "Summary", "done", { result: { done: "0", total: "1", blocked: "1" } }),
      ],
      "failed",
    );
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    mount();
    await screen.findByRole("list", { name: "Items of the update" });
    const row = rowOf("web");
    const list = within(row).getByRole("list", { name: "Findings" });
    const ids = within(list)
      .getAllByRole("listitem")
      .map((li) => li.textContent?.match(/CVE-2026-\d+/)?.[0]);
    expect(ids).toEqual(["CVE-2026-0000", "CVE-2026-0001", "CVE-2026-0002"]);
    // Five distinct findings in all, three shown.
    expect(within(row).getByText("and 2 more")).toBeTruthy();
    expect(errors.mock.calls.flat().join(" ")).not.toContain("same key");
    errors.mockRestore();
  });

  it("says an image that could not be checked couldn't be checked", async () => {
    bulk(
      [
        ...refused("i0", "web", "vuln_unverified"),
        top("i1", "Update api", "done"),
        top("summary", "Summary", "done", { result: { done: "1", total: "2", blocked: "1" } }),
      ],
      "failed",
    );
    mount();
    await screen.findByRole("list", { name: "Items of the update" });
    const row = rowOf("web");
    expect(within(row).getByText("Couldn't be checked")).toBeTruthy();
    expect(within(row).getByText("TierPlan stopped before changing web.")).toBeTruthy();
  });

  it("counts the blocked items from the rows before the summary has arrived", async () => {
    bulk(
      [
        ...refused("i0", "web"),
        top("i1", "Update api", "running"),
        top("summary", "Summary", "waiting"),
      ],
      "running",
    );
    mount();
    await screen.findByRole("list", { name: "Items of the update" });
    expect(within(rowOf("web")).getByText("Blocked by vulnerabilities")).toBeTruthy();
    expect(screen.queryByText("Partly done")).toBeNull();
  });

  it("ends with Partly done when some were updated and some blocked", async () => {
    bulk(
      [
        top("i0", "Update web", "done"),
        top("i1", "Update api", "done"),
        ...refused("i2", "cache"),
        top("summary", "Summary", "done", { result: { done: "2", total: "3", blocked: "1" } }),
      ],
      "failed",
    );
    mount();
    const title = await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
    expect(title.closest("[role=status]")?.textContent).toContain(
      "Updated 2 of 3. 1 blocked by vulnerabilities.",
    );
    expect(screen.queryByText("Nothing was updated")).toBeNull();
  });

  it("keeps the destructive alert when nothing was updated", async () => {
    bulk(
      [
        ...refused("i0", "web"),
        top("summary", "Summary", "done", { result: { done: "0", total: "1", blocked: "1" } }),
      ],
      "failed",
    );
    mount();
    const title = await screen.findByText("Nothing was updated", {
      selector: "[data-slot=alert-title]",
    });
    expect(title.closest("[role=alert]")?.textContent).toContain(
      "Updated 0 of 1. 1 blocked by vulnerabilities.",
    );
  });

  // "Override and update…" on a blocked row (D-24): one single update with the override, never the whole bulk.
  describe("Override and update… on a blocked row", () => {
    beforeEach(() => {
      role = "operator";
    });

    const blockedBulk = (rows: Item[]) =>
      bulk(
        [
          ...rows,
          top("i9", "Update api", "done"),
          top("summary", "Summary", "done", {
            result: {
              done: "1",
              total: String(rows.length / 3 + 1),
              blocked: String(rows.length / 3),
            },
          }),
        ],
        "failed",
      );

    it("starts one update from the row's own request, with the typed reason and the refused keys", async () => {
      meExtras = ["vulns.override"];
      blockedBulk(refused("i0", "web"));
      const router = mountRouted();
      const row = await waitFor(() => rowOf("web"));
      fireEvent.click(await within(row).findByRole("button", { name: "Override and update…" }));
      const dialog = await screen.findByRole("dialog", {
        name: "Update with known vulnerabilities?",
      });
      fireEvent.change(within(dialog).getByRole("textbox", { name: "Reason" }), {
        target: { value: "patched next week" },
      });
      fireEvent.click(within(dialog).getByRole("button", { name: "Update anyway" }));
      await waitFor(() => expect(runBodies).toHaveLength(1));
      expect(runBodies[0]).toEqual({
        kind: "service",
        name: "web",
        expect: { web: B },
        vulnOverride: { reason: "patched next week", keys: [KEY] },
      });
      await waitFor(() => expect(router.state.location.pathname).toBe("/env/e1/update-jobs/j2"));
      // The bulk console stays in history: Back returns to it.
      expect(router.history.canGoBack()).toBe(true);
    });

    it("overrides only the row it was pressed on when two are blocked", async () => {
      meExtras = ["vulns.override"];
      const KEY2 = "sha256:ccc linux/amd64";
      blockedBulk([
        ...refused("i0", "web"),
        ...refused("i1", "cache", "vuln_blocked", { keys: [KEY2] }),
      ]);
      mountRouted();
      const row = await waitFor(() => rowOf("cache"));
      expect(await screen.findAllByRole("button", { name: "Override and update…" })).toHaveLength(
        2,
      );
      fireEvent.click(await within(row).findByRole("button", { name: "Override and update…" }));
      const dialog = await screen.findByRole("dialog", {
        name: "Update with known vulnerabilities?",
      });
      fireEvent.change(within(dialog).getByRole("textbox", { name: "Reason" }), {
        target: { value: "cache only" },
      });
      fireEvent.click(within(dialog).getByRole("button", { name: "Update anyway" }));
      await waitFor(() => expect(runBodies).toHaveLength(1));
      expect(runBodies[0]).toEqual({
        kind: "service",
        name: "cache",
        expect: { cache: B },
        vulnOverride: { reason: "cache only", keys: [KEY2] },
      });
    });

    it("offers no override without vulns.override", async () => {
      meExtras = [];
      blockedBulk(refused("i0", "web"));
      mountRouted();
      const row = await waitFor(() => rowOf("web"));
      await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
      expect(within(row).queryByRole("button")).toBeNull();
    });

    it("offers no override where overrides are off", async () => {
      meExtras = ["vulns.override"];
      blockedBulk(refused("i0", "web", "vuln_blocked", { overrideAllowed: "false" }));
      mountRouted();
      const row = await waitFor(() => rowOf("web"));
      await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
      expect(within(row).queryByRole("button")).toBeNull();
    });

    it("offers no override for a refusal that names no key", async () => {
      meExtras = ["vulns.override"];
      // Neither the step nor its sub-row names a key to cover.
      blockedBulk(
        refused("i0", "web", "vuln_blocked", { keys: [] }).map((i) =>
          i.id.includes("|") ? { ...i, result: { ...i.result, key: "" } } : i,
        ),
      );
      mountRouted();
      const row = await waitFor(() => rowOf("web"));
      await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
      expect(within(row).queryByRole("button")).toBeNull();
    });

    it("offers no override for a row that was not blocked, and none for the whole bulk", async () => {
      meExtras = ["vulns.override"];
      blockedBulk(refused("i0", "web"));
      mountRouted();
      await screen.findByText("Partly done", { selector: "[data-slot=alert-title]" });
      expect(within(rowOf("api")).queryByRole("button")).toBeNull();
      expect(screen.queryByRole("button", { name: /Override all/ })).toBeNull();
      expect(await screen.findAllByRole("button", { name: /Override/ })).toHaveLength(1);
    });
  });
});
