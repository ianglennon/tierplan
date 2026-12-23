// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import type { StackLock } from "@/api/stacks";
import { TooltipProvider } from "@/components/ui/tooltip";
import { OperationLockAlert } from "@/features/stacks/operation-lock-alert";
import "@/i18n";
import { TestRouter } from "@/test-router";

// The operation lock (plan 07-18, UI-SPEC "Shared refusals", "Operation lock"): a warning on every stack
// page of an environment while one stack operation runs on it.

afterEach(cleanup);

const lock = (over: Partial<StackLock> = {}): StackLock => ({
  stackId: "s9",
  stackName: "tracer",
  jobId: "j9",
  kind: "deploy",
  startedAt: new Date(Date.now() - 5 * 60_000).toISOString(),
  startedBy: "ada",
  ...over,
});

function mount(l: StackLock) {
  render(
    <TestRouter>
      <TooltipProvider>
        <OperationLockAlert lock={l} envId="e1" envName="Prod" />
      </TooltipProvider>
    </TestRouter>,
  );
}

describe("the operation lock alert", () => {
  it("says which stack holds the environment and since when", async () => {
    mount(lock());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(
      /^Another stack operation is running on Prod: tracer, started 5 min ago\./,
    );
  });

  it("links Open it to the console of the operation that holds it", async () => {
    mount(lock());
    const link = await screen.findByRole("link", { name: "Open it" });
    expect(link.getAttribute("href")).toBe("/env/e1/stacks/s9/deploys/j9");
  });

  it("links to the holder's stack when its job is not known yet", async () => {
    mount(lock({ jobId: "" }));
    const link = await screen.findByRole("link", { name: "Open it" });
    expect(link.getAttribute("href")).toBe("/env/e1/stacks/s9");
  });

  it("draws the stack's name as text", async () => {
    mount(lock({ stackName: "<b>x</b>" }));
    const alert = await screen.findByRole("alert");
    expect(alert.querySelector("b")).toBeNull();
    expect(alert.textContent).toContain("<b>x</b>");
  });

  it("says the janitor is cleaning the environment, and links to its run", async () => {
    mount(lock({ kind: "janitor", runId: "r9", stackId: "", stackName: "", jobId: "j1" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(/^The janitor is cleaning Prod, started 5 min ago\./);
    expect(alert.textContent).not.toMatch(/Another stack operation/);
    const link = screen.getByRole("link", { name: "Open it" });
    expect(link.getAttribute("href")).toBe("/env/e1/janitor/runs/r9");
  });

  it("has no link for a janitor hold whose run is not known yet", async () => {
    mount(lock({ kind: "janitor", runId: undefined, stackId: "", stackName: "", jobId: "" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(/^The janitor is cleaning Prod/);
    expect(screen.queryByRole("link", { name: "Open it" })).toBeNull();
  });

  // WR-06 of the gap review: a hold that is not a stack's names the workload and has no link to a stack that isn't there.
  it.each<[StackLock["kind"], string | undefined, RegExp]>([
    ["service_write", "api", /^Service api is being changed on Prod, started 5 min ago\./],
    ["image_update", "web", /^web is being updated on Prod, started 5 min ago\./],
    ["ingress", undefined, /^TierPlan is changing ingress on Prod, started 5 min ago\./],
    ["image_delete", undefined, /^Unused images are being deleted on Prod, started 5 min ago\./],
  ])("says what the %s hold is doing, with no link to a stack", async (kind, workload, text) => {
    mount(lock({ kind, workload, stackId: "", stackName: "", jobId: "j1" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(text);
    expect(alert.textContent).not.toMatch(/Another stack operation/);
    expect(screen.queryByRole("link")).toBeNull();
  });

  // An adoption holds the environment before its stack exists: there is a name, and nothing to open.
  it("has no link for a hold on a stack that has no ID", async () => {
    mount(lock({ kind: "adopt", stackId: "", jobId: "" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(/^Another stack operation is running on Prod: tracer/);
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("draws the workload's name as text", async () => {
    mount(
      lock({
        kind: "service_write",
        workload: "<b>x</b>",
        stackId: "",
        stackName: "",
        jobId: "j1",
      }),
    );
    const alert = await screen.findByRole("alert");
    expect(alert.querySelector("b")).toBeNull();
    expect(alert.textContent).toContain("<b>x</b>");
  });
});
