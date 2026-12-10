// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import {
  type OverrideKey,
  VulnOverrideDialog,
  type VulnOverrideDialogProps,
} from "@/features/vulns/vuln-override-dialog";
import "@/i18n";

// The override dialog (plan 35-20, D-14 to D-16, S4): a reason for exactly the refused keys.

afterEach(cleanup);

const blocked: OverrideKey[] = [
  {
    key: "aaa_linux_amd64",
    image: "docker.io/library/nginx:1.27",
    platform: "linux/amd64",
    breakdown: "2 Critical · 1 High",
  },
  { key: "bbb_linux_amd64", image: "redis:7", breakdown: "1 Critical" },
];

function mount(over: Partial<VulnOverrideDialogProps> = {}) {
  const props: VulnOverrideDialogProps = {
    open: true,
    onOpenChange: vi.fn(),
    kind: "deploy",
    envName: "Production",
    threshold: 9,
    keys: blocked,
    onConfirm: vi.fn(async () => {}),
    ...over,
  };
  render(
    <TooltipProvider>
      <VulnOverrideDialog {...props} />
    </TooltipProvider>,
  );
  return props;
}

// Typing is one change event carrying the whole text, as a paste is.
const typeReason = (value: string) => fireEvent.change(reasonField(), { target: { value } });

const confirm = () =>
  screen.getByRole("button", { name: /^(Deploy|Update|Create|Apply) anyway$|^Starting…$/ });
const reasonField = () => screen.getByRole("textbox", { name: "Reason" }) as HTMLTextAreaElement;

describe("VulnOverrideDialog", () => {
  it("lists every key it will send and titles a blocked deploy", () => {
    mount();
    expect(screen.getByRole("dialog", { name: "Deploy with known vulnerabilities?" })).toBeTruthy();
    const list = screen.getByRole("list", { name: "Images this reason covers" });
    const rows = within(list).getAllByRole("listitem") as [HTMLElement, HTMLElement];
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("docker.io/library/nginx:1.27");
    expect(rows[0].textContent).toContain("linux/amd64");
    expect(rows[0].textContent).toContain("2 Critical · 1 High");
    expect(rows[1].textContent).toContain("redis:7");
    // A chip names a platform only when the row has one.
    expect(within(rows[1]).queryByText(/linux\//)).toBeNull();
    expect(
      screen.getByText(
        "Production blocks images with findings at or above Critical (9.0). The images below would be refused. Your reason is saved in the audit log with your name, and it covers only this deploy.",
      ),
    ).toBeTruthy();
  });

  it("words one key in the singular", () => {
    mount({ keys: blocked.slice(0, 1) });
    expect(screen.getByText(/The image below would be refused\./)).toBeTruthy();
  });

  it("keeps Confirm aria-disabled until a reason is typed", () => {
    const props = mount();
    expect(confirm().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(confirm());
    expect(props.onConfirm).not.toHaveBeenCalled();
    typeReason("Patched in the next sprint");
    expect(confirm().getAttribute("aria-disabled")).not.toBe("true");
  });

  it("shows a linked error for a reason of only spaces and keeps Confirm disabled", async () => {
    const props = mount();
    typeReason("   ");
    const error = screen.getByText("Say why, in 1 to 500 characters.");
    expect(reasonField().getAttribute("aria-describedby")).toContain(error.id);
    expect(reasonField().getAttribute("aria-invalid")).toBe("true");
    expect(confirm().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(confirm());
    expect(props.onConfirm).not.toHaveBeenCalled();
  });

  it("stops typing at 500 characters and counts them", () => {
    mount();
    expect(screen.getByText("0/500")).toBeTruthy();
    fireEvent.change(reasonField(), { target: { value: "x".repeat(600) } });
    expect(reasonField().value).toHaveLength(500);
    expect(screen.getByText("500/500")).toBeTruthy();
    expect(confirm().getAttribute("aria-disabled")).not.toBe("true");
  });

  it("sends the trimmed reason and exactly the listed keys", async () => {
    const props = mount();
    typeReason("  Accepted for the demo  ");
    fireEvent.click(confirm());
    await waitFor(() => expect(props.onConfirm).toHaveBeenCalledTimes(1));
    expect(props.onConfirm).toHaveBeenCalledWith("Accepted for the demo", [
      "aaa_linux_amd64",
      "bbb_linux_amd64",
    ]);
    await waitFor(() => expect(props.onOpenChange).toHaveBeenCalledWith(false));
  });

  it("shows Starting…, ignores a second press and does not close on an outside click while pending", async () => {
    let release: () => void = () => {};
    const onConfirm = vi.fn(() => new Promise<void>((resolve) => (release = resolve)));
    const props = mount({ onConfirm });
    typeReason("Needed now");
    fireEvent.click(confirm());
    const pending = await screen.findByRole("button", { name: "Starting…" });
    expect(pending.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(pending);
    expect(onConfirm).toHaveBeenCalledTimes(1);
    // An outside click and Escape leave it open.
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    const overlay = document.querySelector('[data-slot="dialog-overlay"]');
    if (overlay) fireEvent.click(overlay);
    expect(props.onOpenChange).not.toHaveBeenCalled();
    release();
    await waitFor(() => expect(props.onOpenChange).toHaveBeenCalledWith(false));
  });

  it("says why a start was refused and keeps the typed reason", async () => {
    const onConfirm = vi.fn(async () => {
      throw Object.assign(new Error("refused"), { status: 409, type: "vuln_override_not_allowed" });
    });
    const props = mount({ onConfirm });
    typeReason("Needed now");
    fireEvent.click(confirm());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(
      "Overrides were turned off in Production while you were typing.",
    );
    expect(reasonField().value).toBe("Needed now");
    expect(props.onOpenChange).not.toHaveBeenCalled();
    // The dialog is usable again.
    expect(confirm().getAttribute("aria-disabled")).not.toBe("true");
  });

  it.each([
    ["vuln_override_forbidden", "You no longer have permission to override a block."],
    [
      "vuln_override_keys",
      "The image changed since the review, so this reason no longer covers it. Review it again.",
    ],
    [
      "operation_locked",
      "Another stack operation started on Production just now. Try again when it finishes.",
    ],
    [
      "update_moved",
      "The image changed since you chose to update, so this reason no longer covers it. Start the update again from the list.",
    ],
    ["nothing_to_update", "There is nothing left to update: it already runs the newest version."],
    [
      "previously_failed",
      "An update to this version failed before. Start the update again from the list and choose Update anyway.",
    ],
    ["something_else", "TierPlan couldn't start the deploy. Try again."],
  ])("words the start failure %s", async (type, sentence) => {
    mount({
      onConfirm: vi.fn(async () => {
        throw Object.assign(new Error("x"), { status: 409, type });
      }),
    });
    typeReason("Needed now");
    fireEvent.click(confirm());
    expect((await screen.findByRole("alert")).textContent).toBe(sentence);
  });

  it("words an error with no code as the generic sentence", async () => {
    mount({
      kind: "update",
      onConfirm: vi.fn(async () => {
        throw new Error("network down: secret detail");
      }),
    });
    typeReason("Needed now");
    fireEvent.click(confirm());
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("TierPlan couldn't start the update. Try again.");
    expect(alert.textContent).not.toContain("secret detail");
  });

  it("titles unverified-only keys as a deploy without a finished scan, and words their reason", () => {
    mount({
      keys: [{ key: "ccc_linux_amd64", image: "redis:7", reason: "db_missing" }],
    });
    expect(screen.getByRole("dialog", { name: "Deploy without a finished scan?" })).toBeTruthy();
    expect(
      screen.getByText("Couldn't be checked: the vulnerability database is not on the host yet"),
    ).toBeTruthy();
  });

  it("names no threshold when every key is an image that could not be checked", () => {
    mount({
      threshold: undefined,
      keys: [{ key: "ccc_linux_amd64", image: "redis:7", reason: "gate_timeout" }],
    });
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain(
      "Production refuses a switch when an image can't be checked. The image below couldn't be checked.",
    );
    expect(dialog.textContent).not.toContain("at or above");
    expect(dialog.textContent).not.toContain("—");
  });

  it("keeps the threshold sentence when a key is blocked", () => {
    mount({
      keys: [
        { key: "ccc_linux_amd64", image: "redis:7", reason: "gate_timeout" },
        { key: "aaa_linux_amd64", image: "nginx:1.27", breakdown: "2 at or above Critical (9.0)" },
      ],
    });
    expect(screen.getByRole("dialog").textContent).toContain(
      "Production blocks images with findings at or above Critical (9.0).",
    );
  });

  it("words a whole-sentence reason as a clause after Couldn't be checked", () => {
    mount({
      keys: [{ key: "ccc_linux_amd64", image: "redis:7", reason: "gate_timeout" }],
    });
    expect(
      screen.getByText("Couldn't be checked: the scan didn't finish within 15 minutes"),
    ).toBeTruthy();
  });

  it("words an update dialog with Update anyway", () => {
    mount({ kind: "update" });
    expect(screen.getByRole("dialog", { name: "Update with known vulnerabilities?" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Update anyway" })).toBeTruthy();
    expect(screen.getByText(/it covers only this update\./)).toBeTruthy();
  });

  it("words an edit dialog with Apply anyway", () => {
    mount({ kind: "edit", keys: blocked.slice(0, 1) });
    expect(screen.getByRole("dialog", { name: "Apply with known vulnerabilities?" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Apply anyway" })).toBeTruthy();
    expect(screen.getByText(/it covers only this change\.$/)).toBeTruthy();
  });

  it("titles unverified-only keys of an edit as an apply without a finished scan", () => {
    mount({
      kind: "edit",
      keys: [{ key: "ccc_linux_amd64", image: "redis:7", reason: "db_missing" }],
    });
    expect(screen.getByRole("dialog", { name: "Apply without a finished scan?" })).toBeTruthy();
    expect(screen.getByText(/it covers only this change\.$/)).toBeTruthy();
  });

  it("words a create dialog with Create anyway", () => {
    mount({ kind: "create", keys: blocked.slice(0, 1) });
    expect(screen.getByRole("dialog", { name: "Create with known vulnerabilities?" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Create anyway" })).toBeTruthy();
    expect(screen.getByText(/it covers only this new service\.$/)).toBeTruthy();
  });

  it("titles unverified-only keys of a create as a create without a finished scan", () => {
    mount({
      kind: "create",
      keys: [{ key: "ccc_linux_amd64", image: "redis:7", reason: "db_missing" }],
    });
    expect(screen.getByRole("dialog", { name: "Create without a finished scan?" })).toBeTruthy();
    expect(screen.getByText(/it covers only this new service\.$/)).toBeTruthy();
  });

  it("words several keys of a service in the plural", () => {
    mount({ kind: "edit" });
    expect(screen.getByText(/The images below would be refused\./)).toBeTruthy();
  });

  it.each([
    ["edit", "TierPlan couldn't apply the change. Try again."],
    ["create", "TierPlan couldn't create the service. Try again."],
  ] as const)(
    "words an unknown refusal of a %s as its own generic sentence",
    async (kind, sentence) => {
      mount({
        kind,
        onConfirm: vi.fn(async () => {
          throw Object.assign(new Error("secret detail"), { status: 500, type: "boom" });
        }),
      });
      typeReason("Needed now");
      fireEvent.click(confirm());
      const alert = await screen.findByRole("alert");
      expect(alert.textContent).toBe(sentence);
      expect(alert.textContent).not.toContain("secret detail");
    },
  );

  it.each([
    [
      "edit",
      "vuln_override_not_allowed",
      "Overrides were turned off in Production while you were typing.",
    ],
    ["create", "vuln_override_forbidden", "You no longer have permission to override a block."],
    [
      "edit",
      "vuln_override_keys",
      "The image changed since you reviewed this change, so this reason no longer covers it. Go back to the review and apply again.",
    ],
    [
      "create",
      "vuln_override_keys",
      "The image changed since you reviewed this change, so this reason no longer covers it. Go back to the review and apply again.",
    ],
    [
      "edit",
      "vuln_override_reason",
      "TierPlan refused the reason. Say why in 1 to 500 characters, on one line.",
    ],
    [
      "create",
      "vuln_override_reason",
      "TierPlan refused the reason. Say why in 1 to 500 characters, on one line.",
    ],
    [
      "deploy",
      "vuln_override_reason",
      "TierPlan refused the reason. Say why in 1 to 500 characters, on one line.",
    ],
    [
      "edit",
      "service_changed",
      "Someone changed this service since you reviewed it. Reload it and make your change again.",
    ],
    [
      "create",
      "service_name_taken",
      "A service with this name was created since you reviewed it. Go back and choose another name.",
    ],
    [
      "edit",
      "operation_locked",
      "Another stack operation started on Production just now. Try again when it finishes.",
    ],
  ] as const)(
    "words the %s resend refusal %s and keeps the reason",
    async (kind, type, sentence) => {
      const props = mount({
        kind,
        onConfirm: vi.fn(async () => {
          throw Object.assign(new Error("server words"), { status: 409, type });
        }),
      });
      typeReason("Needed now");
      fireEvent.click(confirm());
      const alert = await screen.findByRole("alert");
      expect(alert.textContent).toBe(sentence);
      expect(reasonField().value).toBe("Needed now");
      expect(props.onOpenChange).not.toHaveBeenCalled();
    },
  );

  it("still words vuln_override_keys of a deploy as moved", async () => {
    mount({
      onConfirm: vi.fn(async () => {
        throw Object.assign(new Error("x"), { status: 422, type: "vuln_override_keys" });
      }),
    });
    typeReason("Needed now");
    fireEvent.click(confirm());
    expect((await screen.findByRole("alert")).textContent).toBe(
      "The image changed since the review, so this reason no longer covers it. Review it again.",
    );
  });

  it("keeps the covered list scrolling inside the body, with the reason and buttons outside it", () => {
    mount();
    const list = screen.getByRole("list", { name: "Images this reason covers" });
    expect(list.className).toContain("overflow-y-auto");
    expect(list.contains(reasonField())).toBe(false);
    expect(screen.getByRole("dialog").className).toContain("max-h-[90svh]");
  });

  it("takes focus in the reason field when it opens", () => {
    mount();
    expect(document.activeElement).toBe(reasonField());
  });

  it("draws nothing while closed", () => {
    mount({ open: false });
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
