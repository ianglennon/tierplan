// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import "@/i18n";
import { ActorName } from "./actor-name";

afterEach(() => cleanup());

function mount(props: { service?: boolean; deleted: boolean; bare?: boolean }) {
  return render(
    <TooltipProvider>
      <ActorName name="deploy-bot" {...props} />
    </TooltipProvider>,
  );
}

describe("ActorName", () => {
  it("shows a plain name with no badge and no deletion note", () => {
    mount({ deleted: false });
    expect(screen.getByText("deploy-bot")).toBeTruthy();
    expect(screen.queryByText("Service account")).toBeNull();
    expect(screen.queryByText("(deleted)")).toBeNull();
  });

  it("marks a service account with the badge after the name", () => {
    const { container } = mount({ deleted: false, service: true });
    const name = screen.getByText("deploy-bot");
    const badge = screen.getByText("Service account");
    expect(name.compareDocumentPosition(badge) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(badge.className).toContain("shrink-0");
    expect(container.textContent).not.toContain("(deleted)");
  });

  it("marks a deleted human with (deleted) and no badge", () => {
    mount({ deleted: true });
    expect(screen.getByText("(deleted)")).toBeTruthy();
    expect(screen.queryByText("Service account")).toBeNull();
  });

  it("reads the name, the badge, then (deleted) when both apply", () => {
    mount({ deleted: true, service: true });
    const name = screen.getByText("deploy-bot");
    const badge = screen.getByText("Service account");
    const gone = screen.getByText("(deleted)");
    expect(name.compareDocumentPosition(badge) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(badge.compareDocumentPosition(gone) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(gone.className).toContain("shrink-0");
  });

  it("shows the badge for a bare name inside a button", () => {
    mount({ deleted: false, service: true, bare: true });
    expect(screen.getByText("deploy-bot").className).toContain("truncate");
    expect(screen.getByText("Service account")).toBeTruthy();
  });
});
