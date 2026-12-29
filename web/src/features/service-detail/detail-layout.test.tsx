// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { queryClient } from "@/api/query-client";
import { serviceRetry } from "@/api/services";
import { FakeEventSource } from "@/features/dashboard/fake-event-source";
import { routeTree } from "@/routeTree.gen";
import "@/i18n";
import { makeMe } from "@/test-me";
import {
  bareServiceDetail,
  DIGEST,
  rollout,
  SERVICE_ENV,
  SERVICE_ID,
  type ServiceApiState,
  type ServiceDetailBody,
  serviceDetail,
  serviceFetch,
} from "@/test-service";
import { vulnRollup, vulnSummary, vulnVerdict } from "@/test-vulns";

// The service page: header, alerts, tabs, and the states of loading, failing and being gone
// (plan 06-06, RES-02, D-05, UI-SPEC "Service detail").

const PAGE = `/env/${SERVICE_ENV}/services/${SERVICE_ID}`;

function problem(status: number, type: string) {
  return Response.json({ type, title: "x", status }, { status });
}

let state: ServiceApiState;
// The environment's vulnerability summary the server answers, and its status.
let summary: unknown;
let summaryStatus: number;
const defaults = queryClient.getDefaultOptions();

beforeEach(() => {
  state = {
    sent: [],
    me: makeMe({ envs: { [SERVICE_ENV]: "operator" } }),
    detail: () => Response.json(serviceDetail()),
    inspect: () => Response.json({ masked: true, document: { ID: SERVICE_ID } }),
    scale: () =>
      Response.json({
        results: [
          { serviceId: SERVICE_ID, name: "api", result: "done", replicas: 5, changed: true },
        ],
      }),
  };
  queryClient.setDefaultOptions({ queries: { retry: false, refetchOnWindowFocus: false } });
  serviceRetry.attempts = 0;
  setCsrfToken(null);
  FakeEventSource.reset();
  vi.stubGlobal("EventSource", FakeEventSource);
  summary = vulnSummary();
  summaryStatus = 200;
  const serve = serviceFetch(state);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname === `/api/env/${SERVICE_ENV}/vulns/summary`) {
        if (summaryStatus !== 200) {
          return Response.json({ title: "x", status: summaryStatus }, { status: summaryStatus });
        }
        return Response.json(summary);
      }
      return serve(req);
    }),
  );
});

afterEach(() => {
  toast.dismiss();
  cleanup();
  vi.unstubAllGlobals();
  queryClient.clear();
  queryClient.setDefaultOptions(defaults);
  serviceRetry.attempts = 1;
  document.title = "";
});

function renderAt(path = PAGE) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

// headerOf is the page's header, so a word the cards repeat is not counted twice.
function headerOf(): HTMLElement {
  const header = screen.getByRole("heading", { level: 2 }).closest("header");
  if (!header) throw new Error("no header");
  return header;
}

// openMore opens the More menu once the signed-in user is known.
async function openMore() {
  const more = await screen.findByRole("button", { name: "More actions" });
  await waitFor(() => expect(state.sent.some((s) => s.path === "/api/me")).toBe(true));
  await act(async () => {});
  await act(async () => {
    fireEvent.keyDown(more, { key: "Enter" });
  });
}

// An update object for a service with a newer image on offer.
function updateInfo(extra: Partial<NonNullable<ServiceDetailBody["update"]>> = {}) {
  return {
    state: "update_available" as const,
    reason: "" as const,
    registry: "docker.io",
    repository: "library/nginx",
    tag: "1.4",
    runningDigest: `sha256:${"a".repeat(64)}`,
    remoteDigest: `sha256:${"b".repeat(64)}`,
    changedPlatforms: [],
    checkedAt: "2026-11-04T10:00:00Z",
    successAt: "2026-11-04T10:00:00Z",
    note: "" as const,
    task: false,
    ...extra,
  };
}

function answerWith(body: ServiceDetailBody) {
  state.detail = () => Response.json(body);
}

describe("the page frame", () => {
  it("shows the breadcrumb, the name with its state and badges, and the image line", async () => {
    renderAt();
    expect(await screen.findByRole("heading", { name: "api" })).toBeTruthy();
    const crumb = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(crumb).getByRole("link", { name: "Services" }).getAttribute("href")).toBe(
      "/env/e1/services",
    );
    expect(crumb.textContent).toContain("api");
    // Two of three tasks are running.
    expect(screen.getAllByText("Degraded").length).toBeGreaterThanOrEqual(1);
    expect(screen.getAllByText("Replicated").length).toBeGreaterThanOrEqual(1);
    // The tag in mono and the short digest as a chip; the full digest is not on the line.
    expect(within(headerOf()).getByText("1.4")).toBeTruthy();
    const chip = screen.getByRole("button", { name: `Pinned to ${DIGEST}` });
    expect(chip.textContent).toBe(DIGEST.slice(0, 19));
    expect(within(headerOf()).getByText(/Updated/)).toBeTruthy();
    expect(document.title).toBe("api · Lab");
  });

  it("shows the service's update badge in the header beside its name, and none when the server sent no update object", async () => {
    answerWith(
      serviceDetail({
        update: {
          state: "update_available",
          reason: "",
          registry: "registry.example.com",
          repository: "shop/api",
          tag: "1.4",
          runningDigest: DIGEST,
          remoteDigest: `sha256:${"b".repeat(64)}`,
          changedPlatforms: [],
          checkedAt: new Date().toISOString(),
          successAt: "",
          note: "",
          task: false,
        },
      }),
    );
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(within(headerOf()).getByText("Update available")).toBeTruthy();
  });

  it("shows the long-form vulnerability badge beside the update badge, linking to the environment's Vulnerabilities page", async () => {
    summary = vulnSummary({
      services: [
        vulnRollup({
          name: "api",
          state: "vulnerable",
          verdict: vulnVerdict({ notifyHigh: 3, notifyMedium: 4 }),
        }),
      ],
    });
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    const badge = await within(headerOf()).findByTestId("vuln-badge");
    expect(badge.textContent).toMatch(/3 High/);
    expect(badge.getAttribute("href")).toContain("/vulnerabilities");
    expect(badge.getAttribute("href")).toContain("env=e1");
    // It sits in the same row as the name, 8px (gap-2) from its neighbours.
    expect(badge.closest("div")?.className).toContain("gap-2");
  });

  it("links a clean header badge to the Vulnerabilities page too", async () => {
    summary = vulnSummary({ services: [vulnRollup({ name: "api", state: "clean" })] });
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    const badge = await within(headerOf()).findByTestId("vuln-badge");
    expect(badge.textContent).toContain("None found");
    expect(badge.getAttribute("href")).toContain("env=e1");
  });

  it("reads Unavailable in the header when the summary fails, never None found", async () => {
    summaryStatus = 500;
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    await within(headerOf()).findByText("Unavailable");
    expect(within(headerOf()).queryByText("None found")).toBeNull();
  });

  it("shows no update badge in the header without an update object", async () => {
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(within(headerOf()).queryByText(/Update available|Up to date|Check failed/)).toBeNull();
  });

  it("shows the Restart loop badge in the header beside the state, and the alert under it, only for a service in a loop", async () => {
    answerWith(
      serviceDetail({
        restartLoop: {
          state: "flagged",
          count: 5,
          windowMinutes: 10,
          latestError: "boom",
          since: "2026-10-14T09:00:00Z",
        },
      }),
    );
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(within(headerOf()).getByText("Restart loop")).toBeTruthy();
    expect(within(headerOf()).getAllByText("Degraded").length).toBeGreaterThanOrEqual(1);
    expect(await screen.findByText("api is in a restart loop")).toBeTruthy();
    cleanup();
    queryClient.clear();
    answerWith(serviceDetail());
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(screen.queryByText("Restart loop")).toBeNull();
  });

  it("shows the Muted badge in the header whenever the service is muted, in a loop or not", async () => {
    answerWith(serviceDetail({ muted: true }));
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(within(headerOf()).getByText("Muted")).toBeTruthy();
    expect(within(headerOf()).queryByText("Restart loop")).toBeNull();
    cleanup();
    queryClient.clear();
    answerWith(
      serviceDetail({
        muted: true,
        restartLoop: {
          state: "muted",
          count: 5,
          windowMinutes: 10,
          latestError: "boom",
          since: "2026-10-14T09:00:00Z",
        },
      }),
    );
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(within(headerOf()).getByText("Muted")).toBeTruthy();
    expect(within(headerOf()).queryByText("Restart loop")).toBeNull();
  });

  it("asks for the service by the ID in the address", async () => {
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(state.sent.some((s) => s.path === `/api/env/e1/services/${SERVICE_ID}`)).toBe(true);
  });

  it("has an Overview tab and an Inspect tab, the first at the page's own address", async () => {
    renderAt();
    const overview = await screen.findByRole("tab", { name: "Overview" });
    expect(overview.getAttribute("href")).toBe(`/env/e1/services/${SERVICE_ID}`);
    await waitFor(() => expect(overview.getAttribute("data-active")).toBeTruthy());
    expect(screen.getByRole("tab", { name: "Inspect" }).getAttribute("href")).toBe(
      `/env/e1/services/${SERVICE_ID}/inspect`,
    );
  });

  it("has a Placement tab after Tasks and, after it, a Logs tab, the Stats tab and the Inspect tab", async () => {
    renderAt();
    const placement = await screen.findByRole("tab", { name: "Placement" });
    expect(placement.getAttribute("href")).toBe(`/env/e1/services/${SERVICE_ID}/placement`);
    expect(screen.getAllByRole("tab").map((tab) => tab.textContent)).toEqual([
      "Overview",
      "Tasks",
      "Placement",
      "Logs",
      "Stats",
      "Inspect",
    ]);
    expect(screen.getByRole("tab", { name: "Logs" }).getAttribute("href")).toBe(
      `/env/e1/services/${SERVICE_ID}/logs`,
    );
    expect(screen.getByRole("tab", { name: "Stats" }).getAttribute("href")).toBe(
      `/env/e1/services/${SERVICE_ID}/stats`,
    );
  });

  it("shows the tabs and skeletons at once, before the service has loaded", async () => {
    state.detail = () => new Promise<Response>(() => {});
    renderAt();
    expect(await screen.findByRole("tab", { name: "Overview" })).toBeTruthy();
    expect(screen.getAllByRole("status").some((s) => s.textContent === "Loading the service")).toBe(
      true,
    );
    expect(screen.queryByRole("heading", { name: "api" })).toBeNull();
  });

  it("copies the digest from the chip", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    renderAt();
    fireEvent.click(await screen.findByRole("button", { name: `Pinned to ${DIGEST}` }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(DIGEST));
  });

  it("leaves the digest chip out of an image that is not pinned", async () => {
    answerWith(bareServiceDetail());
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(screen.queryByRole("button", { name: /^Pinned to / })).toBeNull();
    expect(within(headerOf()).getByText("1")).toBeTruthy();
  });
});

describe("the alerts", () => {
  it("shows the info notice for a stack-owned service, with the stack badge", async () => {
    answerWith(serviceDetail({ stack: "shop" }));
    renderAt();
    expect(await screen.findByText("Managed by stack shop")).toBeTruthy();
    expect(
      screen.getByText(
        "Change its settings through the stack so the next deploy doesn't overwrite them. You can still scale, force update and roll back here, but a stack deploy sets those again.",
      ),
    ).toBeTruthy();
    expect(screen.getByText("Stack shop")).toBeTruthy();
  });

  it("shows no notice for a service made on its own", async () => {
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    expect(screen.queryByText(/Managed by stack/)).toBeNull();
    expect(screen.queryByText(/Stack /)).toBeNull();
  });

  it("warns on TierPlan's agent service, and badges it", async () => {
    answerWith(serviceDetail({ agent: true, name: "tierplan-agent" }));
    renderAt();
    expect(
      await screen.findByText(
        "This is TierPlan's agent service. Removing or changing it can cut TierPlan off from every node it runs on.",
      ),
    ).toBeTruthy();
    expect(screen.getAllByText("TierPlan agent").length).toBeGreaterThanOrEqual(1);
  });
});

describe("the rollout region", () => {
  it("shows the update's progress under the header while it runs", async () => {
    state.rollout = () => Response.json(rollout({ state: "updating", updated: 1, total: 3 }));
    renderAt();
    expect(await screen.findByText("Updating api")).toBeTruthy();
    expect(screen.getByText("1 of 3 tasks are on the new version.")).toBeTruthy();
    const bar = screen.getByRole("progressbar", { name: "Update progress" });
    expect(bar.getAttribute("aria-valuenow")).toBe("33");
    // Under the header, above the tabs.
    const header = headerOf();
    const tabs = screen.getByRole("tablist");
    expect(header.compareDocumentPosition(bar) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(bar.compareDocumentPosition(tabs) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("opens the retry dialog from a paused update", async () => {
    state.rollout = () => Response.json(rollout({ state: "paused", message: "task t1 failed" }));
    renderAt();
    expect(await screen.findByText("Update paused")).toBeTruthy();
    const retry = screen.getByRole("button", { name: "Retry update" });
    await waitFor(() => expect(retry.getAttribute("aria-disabled")).toBeNull());
    fireEvent.click(retry);
    expect(await screen.findByRole("dialog", { name: "Retry the update on api?" })).toBeTruthy();
  });

  it("opens the rollback dialog from a paused update", async () => {
    state.rollout = () => Response.json(rollout({ state: "paused", message: "task t1 failed" }));
    renderAt();
    await screen.findByText("Update paused");
    const rollBack = screen.getByRole("button", { name: "Roll back" });
    await waitFor(() => expect(rollBack.getAttribute("aria-disabled")).toBeNull());
    fireEvent.click(rollBack);
    expect(await screen.findByRole("dialog", { name: "Roll back api?" })).toBeTruthy();
  });

  it("shows the replicas-short alert with the latest task error when no update explains it", async () => {
    state.rollout = () => Response.json(rollout({ latestTaskError: "no suitable node" }));
    renderAt();
    expect(await screen.findByText("1 of 3 tasks aren't running")).toBeTruthy();
    expect(screen.getByText("Latest task error: no suitable node")).toBeTruthy();
  });

  it("does not show the replicas-short alert during an update", async () => {
    state.rollout = () => Response.json(rollout({ state: "updating", updated: 0, total: 3 }));
    renderAt();
    await screen.findByText("Updating api");
    expect(screen.queryByText(/tasks aren't running/)).toBeNull();
  });

  it("makes the header actions unavailable while a force update waits for its answer", async () => {
    state.forceUpdate = () => new Promise<Response>(() => {});
    renderAt();
    fireEvent.click(await screen.findByRole("button", { name: "Force update…" }));
    const dialog = await screen.findByRole("dialog", { name: "Force update api?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Force update" }));
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Scale…", hidden: true }).hasAttribute("disabled"),
      ).toBe(true),
    );
    for (const name of ["Force update…", "More actions"]) {
      expect(screen.getByRole("button", { name, hidden: true }).hasAttribute("disabled")).toBe(
        true,
      );
    }
  });
});

describe("the header actions", () => {
  it("offers Scale… to an Operator, opening the scale dialog for this service", async () => {
    renderAt();
    const scale = await screen.findByRole("button", { name: "Scale…" });
    expect(scale.getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(scale);
    expect(await screen.findByRole("dialog", { name: "Scale api" })).toBeTruthy();
  });

  it("shows Scale… to a Viewer unavailable, with the reason", async () => {
    state.me = makeMe({ envs: { [SERVICE_ENV]: "viewer" } });
    renderAt();
    const scale = await screen.findByRole("button", { name: "Scale…" });
    expect(scale.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getAllByText("Needs Operator").length).toBeGreaterThan(0);
    fireEvent.click(scale);
    expect(screen.queryByRole("dialog", { name: "Scale api" })).toBeNull();
  });

  it("hides Scale… for a global service and a job", async () => {
    for (const mode of ["global", "replicated-job", "global-job"] as const) {
      answerWith(serviceDetail({ mode }));
      renderAt();
      await screen.findByRole("heading", { name: "api" });
      expect(screen.queryByRole("button", { name: "Scale…" })).toBeNull();
      cleanup();
      queryClient.clear();
    }
  });

  it("offers Force update… to an Operator as an outline button, opening its dialog", async () => {
    renderAt();
    const force = await screen.findByRole("button", { name: "Force update…" });
    expect(force.getAttribute("aria-disabled")).toBeNull();
    expect(force.getAttribute("data-variant")).toBe("outline");
    fireEvent.click(force);
    expect(await screen.findByRole("dialog", { name: "Force update api?" })).toBeTruthy();
  });

  it("shows Force update… to a Viewer unavailable, with the reason, and opens nothing", async () => {
    state.me = makeMe({ envs: { [SERVICE_ENV]: "viewer" } });
    renderAt();
    const force = await screen.findByRole("button", { name: "Force update…" });
    expect(force.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getAllByText("Needs Operator").length).toBeGreaterThan(0);
    fireEvent.click(force);
    expect(screen.queryByRole("dialog", { name: "Force update api?" })).toBeNull();
  });

  it("offers an outline Update only while an update is on offer, and it opens the confirm", async () => {
    answerWith(serviceDetail({ update: updateInfo() }));
    renderAt();
    const update = await screen.findByRole("button", { name: "Update" });
    expect(update.getAttribute("data-variant")).toBe("outline");
    expect(update.getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(update);
    expect(await screen.findByRole("dialog", { name: "Update api" })).toBeTruthy();
  });

  it("offers Update for a service of a stack TierPlan manages, and the confirm says it is a revision of the stack", async () => {
    answerWith(serviceDetail({ update: updateInfo(), tierplanStackId: "s1", stack: "shop" }));
    renderAt();
    fireEvent.click(await screen.findByRole("button", { name: "Update" }));
    expect(await screen.findByRole("dialog", { name: "Update api" })).toBeTruthy();
    expect(
      screen.getByText(
        "TierPlan pulls the new image and updates the service in place. This is saved as a new revision of shop, so you can roll back from History.",
      ),
    ).toBeTruthy();
  });

  it("shows no Update for a version that is current, or when nothing was checked", async () => {
    for (const extra of [{ update: updateInfo({ state: "up_to_date" }) }, { update: undefined }]) {
      answerWith(serviceDetail(extra));
      renderAt();
      await screen.findByRole("button", { name: "Force update…" });
      expect(screen.queryByRole("button", { name: "Update" })).toBeNull();
      cleanup();
      queryClient.clear();
    }
  });

  it("shows Update to a Viewer unavailable, with the reason, and opens nothing", async () => {
    state.me = makeMe({ envs: { [SERVICE_ENV]: "viewer" } });
    answerWith(serviceDetail({ update: updateInfo() }));
    renderAt();
    const update = await screen.findByRole("button", { name: "Update" });
    await waitFor(() => expect(update.getAttribute("aria-disabled")).toBe("true"));
    expect(document.body.textContent).toContain("Needs Operator on");
    fireEvent.click(update);
    expect(screen.queryByRole("dialog", { name: "Update api" })).toBeNull();
  });

  it("keeps Force update… and Roll back… on a global service, a job and a stack-owned service", async () => {
    for (const extra of [
      { mode: "global" as const },
      { mode: "replicated-job" as const },
      { stack: "shop" },
    ]) {
      answerWith(serviceDetail(extra));
      renderAt();
      const force = await screen.findByRole("button", { name: "Force update…" });
      expect(force.getAttribute("aria-disabled")).toBeNull();
      await openMore();
      const back = await screen.findByRole("menuitem", { name: /^Roll back…/ });
      expect(back.getAttribute("aria-disabled")).toBeNull();
      cleanup();
      queryClient.clear();
    }
  });

  it("offers Roll back… in More, opening the rollback dialog with the diff", async () => {
    state.spec = () =>
      Response.json({
        version: 9,
        name: "api",
        mode: "replicated",
        stack: "",
        agent: false,
        masked: false,
        spec: { Name: "api", TaskTemplate: { ContainerSpec: { Image: "api:2" } } },
        previousSpec: { Name: "api", TaskTemplate: { ContainerSpec: { Image: "api:1" } } },
      });
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    await openMore();
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Roll back…/ }));
    expect(await screen.findByRole("dialog", { name: "Roll back api?" })).toBeTruthy();
    expect(await screen.findByRole("table", { name: "Changes to api" })).toBeTruthy();
  });

  it("shows Roll back… unavailable with the reason when the service has no earlier version", async () => {
    answerWith(serviceDetail({ hasPreviousSpec: false }));
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    await openMore();
    const back = await screen.findByRole("menuitem", { name: /^Roll back…/ });
    expect(back.getAttribute("aria-disabled")).toBe("true");
    expect(
      screen.getAllByText("There's no earlier version to roll back to.").length,
    ).toBeGreaterThan(0);
    fireEvent.click(back);
    expect(screen.queryByRole("dialog", { name: "Roll back api?" })).toBeNull();
  });

  it("shows Roll back… to a Viewer unavailable with Needs Operator", async () => {
    state.me = makeMe({ envs: { [SERVICE_ENV]: "viewer" } });
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    await openMore();
    const back = await screen.findByRole("menuitem", { name: /^Roll back…/ });
    expect(back.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getAllByText("Needs Operator").length).toBeGreaterThan(0);
  });

  it("copies the service ID from More", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    renderAt();
    const more = await screen.findByRole("button", { name: "More actions" });
    await act(async () => {
      fireEvent.keyDown(more, { key: "Enter" });
    });
    fireEvent.click(await screen.findByRole("menuitem", { name: "Copy service ID" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(SERVICE_ID));
  });
});

describe("the error and gone states", () => {
  it("says it couldn't load the service, and tries again on Retry", async () => {
    state.detail = () => problem(500, "internal");
    renderAt();
    expect(await screen.findByText(`Couldn't load ${SERVICE_ID}.`)).toBeTruthy();
    state.detail = () => Response.json(serviceDetail());
    fireEvent.click(screen.getByRole("button", { name: `Retry loading ${SERVICE_ID}` }));
    expect(await screen.findByRole("heading", { name: "api" })).toBeTruthy();
  });

  it("turns into the gone state when the swarm has no such service", async () => {
    state.detail = () => problem(404, "service_not_found");
    renderAt();
    expect(await screen.findByRole("heading", { name: "This service is gone" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Back to services" }).getAttribute("href")).toBe(
      "/env/e1/services",
    );
    expect(screen.queryByRole("tab", { name: "Overview" })).toBeNull();
  });

  it("turns into the gone state without a reload when the service is removed while open", async () => {
    renderAt();
    await screen.findByRole("heading", { name: "api" });
    state.detail = () => problem(404, "service_not_found");
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ["env", SERVICE_ENV, "services"] });
    });
    expect(await screen.findByRole("heading", { name: "This service is gone" })).toBeTruthy();
  });
});

describe("the Inspect tab", () => {
  it("shows the document the server sent, with the masking notice, and names the download", async () => {
    renderAt(`${PAGE}/inspect`);
    expect(
      await screen.findByText(
        "Environment variable values are hidden. Needs the reveal secrets permission to show them.",
      ),
    ).toBeTruthy();
    expect(document.body.textContent).toContain('"ID": "svc-api"');
    expect(screen.getByRole("button", { name: "Download JSON" })).toBeTruthy();
  });

  it("shows no notice when nothing was withheld", async () => {
    state.inspect = () => Response.json({ masked: false, document: { ID: SERVICE_ID } });
    renderAt(`${PAGE}/inspect`);
    await screen.findByRole("button", { name: "Download JSON" });
    expect(screen.queryByText(/Environment variable values are hidden/)).toBeNull();
  });

  it("says it couldn't load the inspect output, with Retry", async () => {
    state.inspect = () => problem(500, "internal");
    renderAt(`${PAGE}/inspect`);
    expect(await screen.findByText(/Couldn't load the inspect output of/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});

describe("Edit… in the header", () => {
  it("is the first action: an outline link to the editor, for an Operator", async () => {
    renderAt();
    const edit = await screen.findByRole("link", { name: "Edit…" });
    expect(edit.getAttribute("href")).toBe(`/env/${SERVICE_ENV}/services/${SERVICE_ID}/edit`);
    expect(edit.getAttribute("data-variant")).toBe("outline");
    expect(edit.getAttribute("aria-disabled")).toBeNull();
    const scale = await screen.findByRole("button", { name: "Scale…" });
    expect(edit.compareDocumentPosition(scale) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("is shown to a Viewer unavailable, with the reason, and goes nowhere", async () => {
    state.me = makeMe({ envs: { [SERVICE_ENV]: "viewer" } });
    const router = renderAt();
    const edit = await screen.findByRole("button", { name: "Edit…" });
    expect(edit.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getAllByText("Needs Operator").length).toBeGreaterThan(0);
    fireEvent.click(edit);
    expect(router.state.location.pathname).toBe(PAGE);
  });

  it("is unavailable for a service a stack owns, saying to change it through the stack", async () => {
    answerWith(serviceDetail({ stack: "shop" }));
    const router = renderAt();
    const edit = await screen.findByRole("button", { name: "Edit…" });
    expect(edit.getAttribute("aria-disabled")).toBe("true");
    expect(
      screen.getAllByText("Managed by stack shop. Change it through the stack.").length,
    ).toBeGreaterThan(0);
    fireEvent.click(edit);
    expect(router.state.location.pathname).toBe(PAGE);
  });

  it("sends a neighbour in the stack TierPlan runs in to the person's own file", async () => {
    const serve = fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (req: Request) =>
        new URL(req.url).pathname === `/api/env/${SERVICE_ENV}/stacks/s1`
          ? Response.json({ id: "s1", name: "shop", target: "swarm", own: true })
          : serve(req),
      ),
    );
    answerWith(serviceDetail({ stack: "shop", tierplanStackId: "s1" }));
    renderAt();
    const words =
      "TierPlan runs in stack shop. Change this service in your own file and deploy that yourself.";
    await waitFor(() => expect(screen.getAllByText(words).length).toBeGreaterThan(0));
    const edit = screen.getByRole("button", { name: "Edit…" });
    expect(edit.getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByText(/Change it through the stack/)).toBeNull();
  });

  it("is shown for a global service and a job too", async () => {
    for (const mode of ["global", "replicated-job"] as const) {
      answerWith(serviceDetail({ mode }));
      renderAt();
      await screen.findByRole("link", { name: "Edit…" });
      cleanup();
      queryClient.clear();
    }
  });
});
