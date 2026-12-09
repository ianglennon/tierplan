// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The server's shapes the badge and the page draw, as types only. VulnBadge imports them from here so
// that nothing under it reaches the API client: it draws what it is given and fetches nothing.
export type {
  VulnCoverage,
  VulnImage,
  VulnRollup,
  VulnState,
  VulnVerdict,
} from "@/api/vulns";
