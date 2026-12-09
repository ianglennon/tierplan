// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { environmentsQuery } from "@/api/environments";
import type { StackJobItem } from "@/api/stacks";
import { TooltipProvider } from "@/components/ui/tooltip";
import { DeployStepList } from "@/features/stack-deploy/deploy-step-list";
import "@/i18n";
import { TestRouter } from "@/test-router";
import { scanStepItem, scanSubRow } from "@/test-vulns";

afterEach(cleanup);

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
