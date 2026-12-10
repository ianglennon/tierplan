// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import {
  ServiceActionError,
  type ServiceJob,
  serviceJobTiming,
  serviceRetry,
} from "@/api/services";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ApplyProgress, applyTiming } from "@/features/service-editor/apply-progress";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import {
  JOB_ID,
  JOB2_ID,
  jobSequence,
  rollout,
  SERVICE_ENV,
  SERVICE_ID,
  type ServiceApiState,
  serviceDetail,
  serviceFetch,
  serviceJobBody,
  serviceJobItem,
} from "@/test-service";
import { settled } from "@/test-settle";
import { scanStepItem, scanSubRow } from "@/test-vulns";

// The apply step (plan 06-19, D-03, P2 D-42; UI-SPEC "Review and apply"): the ordered steps of an
// update with their state, then the rolling update, and the refusal when it did not happen.

let state: ServiceApiState;
let onBack: ReturnType<typeof vi.fn<() => void>>;
let onClose: ReturnType<typeof vi.fn<() => void>>;
let onReload: ReturnType<typeof vi.fn<() => void>>;
let onJobDone: ReturnType<typeof vi.fn<() => void>>;
const defaults = queryClient.getDefaultOptions();

beforeEach(() => {
  state = {
    sent: [],
    me: makeMe({ envs: { [SERVICE_ENV]: "operator" } }),
    detail: () => Response.json(serviceDetail()),
    inspect: () => Response.json({ masked: true, document: {} }),
    scale: () => Response.json({ results: [] }),
    rollout: () => Response.json(rollout({ state: "completed", updated: 3, total: 3 })),
  };
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  serviceRetry.attempts = 0;
  applyTiming.settleMs = 10;
  serviceJobTiming.refetchMs = 20;
  setCsrfToken(null);
  vi.stubGlobal("fetch", vi.fn(serviceFetch(state)));
  onBack = vi.fn<() => void>();
  onClose = vi.fn<() => void>();
  onReload = vi.fn<() => void>();
  onJobDone = vi.fn<() => void>();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  queryClient.setDefaultOptions(defaults);
  serviceRetry.attempts = 1;
  applyTiming.settleMs = 2000;
  serviceJobTiming.refetchMs = 1000;
});

interface Options {
  status: "pending" | "success" | "error";
  error?: ServiceActionError;
  lookup?: boolean;
  objects?: { kind: "network" | "secret" | "config"; name: string }[];
  jobId?: string;
  mode?: "edit" | "create";
  serviceId?: string;
}

function progressTree({
  status,
  error,
  lookup = true,
  objects,
  jobId,
  mode,
  serviceId = SERVICE_ID,
}: Options) {
  return (
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <TestRouter>
          <ApplyProgress
            envId={SERVICE_ENV}
            serviceId={serviceId}
            mode={mode}
            name="api"
            jobId={jobId}
            onJobDone={onJobDone}
            status={status}
            error={error}
            lookup={lookup}
            objects={objects}
            onBack={onBack}
            onClose={onClose}
            onReload={onReload}
          />
        </TestRouter>
      </TooltipProvider>
    </QueryClientProvider>
  );
}

function renderProgress(options: Options) {
  return render(progressTree(options));
}

// stepOf is the list entry of a step and the word beside it.
function stepOf(name: string): { text: string; status: string } {
  const item = screen.getByText(name).closest("li");
  if (!item) throw new Error(`no step ${name}`);
  const status = ["Waiting", "Working", "Done", "Failed", "Skipped", "Cancelled"].find((w) =>
    within(item).queryByText(w),
  );
  return { text: item.textContent ?? "", status: status ?? "" };
}

type ServiceJobProblem = NonNullable<ServiceJob["problem"]>;

const fields = (pairs: Record<string, string>) => new Map(Object.entries(pairs));

describe("ApplyProgress", () => {
  it("lists the steps in order, the image first, while the update is sent", () => {
    renderProgress({ status: "pending" });
    expect(screen.getByRole("heading", { name: "Applying changes to api" })).toBeTruthy();
    const steps = within(screen.getByRole("list", { name: "Steps" })).getAllByRole("listitem");
    expect(steps.map((s) => s.textContent)).toEqual([
      expect.stringContaining("Look up the image"),
      expect.stringContaining("Update service api"),
    ]);
    expect(stepOf("Look up the image").status).toBe("Working");
    expect(stepOf("Update service api").status).toBe("Waiting");
  });

  it("leaves out the image step when the image did not change", () => {
    renderProgress({ status: "pending", lookup: false });
    expect(screen.queryByText("Look up the image")).toBeNull();
    expect(stepOf("Update service api").status).toBe("Working");
  });

  it("does not ask for the rollout until the update was accepted", () => {
    renderProgress({ status: "pending" });
    expect(state.sent.some((s) => s.path.endsWith("/rollout"))).toBe(false);
  });

  it("marks the steps done, follows the rolling update, and offers the service", async () => {
    renderProgress({ status: "success" });
    expect(stepOf("Look up the image").status).toBe("Done");
    expect(stepOf("Update service api").status).toBe("Done");
    expect(await screen.findByRole("heading", { name: "Update complete" })).toBeTruthy();
    expect(screen.getByText("api is running 2 tasks on the new settings.")).toBeTruthy();
    const link = screen.getByRole("link", { name: "View service" });
    expect(link.getAttribute("href")).toBe(`/env/${SERVICE_ENV}/services/${SERVICE_ID}`);
  });

  it("shows the rolling update while it runs and says it is complete only when it is", async () => {
    let reads = 0;
    state.rollout = () => {
      reads++;
      return Response.json(
        reads < 3
          ? rollout({ state: "updating", updated: 1, total: 3, startedAt: "2026-10-15T10:00:00Z" })
          : rollout({
              state: "completed",
              updated: 3,
              total: 3,
              startedAt: "2026-10-15T10:00:00Z",
            }),
      );
    };
    renderProgress({ status: "success" });
    expect(await screen.findByText("Updating api")).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Update complete" })).toBeNull();
    expect(screen.getByRole("link", { name: "View service" })).toBeTruthy();
  });

  it("keeps View service when Docker pauses the update, and does not call it complete", async () => {
    state.rollout = () =>
      Response.json(rollout({ state: "paused", message: "task failed", updated: 1, total: 3 }));
    renderProgress({ status: "success" });
    expect(await screen.findByText("Update paused")).toBeTruthy();
    // The component reads the rollout once more after applyTiming.settleMs before it would call a
    // settled update complete: wait for that second read, and for it to be taken in.
    const rolloutReads = () => state.sent.filter((s) => s.path.endsWith("/rollout")).length;
    await waitFor(() => expect(rolloutReads()).toBeGreaterThanOrEqual(2));
    await settled(queryClient);
    expect(screen.queryByRole("heading", { name: "Update complete" })).toBeNull();
    expect(screen.getByRole("link", { name: "View service" })).toBeTruthy();
  });

  it("settles on a change that starts no rolling update", async () => {
    state.rollout = () => Response.json(rollout({ state: "none" }));
    renderProgress({ status: "success", lookup: false });
    expect(await screen.findByRole("heading", { name: "Update complete" })).toBeTruthy();
  });

  it("shows a refusal inline, with the way back and the way out, and sends nothing again", () => {
    renderProgress({ status: "error", error: new ServiceActionError(500, "update_failed") });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Something went wrong on the server.");
    fireEvent.click(screen.getByRole("button", { name: "Back to editing" }));
    expect(onBack).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole("button", { name: "Close editor" }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("link", { name: "View service" })).toBeNull();
    expect(state.sent.some((s) => s.path.endsWith("/rollout"))).toBe(false);
  });

  it("says the service was changed by someone else, and offers to reload it", () => {
    renderProgress({ status: "error", error: new ServiceActionError(409, "service_changed") });
    expect(
      screen.getByText(
        "This service was changed by someone else while you were editing. Reload it, then make your changes again.",
      ),
    ).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Reload service" }));
    expect(onReload).toHaveBeenCalledTimes(1);
  });

  it("fails the image step when the digest could not be looked up", () => {
    renderProgress({
      status: "error",
      error: new ServiceActionError(
        422,
        "image_unresolved",
        fields({
          "image.ref": "registry.example.com/shop/api:1.5",
          "image.host": "registry.example.com",
        }),
      ),
    });
    expect(stepOf("Look up the image").status).toBe("Failed");
    expect(stepOf("Update service api").status).toBe("Skipped");
    expect(
      screen.getByText(
        "Couldn't look up registry.example.com/shop/api:1.5 on registry.example.com to pin it to a digest. Check the name, the tag and the credential, then try again.",
      ),
    ).toBeTruthy();
  });

  it("fails the update step when Docker rejects the settings, and says Docker's words", () => {
    renderProgress({
      status: "error",
      error: new ServiceActionError(
        422,
        "spec_rejected",
        new Map(),
        "Docker rejected these settings: secret not found: db_pw",
      ),
    });
    expect(stepOf("Look up the image").status).toBe("Done");
    expect(stepOf("Update service api").status).toBe("Failed");
    expect(
      screen.getByText("Docker rejected these settings: secret not found: db_pw"),
    ).toBeTruthy();
  });

  it("names the settings that need Admin when the server refuses them", () => {
    renderProgress({
      status: "error",
      error: new ServiceActionError(
        403,
        "privileged_service",
        fields({ "TaskTemplate.ContainerSpec.CapabilityAdd[0]": "SYS_ADMIN" }),
      ),
    });
    expect(
      screen.getByText(
        "This service uses settings that need Admin: TaskTemplate.ContainerSpec.CapabilityAdd[0]: SYS_ADMIN. Ask an administrator to apply it.",
      ),
    ).toBeTruthy();
  });

  it("shows the agent notice when the host's agent is too old", () => {
    renderProgress({ status: "error", error: new ServiceActionError(502, "agent_policy_denied") });
    expect(screen.getByText("This host's agent needs an update")).toBeTruthy();
  });

  it("says a lost connection is not known to have failed", () => {
    renderProgress({ status: "error", error: new ServiceActionError(0) });
    expect(screen.getByRole("alert").textContent).toContain(
      "The connection dropped before TierPlan answered. The list shows whether it happened.",
    );
  });

  it("asks nothing again after a failure", async () => {
    renderProgress({ status: "error", error: new ServiceActionError(409, "service_changed") });
    await settled(queryClient);
    expect(state.sent.filter((s) => s.method === "POST")).toHaveLength(0);
  });
});

describe("ApplyProgress: objects made for the change", () => {
  const objects = [
    { kind: "network" as const, name: "front" },
    { kind: "secret" as const, name: "db-pass" },
  ];
  const entries = (pairs: [string, string][]) =>
    pairs.map(([location, message]) => ({ location, message }));
  const failure = (type: string, status: number, detail: string, pairs: [string, string][] = []) =>
    new ServiceActionError(status, type, fields({}), detail, entries(pairs));

  it("shows a step for each object between the image and the update, the first one working", () => {
    renderProgress({ status: "pending", lookup: false, objects });
    const steps = within(screen.getByRole("list", { name: "Steps" })).getAllByRole("listitem");
    expect(steps.map((s) => s.textContent)).toEqual([
      expect.stringContaining("Create network front"),
      expect.stringContaining("Create secret db-pass"),
      expect.stringContaining("Update service api"),
    ]);
    expect(stepOf("Create network front").status).toBe("Working");
    expect(stepOf("Create secret db-pass").status).toBe("Waiting");
    expect(stepOf("Update service api").status).toBe("Waiting");
  });

  it("marks every step done when the update was accepted", async () => {
    renderProgress({ status: "success", lookup: false, objects });
    expect(stepOf("Create network front").status).toBe("Done");
    expect(stepOf("Create secret db-pass").status).toBe("Done");
    expect(stepOf("Update service api").status).toBe("Done");
    expect(await screen.findByRole("heading", { name: "Update complete" })).toBeTruthy();
  });

  it("says the objects were removed when the update failed after they were made, and keeps the way back", () => {
    renderProgress({
      status: "error",
      lookup: false,
      objects,
      error: failure(
        "spec_rejected",
        422,
        "Couldn't update api. Docker rejected these settings: bad spec The 2 objects created for this change were removed.",
        [
          ["reason", "Docker rejected these settings: bad spec"],
          ["removed", "secret:db-pass"],
          ["removed", "network:front"],
        ],
      ),
    });
    expect(stepOf("Create network front").status).toBe("Done");
    expect(stepOf("Create secret db-pass").status).toBe("Done");
    expect(stepOf("Update service api").status).toBe("Failed");
    expect(
      screen.getByText(
        "Couldn't update api. Docker rejected these settings: bad spec The 2 objects created for this change were removed.",
      ),
    ).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Back to editing" }));
    expect(onBack).toHaveBeenCalledTimes(1);
  });

  it("names what could not be removed and where to remove it", () => {
    renderProgress({
      status: "error",
      lookup: false,
      objects,
      error: failure("spec_rejected", 422, "ignored", [
        ["reason", "Docker rejected these settings: bad spec"],
        ["removed", "network:front"],
        ["notRemoved", "secret:db-pass"],
      ]),
    });
    expect(
      screen.getByText(
        "Couldn't update api. Docker rejected these settings: bad spec TierPlan couldn't remove secret db-pass. Remove them under Networks, Secrets or Configs.",
      ),
    ).toBeTruthy();
  });

  it("marks the object whose name was taken as failed and the steps after it as skipped", () => {
    renderProgress({
      status: "error",
      lookup: false,
      objects,
      error: failure(
        "name_taken",
        409,
        "Couldn't update api. A secret named db-pass already exists. The 1 objects created for this change were removed.",
        [
          ["object", "secret:db-pass"],
          ["reason", "A secret named db-pass already exists."],
          ["removed", "network:front"],
        ],
      ),
    });
    expect(stepOf("Create network front").status).toBe("Done");
    expect(stepOf("Create secret db-pass").status).toBe("Failed");
    expect(stepOf("Update service api").status).toBe("Skipped");
    expect(
      screen.getByText(
        "Couldn't update api. A secret named db-pass already exists. The 1 objects created for this change were removed.",
      ),
    ).toBeTruthy();
  });

  it("says a caller who may not create the objects needs Admin, with nothing created", () => {
    renderProgress({
      status: "error",
      lookup: false,
      objects,
      error: failure("object_permission", 403, "Needs Admin to create networks and secrets."),
    });
    expect(stepOf("Create network front").status).toBe("Failed");
    expect(stepOf("Update service api").status).toBe("Skipped");
    expect(screen.getByText("Needs Admin to create networks and secrets.")).toBeTruthy();
  });
});

// A gated create or edit answers 202 with a job: the apply step follows it through the image, the
// scan and the write (plan 35-28, D-09).
describe("ApplyProgress: following a service job", () => {
  const imageDone = serviceJobItem({ id: "image", label: "Look up the image", state: "done" });
  const scanRunning = scanStepItem({ state: "running" });
  const subScanning = scanSubRow({
    id: "scan:nginx@sha256:aaa",
    state: "running",
    result: { phase: "scanning", node: "node-1", startedAt: "2026-12-10T10:00:00Z" },
  });
  const scanDone = scanStepItem({ state: "done", result: { outcome: "passed" } });
  const waiting = (id: string) => serviceJobItem({ id });
  const writing = serviceJobItem({ id: "service", state: "running" });
  const written = serviceJobItem({ id: "service", state: "done" });

  const running = serviceJobBody({
    items: [imageDone, scanRunning, subScanning, waiting("service")],
  });
  const done = serviceJobBody({
    state: "done",
    finishedAt: "2026-12-10T10:01:00Z",
    items: [imageDone, scanDone, written],
    result: {
      id: SERVICE_ID,
      name: "api",
      image: "nginx:1.27",
      digest: "",
      pinned: false,
      warnings: [],
      steps: [],
      cleanup: { removed: [], notRemoved: [] },
    },
  });

  it("shows the lookup done and the scan running with its rows and the wait note", async () => {
    state.job = jobSequence(running);
    renderProgress({ status: "success", jobId: JOB_ID });
    expect(await screen.findByText(/Scanning on node-1/)).toBeTruthy();
    expect(stepOf("Look up the image").status).toBe("Done");
    expect(stepOf("Check the image for vulnerabilities").status).toBe("Working");
    expect(stepOf("Update service api").status).toBe("Waiting");
    expect(
      screen.getByText(
        "TierPlan checks the new image before it switches. The first check of an image can take up to 15 minutes.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Update complete" })).toBeNull();
    expect(onJobDone).not.toHaveBeenCalled();
    expect(state.sent.some((s) => s.path.endsWith("/rollout"))).toBe(false);
  });

  it("follows the job to done, then to the rolling update, and says so once", async () => {
    state.job = jobSequence(
      running,
      serviceJobBody({ items: [imageDone, scanDone, writing] }),
      done,
    );
    renderProgress({ status: "success", jobId: JOB_ID });
    expect(await screen.findByText(/Scanning on node-1/)).toBeTruthy();
    expect(await screen.findByRole("heading", { name: "Update complete" })).toBeTruthy();
    expect(stepOf("Check the image for vulnerabilities").status).toBe("Done");
    expect(stepOf("Update service api").status).toBe("Done");
    expect(screen.queryByText(/Scanning on node-1/)).toBeNull();
    expect(screen.getByRole("link", { name: "View service" })).toBeTruthy();
    expect(onJobDone).toHaveBeenCalledTimes(1);
    await settled(queryClient);
    expect(onJobDone).toHaveBeenCalledTimes(1);
    expect(
      state.sent.filter((s) => s.path.endsWith(`/service-jobs/${JOB_ID}`)).length,
    ).toBeGreaterThan(1);
  });

  it("stops asking for the job once it has ended", async () => {
    state.job = jobSequence(done);
    renderProgress({ status: "success", jobId: JOB_ID });
    await screen.findByRole("heading", { name: "Update complete" });
    const reads = () => state.sent.filter((s) => s.path.endsWith(`/service-jobs/${JOB_ID}`)).length;
    const before = reads();
    await new Promise((r) => setTimeout(r, 120));
    expect(reads()).toBe(before);
  });

  it("says why a scan had nothing to do under its step", async () => {
    state.job = jobSequence(
      serviceJobBody({
        state: "done",
        items: [
          imageDone,
          scanStepItem({ state: "done", result: { skip: "no_image_changes" } }),
          written,
        ],
      }),
    );
    renderProgress({ status: "success", jobId: JOB_ID });
    expect(await screen.findByText("No image changes, so nothing needs a scan.")).toBeTruthy();
    expect(stepOf("Check the image for vulnerabilities").status).toBe("Skipped");
  });

  it("draws nothing for a scan step the server did not wire in", async () => {
    state.job = jobSequence(
      serviceJobBody({
        state: "done",
        items: [imageDone, scanStepItem({ state: "done", result: { skip: "gate_off" } }), written],
      }),
    );
    renderProgress({ status: "success", jobId: JOB_ID });
    await screen.findByRole("heading", { name: "Update complete" });
    expect(screen.queryByText("Check the image for vulnerabilities")).toBeNull();
  });

  it("follows a create to the service it made", async () => {
    state.job = jobSequence(
      serviceJobBody({
        mode: "create",
        serviceId: "svc-made",
        state: "done",
        items: [imageDone, scanDone, written],
      }),
    );
    renderProgress({ status: "success", jobId: JOB_ID, mode: "create", serviceId: "" });
    expect(await screen.findByRole("heading", { name: "Created api" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "View service" }).getAttribute("href")).toBe(
      `/env/${SERVICE_ENV}/services/svc-made`,
    );
    expect(onJobDone).toHaveBeenCalledTimes(1);
    expect(state.sent.some((s) => s.path.endsWith("/rollout"))).toBe(false);
  });

  it("says the outcome is not known when the job is gone, and links to the service", async () => {
    state.job = jobSequence(
      Response.json({ type: "service_job_not_found", title: "x", status: 404 }, { status: 404 }),
    );
    renderProgress({ status: "success", jobId: JOB_ID });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("The outcome is unknown. Check the service.");
    expect(document.body.textContent).not.toContain("The connection dropped");
    expect(
      within(alert).getByRole("link", { name: "Check the service." }).getAttribute("href"),
    ).toBe(`/env/${SERVICE_ENV}/services/${SERVICE_ID}`);
    fireEvent.click(screen.getByRole("button", { name: "Close editor" }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onJobDone).not.toHaveBeenCalled();
  });

  it("links a create whose job is gone to the services, which it has no service ID for", async () => {
    state.job = jobSequence(
      Response.json({ type: "service_job_not_found", title: "x", status: 404 }, { status: 404 }),
    );
    renderProgress({ status: "success", jobId: JOB_ID, mode: "create", serviceId: "" });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("The outcome is unknown. Check the services.");
    expect(
      within(alert).getByRole("link", { name: "Check the services." }).getAttribute("href"),
    ).toBe(`/env/${SERVICE_ENV}/services`);
  });

  describe("a job that cannot be read", () => {
    const jobReads = () =>
      state.sent.filter((s) => s.method === "GET" && s.path.endsWith(`/service-jobs/${JOB_ID}`));

    it.each([
      [401, "Something went wrong on the server."],
      [403, "You no longer have permission to do that."],
    ])(
      "stops reading after a %i and words the failure with the way back",
      async (status, words) => {
        state.job = () => Response.json({ type: "x", title: "x", status }, { status });
        renderProgress({ status: "success", jobId: JOB_ID });
        const alert = await screen.findByRole("alert");
        expect(alert.textContent).toContain(words);
        expect(screen.getByRole("button", { name: "Back to editing" })).toBeTruthy();
        expect(screen.getByRole("button", { name: "Close editor" })).toBeTruthy();
        const reads = jobReads().length;
        await new Promise((r) => setTimeout(r, 120));
        expect(jobReads()).toHaveLength(reads);
      },
    );

    it("keeps reading after other failures, and says so after three in a row", async () => {
      let reads = 0;
      state.job = () => {
        reads++;
        return reads <= 3
          ? Response.json({ type: "x", title: "x", status: 503 }, { status: 503 })
          : Response.json(
              serviceJobBody({ items: [serviceJobItem({ id: "image", state: "running" })] }),
            );
      };
      renderProgress({ status: "success", jobId: JOB_ID });
      expect(await screen.findByText("Can't reach TierPlan. Still trying.")).toBeTruthy();
      expect(screen.queryByRole("alert")).toBeNull();
      // The next read answers, and the line goes.
      await waitFor(() =>
        expect(screen.queryByText("Can't reach TierPlan. Still trying.")).toBeNull(),
      );
      expect(reads).toBeGreaterThan(3);
    });

    it("says nothing about a read that failed once or twice", async () => {
      let reads = 0;
      state.job = () => {
        reads++;
        return reads <= 2
          ? Response.json({ type: "x", title: "x", status: 503 }, { status: 503 })
          : Response.json(
              serviceJobBody({ items: [serviceJobItem({ id: "image", state: "running" })] }),
            );
      };
      renderProgress({ status: "success", jobId: JOB_ID });
      await waitFor(() => expect(reads).toBeGreaterThan(3));
      expect(screen.queryByText("Can't reach TierPlan. Still trying.")).toBeNull();
    });
  });

  it("does nothing different for an answer without a job", async () => {
    renderProgress({ status: "success" });
    await screen.findByRole("heading", { name: "Update complete" });
    expect(state.sent.some((s) => s.path.includes("/service-jobs/"))).toBe(false);
    expect(screen.queryByText("Check the image for vulnerabilities")).toBeNull();
    expect(onJobDone).not.toHaveBeenCalled();
  });

  describe("a job that failed", () => {
    const objects = [{ kind: "network" as const, name: "front" }];
    const failedAfterScan = (problem?: ServiceJobProblem) =>
      serviceJobBody({
        state: "failed",
        items: [imageDone, scanDone, serviceJobItem({ id: "service", state: "failed" })],
        problem,
      });

    it("reads as the synchronous refusal, with the objects removed and the way back", async () => {
      state.job = jobSequence(
        failedAfterScan({
          status: 422,
          type: "spec_rejected",
          detail: "never drawn",
          errors: [
            { location: "reason", message: "Docker rejected these settings: x" },
            { location: "removed", message: "network:front" },
          ],
        }),
      );
      renderProgress({ status: "success", jobId: JOB_ID, lookup: false, objects });
      expect(
        await screen.findByText(
          "Couldn't update api. Docker rejected these settings: x The 1 objects created for this change were removed.",
        ),
      ).toBeTruthy();
      expect(screen.queryByText("never drawn")).toBeNull();
      expect(stepOf("Check the image for vulnerabilities").status).toBe("Done");
      expect(stepOf("Create network front").status).toBe("Done");
      expect(stepOf("Update service api").status).toBe("Failed");
      fireEvent.click(screen.getByRole("button", { name: "Back to editing" }));
      expect(onBack).toHaveBeenCalledTimes(1);
      fireEvent.click(screen.getByRole("button", { name: "Close editor" }));
      expect(onClose).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole("link", { name: "View service" })).toBeNull();
      expect(onJobDone).not.toHaveBeenCalled();
      expect(state.sent.some((s) => s.path.endsWith("/rollout"))).toBe(false);
    });

    it("offers to reload a service that was changed meanwhile", async () => {
      state.job = jobSequence(
        failedAfterScan({ status: 409, type: "service_changed", detail: "x" }),
      );
      renderProgress({ status: "success", jobId: JOB_ID });
      fireEvent.click(await screen.findByRole("button", { name: "Reload service" }));
      expect(onReload).toHaveBeenCalledTimes(1);
    });

    it("fails the lookup and does not run the scan when the image could not be looked up", async () => {
      state.job = jobSequence(
        serviceJobBody({
          state: "failed",
          items: [
            serviceJobItem({ id: "image", state: "failed" }),
            scanStepItem({ state: "skipped" }),
            serviceJobItem({ id: "service", state: "skipped" }),
          ],
          problem: {
            status: 422,
            type: "image_unresolved",
            detail: "never drawn",
            errors: [
              { location: "image.ref", message: "registry.example.com/shop/api:1.5" },
              { location: "image.host", message: "registry.example.com" },
            ],
          },
        }),
      );
      renderProgress({ status: "success", jobId: JOB_ID });
      expect(
        await screen.findByText(
          "Couldn't look up registry.example.com/shop/api:1.5 on registry.example.com to pin it to a digest. Check the name, the tag and the credential, then try again.",
        ),
      ).toBeTruthy();
      expect(stepOf("Look up the image").status).toBe("Failed");
      expect(stepOf("Check the image for vulnerabilities").status).toBe("Skipped");
      expect(stepOf("Update service api").status).toBe("Skipped");
    });

    it("reads the steps after a scan refusal that never ran as Skipped, a staged secret's among them", async () => {
      state.job = jobSequence(
        serviceJobBody({
          state: "failed",
          items: [
            imageDone,
            scanStepItem({
              state: "failed",
              code: "vuln_blocked",
              result: {
                outcome: "refused",
                image: "nginx:1.27",
                keys: JSON.stringify(["sha256:aaa linux/amd64"]),
                blocking: "true",
                overrideAllowed: "false",
                automatic: "false",
              },
            }),
            serviceJobItem({ id: "service", state: "skipped" }),
          ],
        }),
      );
      renderProgress({
        status: "success",
        jobId: JOB_ID,
        lookup: false,
        objects: [{ kind: "secret" as const, name: "db-pass" }],
      });
      expect(await screen.findByText("Change blocked by vulnerabilities")).toBeTruthy();
      expect(stepOf("Check the image for vulnerabilities").status).toBe("Failed");
      expect(stepOf("Create secret db-pass").status).toBe("Skipped");
      expect(stepOf("Update service api").status).toBe("Skipped");
    });

    it("reads as the generic failure when it has no problem", async () => {
      state.job = jobSequence(failedAfterScan());
      renderProgress({ status: "success", jobId: JOB_ID });
      expect((await screen.findByRole("alert")).textContent).toContain(
        "Something went wrong on the server.",
      );
      expect(stepOf("Update service api").status).toBe("Failed");
    });

    it("words a scan refusal with the refusal alert and not as the generic failure", async () => {
      state.job = jobSequence(
        serviceJobBody({
          state: "failed",
          items: [
            imageDone,
            scanStepItem({
              state: "failed",
              code: "vuln_blocked",
              result: {
                outcome: "refused",
                image: "nginx:1.27",
                keys: JSON.stringify(["sha256:aaa linux/amd64"]),
                blocking: "true",
                overrideAllowed: "false",
                automatic: "false",
              },
            }),
            serviceJobItem({ id: "service", state: "skipped" }),
          ],
        }),
      );
      renderProgress({ status: "success", jobId: JOB_ID });
      expect(await screen.findByText("Change blocked by vulnerabilities")).toBeTruthy();
      expect(document.body.textContent).not.toContain("Something went wrong on the server.");
      expect(stepOf("Check the image for vulnerabilities").status).toBe("Failed");
      expect(stepOf("Update service api").status).toBe("Skipped");
    });
  });
});

describe("ApplyProgress: cancelling the scan of a service job", () => {
  const imageDone = serviceJobItem({ id: "image", label: "Look up the image", state: "done" });
  const running = serviceJobBody({
    items: [
      imageDone,
      scanStepItem({ state: "running" }),
      scanSubRow({
        state: "running",
        result: { phase: "scanning", node: "node-1", startedAt: "2026-12-10T10:00:00Z" },
      }),
      serviceJobItem({ id: "service" }),
    ],
  });
  const cancelled = (over: Parameters<typeof serviceJobBody>[0] = {}) =>
    serviceJobBody({
      state: "cancelled",
      finishedAt: "2026-12-10T10:00:30Z",
      items: [
        imageDone,
        scanStepItem({ state: "cancelled", code: "cancelled" }),
        serviceJobItem({ id: "service", state: "skipped" }),
      ],
      ...over,
    });
  const cancelPosts = () =>
    state.sent.filter((s) => s.method === "POST" && s.path.endsWith("/cancel"));

  it("stops the scan, says Cancelling… until the job ends, then says nothing was changed", async () => {
    let ended = false;
    state.job = () => Response.json(ended ? cancelled() : running);
    state.cancel = () => Response.json({ jobId: JOB_ID }, { status: 202 });
    renderProgress({ status: "success", jobId: JOB_ID });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(cancelPosts()).toHaveLength(1));
    expect(cancelPosts()[0]?.path).toBe(`/api/env/${SERVICE_ENV}/service-jobs/${JOB_ID}/cancel`);
    const pending = await screen.findByRole("button", { name: "Cancelling…" });
    expect(pending.getAttribute("aria-disabled")).toBe("true");
    ended = true;
    expect(await screen.findByText("Cancelled. api was not changed.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Cancel/ })).toBeNull();
    expect(screen.queryByText("Something went wrong on the server.")).toBeNull();
    expect(stepOf("Check the image for vulnerabilities").status).toBe("Cancelled");
    expect(stepOf("Update service api").status).toBe("Skipped");
    fireEvent.click(screen.getByRole("button", { name: "Back to editing" }));
    expect(onBack).toHaveBeenCalledTimes(1);
    expect(onJobDone).not.toHaveBeenCalled();
  });

  it("says a create was not created", async () => {
    state.job = jobSequence(running, cancelled({ mode: "create", service: "chat" }));
    state.cancel = () => Response.json({ jobId: JOB_ID }, { status: 202 });
    renderProgress({ status: "success", jobId: JOB_ID, mode: "create", serviceId: "" });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(await screen.findByText("Cancelled. api was not created.")).toBeTruthy();
  });

  it("shows no error when the job had already ended: the job's own ending is shown", async () => {
    let ended = false;
    state.job = () => Response.json(ended ? cancelled() : running);
    state.cancel = () => {
      ended = true;
      return Response.json(
        { type: "job_finished", title: "x", status: 409, detail: "ended" },
        { status: 409 },
      );
    };
    renderProgress({ status: "success", jobId: JOB_ID });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(await screen.findByText("Cancelled. api was not changed.")).toBeTruthy();
    expect(screen.queryByText("Couldn't cancel the check. Try again.")).toBeNull();
  });

  it("says so, and offers Cancel again, when the cancel itself could not be sent", async () => {
    state.job = jobSequence(running);
    state.cancel = () => Response.json({ type: "x", title: "x", status: 500 }, { status: 500 });
    renderProgress({ status: "success", jobId: JOB_ID });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(await screen.findByText("Couldn't cancel the check. Try again.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();
  });

  it("words a cancel that came after the scan, and does not say Cancelling…", async () => {
    const writing = serviceJobBody({
      items: [
        imageDone,
        scanStepItem({ state: "done", result: { outcome: "passed" } }),
        serviceJobItem({ id: "service", state: "running" }),
      ],
    });
    let cancelSent = false;
    state.job = () => Response.json(cancelSent ? writing : running);
    state.cancel = () => {
      cancelSent = true;
      return Response.json(
        {
          type: "job_past_scan",
          title: "x",
          status: 409,
          detail: "The check is over and the change is being made, so it can't be stopped now.",
        },
        { status: 409 },
      );
    };
    renderProgress({ status: "success", jobId: JOB_ID });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(
      await screen.findByText(
        "The check is over and the change is being made, so it can't be stopped now.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Cancelling…" })).toBeNull();
    expect(screen.queryByText("Couldn't cancel the check. Try again.")).toBeNull();
    await waitFor(() => expect(screen.queryByRole("button", { name: /^Cancel/ })).toBeNull());
  });

  it("does not carry a cancel of one job over to the next", async () => {
    state.job = () => Response.json(running);
    state.job2 = () => Response.json(serviceJobBody({ id: JOB2_ID, items: running.items }));
    state.cancel = () => Response.json({ jobId: JOB_ID }, { status: 202 });
    const view = renderProgress({ status: "success", jobId: JOB_ID });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    expect(await screen.findByRole("button", { name: "Cancelling…" })).toBeTruthy();
    view.rerender(progressTree({ status: "success", jobId: JOB2_ID }));
    const next = await screen.findByRole("button", { name: "Cancel" });
    expect(next.getAttribute("aria-disabled")).toBeNull();
    expect(screen.queryByRole("button", { name: "Cancelling…" })).toBeNull();
  });

  it("shows no Cancel once the scan has ended, or while the scan has not started", async () => {
    state.job = jobSequence(
      serviceJobBody({ items: [serviceJobItem({ id: "image", state: "running" })] }),
      serviceJobBody({
        items: [
          imageDone,
          scanStepItem({ state: "done", result: { outcome: "passed" } }),
          serviceJobItem({ id: "service", state: "running" }),
        ],
      }),
    );
    renderProgress({ status: "success", jobId: JOB_ID });
    await screen.findByText("Look up the image");
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
    await waitFor(() => expect(stepOf("Check the image for vulnerabilities").status).toBe("Done"));
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
  });
});
