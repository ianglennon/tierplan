// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import type { TokenInfo } from "@/api/tokens";
import { TooltipProvider } from "@/components/ui/tooltip";
import { TokensTable } from "@/features/account/tokens-table";
import "@/i18n";
import { formatClock } from "@/lib/format";

const token = (over: Partial<TokenInfo> = {}): TokenInfo => ({
  id: "t".repeat(32),
  name: "Homepage",
  hint: "tpu_…k2JK",
  mode: "read",
  envScope: "all",
  createdAt: new Date().toISOString(),
  expiresAt: "2030-01-01T00:00:00Z",
  expired: false,
  ...over,
});

// jsdom has no layout, so every element measures 0 by 0. Overflow is faked by name: an element
// whose text is in `clipped` is wider than its box.
function fakeLayout(clipped: string[]) {
  const proto = HTMLElement.prototype;
  const widths = (el: HTMLElement) =>
    clipped.includes(el.textContent ?? "") ? [200, 100] : [0, 0];
  Object.defineProperty(proto, "scrollWidth", {
    configurable: true,
    get(this: HTMLElement) {
      return widths(this)[0];
    },
  });
  Object.defineProperty(proto, "clientWidth", {
    configurable: true,
    get(this: HTMLElement) {
      return widths(this)[1];
    },
  });
}

afterEach(() => {
  cleanup();
  delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollWidth;
  delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientWidth;
});

function renderTable(tokens: TokenInfo[]) {
  return render(
    <TooltipProvider>
      <TokensTable tokens={tokens} renderAction={() => null} />
    </TooltipProvider>,
  );
}

describe("TokensTable Phase 41 cells", () => {
  // The tracer: a narrowed read-and-write token in a rotation overlap shows its badge, its
  // environments in the server's order and the end of the old secret.
  it("shows a narrowed read-and-write token in an overlap", () => {
    const until = new Date(Date.now() + 60 * 60 * 1000).toISOString();
    renderTable([
      token({
        mode: "write",
        envScope: "listed",
        envs: [
          { id: "e1", name: "Production", reachable: true },
          { id: "e2", name: "Staging", reachable: true },
        ],
        previousUntil: until,
      }),
    ]);
    expect(screen.getByText("Read and write")).toBeTruthy();
    const names = screen.getAllByText(/^(Production|Staging)$/).map((n) => n.textContent);
    expect(names).toEqual(["Production", "Staging"]);
    expect(screen.getByText(`Old secret works until ${formatClock(until)}`)).toBeTruthy();
  });
});

describe("TokensTable focus stops (WR-06)", () => {
  it("makes neither the name nor the expiry a tab stop while they fit", () => {
    renderTable([token()]);
    expect(screen.getByText("Homepage").getAttribute("tabindex")).toBeNull();
    const time = document.querySelector('time[datetime="2030-01-01T00:00:00Z"]');
    expect(time).not.toBeNull();
    expect(time?.getAttribute("tabindex")).toBeNull();
  });

  it("makes a clipped name, and only that one, a tab stop", () => {
    fakeLayout(["A very long token name"]);
    renderTable([
      token({ id: "a".repeat(32), name: "A very long token name" }),
      token({ id: "b".repeat(32), name: "Short" }),
    ]);
    expect(screen.getByText("A very long token name").getAttribute("tabindex")).toBe("0");
    expect(screen.getByText("Short").getAttribute("tabindex")).toBeNull();
  });
});
