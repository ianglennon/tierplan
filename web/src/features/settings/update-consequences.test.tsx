// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { UpdateConsequences } from "@/features/settings/update-consequences";
import "@/i18n";

// What the dialog says of the file afterwards and of what not to run meanwhile (SELF-06, SELF-07;
// D-07, D-24, D-33, D-47, D-52; the UI spec's screen 2). Its sentences are written out in full.

const OLDER = "Your file, as last applied, will then name an older TierPlan";
// A line with a digest is not mended by the tag alone, so both sentences name the digest too.
const COMPOSE: Record<string, string> = {
  older: `${OLDER}, and compose could start that again. After the update, change the tag on its image line to 0.6, remove any digest after it, and apply it. About shows the line and the commands.`,
  stays:
    "Your file named 0.6 when it was last applied, so it stays right. The next docker compose up -d restarts TierPlan once more, on v0.6.0.",
  unknown:
    "TierPlan can't tell which version your file named. If it's an older one, change it after the update.",
};
const STACK: Record<string, string> = {
  older: `${OLDER}, and your next stack deploy could start it. After the update, change the tag on its image line to 0.6, remove any digest after it, and deploy. About shows the line and the command.`,
  stays:
    "Your file named 0.6 when it was last applied, so it stays right. The next docker stack deploy restarts TierPlan once, on v0.6.0 or a newer patch release.",
  unknown: COMPOSE.unknown as string,
};
const FILES: Record<string, { heading: string; says: Record<string, string> }> = {
  compose: { heading: "Afterwards: your compose file", says: COMPOSE },
  swarm_stack: { heading: "Afterwards: your stack file", says: STACK },
};

const FINAL = "Once v0.6.0 has passed its checks, there's no one-click way back.";
const GENERAL = "Don't remove or prune anything on this host until the update is done.";
const MEANWHILE: Record<string, string> = {
  docker_run:
    "Don't remove or prune containers on this host until the update is done. The old TierPlan container is the way back.",
  compose:
    "Don't run docker compose for this project until the update is done. docker compose up can delete the old TierPlan container, and then there's no way back. Don't remove or prune containers either.",
  swarm_stack:
    "Until the update is done, don't deploy this stack, change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
  swarm_service:
    "Until the update is done, don't change TierPlan's service or prune this node. If something else changes the service, TierPlan stops the update and doesn't go back by itself.",
};

const SHAPES = [
  "docker_run",
  "compose",
  "swarm_stack",
  "swarm_service",
  "unmanaged",
  "unreadable",
  // Words the page does not have, and no answer at all.
  "podman_quadlet",
  "toString",
  "",
  undefined,
];
// The tag is empty where the server gives none.
const AFTER = [
  { state: "older", tag: "0.6" },
  { state: "stays", tag: "0.6" },
  { state: "unknown", tag: "" },
  { state: "none", tag: "" },
  { state: "a_new_word", tag: "" },
  { state: "toString", tag: "" },
  undefined,
];

afterEach(cleanup);

// The block about the file, as its heading and its text, or null.
function fileBlock() {
  const heading = screen.queryByRole("heading", { level: 3, name: /^Afterwards/ });
  if (!heading) return null;
  const parts = Array.from(heading.parentElement?.children ?? []);
  return { tags: parts.map((p) => p.tagName), text: parts.map((p) => p.textContent) };
}

const box = () =>
  Array.from(screen.getByText(FINAL).parentElement?.children ?? [], (p) => p.textContent);

describe("UpdateConsequences", () => {
  const pairs = SHAPES.flatMap((shape) =>
    AFTER.map((after) => ({ shape, after, state: after?.state })),
  );

  it.each(pairs)("of $shape and $state", ({ shape, after }) => {
    render(<UpdateConsequences version="v0.6.0" from="v0.5.0" shape={shape} fileAfter={after} />);
    const file = shape !== undefined && Object.hasOwn(FILES, shape) ? FILES[shape] : undefined;
    let expected: ReturnType<typeof fileBlock> = null;
    if (file && after && after.state !== "none") {
      // A word the page does not have says the most careful thing there is.
      const said = Object.hasOwn(file.says, after.state) ? after.state : "unknown";
      expected = { tags: ["H3", "P"], text: [file.heading, file.says[said] as string] };
    }
    expect(fileBlock()).toEqual(expected);
    const second =
      shape !== undefined && Object.hasOwn(MEANWHILE, shape) ? MEANWHILE[shape] : GENERAL;
    expect(box()).toEqual([FINAL, second]);
    // The block about the file is no second warning box, and nothing here is an alert.
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("stands the file after what goes wrong and before the warning box", () => {
    render(
      <UpdateConsequences
        version="v0.6.0"
        from="v0.5.0"
        shape="compose"
        fileAfter={{ state: "older", tag: "0.6" }}
      />,
    );
    const body = document.body.textContent ?? "";
    const order = ["If it goes wrong", "Afterwards: your compose file", FINAL].map((text) =>
      body.indexOf(text),
    );
    expect(order.every((at) => at >= 0)).toBe(true);
    expect(order).toEqual([...order].sort((a, b) => a - b));
  });

  it("claims no more than is true of what a rollback loses", () => {
    render(<UpdateConsequences version="v0.6.0" from="v0.5.0" />);
    expect(
      screen.getByText(
        "No change is accepted meanwhile, so going back loses none. It can lose the record of something you only viewed meanwhile, such as the audit entry of an opened log. Refused requests aren't kept: send a webhook or script again if you need it. A scheduled task that falls due meanwhile may wait until its next time.",
      ).tagName,
    ).toBe("P");
  });

  it("wraps the box at any width", () => {
    render(<UpdateConsequences version="v0.6.0" from="v0.5.0" shape="compose" />);
    const column = screen.getByText(FINAL).parentElement as HTMLElement;
    for (const name of ["min-w-0", "wrap-anywhere"]) {
      expect(column.className.split(" ")).toContain(name);
    }
  });
});
