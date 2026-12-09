// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { SCAN_JOB_POLL_MS, type ScanTarget, type VulnScanJob } from "@/api/vuln-scans";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ScanNowButton, ScanNowItem, ScanProgress } from "@/features/vulns/scan-now";
import "@/i18n";
import { makeMe } from "@/test-me";
import { waitUnderFakeClock } from "@/test-settle";

const toasts = vi.hoisted(() => ({
  success: vi.fn<(m: string) => void>(),
  error: vi.fn<(m: string) => void>(),
  info: vi.fn<(m: string, ms?: number) => void>(),
}));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
}));

const ENV = "e1";
type VulnScanItem = NonNullable<VulnScanJob["items"]>[number];

const TARGET: ScanTarget = { kind: "image", image: "nginx:1.27" };

interface Sent {
  method: string;
  path: string;
  body?: unknown;
}

let sent: Sent[];
let me: ReturnType<typeof makeMe>;
let client: QueryClient;
let jobs: VulnScanJob[];
let reads: number;

function job(
  state: VulnScanJob["state"],
  done: number,
  total: number,
  itemState: (n: number) => VulnScanItem["state"],
): VulnScanJob {
  return {
    id: "j1",
    createdAt: "2026-12-09T10:00:00Z",
    finishedAt: state === "running" ? "" : "2026-12-09T10:01:00Z",
    force: false,
    image: "nginx:1.27",
    platform: "",
    scope: "image",
    stack: "",
    state,
    done,
    total,
    items: Array.from({ length: total }, (_, n) => ({
      id: `i${n}`,
      label: `img${n}`,
      code: "",
      current: 0,
      detail: "",
      message: "",
      result: {},
      state: itemState(n),
      total: 0,
    })),
  };
}

const running = (done: number, total: number) =>
  job("running", done, total, (n) => (n < done ? "done" : n === done ? "running" : "waiting"));
const queued = (total: number) => job("running", 0, total, () => "waiting");
const finished = (total: number) => job("done", total, total, () => "done");

beforeEach(() => {
  vi.useFakeTimers();
  sent = [];
  reads = 0;
  jobs = [running(3, 7)];
  me = makeMe({ envs: { [ENV]: "operator" } });
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  for (const m of Object.values(toasts)) m.mockClear();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      sent.push({ method: req.method, path });
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: ENV, name: "Prod", envType: "swarm" }] });
      }
      if (path === `/api/env/${ENV}/vulns/scan` && req.method === "POST") {
        return Response.json({ jobId: "j1", items: 7 }, { status: 202 });
      }
      if (path === `/api/env/${ENV}/vulns/scan/jobs/j1/cancel` && req.method === "POST") {
        return Response.json({ jobId: "j1" }, { status: 202 });
      }
      if (path === `/api/env/${ENV}/vulns/scan/jobs/j1` && req.method === "GET") {
        const body = jobs[Math.min(reads, jobs.length - 1)];
        reads += 1;
        return Response.json(body);
      }
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  setCsrfToken(null);
});

const posts = () => sent.filter((s) => s.method === "POST");
const jobGets = () => sent.filter((s) => s.path.includes("/scan/jobs/"));

function wrap(children: React.ReactNode) {
  return (
    <QueryClientProvider client={client}>
      <TooltipProvider>{children}</TooltipProvider>
    </QueryClientProvider>
  );
}

// The menu is controlled and held open, so the item stays mounted after a press and its states can be
// looked at; a real menu closes on a press.
function menu(runningJobId?: string) {
  return wrap(
    <DropdownMenu open>
      <DropdownMenuTrigger>menu</DropdownMenuTrigger>
      <DropdownMenuContent>
        <ScanNowItem envId={ENV} target={TARGET} runningJobId={runningJobId} />
      </DropdownMenuContent>
    </DropdownMenu>,
  );
}

async function ready() {
  await waitUnderFakeClock(() => expect(sent.some((s) => s.path === "/api/me")).toBe(true));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
}

describe("ScanNowItem", () => {
  it("is unavailable without vulns.scan, says why and sends no request", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    render(menu());
    await ready();
    const item = await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Scan now" }));
    await waitUnderFakeClock(() => expect(item.getAttribute("aria-disabled")).toBe("true"));

    fireEvent.click(item);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 2);
    });
    expect(posts().filter((p) => p.path.includes("/vulns/"))).toHaveLength(0);
    expect(jobGets()).toHaveLength(0);
    expect(toasts.info).toHaveBeenCalledWith("Needs Operator to scan in Prod.");
  });

  it("posts once, reads Scanning…, is busy, ignores a second press and polls until the end", async () => {
    jobs = [running(1, 7), running(2, 7), finished(7)];
    render(menu());
    await ready();
    const item = await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Scan now" }));
    expect(item.getAttribute("aria-busy")).toBeNull();

    fireEvent.click(item);
    await waitUnderFakeClock(() =>
      expect(screen.getByRole("menuitem", { name: "Scanning…" }).getAttribute("aria-busy")).toBe(
        "true",
      ),
    );
    const busy = screen.getByRole("menuitem", { name: "Scanning…" });
    fireEvent.click(busy);
    fireEvent.click(busy);
    expect(posts().filter((p) => p.path === `/api/env/${ENV}/vulns/scan`)).toHaveLength(1);

    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(2));
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(3));
    await waitUnderFakeClock(() =>
      expect(
        screen.getByRole("menuitem", { name: "Scan now" }).getAttribute("aria-busy"),
      ).toBeNull(),
    );
    expect(toasts.success).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 5);
    expect(jobGets()).toHaveLength(3);
  });

  it("shows a scan that runs when it opens, from the job ID it is given, with no press", async () => {
    render(menu("j1"));
    await ready();
    await waitUnderFakeClock(() =>
      expect(screen.getByRole("menuitem", { name: "Scanning…" })).toBeTruthy(),
    );
    expect(posts().filter((p) => p.path === `/api/env/${ENV}/vulns/scan`)).toHaveLength(0);
  });
});

describe("ScanNowButton", () => {
  it("starts a scan once and says Scanning… while it runs", async () => {
    render(wrap(<ScanNowButton envId={ENV} target={TARGET} />));
    await ready();
    const button = await waitUnderFakeClock(() => screen.getByRole("button", { name: "Scan now" }));
    fireEvent.click(button);
    await waitUnderFakeClock(() =>
      expect(screen.getByRole("button", { name: "Scanning…" }).getAttribute("aria-busy")).toBe(
        "true",
      ),
    );
    fireEvent.click(screen.getByRole("button", { name: "Scanning…" }));
    expect(posts().filter((p) => p.path === `/api/env/${ENV}/vulns/scan`)).toHaveLength(1);
  });

  it("sends no cancel request when it is unmounted while the scan runs", async () => {
    const view = render(wrap(<ScanNowButton envId={ENV} target={TARGET} />));
    await ready();
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("button", { name: "Scan now" })),
    );
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));
    view.unmount();
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 3);
    expect(posts().filter((p) => p.path.endsWith("/cancel"))).toHaveLength(0);
  });
});

describe("ScanProgress", () => {
  it("shows how many images have ended and a bar", async () => {
    jobs = [running(3, 7)];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() =>
      expect(screen.getByText("Scanning 3 of 7 images…")).toBeTruthy(),
    );
    const bar = screen.getByRole("progressbar");
    expect(bar.getAttribute("aria-valuenow")).toBe("43");
  });

  it("says one image, not one images", async () => {
    jobs = [running(0, 1)];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() => expect(screen.getByText("Scanning 0 of 1 image…")).toBeTruthy());
  });

  it("says it is waiting to start while nothing has started", async () => {
    jobs = [queued(7)];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() => expect(screen.getByText("Waiting to start…")).toBeTruthy());
  });

  it("draws nothing once the scan has ended", async () => {
    jobs = [finished(7)];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));
    await waitUnderFakeClock(() => expect(screen.queryByTestId("scan-progress")).toBeNull());
  });

  it("cancels only when Cancel scan is pressed and the toast says it was cancelled", async () => {
    jobs = [running(3, 7), job("cancelled", 7, 7, (n) => (n < 3 ? "done" : "cancelled"))];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    const cancel = await waitUnderFakeClock(() =>
      screen.getByRole("button", { name: "Cancel scan" }),
    );
    expect(posts().filter((p) => p.path.endsWith("/cancel"))).toHaveLength(0);

    fireEvent.click(cancel);
    await waitUnderFakeClock(() =>
      expect(posts().filter((p) => p.path.endsWith("/cancel"))).toHaveLength(1),
    );
    await waitUnderFakeClock(() => expect(toasts.info).toHaveBeenCalledTimes(1));
    expect(toasts.info.mock.calls[0]?.[0]).toBe("Scan cancelled. 3 scanned before it stopped.");
    await waitUnderFakeClock(() => expect(screen.queryByTestId("scan-progress")).toBeNull());
  });

  it("leaves the cancel button out for a person who cannot scan", async () => {
    me = makeMe({ envs: { [ENV]: "viewer" } });
    jobs = [running(3, 7)];
    render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() =>
      expect(screen.getByText("Scanning 3 of 7 images…")).toBeTruthy(),
    );
    expect(screen.queryByRole("button", { name: "Cancel scan" })).toBeNull();
  });

  it("does not cancel when it is unmounted", async () => {
    jobs = [running(3, 7)];
    const view = render(wrap(<ScanProgress envId={ENV} target={TARGET} runningJobId="j1" />));
    await ready();
    await waitUnderFakeClock(() =>
      expect(screen.getByText("Scanning 3 of 7 images…")).toBeTruthy(),
    );
    view.unmount();
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 3);
    expect(posts().filter((p) => p.path.endsWith("/cancel"))).toHaveLength(0);
  });
});
