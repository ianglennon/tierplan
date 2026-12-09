// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type LucideIcon, ShieldAlert, ShieldQuestionMark } from "lucide-react";

import type { VulnVerdict } from "@/api/vulns";

// The icon and the tone of each band (UI-SPEC "Severity and badge colours"). Status colour sits on
// the icon only, is always paired with a word, and no band uses a fill or a new hue. The page and the
// badge share this table so a band looks the same everywhere.
export type Band = "critical" | "high" | "medium" | "low";

// Highest first.
export const BANDS: readonly Band[] = ["critical", "high", "medium", "low"];

export interface BandStyle {
  icon: LucideIcon;
  // The name of the icon, for tests and for the icon's data-testid.
  iconId: string;
  tone: string;
}

export const BAND_STYLE: Record<Band | "unscored", BandStyle> = {
  critical: { icon: ShieldAlert, iconId: "ShieldAlert", tone: "text-status-offline-text" },
  high: { icon: ShieldAlert, iconId: "ShieldAlert", tone: "text-status-warning-text" },
  medium: { icon: ShieldAlert, iconId: "ShieldAlert", tone: "text-foreground" },
  low: { icon: ShieldAlert, iconId: "ShieldAlert", tone: "text-muted-foreground" },
  unscored: {
    icon: ShieldQuestionMark,
    iconId: "ShieldQuestionMark",
    tone: "text-muted-foreground",
  },
};

// notifyCounts reads the server's per-band counts of the findings at or above the notify threshold.
// It places nothing in a band: the server did.
export function notifyCounts(verdict: VulnVerdict): Record<Band, number> {
  return {
    critical: verdict.notifyCritical,
    high: verdict.notifyHigh,
    medium: verdict.notifyMedium,
    low: verdict.notifyLow,
  };
}

// worstBand is the highest band the server counted any finding in, for the colour of a badge's icon.
export function worstBand(counts: Record<Band, number>): Band | undefined {
  return BANDS.find((band) => counts[band] > 0);
}
