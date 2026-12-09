// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { SCAN_JOB_POLL_MS, scanJobKey, type VulnScanJob } from "@/api/vuln-scans";
import { useScanJob } from "@/features/vulns/use-scan-job";
import "@/i18n";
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
const IMAGE = { kind: "image", image: "nginx:1.27", platform: "linux/amd64" } as const;

interface Sent {
  method: string;
  path: string;
  body?: unknown;
}

let sent: Sent[];
let client: QueryClient;
let startAnswer: () => Response;
// What each read of the job answers, in order; the last one repeats.
let jobStates: VulnScanJob[];
let jobReads: number;

function job(state: VulnScanJob["state"], extra: Partial<VulnScanJob> = {}): VulnScanJob {
  return {
    id: "j1",
    createdAt: "2026-12-09T10:00:00Z",
    finishedAt: state === "running" ? "" : "2026-12-09T10:01:00Z",
    force: false,
    image: "nginx:1.27",
    platform: "linux/amd64",
    scope: "image",
    stack: "",
    state,
    done: state === "running" ? 0 : 7,
    total: 7,
    items: Array.from({ length: 7 }, (_, i) => ({
      id: `i${i}`,
      label: `img${i}`,
      code: "",
      current: 0,
      detail: "",
      message: "",
      result: {},
      state: state === "running" ? ("waiting" as const) : ("done" as const),
      total: 0,
    })),
    ...extra,
  };
}

const doneItems = () => job("done").items ?? [];

beforeEach(() => {
  vi.useFakeTimers();
  sent = [];
  jobReads = 0;
  jobStates = [job("done")];
  startAnswer = () => Response.json({ jobId: "j1", items: 7 }, { status: 202 });
  toasts.success.mockClear();
  toasts.error.mockClear();
  toasts.info.mockClear();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      const body = await req
        .clone()
        .json()
        .catch(() => undefined);
      sent.push({ method: req.method, path, body });
      if (path === `/api/env/${ENV}/vulns/scan` && req.method === "POST") return startAnswer();
      if (path.endsWith("/cancel") && req.method === "POST") {
        return Response.json({ jobId: "j1" }, { status: 202 });
      }
      if (path.startsWith(`/api/env/${ENV}/vulns/scan/jobs/`) && req.method === "GET") {
        const body = jobStates[Math.min(jobReads, jobStates.length - 1)];
        jobReads += 1;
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

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>;
}

const jobGets = () => sent.filter((s) => s.method === "GET");
const posts = () => sent.filter((s) => s.method === "POST");

describe("useScanJob", () => {
  it("posts the image and platform, keeps the job ID in the cache and reads that job", async () => {
    jobStates = [job("running")];
    const { result } = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => result.current.start());
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));

    expect(posts()).toHaveLength(1);
    expect(posts()[0]?.path).toBe(`/api/env/${ENV}/vulns/scan`);
    expect(posts()[0]?.body).toEqual({ image: "nginx:1.27", platform: "linux/amd64" });
    expect(jobGets()[0]?.path).toBe(`/api/env/${ENV}/vulns/scan/jobs/j1`);
    expect(client.getQueryData(scanJobKey(ENV, IMAGE))).toBe("j1");
    await waitUnderFakeClock(() => expect(result.current.running).toBe(true));
  });

  it("posts the stack and the whole-environment scopes", async () => {
    jobStates = [job("running")];
    const stack = renderHook(() => useScanJob(ENV, { kind: "stack", stack: "web" }), { wrapper });
    act(() => stack.result.current.start());
    await waitUnderFakeClock(() => expect(posts()).toHaveLength(1));
    expect(posts()[0]?.body).toEqual({ stack: "web" });

    const all = renderHook(() => useScanJob(ENV, { kind: "environment" }), { wrapper });
    act(() => all.result.current.start());
    await waitUnderFakeClock(() => expect(posts()).toHaveLength(2));
    expect(posts()[1]?.body).toEqual({ all: true });
  });

  it("asks again after two seconds while the job runs and never again after it is done", async () => {
    jobStates = [job("running"), job("running"), job("done")];
    const { result } = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => result.current.start());
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));

    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS - 100);
    expect(jobGets()).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(100);
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(2));
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(3));
    await waitUnderFakeClock(() => expect(result.current.running).toBe(false));

    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 5);
    expect(jobGets()).toHaveLength(3);
  });

  it("refreshes the lists and sends one toast on done, also when the job is read done twice", async () => {
    const invalidate = vi.spyOn(client, "invalidateQueries");
    const { result } = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => result.current.start());
    await waitUnderFakeClock(() => expect(toasts.success).toHaveBeenCalledTimes(1));
    expect(toasts.success).toHaveBeenCalledWith("Scan finished. 7 scanned.");

    const keys = invalidate.mock.calls.map((c) => JSON.stringify(c[0]?.queryKey));
    expect(keys).toContain(JSON.stringify(["env", ENV, "vulns"]));
    expect(keys).toContain(JSON.stringify(["vulns", "findings"]));

    // A second read of the same final state, and a re-render, say nothing more.
    await act(async () => {
      await client.refetchQueries({ queryKey: ["env", ENV, "vuln-scan-jobs", "j1"] });
      await client.refetchQueries({ queryKey: ["env", ENV, "vuln-scan-jobs", "j1"] });
    });
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 3);
    expect(toasts.success).toHaveBeenCalledTimes(1);
    expect(toasts.error).not.toHaveBeenCalled();
    expect(toasts.info).not.toHaveBeenCalled();
  });

  it("still reports once when the control that pressed is gone before the scan ends", async () => {
    jobStates = [job("running"), job("done")];
    const first = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => first.result.current.start());
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));
    first.unmount();

    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() => expect(toasts.success).toHaveBeenCalledTimes(1));
    expect(toasts.success).toHaveBeenCalledWith("Scan finished. 7 scanned.");
    // The unmount sent no cancel.
    expect(posts()).toHaveLength(1);

    // Coming back to the page finds the finished job and says nothing again.
    renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    await vi.advanceTimersByTimeAsync(SCAN_JOB_POLL_MS * 3);
    expect(toasts.success).toHaveBeenCalledTimes(1);
  });

  it("words a scan that failed some, and one that was cancelled", async () => {
    const failedSome = job("partial", {
      done: 7,
      items: [
        ...doneItems().slice(0, 5),
        ...doneItems()
          .slice(5)
          .map((i) => ({ ...i, state: "failed" as const })),
      ],
    });
    jobStates = [failedSome];
    const a = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => a.result.current.start());
    await waitUnderFakeClock(() => expect(toasts.error).toHaveBeenCalledTimes(1));
    expect(toasts.error).toHaveBeenCalledWith("Scan finished. 5 scanned, 2 failed.");

    jobStates = [
      job("cancelled", {
        id: "j2",
        done: 7,
        items: doneItems().map((i, n) => ({
          ...i,
          state: n < 3 ? ("done" as const) : ("cancelled" as const),
        })),
      }),
    ];
    startAnswer = () => Response.json({ jobId: "j2", items: 7 }, { status: 202 });
    const b = renderHook(() => useScanJob(ENV, { kind: "stack", stack: "web" }), { wrapper });
    act(() => b.result.current.start());
    await waitUnderFakeClock(() => expect(toasts.info).toHaveBeenCalledTimes(1));
    expect(toasts.info.mock.calls[0]?.[0]).toBe("Scan cancelled. 3 scanned before it stopped.");
  });

  it("toasts the rate-limit sentence on a 429 and the start-failed sentence on a 500", async () => {
    startAnswer = () =>
      Response.json(
        { status: 429, title: "Too Many Requests", type: "too_many_requests" },
        { status: 429 },
      );
    const { result } = renderHook(() => useScanJob(ENV, IMAGE), { wrapper });
    act(() => result.current.start());
    await waitUnderFakeClock(() => expect(toasts.info).toHaveBeenCalledTimes(1));
    expect(toasts.info).toHaveBeenCalledWith(
      "A scan started a moment ago. Try again in a few seconds.",
    );
    expect(toasts.error).not.toHaveBeenCalled();

    startAnswer = () =>
      Response.json({ status: 500, title: "Internal Server Error" }, { status: 500 });
    act(() => result.current.start());
    await waitUnderFakeClock(() => expect(toasts.error).toHaveBeenCalledTimes(1));
    expect(toasts.error).toHaveBeenCalledWith("TierPlan couldn't start the scan. Try again.");
    // A refused start leaves no job to read and is not running.
    expect(jobGets()).toHaveLength(0);
    expect(result.current.running).toBe(false);
  });

  it("follows a running job it is given without posting a start", async () => {
    jobStates = [job("running", { done: 3 })];
    const { result } = renderHook(() => useScanJob(ENV, IMAGE, "j1"), { wrapper });
    await waitUnderFakeClock(() => expect(jobGets()).toHaveLength(1));
    await waitUnderFakeClock(() => expect(result.current.done).toBe(3));
    expect(result.current.total).toBe(7);
    expect(result.current.running).toBe(true);
    expect(result.current.queued).toBe(false);
    expect(posts()).toHaveLength(0);
  });

  it("is queued while nothing has started", async () => {
    jobStates = [job("running")];
    const { result } = renderHook(() => useScanJob(ENV, IMAGE, "j1"), { wrapper });
    await waitUnderFakeClock(() => expect(result.current.job).toBeDefined());
    expect(result.current.queued).toBe(true);
  });

  it("sends the cancel route only when cancel is called", async () => {
    jobStates = [job("running")];
    const { result, unmount } = renderHook(() => useScanJob(ENV, IMAGE, "j1"), { wrapper });
    await waitUnderFakeClock(() => expect(result.current.job).toBeDefined());
    expect(posts()).toHaveLength(0);

    act(() => result.current.cancel());
    await waitUnderFakeClock(() => expect(posts()).toHaveLength(1));
    expect(posts()[0]?.path).toBe(`/api/env/${ENV}/vulns/scan/jobs/j1/cancel`);
    unmount();
    expect(posts()).toHaveLength(1);
  });
});
