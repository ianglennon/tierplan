// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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

function renderTable(
  tokens: TokenInfo[],
  props: { apiTokensEnabled?: boolean; writesEnabled?: boolean } = {},
) {
  return render(
    <TooltipProvider>
      <TokensTable tokens={tokens} renderAction={() => null} {...props} />
    </TooltipProvider>,
  );
}

const env = (name: string, reachable = true) => ({ id: `env-${name}`, name, reachable });
const MARKER = "Acts as read-only while write tokens are off";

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

describe("TokensTable mode, markers and environments", () => {
  it("says the mode in words on every row (UC-41-04)", () => {
    renderTable([
      token({ id: "a".repeat(32), name: "Reader", mode: "read" }),
      token({ id: "b".repeat(32), name: "Writer", mode: "write" }),
    ]);
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows[0]?.textContent).toContain("Read-only");
    expect(rows[0]?.textContent).not.toContain("Read and write");
    expect(rows[1]?.textContent).toContain("Read and write");
    expect(rows[1]?.textContent).not.toContain("Read-only");
  });

  it("shows the writes-off marker only for a write token while API tokens are on and writes are off (UC-41-05)", () => {
    const tokens = [
      token({ id: "a".repeat(32), name: "Reader", mode: "read" }),
      token({ id: "b".repeat(32), name: "Writer", mode: "write" }),
    ];
    renderTable(tokens, { apiTokensEnabled: true, writesEnabled: false });
    // One marker, on the write row, with the id the Rotate button points at.
    const markers = screen.getAllByText(MARKER);
    expect(markers).toHaveLength(1);
    expect(markers[0]?.id).toBe(`token-${"b".repeat(32)}-writes-off`);
    expect(markers[0]?.closest("tr")?.textContent).toContain("Writer");
    cleanup();

    renderTable(tokens, { apiTokensEnabled: true, writesEnabled: true });
    expect(screen.queryByText(MARKER)).toBeNull();
    cleanup();

    // The list never shows the marker while API tokens are off.
    renderTable(tokens, { apiTokensEnabled: false, writesEnabled: false });
    expect(screen.queryByText(MARKER)).toBeNull();
  });

  it("shows All for a token that reaches every environment", () => {
    renderTable([token()]);
    expect(screen.getByText("All")).toBeTruthy();
    expect(screen.queryByText("No access now")).toBeNull();
  });

  it("shows No access now after the name of an environment the owner cannot reach (UC-41-05)", () => {
    renderTable([
      token({
        envScope: "listed",
        envs: [env("Production"), env("Retired", false)],
      }),
    ]);
    const retired = screen.getByText("Retired");
    expect(retired.parentElement?.textContent).toBe("RetiredNo access now");
    expect(screen.getByText("Production").parentElement?.textContent).toBe("Production");
    expect(screen.getAllByText("No access now")).toHaveLength(1);
  });

  it("shows three names and a focusable +2 more whose tooltip lists the rest with their markers (UC-41-06)", async () => {
    renderTable([
      token({
        envScope: "listed",
        envs: [env("A"), env("B"), env("C"), env("D"), env("E", false)],
      }),
    ]);
    for (const shown of ["A", "B", "C"]) expect(screen.getByText(shown)).toBeTruthy();
    expect(screen.queryByText("D")).toBeNull();
    expect(screen.queryByText("E")).toBeNull();

    const more = screen.getByText("+2 more");
    expect(more.getAttribute("tabindex")).toBe("0");
    await act(async () => {
      fireEvent.focus(more);
    });
    const listed = screen.getAllByRole("listitem").map((li) => li.textContent);
    expect(listed).toEqual(["D", "ENo access now"]);
  });

  it("shows exactly three names and no more line for three environments", () => {
    renderTable([token({ envScope: "listed", envs: [env("A"), env("B"), env("C")] })]);
    expect(screen.getByText("C")).toBeTruthy();
    expect(screen.queryByText(/more$/)).toBeNull();
  });

  it("shows No environments left with its hint, and every other cell as usual (UC-41-01)", () => {
    renderTable([
      token({
        envScope: "listed",
        envs: [],
        lastUsedAt: "2026-12-14T10:00:00Z",
        lastUsedIp: "203.0.113.5",
      }),
    ]);
    expect(screen.getByText("No environments left")).toBeTruthy();
    expect(screen.getByText("It can't see anything. Revoke it if you don't need it.")).toBeTruthy();
    const row = screen.getAllByRole("row")[1] as HTMLElement;
    expect(row.textContent).toContain("Homepage");
    expect(row.textContent).toContain("Read-only");
    expect(row.textContent).toContain("203.0.113.5");
    expect(row.className).not.toContain("text-muted-foreground");
  });
});

describe("TokensTable overlap line (D-11)", () => {
  const END = "2026-12-16T12:00:00Z";
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it("shows the line one second before the end and drops it by the next tick after it", () => {
    vi.setSystemTime(new Date(Date.parse(END) - 1000));
    renderTable([token({ previousUntil: END })]);
    const line = `Old secret works until ${formatClock(END)}`;
    expect(screen.getByText(line)).toBeTruthy();

    act(() => {
      vi.advanceTimersByTime(30_000);
    });
    expect(screen.queryByText(line)).toBeNull();
    // The rest of the Name cell is still there.
    expect(screen.getByText("Homepage")).toBeTruthy();
    expect(screen.getByText("tpu_…k2JK")).toBeTruthy();
  });

  it("shows no line for a token without a previous secret", () => {
    vi.setSystemTime(new Date(Date.parse(END) - 1000));
    renderTable([token()]);
    expect(screen.queryByText(/Old secret works until/)).toBeNull();
  });

  it("puts the absolute time in the tooltip of the line", async () => {
    vi.setSystemTime(new Date(Date.parse(END) - 1000));
    renderTable([token({ previousUntil: END })]);
    await act(async () => {
      fireEvent.focus(screen.getByText(`Old secret works until ${formatClock(END)}`));
    });
    const tip = screen.getAllByText(/2026/);
    expect(tip.some((n) => /\d{2}:\d{2}:\d{2}/.test(n.textContent ?? ""))).toBe(true);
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
