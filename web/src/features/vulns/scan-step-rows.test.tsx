// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { environmentsQuery } from "@/api/environments";
import type { StackJobItem } from "@/api/stacks";
import { TooltipProvider } from "@/components/ui/tooltip";
import { DeployStepList } from "@/features/stack-deploy/deploy-step-list";
import "@/i18n";
import { TestRouter } from "@/test-router";
import { scanStepItem, scanSubRow } from "@/test-vulns";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const ENV = "e1";

const base = (id: string, label: string, over: Partial<StackJobItem> = {}): StackJobItem => ({
  code: "",
  current: 0,
  detail: "",
  id,
  kind: "step",
  label,
  message: "",
  parent: "",
  result: {},
  state: "done",
  total: 0,
  unit: "",
  ...over,
});

// The steps of a swarm deploy up to the scan, with the scan step and its sub-rows as the test gives them.
function draw(scan: StackJobItem[]) {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  // The environment list the name hook reads; only the name is used, so the rest of an item is left out.
  client.setQueryData(environmentsQuery.queryKey, { items: [{ id: ENV, name: "prod" }] } as never);
  const items = [
    base("check", "Check the stack"),
    base("lookup", "Look up images"),
    ...scan,
    base("networks", "Networks", { state: "waiting" }),
  ];
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <DeployStepList items={items} envId={ENV} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

const line = (label: string) => screen.getByText(label).closest("li") as HTMLElement;

describe("the scan step of the deploy console", () => {
  const skips: [string, string][] = [
    ["no_image_changes", "No image changes, so nothing needs a scan."],
    ["rollback", "A roll back is never scanned."],
    ["system", "TierPlan's own services are not scanned."],
    ["scanning_off", "Scanning is off in prod, so images are not checked before the switch."],
    [
      "agent_needed",
      "Scanning needs an agent on this host, so images here are not checked before the switch.",
    ],
  ];

  it.each(skips)("draws the step with its skip sentence for %s", (skip, sentence) => {
    draw([scanStepItem({ result: { skip } })]);
    const step = line("Check for vulnerabilities");
    expect(within(step).getByText("Skipped")).toBeTruthy();
    expect(within(step).getByText(sentence)).toBeTruthy();
    // A skipped scan is never a clean result (T-35-06).
    expect(screen.queryByText(/None found/)).toBeNull();
    expect(screen.queryByTestId("vuln-badge")).toBeNull();
    expect(screen.queryByTestId("vuln-icon-ShieldCheck")).toBeNull();
  });

  it("words the scan step of a standalone deploy from TierPlan's own words, not the server's", () => {
    draw([
      base("volumes", "Volumes", { kind: "group" }),
      scanStepItem({ label: "the server's words", result: { skip: "no_image_changes" } }),
    ]);
    expect(screen.getByText("Check for vulnerabilities")).toBeTruthy();
    expect(screen.queryByText("the server's words")).toBeNull();
  });

  it("hides a scan step the server did not gate", () => {
    draw([scanStepItem({ result: { skip: "gate_off" } })]);
    expect(screen.queryByText("Check for vulnerabilities")).toBeNull();
    // The steps around it are still drawn.
    expect(screen.getByText("Look up images")).toBeTruthy();
    expect(screen.getByText("Networks")).toBeTruthy();
  });

  it("draws scan sub-rows under the step, not as lines", () => {
    draw([
      scanStepItem({ state: "running" }),
      scanSubRow({ id: "scan:nginx@sha256:aaa", result: { phase: "waiting" } }),
    ]);
    const lines = screen.getAllByRole("listitem");
    // check, lookup, scan, networks: four lines of the step list, and the sub-row inside the scan line.
    const step = line("Check for vulnerabilities");
    expect(within(step).getByText("nginx@sha256:aaa")).toBeTruthy();
    expect(within(step).getByText("Waiting")).toBeTruthy();
    expect(lines.filter((li) => li.parentElement?.tagName === "OL")).toHaveLength(4);
  });
});

// A running scan step with the one sub-row a test gives it, drawn the way the console draws it.
function drawRows(rows: StackJobItem[], step: Partial<StackJobItem> = {}) {
  return draw([scanStepItem({ state: "running", ...step }), ...rows]);
}

const HOUR = 3_600_000;
const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
const row = (result: Record<string, string>, over: Partial<StackJobItem> = {}) =>
  scanSubRow({ ...over, result: { node: "node-a", ...result } });
const finding = (n: number) => ({
  id: `CVE-2026-000${n}`,
  package: "openssl",
  installed: `3.0.${n}`,
  score: 9.8,
});
const verdictJson = (over = {}) =>
  JSON.stringify({
    block: 2,
    blockMin: 9,
    critical: 2,
    estimated: 0,
    fixable: 0,
    high: 0,
    ignored: 0,
    low: 0,
    medium: 0,
    noFix: 0,
    notify: 2,
    notifyCritical: 2,
    notifyHigh: 0,
    notifyLow: 0,
    notifyMedium: 0,
    notifyMin: 4,
    unscored: 0,
    worstScore: 9.8,
    ...over,
  });

describe("the phases of a scan sub-row", () => {
  it("words a queue behind other scans with the count", () => {
    drawRows([row({ phase: "queued", queuedBehind: "1" })]);
    expect(screen.getByText("Queued behind 1 scan")).toBeTruthy();
    cleanup();
    drawRows([row({ phase: "queued", queuedBehind: "3" })]);
    expect(screen.getByText("Queued behind 3 scans")).toBeTruthy();
  });

  it("says it waits for a scanner when nothing is ahead", () => {
    drawRows([row({ phase: "queued", queuedBehind: "0" })]);
    expect(screen.getByText("Waiting for a free scanner on node-a.")).toBeTruthy();
  });

  it("names the node while pulling, with the byte progress", () => {
    drawRows([row({ phase: "pulling" }, { state: "running", current: 524_288, total: 1_048_576 })]);
    const li = screen.getByText("Pulling on node-a").closest("li") as HTMLElement;
    expect(li.textContent).toMatch(/of/);
  });

  it("counts the scan clock from the server's startedAt", () => {
    vi.useFakeTimers({ now: Date.parse("2026-12-09T12:00:00Z") });
    drawRows([row({ phase: "scanning", startedAt: "2026-12-09T11:58:45Z" }, { state: "running" })]);
    const clock = screen.getByText("Scanning on node-a · 01:15");
    expect(clock.className).toContain("tabular-nums");
    // A reopened page continues from startedAt, and the clock ticks each second.
    act(() => {
      vi.advanceTimersByTime(5000);
    });
    expect(screen.getByText("Scanning on node-a · 01:20")).toBeTruthy();
  });

  it("words a cancelled or failed scan by its state and stops its clock", () => {
    vi.useFakeTimers({ now: Date.parse("2026-12-09T12:00:00Z") });
    drawRows(
      [
        row({ phase: "scanning", startedAt: "2026-12-09T11:58:45Z" }, { state: "cancelled" }),
        row(
          { phase: "queued", queuedBehind: "2", image: "redis@sha256:bbb" },
          { id: "scan:redis@sha256:bbb", state: "cancelled" },
        ),
        row(
          { phase: "pulling", image: "alpine@sha256:ccc" },
          { id: "scan:alpine@sha256:ccc", state: "failed" },
        ),
      ],
      { state: "cancelled" },
    );
    const first = screen.getByText("nginx@sha256:aaa").closest("li") as HTMLElement;
    expect(within(first).getByText("Cancelled")).toBeTruthy();
    const queued = screen.getByText("redis@sha256:bbb").closest("li") as HTMLElement;
    expect(within(queued).getByText("Cancelled")).toBeTruthy();
    expect(screen.queryByText(/Scanning on/)).toBeNull();
    expect(screen.queryByText(/Queued behind/)).toBeNull();
    expect(screen.queryByText(/Pulling on/)).toBeNull();
    const failed = screen.getByText("alpine@sha256:ccc").closest("li") as HTMLElement;
    expect(within(failed).getByText("Failed")).toBeTruthy();
  });

  it("says a new scan was just now and a reused one when it ran", () => {
    drawRows([row({ phase: "done", source: "new", badge: "clean", outcome: "passed" })]);
    expect(screen.getByText("Scanned just now on node-a.")).toBeTruthy();
    cleanup();
    drawRows([
      row({
        phase: "done",
        source: "reused",
        scannedAt: ago(2 * HOUR),
        badge: "clean",
        outcome: "passed",
      }),
    ]);
    expect(screen.getByText("Scanned 2 h ago on node-a.")).toBeTruthy();
  });
});

describe("a finished scan sub-row", () => {
  it("draws the badge from the server's fields and the clean sentence", () => {
    drawRows([
      row(
        {
          phase: "done",
          source: "new",
          badge: "clean",
          outcome: "passed",
          blockCount: "0",
          threshold: "9.0",
          verdict: verdictJson({ block: 0, notify: 0, notifyCritical: 0, worstScore: 0 }),
        },
        { state: "done" },
      ),
    ]);
    expect(screen.getByTestId("vuln-badge")).toBeTruthy();
    expect(screen.getByText("Nothing at or above Critical (9.0).")).toBeTruthy();
  });

  it("words findings the deploy goes on past, and marks the step with the warning triangle", () => {
    const { container } = drawRows(
      [
        row(
          {
            phase: "done",
            source: "new",
            badge: "vulnerable",
            outcome: "warned",
            blockCount: "2",
            threshold: "9.0",
            verdict: verdictJson(),
          },
          { state: "done" },
        ),
      ],
      { state: "done", result: { outcome: "warned" } },
    );
    expect(
      screen.getByText(
        "2 findings at or above Critical (9.0). Blocking is off, so the deploy goes on.",
      ),
    ).toBeTruthy();
    const mark = line("Check for vulnerabilities").querySelector("span svg");
    expect(mark?.getAttribute("class")).toContain("lucide-triangle-alert");
    expect(mark?.getAttribute("class")).toContain("text-status-warning-text");
    expect(container.querySelector(".lucide-circle-x")).toBeNull();
  });

  it("marks the step of an overridden deploy with the warning triangle, not the check", () => {
    drawRows(
      [
        row({
          phase: "done",
          source: "new",
          badge: "vulnerable",
          outcome: "overridden",
          blockCount: "2",
          threshold: "9.0",
          verdict: verdictJson(),
        }),
      ],
      { state: "done", result: { outcome: "overridden" } },
    );
    const mark = line("Check for vulnerabilities").querySelector("span svg");
    expect(mark?.getAttribute("class")).toContain("lucide-triangle-alert");
    expect(mark?.getAttribute("class")).not.toContain("lucide-check");
  });

  it("words a check that failed with the reason the server's code maps to", () => {
    drawRows([
      row({ phase: "done", outcome: "warned", badge: "failed", reasonCode: "db_missing" }),
    ]);
    expect(
      screen.getByText(
        "Couldn't check this image: the vulnerability database is not on the host yet. Blocking is off, so the deploy goes on.",
      ),
    ).toBeTruthy();
  });

  it("words a timeout and a missing scanner as the sentences they are", () => {
    drawRows([
      row({ phase: "done", outcome: "warned", badge: "failed", reasonCode: "gate_timeout" }),
    ]);
    expect(
      screen.getByText(
        "The scan didn't finish within 15 minutes. It keeps running, and its result will show on the Vulnerabilities page. Blocking is off, so the deploy goes on.",
      ),
    ).toBeTruthy();
    cleanup();
    drawRows([
      row({
        phase: "done",
        outcome: "warned",
        badge: "failed",
        reasonCode: "no_capable_holder",
        platform: "linux/arm64",
      }),
    ]);
    expect(
      screen.getByText(
        "No agent that can scan linux/arm64 was available. Blocking is off, so the deploy goes on.",
      ),
    ).toBeTruthy();
  });

  it("never draws the scanner's own text for a code it has no words for", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "warned",
        badge: "failed",
        reasonCode: "<img src=x onerror=alert(1)>",
      }),
    ]);
    expect(
      screen.getByText(
        "Couldn't check this image: the scanner gave no reason. Blocking is off, so the deploy goes on.",
      ),
    ).toBeTruthy();
    expect(document.querySelector("img")).toBeNull();
  });

  it("does not say a scan ran on a row whose check failed", () => {
    // The gate sets source only on the verdict path: a row that failed has no source and no node.
    drawRows([
      scanSubRow({
        result: { phase: "done", outcome: "unverified", badge: "failed", reasonCode: "db_missing" },
      }),
    ]);
    expect(screen.queryByText(/Scanned/)).toBeNull();
    expect(screen.getByText(/Couldn't check this image/)).toBeTruthy();
  });

  it("gives the badge of an unscannable image the reason the server named", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "unverified",
        badge: "unscannable",
        reasonCode: "agent_needs_update",
      }),
    ]);
    const badge = screen.getByTestId("vuln-badge");
    const id = badge.getAttribute("aria-describedby") ?? "";
    expect(document.getElementById(id)?.textContent).toBe(
      "This host's agent is too old to scan. Update the agent to scan it.",
    );
  });

  it("is not clean when the scan failed", () => {
    drawRows([row({ phase: "done", outcome: "warned", badge: "failed", reasonCode: "timeout" })]);
    expect(screen.queryByText(/None found/)).toBeNull();
    expect(screen.queryByText(/Nothing at or above/)).toBeNull();
  });

  it("draws bad JSON as if it were absent", () => {
    drawRows([
      row({
        phase: "done",
        source: "new",
        outcome: "passed",
        badge: "clean",
        verdict: "{nope",
        findings: "[",
      }),
    ]);
    expect(screen.getByText("Scanned just now on node-a.")).toBeTruthy();
  });

  it("opens at most five findings and links to the rest", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "warned",
        badge: "vulnerable",
        blockCount: "7",
        threshold: "9.0",
        verdict: verdictJson({ block: 7 }),
        findings: JSON.stringify([1, 2, 3, 4, 5].map(finding)),
        findingsTotal: "7",
        repository: "nginx",
      }),
    ]);
    const list = screen.getByRole("list", { name: "Findings" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(5);
    expect(list.textContent).toContain("CVE-2026-0001");
    expect(list.textContent).toContain("openssl 3.0.1");
    expect(list.textContent).toContain("9.8");
    const more = screen.getByRole("link", { name: "and 2 more" });
    expect(more.getAttribute("href")).toContain("/vulnerabilities");
    expect(more.getAttribute("href")).toContain("env=e1");
    expect(more.getAttribute("href")).toContain("q=nginx");
  });

  it("shows no list and no link when nothing was found", () => {
    drawRows([row({ phase: "done", outcome: "passed", badge: "clean", blockCount: "0" })]);
    expect(screen.queryByRole("list", { name: "Findings" })).toBeNull();
    expect(screen.queryByText(/and \d+ more/)).toBeNull();
  });

  it("draws the platform chip only when an image has more than one platform", () => {
    drawRows([
      row({ platform: "linux/amd64" }, { id: "scan:nginx@sha256:aaa|linux/amd64" }),
      row({ platform: "linux/arm64" }, { id: "scan:nginx@sha256:aaa|linux/arm64" }),
    ]);
    expect(screen.getByText("linux/amd64")).toBeTruthy();
    expect(screen.getByText("linux/arm64")).toBeTruthy();
    cleanup();
    drawRows([row({ platform: "linux/amd64" })]);
    expect(screen.queryByText("linux/amd64")).toBeNull();
  });

  it("adds the stale database line without changing the mark to a refusal", () => {
    const { container } = drawRows([
      row({
        phase: "done",
        outcome: "passed",
        badge: "clean",
        blockCount: "0",
        threshold: "9.0",
        dbLevel: "stale",
        dbAgeDays: "3",
      }),
    ]);
    const stale = screen.getByText(/The vulnerability database is 3 days old/);
    expect(stale.closest("p")?.className ?? "").toContain("text-status-warning-text");
    expect(container.querySelector(".lucide-history")).toBeTruthy();
    expect(container.querySelector(".lucide-circle-x")).toBeNull();
    expect(container.querySelector(".lucide-check")).toBeTruthy();
  });

  it("marks an escalated database red", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "passed",
        badge: "clean",
        dbLevel: "escalated",
        dbAgeDays: "7",
      }),
    ]);
    const stale = screen.getByText(/The vulnerability database is 7 days old/);
    expect(stale.closest("p")?.className ?? "").toContain("text-status-offline-text");
  });
});

describe("a blocked scan sub-row", () => {
  it("draws the refused mark, the blocked words and the findings, with the rest linked", () => {
    drawRows(
      [
        row(
          {
            phase: "done",
            source: "new",
            badge: "vulnerable",
            outcome: "blocked",
            blockCount: "7",
            threshold: "9.0",
            verdict: verdictJson({ block: 7 }),
            findings: JSON.stringify([1, 2, 3, 4, 5].map(finding)),
            findingsTotal: "7",
            repository: "nginx",
          },
          { state: "failed" },
        ),
      ],
      { state: "failed" },
    );
    const sub = screen.getByText("nginx@sha256:aaa").closest("li") as HTMLElement;
    expect(
      within(sub).getByText("7 at or above Critical (9.0). This image is blocked."),
    ).toBeTruthy();
    const mark = sub.querySelector("span svg");
    expect(mark?.getAttribute("class")).toContain("lucide-circle-x");
    expect(mark?.getAttribute("class")).toContain("text-destructive");
    expect(
      within(within(sub).getByRole("list", { name: "Findings" })).getAllByRole("listitem"),
    ).toHaveLength(5);
    expect(within(sub).getByRole("link", { name: "and 2 more" })).toBeTruthy();
  });
});

describe("an unverified or overridden scan sub-row", () => {
  const sub = () => screen.getByText("nginx@sha256:aaa").closest("li") as HTMLElement;

  it("words an image that could not be checked with blocking on as refused", () => {
    drawRows([
      row(
        { phase: "done", outcome: "unverified", badge: "failed", reasonCode: "db_missing" },
        { state: "failed" },
      ),
    ]);
    expect(
      within(sub()).getByText(
        "Couldn't check this image: the vulnerability database is not on the host yet. Blocking is on, so the switch is refused.",
      ),
    ).toBeTruthy();
    expect(sub().querySelector("span svg")?.getAttribute("class")).toContain("lucide-circle-x");
  });

  it("words a timeout as the sentence it is when blocking is on", () => {
    drawRows([
      row({ phase: "done", outcome: "unverified", badge: "failed", reasonCode: "gate_timeout" }),
    ]);
    expect(
      screen.getByText(
        "The scan didn't finish within 15 minutes. It keeps running, and its result will show on the Vulnerabilities page. Blocking is on, so the switch is refused.",
      ),
    ).toBeTruthy();
    expect(sub().querySelector("span svg")?.getAttribute("class")).toContain("lucide-circle-x");
  });

  it("words an overridden block with the warning mark", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "overridden",
        badge: "vulnerable",
        blockCount: "2",
        threshold: "9.0",
        verdict: verdictJson(),
      }),
    ]);
    expect(within(sub()).getByText("Overridden: 2 at or above Critical (9.0).")).toBeTruthy();
    const mark = sub().querySelector("span svg");
    expect(mark?.getAttribute("class")).toContain("lucide-triangle-alert");
    expect(mark?.getAttribute("class")).toContain("text-status-warning-text");
  });

  it("words an overridden image that was never scanned to the end", () => {
    drawRows([
      row({ phase: "done", outcome: "overridden", badge: "failed", reasonCode: "db_missing" }),
    ]);
    expect(within(sub()).getByText("Overridden without a finished scan.")).toBeTruthy();
    expect(sub().querySelector("span svg")?.getAttribute("class")).toContain(
      "lucide-triangle-alert",
    );
  });

  it("never draws the typed reason", () => {
    drawRows([
      row({
        phase: "done",
        outcome: "overridden",
        badge: "vulnerable",
        blockCount: "1",
        threshold: "9.0",
        reason: "my secret reason",
      }),
    ]);
    expect(screen.queryByText(/my secret reason/)).toBeNull();
  });
});
