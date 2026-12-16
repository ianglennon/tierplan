// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { TokenInfo } from "@/api/tokens";
import { Toaster } from "@/components/ui/sonner";
import { TokenCreatedPanel } from "@/features/account/token-created-panel";
import { formatClock } from "@/lib/format";
import "@/i18n";

// An obviously fake 53-character secret: tpu_ and 49 more characters.
const SECRET = `tpu_${"FAKETOKEN".repeat(6).slice(0, 49)}`;
const UNTIL = new Date(2026, 11, 15, 11, 0, 0).toISOString();

function token(over: Partial<TokenInfo> = {}): TokenInfo {
  return {
    id: "t".repeat(32),
    name: "Homepage",
    hint: "tpu_…FAKE",
    mode: "read",
    envScope: "all",
    createdAt: new Date(2026, 11, 15, 10, 0, 0).toISOString(),
    expired: false,
    ...over,
  };
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

// row is the dd that follows the dt with this text.
function row(label: string): HTMLElement {
  const dt = screen.getByText(label, { selector: "dt" });
  return dt.nextElementSibling as HTMLElement;
}

describe("kind created", () => {
  it("keeps the Phase 40 text and adds the Access and Environments rows", () => {
    render(
      <TokenCreatedPanel
        token={token({ mode: "write", envScope: "all" })}
        secret={SECRET}
        onDone={() => {}}
      />,
    );
    expect(screen.getByText("You won't see this token again")).toBeTruthy();
    expect(
      screen.getByText(
        "TierPlan keeps only a hash of it. If you lose it, revoke it and create a new one.",
      ),
    ).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy the API token" })).toBeTruthy();
    expect(row("Name").textContent).toBe("Homepage");
    expect(row("Access").textContent).toBe("Read and write");
    expect(row("Environments").textContent).toBe("All");
    expect(screen.queryByText("Old secret", { selector: "dt" })).toBeNull();
  });
});

describe("kind rotated", () => {
  it("shows the rotate copy and the old secret's end time", () => {
    render(
      <TokenCreatedPanel
        kind="rotated"
        token={token()}
        secret={SECRET}
        previousUntil={UNTIL}
        onDone={() => {}}
      />,
    );
    expect(screen.getByText("You won't see this secret again")).toBeTruthy();
    expect(
      screen.getByText("TierPlan keeps only a hash of it. If you lose it, rotate the token again."),
    ).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy the new API token" })).toBeTruthy();
    expect(screen.getByText(SECRET)).toBeTruthy();
    expect(row("Old secret").textContent).toBe(`Works until ${formatClock(UNTIL)}.`);
  });

  it("says Stopped when the old secret ended at once", () => {
    render(<TokenCreatedPanel kind="rotated" token={token()} secret={SECRET} onDone={() => {}} />);
    expect(row("Old secret").textContent).toBe("Stopped.");
  });

  it("calls onDone from Done", () => {
    const onDone = vi.fn();
    render(<TokenCreatedPanel kind="rotated" token={token()} secret={SECRET} onDone={onDone} />);
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(onDone).toHaveBeenCalledTimes(1);
  });
});

describe("the Environments row (UC-41-28)", () => {
  it("joins the names with a comma and wraps and breaks long words", () => {
    const long = "x".repeat(64);
    render(
      <TokenCreatedPanel
        token={token({
          envScope: "listed",
          envs: [
            { id: "a", name: "Alpha", reachable: true },
            { id: "b", name: long, reachable: false },
          ],
        })}
        secret={SECRET}
        onDone={() => {}}
      />,
    );
    const dd = row("Environments");
    expect(dd.textContent).toBe(`Alpha, ${long}`);
    expect(dd.className).toContain("min-w-0");
    expect(dd.className).toContain("break-words");
  });

  it("says No environments left for a chosen set that was all deleted", () => {
    render(
      <TokenCreatedPanel
        token={token({ envScope: "listed", envs: [] })}
        secret={SECRET}
        onDone={() => {}}
      />,
    );
    expect(row("Environments").textContent).toBe("No environments left");
  });
});

describe("the clipboard (UC-41-27)", () => {
  it("selects the text and toasts env.copy.failed when the copy fails, and logs nothing", async () => {
    const spies = (["log", "error", "warn", "info", "debug"] as const).map((m) =>
      vi.spyOn(console, m).mockImplementation(() => {}),
    );
    vi.stubGlobal("navigator", {
      ...navigator,
      clipboard: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
    });
    render(
      <>
        <TokenCreatedPanel kind="rotated" token={token()} secret={SECRET} onDone={() => {}} />
        <Toaster />
      </>,
    );
    const panel = document.body;
    fireEvent.click(within(panel).getByRole("button", { name: "Copy the new API token" }));

    expect(
      await screen.findByText("Copy failed. Select the text and copy it manually."),
    ).toBeTruthy();
    await waitFor(() => expect(window.getSelection()?.toString()).toBe(SECRET));
    for (const spy of spies) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(SECRET);
      }
    }
  });
});
