// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute, redirect } from "@tanstack/react-router";

// /settings/access has no page of its own: it opens the Users sub-tab.
export const Route = createFileRoute("/_app/settings/access/")({
  beforeLoad: () => {
    throw redirect({ to: "/settings/access/users", replace: true });
  },
});
