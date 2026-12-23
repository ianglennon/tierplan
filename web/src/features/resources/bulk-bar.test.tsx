// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ComponentProps } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { BulkBar } from "@/features/resources/bulk-bar";
import "@/i18n";

afterEach(cleanup);

const mount = (selectAll?: ComponentProps<typeof BulkBar>["selectAll"]) =>
  render(
    <BulkBar
      count={2}
      actions={[{ id: "remove", label: "Remove…", onClick: () => {} }]}
      onClear={() => {}}
      selectAll={selectAll}
    />,
  );

const buttons = () => screen.getAllByRole("button").map((b) => b.textContent);

describe("BulkBar's Select all", () => {
  it.each([
    [1203, "Select all 1,203"],
    [5, "Select all 5"],
  ])("offers %i as '%s'", (count, name) => {
    const onSelect = vi.fn();
    mount({ count, onSelect });
    const button = screen.getByRole("button", { name });
    expect(button.getAttribute("aria-disabled")).toBeNull();
    expect(button.querySelector('[data-slot="spinner"]')).toBeNull();
    fireEvent.click(button);
    expect(onSelect).toHaveBeenCalledTimes(1);
  });

  it("says it is reading the rows while pending, and ignores a press", () => {
    const onSelect = vi.fn();
    mount({ count: 1203, onSelect, pending: true });
    const button = screen.getByRole("button", { name: "Selecting…" });
    expect(button.querySelector('[data-slot="spinner"]')).not.toBeNull();
    // Unavailable but still in the tab order: aria-disabled and never disabled.
    expect(button.getAttribute("aria-disabled")).toBe("true");
    expect(button.hasAttribute("disabled")).toBe(false);
    expect(button.getAttribute("tabindex")).not.toBe("-1");
    fireEvent.click(button);
    expect(onSelect).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: /^Select all/ })).toBeNull();
  });

  it("is not there without selectAll", () => {
    mount();
    expect(buttons()).toEqual(["Remove…", "Clear selection"]);
    expect(screen.getByRole("status").textContent).toBe("2 selected");
  });
});
