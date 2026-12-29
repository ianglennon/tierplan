// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { InstallInfo } from "@/api/selfupdate";

export function FileVersionSteps(_props: {
  file: NonNullable<InstallInfo["fileImage"]>;
  kind: "compose" | "stack";
}) {
  return null;
}
