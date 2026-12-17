// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { EnvAccessCandidates } from "@/api/envaccess";
import { type Who, WhoCombobox } from "@/features/access/who-combobox";
import "@/i18n";

// The Who list of the grant dialog offers service accounts in a group of their own (D-05, D-15,
// UI-SPEC H). The badge comes from the API flag only: the human here is named "ci-bot" and the
// service account "alice-ci".

afterEach(cleanup);

const CANDIDATES: EnvAccessCandidates = {
  teams: [{ id: "t1", name: "platform" }],
  users: [
    { id: "u1", username: "ci-bot", displayName: "Ci Bot", service: false },
    {
      id: "s1",
      username: "alice-ci",
      description: "nightly deploys",
      service: true,
    },
    { id: "s2", username: "plain-sa", service: true },
  ],
};

function Harness({
  candidates = CANDIDATES,
  onChange = () => {},
}: {
  candidates?: EnvAccessCandidates;
  onChange?: (who: Who) => void;
}) {
  const [value, setValue] = useState<Who | null>(null);
  return (
    <>
      <label htmlFor="who">Who</label>
      <WhoCombobox
        id="who"
        candidates={candidates}
        value={value}
        onChange={(w) => {
          setValue(w);
          onChange(w);
        }}
      />
    </>
  );
}

async function openList() {
  fireEvent.click(screen.getByRole("combobox", { name: "Who" }));
  return screen.findByRole("listbox");
}

describe("the Service accounts group", () => {
  it("lists service accounts in a third group after Users, with the badge on them only", async () => {
    render(<Harness />);
    const list = await openList();
    const headings = within(list)
      .getAllByRole("group")
      .map((g) => g.getAttribute("aria-labelledby"))
      .map((id) => (id ? document.getElementById(id)?.textContent : ""));
    expect(headings).toEqual(["Teams", "Users", "Service accounts"]);

    const human = within(list).getByRole("option", { name: /ci-bot/ });
    expect(within(human).queryByText("Service account")).toBeNull();
    const sa = within(list).getByRole("option", { name: /alice-ci/ });
    expect(within(sa).getByText("Service account")).toBeTruthy();
    expect(within(sa).getByText("nightly deploys")).toBeTruthy();
    // An item with no description shows one line.
    const plain = within(list).getByRole("option", { name: /plain-sa/ });
    expect(within(plain).getByText("Service account")).toBeTruthy();
  });

  it("has no group when there is no service account", async () => {
    render(
      <Harness
        candidates={{ teams: [], users: [{ id: "u1", username: "ci-bot", service: false }] }}
      />,
    );
    await openList();
    expect(screen.queryByText("Service accounts")).toBeNull();
    expect(screen.queryByText("Service account")).toBeNull();
  });

  it("shows a group of one, and the heading never carries a count", async () => {
    render(
      <Harness
        candidates={{ teams: [], users: [{ id: "s1", username: "solo", service: true }] }}
      />,
    );
    const list = await openList();
    expect(within(list).getByText("Service accounts")).toBeTruthy();
    expect(within(list).getAllByRole("option")).toHaveLength(1);
  });

  it("finds a service account by its description and not a human by it", async () => {
    render(<Harness />);
    await openList();
    fireEvent.change(screen.getByPlaceholderText(/Find a user or team/), {
      target: { value: "nightly" },
    });
    expect(screen.getByRole("option", { name: /alice-ci/ })).toBeTruthy();
    expect(screen.queryByRole("option", { name: /ci-bot/ })).toBeNull();
  });

  it("chooses a service account as a user with service: true and shows the badge on the trigger", async () => {
    const onChange = vi.fn();
    render(<Harness onChange={onChange} />);
    await openList();
    fireEvent.click(screen.getByRole("option", { name: /alice-ci/ }));
    expect(onChange).toHaveBeenCalledWith({
      type: "user",
      id: "s1",
      name: "alice-ci",
      service: true,
    });
    const trigger = screen.getByRole("combobox");
    expect(trigger.textContent).toContain("alice-ci");
    expect(within(trigger).getByText("Service account")).toBeTruthy();
  });

  it("chooses a human without the flag and shows no badge on the trigger", async () => {
    const onChange = vi.fn();
    render(<Harness onChange={onChange} />);
    await openList();
    fireEvent.click(screen.getByRole("option", { name: /ci-bot/ }));
    expect(onChange).toHaveBeenCalledWith({ type: "user", id: "u1", name: "ci-bot" });
    expect(within(screen.getByRole("combobox")).queryByText("Service account")).toBeNull();
  });
});
