// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { components } from "@/api/schema";

type Update = components["schemas"]["WarningUpdate"];

export function updateSeverity(_update: Update): "info" | "warning" {
  return "info";
}

export function UpdateOutcomeItem(_props: {
  update: Update;
  // sameTab is false for a click that opens About in another tab or window.
  close: (sameTab: boolean) => void;
  // The entry is about to go, for good or for a newer one: whoever holds it takes the focus.
  onDismissed: () => void;
}) {
  return <div role="listitem" data-warning="update_outcome" />;
}
