// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Toaster } from "@/components/ui/sonner";
import { Switch } from "@/components/ui/switch";
import { TooltipProvider } from "@/components/ui/tooltip";
import "@/i18n";

afterEach(cleanup);

function renderIt(reason: string | undefined, onClick = vi.fn()) {
  render(
    <TooltipProvider>
      <NeedsTooltip reason={reason}>
        <Button type="button" onClick={onClick}>
          Delete user
        </Button>
      </NeedsTooltip>
      <Toaster />
    </TooltipProvider>,
  );
  return onClick;
}

describe("NeedsTooltip", () => {
  it("marks the control aria-disabled, not disabled, and keeps it in the tab order", () => {
    renderIt("Needs Admin");
    const button = screen.getByRole("button", { name: "Delete user" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    expect(button.getAttribute("tabindex")).not.toBe("-1");
    button.focus();
    expect(document.activeElement).toBe(button);
  });

  it("links the reason to the control with aria-describedby", () => {
    renderIt("Needs Admin");
    const button = screen.getByRole("button", { name: "Delete user" });
    const id = button.getAttribute("aria-describedby") ?? "";
    expect(id).not.toBe("");
    expect(document.getElementById(id)?.textContent).toBe("Needs Admin");
  });

  it("shows the reason in a tooltip on keyboard focus and on hover", async () => {
    renderIt("Needs Admin");
    const button = screen.getByRole("button", { name: "Delete user" });
    fireEvent.focus(button);
    expect((await screen.findAllByText("Needs Admin")).length).toBeGreaterThan(0);
    expect(await screen.findByRole("tooltip")).toBeTruthy();
    fireEvent.blur(button);
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    fireEvent.pointerMove(button);
    expect(await screen.findByRole("tooltip")).toBeTruthy();
  });

  it("ignores a click and shows the reason as a toast instead", async () => {
    const onClick = renderIt("Only an instance admin can do this");
    fireEvent.click(screen.getByRole("button", { name: "Delete user" }));
    expect(onClick).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(
        screen
          .getAllByText("Only an instance admin can do this")
          .some((el) => el.getAttribute("role") === "status"),
      ).toBe(true),
    );
  });

  it("also ignores the keyboard, which a button turns into a click", () => {
    const onClick = renderIt("Needs Admin");
    const button = screen.getByRole("button", { name: "Delete user" });
    button.focus();
    fireEvent.keyDown(button, { key: "Enter" });
    fireEvent.click(button);
    expect(onClick).not.toHaveBeenCalled();
  });

  it("leaves the control alone when nothing is needed", () => {
    const onClick = renderIt(undefined);
    const button = screen.getByRole("button", { name: "Delete user" });
    expect(button.getAttribute("aria-disabled")).toBeNull();
    expect(button.getAttribute("aria-describedby")).toBeNull();
    fireEvent.click(button);
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  // G-35-6: the trigger's own data-state ("closed", "delayed-open") must not replace the control's
  // checked state, or every held switch loses its track and a held checkbox reads unchecked.
  it("keeps a held switch's and a held checkbox's own checked state", () => {
    render(
      <TooltipProvider>
        <NeedsTooltip reason="Turn on scanning first.">
          <Switch checked={false} aria-label="Block" />
        </NeedsTooltip>
        <NeedsTooltip reason="Needs Admin">
          <Switch checked aria-label="Override" />
        </NeedsTooltip>
        <NeedsTooltip reason="Needs Admin">
          <Checkbox checked aria-label="Prune" />
        </NeedsTooltip>
      </TooltipProvider>,
    );
    expect(screen.getByRole("switch", { name: "Block" }).getAttribute("data-state")).toBe(
      "unchecked",
    );
    expect(screen.getByRole("switch", { name: "Override" }).getAttribute("data-state")).toBe(
      "checked",
    );
    expect(screen.getByRole("checkbox", { name: "Prune" }).getAttribute("data-state")).toBe(
      "checked",
    );
  });
});
