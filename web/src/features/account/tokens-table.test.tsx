// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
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

// A table with the Rotate and Revoke actions, as the dialog renders it.
function renderActions(
  tokens: TokenInfo[] | undefined,
  props: {
    apiTokensEnabled?: boolean;
    writesEnabled?: boolean;
    busy?: boolean;
    loading?: boolean;
    onRotate?: (token: TokenInfo) => void;
  } = {},
) {
  return render(
    <TooltipProvider>
      <TokensTable
        {...(tokens ? { tokens } : {})}
        onRotate={props.onRotate ?? (() => {})}
        renderAction={(t) => (
          <button type="button" aria-label={`Revoke, ${t.name}`}>
            Revoke
          </button>
        )}
        {...props}
      />
    </TooltipProvider>,
  );
}

const rotateButton = (name: string) =>
  screen.getByRole("button", { name: `Rotate, ${name}` }) as HTMLButtonElement;
const revokeButton = (name: string) =>
  screen.getByRole("button", { name: `Revoke, ${name}` }) as HTMLButtonElement;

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

describe("TokensTable Rotate and Revoke actions (D-16, D-17)", () => {
  it("puts Rotate before Revoke in a right-aligned group under a w-40 header", () => {
    const onRotate = vi.fn();
    renderActions([token({ name: "ci" })], { onRotate });
    const row = screen.getAllByRole("row")[1] as HTMLElement;
    const buttons = within(row).getAllByRole("button");
    expect(buttons.map((b) => b.getAttribute("aria-label"))).toEqual(["Rotate, ci", "Revoke, ci"]);
    expect(buttons[0]?.textContent).toBe("Rotate");
    expect(buttons[0]?.className).toContain("max-md:h-11");
    expect(buttons[0]?.parentElement?.className).toContain("gap-2");
    expect(buttons[0]?.parentElement?.className).toContain("justify-end");
    expect(screen.getByRole("columnheader", { name: "Actions" }).className).toContain("w-40");

    fireEvent.click(rotateButton("ci"));
    expect(onRotate).toHaveBeenCalledWith(expect.objectContaining({ name: "ci" }));
  });

  it("disables every Rotate while API tokens are off and leaves Revoke enabled", () => {
    renderActions(
      [
        token({ id: "a".repeat(32), name: "Reader" }),
        token({ id: "b".repeat(32), name: "Writer", mode: "write" }),
      ],
      { apiTokensEnabled: false, writesEnabled: false },
    );
    expect(rotateButton("Reader").disabled).toBe(true);
    expect(rotateButton("Writer").disabled).toBe(true);
    expect(revokeButton("Reader").disabled).toBe(false);
    expect(revokeButton("Writer").disabled).toBe(false);
    // The marker is not shown while API tokens are off, so there is nothing to point at.
    expect(rotateButton("Writer").getAttribute("aria-describedby")).toBeNull();
  });

  it("disables a write token's Rotate while writes are off, pointing at its marker, and leaves a read token's enabled", () => {
    renderActions(
      [
        token({ id: "a".repeat(32), name: "Reader" }),
        token({ id: "b".repeat(32), name: "Writer", mode: "write" }),
      ],
      { writesEnabled: false },
    );
    const writer = rotateButton("Writer");
    expect(writer.disabled).toBe(true);
    const marker = document.getElementById(writer.getAttribute("aria-describedby") ?? "");
    expect(marker?.textContent).toBe(MARKER);
    expect(rotateButton("Reader").disabled).toBe(false);
    expect(rotateButton("Reader").getAttribute("aria-describedby")).toBeNull();
    expect(revokeButton("Writer").disabled).toBe(false);
  });

  it("keeps Rotate enabled for a write token while writes are on", () => {
    renderActions([token({ name: "Writer", mode: "write" })]);
    expect(rotateButton("Writer").disabled).toBe(false);
    expect(rotateButton("Writer").getAttribute("aria-describedby")).toBeNull();
  });

  it("keeps Rotate enabled for an expired token (D-10)", () => {
    renderActions([token({ name: "Lapsed", expired: true, expiresAt: "2026-01-01T00:00:00Z" })]);
    expect(rotateButton("Lapsed").disabled).toBe(false);
  });

  it("disables Rotate while another request runs, and leaves Revoke to its own rule", () => {
    renderActions([token({ name: "ci" })], { busy: true });
    expect(rotateButton("ci").disabled).toBe(true);
  });

  it("shows no Rotate or Revoke on the skeleton rows while the tokens load (UC-41-02)", () => {
    renderActions(undefined, { loading: true });
    expect(screen.queryByRole("button", { name: /^Rotate/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /^Revoke/ })).toBeNull();
  });
});

describe("TokensTable revoked rows (D-10)", () => {
  const REVOKED_AT = "2026-12-16T11:00:00Z";
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-16T12:00:00Z"));
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  function renderRevoked(
    revoked: Partial<TokenInfo>,
    extra: { onRotate?: (token: TokenInfo) => void; rotateRef?: TokensTableRef } = {},
  ) {
    const ui = () => (
      <TooltipProvider>
        <TokensTable
          tokens={[
            token({ id: "a".repeat(32), name: "Live one" }),
            token({ id: "b".repeat(32), name: "Gone one", ...revoked }),
          ]}
          onRotate={extra.onRotate ?? (() => {})}
          {...(extra.rotateRef ? { rotateRef: extra.rotateRef } : {})}
          renderAction={(t) => (
            <button type="button" aria-label={`Revoke, ${t.name}`}>
              Revoke
            </button>
          )}
        />
      </TooltipProvider>
    );
    const view = render(ui());
    return { ...view, rerenderSame: () => view.rerender(ui()) };
  }

  type TokensTableRef = (id: string, button: HTMLButtonElement | null) => void;

  it("names the revoker and the time, mutes the row, and offers nothing to do (tracer)", () => {
    renderRevoked({ revokedAt: REVOKED_AT, revokedBy: "ada" });
    const rows = screen.getAllByRole("row").slice(1);
    const live = rows[0] as HTMLElement;
    const gone = rows[1] as HTMLElement;

    expect(within(gone).getByText("Revoked by ada, 1 h ago")).toBeTruthy();
    expect(gone.className).toContain("text-muted-foreground");
    // The Name cell takes the padding of a cell with three lines.
    expect(within(gone).getByText("Gone one").closest("td")?.className).toContain("py-2");
    // No action of any kind in the row.
    expect(within(gone).queryAllByRole("button")).toHaveLength(0);

    // The live row keeps both.
    expect(
      within(live)
        .getAllByRole("button")
        .map((b) => b.getAttribute("aria-label")),
    ).toEqual(["Rotate, Live one", "Revoke, Live one"]);
    expect(live.className).not.toContain("text-muted-foreground");
    expect(within(live).queryByText(/Revoked by/)).toBeNull();
  });

  it("reads Revoked by an admin when the revoker is not known (UC-44-21)", () => {
    renderRevoked({ revokedAt: REVOKED_AT });
    expect(screen.getByText("Revoked by an admin, 1 h ago")).toBeTruthy();
    cleanup();
    renderRevoked({ revokedAt: REVOKED_AT, revokedBy: "" });
    expect(screen.getByText("Revoked by an admin, 1 h ago")).toBeTruthy();
  });

  it("leaves the time out when it cannot be read (UC-44-21)", () => {
    renderRevoked({ revokedAt: "not a time", revokedBy: "ada" });
    expect(screen.getByText("Revoked by ada")).toBeTruthy();
    cleanup();
    renderRevoked({ revokedAt: "not a time" });
    expect(screen.getByText("Revoked by an admin")).toBeTruthy();
  });

  it("puts the absolute time in the tooltip of the line", async () => {
    renderRevoked({ revokedAt: REVOKED_AT, revokedBy: "ada" });
    const line = screen.getByText("Revoked by ada, 1 h ago");
    expect(line.getAttribute("tabindex")).toBe("0");
    await act(async () => {
      fireEvent.focus(line);
    });
    const tip = screen.getAllByText(/2026/);
    expect(tip.some((n) => /\d{2}:\d{2}:\d{2}/.test(n.textContent ?? ""))).toBe(true);
  });

  it("shows no Expired badge on a revoked row whose expiry has passed", () => {
    renderRevoked({
      revokedAt: REVOKED_AT,
      revokedBy: "ada",
      expired: true,
      expiresAt: "2026-01-01T00:00:00Z",
    });
    expect(screen.queryByText("Expired")).toBeNull();
    cleanup();
    // A live expired row keeps its badge.
    renderTable([token({ expired: true, expiresAt: "2026-01-01T00:00:00Z" })]);
    expect(screen.getByText("Expired")).toBeTruthy();
  });

  it("registers no Rotate button for a revoked row and never calls onRotate for it", () => {
    const onRotate = vi.fn();
    // React clears and sets a ref again on every render, so the test keeps what is registered
    // now, as the dialog does, and does not count the calls.
    const registered = new Map<string, HTMLButtonElement>();
    const rotateRef = vi.fn((id: string, button: HTMLButtonElement | null) => {
      if (button) registered.set(id, button);
      else registered.delete(id);
    });
    const { rerenderSame } = renderRevoked(
      { revokedAt: REVOKED_AT, revokedBy: "ada" },
      { onRotate, rotateRef },
    );
    expect([...registered.keys()]).toEqual(["a".repeat(32)]);
    rerenderSame();
    expect([...registered.keys()]).toEqual(["a".repeat(32)]);
    expect(rotateRef.mock.calls.some(([id]) => id !== "a".repeat(32))).toBe(false);
    expect(onRotate).not.toHaveBeenCalled();
  });

  it("renders a revoker or token name that holds a tag as text (T-44-15)", () => {
    renderRevoked({
      name: "<img src=x onerror=alert(1)>",
      revokedAt: REVOKED_AT,
      revokedBy: "<b>mallory</b>",
    });
    expect(screen.getByText("Revoked by <b>mallory</b>, 1 h ago")).toBeTruthy();
    expect(screen.getByText("<img src=x onerror=alert(1)>")).toBeTruthy();
    expect(document.querySelector("b")).toBeNull();
    expect(document.querySelector("img")).toBeNull();
  });
});
