// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setCsrfToken } from "@/api/client";
import { VulnsCreditLine } from "@/features/vulns/credit-line";
import { creditsDocsUrl } from "@/features/vulns/credits";
import "@/i18n";
import { makeMe } from "@/test-me";
import { TestRouter } from "@/test-router";

const SENTENCE =
  "Vulnerability data comes from the Trivy database and the sources behind it, including the NVD.";

let me: ReturnType<typeof makeMe>;
let client: QueryClient;

beforeEach(() => {
  setCsrfToken(null);
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      if (new URL(req.url).pathname === "/api/me") return Response.json(me);
      return Response.json({}, { status: 404 });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  client.clear();
});

function show() {
  render(
    <QueryClientProvider client={client}>
      <TestRouter>
        <VulnsCreditLine />
      </TestRouter>
    </QueryClientProvider>,
  );
}

describe("VulnsCreditLine", () => {
  it("links to the About block in the same tab for a person who can read settings", async () => {
    me = makeMe({ instanceAdmin: true });
    show();
    const link = await screen.findByRole("link", { name: "Credits and licences" });
    expect(link.getAttribute("href")).toBe("/settings/about#vulnerability-data");
    expect(link.hasAttribute("target")).toBe(false);
    expect(link.hasAttribute("rel")).toBe(false);
    expect(screen.getByText(SENTENCE, { exact: false })).toBeTruthy();
  });

  it("links to the docs section in a new tab, with the same words, without settings.read", async () => {
    me = makeMe({ allEnvironments: "viewer" });
    show();
    const link = await screen.findByRole("link", {
      name: "Credits and licences (opens in a new tab)",
    });
    // The /api/me answer has to be in before the target can be judged: without it nobody holds
    // settings.read, so this is the same link a moment earlier. The text stays the same words.
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(link.getAttribute("href")).toBe(creditsDocsUrl());
    expect(link.getAttribute("href")).toBe(
      "https://github.com/ianglennon/tierplan/blob/main/docs/vulnerabilities.md#data-sources-and-credits",
    );
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noopener noreferrer");
    expect(link.textContent).toBe("Credits and licences");
    expect(screen.getByText(SENTENCE, { exact: false })).toBeTruthy();
  });
});
