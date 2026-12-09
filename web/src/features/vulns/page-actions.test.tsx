// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import type { VulnFinding, VulnFindings } from "@/api/vuln-findings";
import { SCAN_JOB_POLL_MS, type VulnScanJob } from "@/api/vuln-scans";
import type { VulnSummary } from "@/api/vulns";
import { TooltipProvider } from "@/components/ui/tooltip";
import { CHANGED_MS } from "@/features/resources/frozen-rows";
import type { FindingsSearch } from "@/features/vulns/findings-search";
import { VulnerabilitiesPage } from "@/features/vulns/vulnerabilities-page";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { waitUnderFakeClock } from "@/test-settle";
import {
  vulnCveRow,
  vulnFinding,
  vulnFindings,
  vulnFindingsGroup,
  vulnFindingsImage,
  vulnSummary,
} from "@/test-vulns";

const flags = vi.hoisted(() => ({ mobile: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => flags.mobile }));

const toasts = vi.hoisted(() => ({
  success: vi.fn<(m: string) => void>(),
  error: vi.fn<(m: string) => void>(),
  info: vi.fn<(m: string, ms?: number) => void>(),
  withAction: vi.fn<(m: string, label: string, onClick: () => void) => void>(),
}));
vi.mock("@/lib/toast", () => ({
  toastSuccess: toasts.success,
  toastError: toasts.error,
  toastInfo: toasts.info,
  toastSuccessWithAction: toasts.withAction,
}));

interface Sent {
  method: string;
  path: string;
  search: string;
  body?: Record<string, unknown>;
}

const SEARCH: FindingsSearch = { group: "image", severity: undefined };

let client: QueryClient;
let me: ReturnType<typeof makeMe>;
let sent: Sent[];
// What the findings route answers; a request with a key answers lines.
let answer: VulnFindings;
let linesAnswer: VulnFindings;
let summary: VulnSummary;
let jobs: VulnScanJob[];
let jobReads: number;

function job(state: VulnScanJob["state"], done: number, total: number): VulnScanJob {
  return {
    id: "j1",
    createdAt: "2026-12-09T10:00:00Z",
    finishedAt: state === "running" ? "" : "2026-12-09T10:01:00Z",
    force: false,
    image: "",
    platform: "",
    scope: "environment",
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
      state:
        n < done ? ("done" as const) : n === done ? ("running" as const) : ("waiting" as const),
      total: 0,
    })),
  };
}

// The server's side of a mute: the next findings answers say whether the image's repository is muted.
function setMuted(muted: boolean) {
  for (const a of [answer, linesAnswer]) {
    for (const g of a.groups ?? []) for (const i of g.images ?? []) i.muted = muted;
  }
}

const posts = () => sent.filter((s) => s.method === "POST");
const jobGets = () => sent.filter((s) => s.path.includes("/scan/jobs/"));

beforeEach(() => {
  vi.useFakeTimers();
  flags.mobile = false;
  me = makeMe({ envs: { e1: "operator" } });
  sent = [];
  answer = vulnFindings();
  linesAnswer = vulnFindings();
  summary = vulnSummary();
  jobs = [job("running", 0, 7)];
  jobReads = 0;
  for (const m of Object.values(toasts)) m.mockClear();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const url = new URL(req.url);
      const entry: Sent = { method: req.method, path: url.pathname, search: url.search };
      if (req.method !== "GET") entry.body = await req.json().catch(() => undefined);
      sent.push(entry);
      const path = url.pathname;
      if (path === "/api/me") return Response.json(me);
      if (path === "/api/environments") {
        return Response.json({ items: [{ id: "e1", name: "Prod", envType: "swarm" }] });
      }
      if (path === "/api/vulns/findings") {
        return Response.json(url.searchParams.has("key") ? linesAnswer : answer);
      }
      if (path === "/api/env/e1/vulns/summary") return Response.json(summary);
      if (path === "/api/env/e1/vulns/ignores" && req.method === "POST") {
        // The server's side of an ignore: the finding is no longer listed.
        for (const a of [answer, linesAnswer]) {
          for (const g of a.groups ?? []) for (const i of g.images ?? []) i.findings = [];
        }
        return Response.json({ ...(entry.body ?? {}), id: "i9" }, { status: 201 });
      }
      if (path === "/api/env/e1/vulns/ignores/i1" && req.method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      if (path.startsWith("/api/env/e1/vulns/alerts/mutes/")) {
        setMuted(req.method === "PUT");
        return Response.json({ repository: "nginx", muted: req.method === "PUT", changed: true });
      }
      if (path === "/api/env/e1/vulns/scan" && req.method === "POST") {
        return Response.json({ jobId: "j1", items: 7 }, { status: 202 });
      }
      if (path === "/api/env/e1/vulns/scan/jobs/j1/cancel") {
        return Response.json({ jobId: "j1" }, { status: 202 });
      }
      if (path === "/api/env/e1/vulns/scan/jobs/j1") {
        const body = jobs[Math.min(jobReads, jobs.length - 1)];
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
  client.clear();
  setCsrfToken(null);
});

function mount(search: FindingsSearch = SEARCH) {
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <VulnerabilitiesPage search={search} onChange={() => {}} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

async function settle(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

const group = () => screen.getByRole("region", { name: "e1" });

describe("Scan now on an environment's header", () => {
  it("scans the whole environment and follows it with progress and Cancel scan, then reports once", async () => {
    jobs = [job("running", 0, 7), job("running", 2, 7), job("done", 7, 7)];
    mount();
    const button = await waitUnderFakeClock(() =>
      within(group()).getByRole("button", { name: "Scan now" }),
    );
    fireEvent.click(button);

    await waitUnderFakeClock(() => expect(posts()).toHaveLength(1));
    expect(posts()[0]).toMatchObject({ path: "/api/env/e1/vulns/scan", body: { all: true } });
    await waitUnderFakeClock(() =>
      expect(within(group()).getByText("Scanning 0 of 7 images…")).toBeTruthy(),
    );
    expect(within(group()).getByRole("button", { name: "Cancel scan" })).toBeTruthy();
    expect(within(group()).queryByRole("button", { name: "Scan now" })).toBeNull();
    expect(within(group()).queryByText(/^Last scan/)).toBeNull();

    await settle(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() =>
      expect(within(group()).getByText("Scanning 2 of 7 images…")).toBeTruthy(),
    );

    const before = sent.filter((s) => s.path === "/api/vulns/findings").length;
    await settle(SCAN_JOB_POLL_MS);
    await waitUnderFakeClock(() => expect(toasts.success).toHaveBeenCalledTimes(1));
    expect(toasts.success.mock.calls[0]?.[0]).toBe("Scan finished. 7 scanned.");
    // The findings are asked again when the job ends.
    await waitUnderFakeClock(() =>
      expect(sent.filter((s) => s.path === "/api/vulns/findings").length).toBeGreaterThan(before),
    );
    await waitUnderFakeClock(() =>
      expect(within(group()).getByRole("button", { name: "Scan now" })).toBeTruthy(),
    );
    expect(toasts.success).toHaveBeenCalledTimes(1);
  });

  it("is unavailable with the reason without vulns.scan on the environment", async () => {
    me = makeMe({ envs: { e1: "viewer" } });
    mount();
    const button = await waitUnderFakeClock(() =>
      within(group()).getByRole("button", { name: "Scan now" }),
    );
    await waitUnderFakeClock(() => expect(button.getAttribute("aria-disabled")).toBe("true"));
    fireEvent.click(button);
    await settle(SCAN_JOB_POLL_MS);
    expect(posts()).toHaveLength(0);
    expect(toasts.info).toHaveBeenCalledWith("Needs Operator to scan in Prod.");
  });

  it("shows the progress of a scan the environment's summary lists on first render", async () => {
    summary = vulnSummary({
      scans: [
        {
          done: 3,
          image: "",
          jobId: "j1",
          platform: "",
          scope: "environment",
          stack: "",
          state: "running",
          total: 7,
        },
      ],
    });
    jobs = [job("running", 3, 7)];
    mount();
    await waitUnderFakeClock(() =>
      expect(within(group()).getByText("Scanning 3 of 7 images…")).toBeTruthy(),
    );
    expect(within(group()).getByRole("button", { name: "Cancel scan" })).toBeTruthy();
    expect(within(group()).queryByRole("button", { name: "Scan now" })).toBeNull();
    expect(posts()).toHaveLength(0);
    expect(jobGets().length).toBeGreaterThan(0);
  });

  it("offers no scan for an environment the summary calls local or one with scanning off", async () => {
    summary = vulnSummary({ scanOn: false });
    mount();
    await waitUnderFakeClock(() => expect(group()).toBeTruthy());
    await waitUnderFakeClock(() =>
      expect(sent.some((s) => s.path === "/api/env/e1/vulns/summary")).toBe(true),
    );
    await settle(0);
    expect(within(group()).queryByRole("button", { name: "Scan now" })).toBeNull();
  });
});

async function openMenu(name: string) {
  const trigger = await waitUnderFakeClock(() => screen.getByRole("button", { name }));
  fireEvent.pointerDown(trigger, { button: 0, ctrlKey: false });
  return trigger;
}

const NGINX_MENU = "Actions for nginx:1.27";

describe("An image row's actions menu", () => {
  it("holds Scan now for the image and, with vulns.ignore, Mute alerts", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    mount();
    await openMenu(NGINX_MENU);
    const scan = await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Scan now" }));
    expect(screen.getByRole("menuitem", { name: "Mute alerts" })).toBeTruthy();
    fireEvent.click(scan);
    await waitUnderFakeClock(() => expect(posts()).toHaveLength(1));
    expect(posts()[0]).toMatchObject({
      path: "/api/env/e1/vulns/scan",
      // The engine's image ID, which the scan route matches, not the row's content key.
      body: { image: "sha256:aaa", platform: "linux/amd64" },
    });
  });

  it("offers no Scan now for an image no holder lists an ID for", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    answer = vulnFindings({
      groups: [vulnFindingsGroup({ images: [vulnFindingsImage({ imageIds: [] })] })],
    });
    mount();
    await openMenu(NGINX_MENU);
    await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Mute alerts" }));
    expect(screen.queryByRole("menuitem", { name: "Scan now" })).toBeNull();
  });

  it("shows a running scan the summary lists by the image's ID as scanning", async () => {
    summary = vulnSummary({
      scans: [
        {
          done: 0,
          image: "sha256:aaa",
          jobId: "j1",
          platform: "linux/amd64",
          scope: "image",
          stack: "",
          state: "running",
          total: 1,
        },
      ],
    });
    jobs = [job("running", 0, 1)];
    mount();
    await openMenu(NGINX_MENU);
    await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Scanning…" }));
  });

  it("has no Mute alerts without vulns.ignore", async () => {
    mount();
    await openMenu(NGINX_MENU);
    await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Scan now" }));
    expect(screen.queryByRole("menuitem", { name: /mute alerts/i })).toBeNull();
  });

  it("keeps the row's pills, score and fixable count after a mute and only gains the marker", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    mount();
    const row = await waitUnderFakeClock(() =>
      screen.getByRole("button", { name: /^nginx:1\.27/, expanded: false }),
    );
    expect(within(row).queryByText("Muted")).toBeNull();

    await openMenu(NGINX_MENU);
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Mute alerts" })),
    );
    await waitUnderFakeClock(() => expect(toasts.withAction).toHaveBeenCalledTimes(1));
    await waitUnderFakeClock(() => expect(within(row).getByText("Muted")).toBeTruthy());
    expect(within(row).getByText("9.8")).toBeTruthy();
    expect(within(row).getByText("2 Critical")).toBeTruthy();
    expect(within(row).getByText("1 High")).toBeTruthy();
    expect(within(row).getByText("3 fixable")).toBeTruthy();

    await openMenu(NGINX_MENU);
    expect(
      await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Unmute alerts" })),
    ).toBeTruthy();
  });
});

describe("The change highlight", () => {
  const rowOf = () => screen.getByRole("button", { name: /^nginx:1\.27/ });
  const highlighted = () => (rowOf().closest("[data-slot='collapsible']") as HTMLElement).className;

  async function refetch() {
    await act(async () => {
      await client.invalidateQueries({ queryKey: ["vulns", "findings"] });
    });
    await settle(0);
  }

  it("marks a row whose counts changed for CHANGED_MS, and not one that did not", async () => {
    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({ key: "k1", names: ["nginx:1.27"] }),
            vulnFindingsImage({ key: "k2", names: ["redis:7"] }),
          ],
        }),
      ],
    });
    mount();
    await waitUnderFakeClock(() => rowOf());
    expect(highlighted()).not.toContain("motion-safe:bg-muted");

    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({
              key: "k1",
              names: ["nginx:1.27"],
              counts: { critical: 1, high: 1, low: 0, medium: 0 },
              fixable: 2,
            }),
            vulnFindingsImage({ key: "k2", names: ["redis:7"] }),
          ],
        }),
      ],
    });
    await refetch();
    await waitUnderFakeClock(() => expect(highlighted()).toContain("motion-safe:bg-muted"));
    const redis = screen
      .getByRole("button", { name: /^redis:7/ })
      .closest("[data-slot='collapsible']");
    expect(redis?.className).not.toContain("motion-safe:bg-muted");

    await settle(CHANGED_MS + 50);
    expect(highlighted()).not.toContain("motion-safe:bg-muted");
  });

  it("leaves an open row open across the refetch", async () => {
    linesAnswer = vulnFindings({
      groups: [vulnFindingsGroup({ images: [vulnFindingsImage({ findings: [vulnFinding()] })] })],
    });
    mount();
    const row = await waitUnderFakeClock(() => rowOf());
    fireEvent.click(row);
    await waitUnderFakeClock(() => expect(row.getAttribute("aria-expanded")).toBe("true"));

    answer = vulnFindings({
      groups: [
        vulnFindingsGroup({
          images: [
            vulnFindingsImage({ fixable: 1, counts: { critical: 1, high: 0, low: 0, medium: 0 } }),
          ],
        }),
      ],
    });
    await refetch();
    await waitUnderFakeClock(() => expect(highlighted()).toContain("motion-safe:bg-muted"));
    expect(rowOf().getAttribute("aria-expanded")).toBe("true");
  });
});

function withLines(findings: VulnFinding[]): VulnFindings {
  return vulnFindings({
    groups: [vulnFindingsGroup({ images: [vulnFindingsImage({ findings })] })],
  });
}

async function openNginx() {
  const row = await waitUnderFakeClock(() => screen.getByRole("button", { name: /^nginx:1\.27/ }));
  fireEvent.click(row);
  return waitUnderFakeClock(() => screen.getByRole("table"));
}

describe("Ignore and Remove ignore on finding lines", () => {
  it("opens the dialog from a scored line, pre-filled from it, and the line leaves the list once saved", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    linesAnswer = withLines([vulnFinding()]);
    mount();
    await openNginx();
    await openMenu("Actions for CVE-2026-0001");
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Ignore…" })),
    );

    const dialog = await waitUnderFakeClock(() => screen.getByRole("dialog"));
    expect(dialog.textContent).toContain("Ignore CVE-2026-0001");
    expect(within(dialog).getByRole("radio", { name: "This package (openssl)" })).toBeTruthy();
    expect(within(dialog).getByRole("radio", { name: "This image (nginx)" })).toBeTruthy();
    expect(within(dialog).getByRole("radio", { name: "This environment (Prod)" })).toBeTruthy();

    fireEvent.click(within(dialog).getByRole("radio", { name: /^Accepted risk/ }));
    fireEvent.change(within(dialog).getByLabelText("Reason"), {
      target: { value: "Not reachable from outside" },
    });
    const submit = within(dialog).getByRole("button", { name: "Ignore finding" });
    await waitUnderFakeClock(() => expect((submit as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(submit);

    await waitUnderFakeClock(() => expect(posts()).toHaveLength(1));
    expect(posts()[0]).toMatchObject({
      path: "/api/env/e1/vulns/ignores",
      body: { vulnId: "CVE-2026-0001", pkg: "openssl", repository: "nginx" },
    });
    // The line is gone only because the refetch said so.
    await waitUnderFakeClock(() =>
      expect(screen.getByText("No findings match these filters.")).toBeTruthy(),
    );
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("offers Remove ignore on an ignored line and sends the DELETE once confirmed", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    linesAnswer = withLines([
      vulnFinding({
        ignored: true,
        ignore: {
          category: "accepted_risk",
          createdAt: "2026-12-08T10:00:00Z",
          createdBy: "Ana",
          expiresAt: null,
          id: "i1",
          reason: "behind the proxy",
          scope: "environment",
        },
      }),
    ]);
    mount({ ...SEARCH, showIgnored: true });
    await openNginx();
    await openMenu("Actions for CVE-2026-0001");
    expect(screen.queryByRole("menuitem", { name: "Ignore…" })).toBeNull();
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Remove ignore" })),
    );

    const confirm = await waitUnderFakeClock(() => screen.getByRole("alertdialog"));
    expect(confirm.textContent).toContain("Remove this ignore?");
    fireEvent.click(within(confirm).getByRole("button", { name: "Remove ignore" }));
    await waitUnderFakeClock(() =>
      expect(
        sent.some((s) => s.method === "DELETE" && s.path === "/api/env/e1/vulns/ignores/i1"),
      ).toBe(true),
    );
  });

  it("has the same actions on By CVE lines", async () => {
    me = makeMe({ envs: { e1: "admin" } });
    answer = vulnFindings({ cves: [vulnCveRow()] });
    mount({ group: "cve", severity: undefined });
    fireEvent.click(
      await waitUnderFakeClock(() =>
        screen.getByRole("button", { name: /CVE-2026-0001/, expanded: false }),
      ),
    );
    await openMenu("Actions for CVE-2026-0001");
    fireEvent.click(
      await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Ignore…" })),
    );
    const dialog = await waitUnderFakeClock(() => screen.getByRole("dialog"));
    expect(dialog.textContent).toContain("Ignore CVE-2026-0001");
    expect(within(dialog).getByRole("radio", { name: "This package (openssl)" })).toBeTruthy();
    expect(within(dialog).getByRole("radio", { name: "This image (nginx)" })).toBeTruthy();
  });

  it("is unavailable with the reason without vulns.ignore on the line's environment", async () => {
    linesAnswer = withLines([vulnFinding()]);
    mount();
    await openNginx();
    await openMenu("Actions for CVE-2026-0001");
    const item = await waitUnderFakeClock(() => screen.getByRole("menuitem", { name: "Ignore…" }));
    expect(item.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(item);
    expect(toasts.info).toHaveBeenCalledWith("Needs Admin to ignore findings in Prod.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(posts()).toHaveLength(0);
  });

  it("draws no menu on a line when nothing could grant the permission", async () => {
    me = makeMe({ envs: { e1: "viewer" } });
    delete me.requirements["vulns.ignore"];
    linesAnswer = withLines([vulnFinding()]);
    mount();
    await openNginx();
    expect(screen.queryByRole("button", { name: "Actions for CVE-2026-0001" })).toBeNull();
  });
});
