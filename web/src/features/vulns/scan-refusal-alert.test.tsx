// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { environmentsQuery } from "@/api/environments";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ScanRefusalAlert, type ScanRefusalAlertProps } from "@/features/vulns/scan-refusal-alert";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";
import { refusedImage } from "@/test-vulns";

const ENV = "e1";

let client: QueryClient;
let me: ReturnType<typeof makeMe>;

beforeEach(() => {
  me = makeMe({ envs: { [ENV]: "operator" }, extras: { [ENV]: ["vulns.override"] } });
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(environmentsQuery.queryKey, {
    items: [{ id: ENV, name: "Production" }],
  } as never);
  setCsrfToken(null);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      if (path === "/api/me") return Response.json(me);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

const base: ScanRefusalAlertProps = {
  kind: "deploy",
  code: "vuln_blocked",
  refusedImages: [refusedImage()],
  threshold: 9,
  blocking: true,
  overrideAllowed: true,
  automatic: false,
  envId: ENV,
  envName: "Production",
  name: "web",
  onOverride: () => {},
};

function mount(over: Partial<ScanRefusalAlertProps> = {}) {
  return render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <TooltipProvider>
          <ScanRefusalAlert {...base} {...over} />
        </TooltipProvider>
      </TestRouter>
    </QueryClientProvider>,
  );
}

describe("ScanRefusalAlert", () => {
  it("is a destructive alert naming the image, with the override button for someone who may", async () => {
    const onOverride = vi.fn();
    mount({ onOverride });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Deploy blocked by vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan stopped before changing anything. docker.io/library/nginx:1.27 has findings at or above Critical (9.0).",
    );
    expect(alert.querySelector(".lucide-circle-x")).toBeTruthy();
    fireEvent.click(await screen.findByRole("button", { name: "Override and deploy…" }));
    expect(onOverride).toHaveBeenCalledTimes(1);
  });

  it("counts several images and names the first", () => {
    mount({
      refusedImages: [
        refusedImage(),
        refusedImage({ image: "redis:7" }),
        refusedImage({ image: "db:1" }),
      ],
    });
    expect(screen.getByRole("alert").textContent).toContain(
      "3 images have findings at or above Critical (9.0), starting with docker.io/library/nginx:1.27.",
    );
  });

  it("is the update words for an update, with its own button", async () => {
    mount({ kind: "update" });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Update blocked by vulnerabilities");
    expect(await screen.findByRole("button", { name: "Override and update…" })).toBeTruthy();
  });

  it("says an automatic job can't be overridden and draws no button", async () => {
    mount({ automatic: true });
    expect(
      screen.getByText(
        "This ran on its own, so it can't be overridden. Open the stack to deploy it by hand.",
      ),
    ).toBeTruthy();
    await screen.findByRole("alert");
    expect(screen.queryByRole("button")).toBeNull();
  });
});
