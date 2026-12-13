// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { QueryClient } from "@tanstack/react-query";

// One client for the app, importable by route loaders (beforeLoad runs outside
// React) as well as by the provider in main.tsx.
export const queryClient = new QueryClient({
  defaultOptions: {
    queries: { retry: 1, refetchOnWindowFocus: false },
  },
});
