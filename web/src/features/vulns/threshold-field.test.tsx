// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { afterEach, describe, expect, it } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import { ThresholdField } from "@/features/vulns/threshold-field";
import "@/i18n";

// The shared threshold control (plan 34-21, D-11): a band select and, for Custom, a score of one's own.

afterEach(cleanup);

function Harness({
  initial,
  locked,
  error,
}: {
  initial: number | null;
  locked?: string;
  error?: string;
}) {
  const [value, setValue] = useState<number | null>(initial);
  return (
    <TooltipProvider>
      <ThresholdField
        id="t"
        label="Notify at"
        value={value}
        onChange={setValue}
        locked={locked}
        error={error}
        describedBy="helper"
      />
      <span data-testid="value">{value === null ? "invalid" : String(value)}</span>
    </TooltipProvider>
  );
}

const score = () => screen.queryByLabelText("Score") as HTMLInputElement | null;

describe("ThresholdField", () => {
  it("shows a value on a band floor as that band with no score input", () => {
    render(<Harness initial={7.0} />);
    expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain(
      "High (7.0 and above)",
    );
    expect(score()).toBeNull();
  });

  it("shows a value off every floor as Custom with the score in the input", () => {
    render(<Harness initial={5.5} />);
    expect(screen.getByRole("combobox", { name: "Notify at" }).textContent).toContain("Custom…");
    expect(score()?.value).toBe("5.5");
  });

  it("sets the band's floor when a band is chosen", async () => {
    render(<Harness initial={5.5} />);
    fireEvent.keyDown(screen.getByRole("combobox", { name: "Notify at" }), { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "Medium (4.0 and above)" }));
    expect(screen.getByTestId("value").textContent).toBe("4");
    expect(score()).toBeNull();
  });

  it("opens a score input when Custom is chosen and takes a typed value", async () => {
    render(<Harness initial={9} />);
    fireEvent.keyDown(screen.getByRole("combobox", { name: "Notify at" }), { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "Custom…" }));
    expect(score()?.value).toBe("9.0");
    fireEvent.change(score() as HTMLInputElement, { target: { value: "5.5" } });
    expect(screen.getByTestId("value").textContent).toBe("5.5");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it.each(["10.1", "7.05", "0", "", "abc"])("refuses %j with the field error", (typed) => {
    render(<Harness initial={5.5} />);
    fireEvent.change(score() as HTMLInputElement, { target: { value: typed } });
    const input = score() as HTMLInputElement;
    expect(screen.getByRole("alert").textContent).toBe(
      "Enter a score from 0.1 to 10.0 with one decimal.",
    );
    expect(input.getAttribute("aria-invalid")).toBe("true");
    const describing = (input.getAttribute("aria-describedby") ?? "").split(" ");
    expect(describing).toContain(screen.getByRole("alert").id);
    expect(describing).toContain("helper");
    expect(screen.getByTestId("value").textContent).toBe("invalid");
  });

  it("draws the refusal the card passes", () => {
    render(<Harness initial={5.5} error="The notify threshold must be from 0.1 to 10.0" />);
    expect(screen.getByRole("alert").textContent).toContain("notify threshold");
    expect(score()?.getAttribute("aria-invalid")).toBe("true");
  });

  it("keeps the value when it is read only", () => {
    render(<Harness initial={5.5} locked="Only an instance admin can do this" />);
    fireEvent.change(score() as HTMLInputElement, { target: { value: "6.5" } });
    expect(screen.getByTestId("value").textContent).toBe("5.5");
  });
});
