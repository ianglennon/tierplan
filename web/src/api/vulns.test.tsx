// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useVulnImages, useVulnSummary } from "@/api/vulns";
import { vulnImage, vulnSummary } from "@/test-vulns";

let paths: string[];
let client: QueryClient;

beforeEach(() => {
  paths = [];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (req: Request) => {
      const path = new URL(req.url).pathname;
      paths.push(path);
      if (path.endsWith("/vulns/summary")) return Response.json(vulnSummary());
      return Response.json({ images: [vulnImage()] });
    }),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  client.clear();
});

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={client}>{children}</QueryClientProvider>;
}

// A badge cell that mounts after the first answer, such as a row a refetch added, reads the answer the
// list holds and sends no request of its own.
describe("the shared badge reads", () => {
  it("reads the summary once for a cell that mounts after the first answer", async () => {
    const first = renderHook(() => useVulnSummary("e1"), { wrapper });
    await waitFor(() => expect(first.result.current.data).toBeDefined());

    const later = renderHook(() => useVulnSummary("e1"), { wrapper });

    // A refetch on mount marks the query as fetching at once, so nothing is fetching and nothing was asked.
    expect(client.isFetching()).toBe(0);
    expect(later.result.current.data).toBeDefined();
    expect(paths).toEqual(["/api/env/e1/vulns/summary"]);
  });

  it("reads the image list once for a cell that mounts after the first answer", async () => {
    const first = renderHook(() => useVulnImages("e1"), { wrapper });
    await waitFor(() => expect(first.result.current.data).toBeDefined());

    const later = renderHook(() => useVulnImages("e1"), { wrapper });

    expect(client.isFetching()).toBe(0);
    expect(later.result.current.data).toBeDefined();
    expect(paths).toEqual(["/api/env/e1/vulns/images"]);
  });
});
