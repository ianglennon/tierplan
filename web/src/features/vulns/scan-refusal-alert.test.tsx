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

  it("draws no button and no action sentence for a refusal with no key to name", async () => {
    mount({ overridable: false });
    const alert = screen.getByRole("alert");
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByRole("button")).toBeNull();
    expect(alert.textContent).not.toMatch(/overridden|override a|Overrides are/);
  });

  it("says overrides are off and names the environment, with the settings link only for vulns.policy", async () => {
    me = makeMe({ envs: { [ENV]: "admin" } });
    mount({ overrideAllowed: false });
    expect(
      await screen.findByText(
        "Overrides are turned off in Production. An Admin can turn them on in the environment's settings.",
      ),
    ).toBeTruthy();
    expect(await screen.findByRole("link", { name: "Open scanning settings" })).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
    cleanup();
    client.clear();
    client.setQueryData(environmentsQuery.queryKey, {
      items: [{ id: ENV, name: "Production" }],
    } as never);
    me = makeMe({ envs: { [ENV]: "operator" }, extras: { [ENV]: ["vulns.override"] } });
    mount({ overrideAllowed: false });
    expect(
      await screen.findByText(
        "Overrides are turned off in Production. An Admin can turn them on in the environment's settings.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Open scanning settings" })).toBeNull();
  });

  it("names the permission for someone without it and draws no button", async () => {
    me = makeMe({ envs: { [ENV]: "operator" } });
    mount();
    expect(
      await screen.findByText(
        "You can't override a vulnerability block. Ask an administrator for the permission \u201cOverride a vulnerability block\u201d.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("draws exactly one action case at a time", async () => {
    mount({ automatic: true, overrideAllowed: false });
    await screen.findByRole("alert");
    expect(screen.getByText(/This ran on its own/)).toBeTruthy();
    expect(screen.queryByText(/Overrides are turned off/)).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("words an update refused for a block with the workload's name", () => {
    mount({ kind: "update", name: "web_app" });
    expect(screen.getByRole("alert").textContent).toContain(
      "TierPlan stopped before changing web_app. It is still running the version it had.",
    );
  });

  it("words an unverified update with the reason", () => {
    mount({
      kind: "update",
      code: "vuln_unverified",
      name: "web_app",
      refusedImages: [refusedImage({ reasonCode: "db_missing" })],
    });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Update stopped: couldn't check for vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan couldn't scan the new image: the vulnerability database is not on the host yet. web_app is still running the version it had.",
    );
  });

  it("words an unverified deploy of one image, and of two", () => {
    mount({
      code: "vuln_unverified",
      refusedImages: [refusedImage({ image: "redis:7", reasonCode: "db_missing" })],
    });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Deploy stopped: couldn't check for vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan couldn't scan redis:7: the vulnerability database is not on the host yet. Blocking is on, so nothing was changed.",
    );
    cleanup();
    mount({
      code: "vuln_unverified",
      refusedImages: [
        refusedImage({ reasonCode: "db_missing" }),
        refusedImage({ image: "redis:7" }),
      ],
    });
    expect(screen.getByRole("alert").textContent).toContain(
      "TierPlan couldn't scan 2 images. Blocking is on, so nothing was changed.",
    );
  });

  it("words a reason that is a whole sentence as a clause after the colon", () => {
    mount({
      kind: "update",
      code: "vuln_unverified",
      name: "web_app",
      refusedImages: [refusedImage({ reasonCode: "gate_timeout" })],
    });
    expect(screen.getByRole("alert").textContent).toContain(
      "TierPlan couldn't scan the new image: the scan didn't finish within 15 minutes. web_app is still running the version it had.",
    );
    cleanup();
    mount({
      code: "vuln_unverified",
      refusedImages: [
        refusedImage({
          image: "redis:7",
          platform: "linux/arm64",
          reasonCode: "no_capable_holder",
        }),
      ],
    });
    expect(screen.getByRole("alert").textContent).toContain(
      "TierPlan couldn't scan redis:7: no agent that can scan linux/arm64 was available. Blocking is on, so nothing was changed.",
    );
  });

  it("has words for a scan that ended with no result", () => {
    mount({
      code: "vuln_unverified",
      refusedImages: [refusedImage({ image: "redis:7", reasonCode: "no_result" })],
    });
    const text = screen.getByRole("alert").textContent ?? "";
    expect(text).toContain("the scan ended without a result TierPlan could read");
    expect(text).not.toContain("the scanner gave no reason");
  });

  it("never draws the scanner's own text for a code it has no words for", () => {
    mount({
      code: "vuln_unverified",
      refusedImages: [refusedImage({ reasonCode: "<img src=x onerror=alert(1)>" })],
    });
    expect(screen.getByRole("alert").textContent).toContain("the scanner gave no reason");
    expect(document.querySelector("img")).toBeNull();
  });

  it("words a refused service edit, with the apply button", async () => {
    const onOverride = vi.fn();
    mount({ kind: "edit", name: "web", onOverride });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Change blocked by vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan stopped before changing web. It is still running the version it had.",
    );
    fireEvent.click(await screen.findByRole("button", { name: "Override and apply\u2026" }));
    expect(onOverride).toHaveBeenCalledTimes(1);
  });

  it("words an unverified service edit with the reason", () => {
    mount({
      kind: "edit",
      code: "vuln_unverified",
      name: "web",
      refusedImages: [refusedImage({ reasonCode: "db_missing" })],
    });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Change stopped: couldn't check for vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan couldn't scan the new image: the vulnerability database is not on the host yet. web is still running the version it had.",
    );
  });

  it("offers an edit override under the same conditions as for a deploy", async () => {
    mount({ kind: "edit", automatic: true });
    expect(screen.getByText(/This ran on its own/)).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
    cleanup();
    mount({ kind: "edit", overridable: false });
    await screen.findByRole("alert");
    expect(screen.queryByRole("button")).toBeNull();
    cleanup();
    mount({ kind: "create", overrideAllowed: false });
    expect(await screen.findByText(/Overrides are turned off in Production/)).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("words a refused service create, with the create button", async () => {
    const onOverride = vi.fn();
    mount({
      kind: "create",
      name: "chat",
      refusedImages: [refusedImage({ image: "chat:1" })],
      onOverride,
    });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Create blocked by vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan stopped before creating chat. chat:1 has findings at or above Critical (9.0).",
    );
    fireEvent.click(await screen.findByRole("button", { name: "Override and create\u2026" }));
    expect(onOverride).toHaveBeenCalledTimes(1);
  });

  it("words an unverified service create with the image and the reason", () => {
    mount({
      kind: "create",
      code: "vuln_unverified",
      name: "chat",
      refusedImages: [refusedImage({ image: "chat:1", reasonCode: "db_missing" })],
    });
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain("Create stopped: couldn't check for vulnerabilities");
    expect(alert.textContent).toContain(
      "TierPlan couldn't scan chat:1: the vulnerability database is not on the host yet. Blocking is on, so chat was not created.",
    );
  });

  it("draws nothing when blocking was off", () => {
    mount({ blocking: false });
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
