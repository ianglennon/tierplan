// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import "@/i18n";

afterEach(() => cleanup());

describe("ServiceAccountBadge", () => {
  it("renders the text, hides the icon from assistive technology and never shrinks", () => {
    const { container } = render(<ServiceAccountBadge />);
    const root = screen.getByText("Service account");
    expect(root.className).toContain("shrink-0");
    const svg = container.querySelector("svg");
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute("aria-hidden")).toBe("true");
  });
});
