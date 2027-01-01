// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute } from "@tanstack/react-router";

import { ProgressPage } from "@/features/rollout/progress-page";

// Settings > About > TierPlan update progress. It is under the About tab and not inside the About page.
export const Route = createFileRoute("/_app/settings/about_/update-progress")({
  component: ProgressPage,
});
