// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import type { ComponentProps } from "react";
import { afterEach, describe, expect, it } from "vitest";

import { TooltipProvider } from "@/components/ui/tooltip";
import { TargetList } from "@/features/resources/target-list";
import "@/i18n";

afterEach(cleanup);

const mount = (props: ComponentProps<typeof TargetList>) =>
  render(
    <TooltipProvider>
      <TargetList {...props} />
    </TooltipProvider>,
  );

const headers = () => screen.getAllByRole("columnheader");
const cells = () => screen.getAllByRole("cell");
const classes = (el: Element) => el.getAttribute("class")?.split(" ") ?? [];

const PINNED = `registry.example.com/shop/api@sha256:${"a".repeat(64)}`;

describe("TargetList", () => {
  it("shows Container, Node and Note in three columns that stay at every width", () => {
    mount({ swarm: true, rows: [{ name: "web", node: "node-1", note: "Running" }] });
    expect(headers().map((h) => h.textContent)).toEqual(["Container", "Node", "Note"]);
    expect(cells().map((c) => c.textContent)).toEqual(["web", "node-1", "Running"]);
    for (const el of [...headers(), ...cells()]) {
      expect(el.getAttribute("class")).not.toContain("max-md:");
    }
    // Nothing is repeated under the name, and the name is still cut with an ellipsis.
    expect(screen.getByText("web").children).toHaveLength(0);
    expect(classes(screen.getByText("web"))).toContain("truncate");
    expect(classes(screen.getByText("web"))).not.toContain("max-md:break-all");
  });

  it("puts every name of a target on its own line, in place of its name", () => {
    mount({
      swarm: false,
      rows: [{ name: "nginx:1", names: ["nginx:1", "nginx:latest", PINNED] }],
    });
    const lines = cells()[0]?.querySelectorAll('[data-slot="tooltip-trigger"]') ?? [];
    expect([...lines].map((l) => l.textContent)).toEqual(["nginx:1", "nginx:latest", PINNED]);
  });

  it("shows a second line under the name", () => {
    mount({ swarm: false, rows: [{ name: "web", detail: "Stack shop · Dead" }] });
    const detail = screen.getByText("Stack shop · Dead");
    expect(classes(detail)).toEqual(expect.arrayContaining(["text-xs", "text-muted-foreground"]));
    expect(cells()[0]?.contains(detail)).toBe(true);
  });

  it("repeats the node and the note under the name for a narrow screen", () => {
    mount({
      swarm: true,
      stacked: true,
      rows: [{ name: "web", node: "node-1", note: "Skipped: kept", skipped: true }],
    });
    // The two columns are gone under 768px, their headers with them.
    for (const el of [...headers().slice(1), ...cells().slice(1)]) {
      expect(classes(el)).toContain("max-md:hidden");
    }
    expect(classes(headers()[0] as Element)).not.toContain("max-md:hidden");
    // And their words stand under the name, only there.
    const name = cells()[0] as HTMLElement;
    for (const words of ["node-1", "Skipped: kept"]) {
      const line = [...name.querySelectorAll("span")].find((s) => s.textContent === words);
      expect(classes(line as Element)).toEqual(
        expect.arrayContaining(["md:hidden", "text-xs", "text-muted-foreground"]),
      );
    }
  });

  it("has no node line off a swarm, and no note line without a note", () => {
    mount({ swarm: false, stacked: true, rows: [{ name: "web", node: "node-1" }] });
    expect(cells()[0]?.textContent).toBe("web");
  });

  it("breaks a long name under 768px, and cuts one with a digest", () => {
    mount({
      swarm: false,
      stacked: true,
      rows: [{ name: "web" }, { name: PINNED, names: [PINNED] }],
    });
    expect(classes(screen.getByText("web"))).toEqual(
      expect.arrayContaining(["max-md:break-all", "max-md:whitespace-normal"]),
    );
    const pinned = screen.getByText(PINNED);
    expect(classes(pinned)).toContain("truncate");
    expect(classes(pinned)).not.toContain("max-md:break-all");
    expect(pinned.getAttribute("data-slot")).toBe("tooltip-trigger");
  });
});
