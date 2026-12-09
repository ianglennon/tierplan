// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import {
  CircleDashed,
  Clock,
  History,
  Info,
  Loader2Icon,
  type LucideIcon,
  ShieldCheck,
  ShieldOff,
  TriangleAlert,
  Unplug,
} from "lucide-react";

import type { VulnRollup, VulnState, VulnVerdict } from "@/api/vulns";
import { Badge } from "@/components/ui/badge";
import { BAND_STYLE, BANDS, type Band, notifyCounts, worstBand } from "@/features/vulns/severity";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

// What a badge can say: one of the server's states, or "unavailable" when the summary could not be read.
// "Loading" is not a state: a cell draws a Skeleton while the answer is on its way.
export type VulnBadgeState = VulnState | "unavailable";

type Translate = (key: string, options?: Record<string, unknown>) => string;

interface StateStyle {
  icon: LucideIcon;
  // The name of the icon, as its data-testid "vuln-icon-{iconId}".
  iconId: string;
  tone: string;
}

// The icon and the tone of each state that is not vulnerable (UI-SPEC "Badge states"). Status colour
// sits on the icon only, and every state has its own icon and words: clean is the only one with
// ShieldCheck and "None found", and it is muted so a long list of clean rows stays quiet.
const STATES: Record<Exclude<VulnBadgeState, "vulnerable" | "stale_db">, StateStyle> = {
  clean: { icon: ShieldCheck, iconId: "ShieldCheck", tone: "text-muted-foreground" },
  not_scanned: { icon: CircleDashed, iconId: "CircleDashed", tone: "text-muted-foreground" },
  queued: { icon: Clock, iconId: "Clock", tone: "text-muted-foreground" },
  scanning: {
    icon: Loader2Icon,
    iconId: "Loader2Icon",
    tone: "text-muted-foreground motion-safe:animate-spin",
  },
  failed: { icon: TriangleAlert, iconId: "TriangleAlert", tone: "text-status-warning-text" },
  unscannable: { icon: ShieldOff, iconId: "ShieldOff", tone: "text-muted-foreground" },
  agent_needed: { icon: Unplug, iconId: "Unplug", tone: "text-muted-foreground" },
  unavailable: { icon: Info, iconId: "Info", tone: "text-muted-foreground" },
};

// How many bands the long words of a vulnerable badge name before they say "+n".
const LONG_BANDS = 2;

// breakdownText words the server's notify counts by band, highest first: every non-zero band, or the
// first `limit` of them and then " · +n" for the findings in the rest.
export function breakdownText(t: Translate, counts: Record<Band, number>, limit?: number): string {
  const present = BANDS.filter((band) => counts[band] > 0);
  const shown = limit === undefined ? present : present.slice(0, limit);
  const rest = present.slice(shown.length).reduce((sum, band) => sum + counts[band], 0);
  const parts = shown.map((band) =>
    t("vulns.badge.vulnerable.band", {
      count: counts[band],
      severity: t(`vulns.severity.${band}`),
    }),
  );
  if (rest > 0) parts.push(t("vulns.badge.vulnerable.more", { count: rest }));
  return parts.join(t("vulns.badge.vulnerable.join"));
}

export interface VulnBadgeProps {
  // What the server says: its state, never derived here.
  state: VulnBadgeState;
  // The verdict of the image or group, for the counts of a vulnerable badge.
  verdict?: VulnVerdict;
  // The staleness of the vulnerability DB behind the result, for a stale_db state's tone.
  dbLevel?: VulnRollup["dbLevel"];
  className?: string;
}

// VulnBadge is the one place a vulnerability state is drawn (D-07): an outline badge with an icon and
// words, from the server's state and fields alone. It fetches nothing and works out no band, verdict
// or staleness; the tone sits on the icon only. A state the server sends that this build has no words
// for reads as unavailable, never as clean.
export function VulnBadge({ state, verdict, dbLevel, className }: VulnBadgeProps) {
  const t = useT();
  const counts = verdict ? notifyCounts(verdict) : undefined;
  const worst = counts ? worstBand(counts) : undefined;

  let style: StateStyle;
  let label: string;
  if (state === "vulnerable" && counts && worst) {
    const band = BAND_STYLE[worst];
    style = { icon: band.icon, iconId: band.iconId, tone: band.tone };
    label = t("vulns.badge.vulnerable.label", { breakdown: breakdownText(t, counts, LONG_BANDS) });
  } else if (state === "stale_db") {
    style = {
      icon: History,
      iconId: "History",
      tone: dbLevel === "escalated" ? "text-status-offline-text" : "text-status-warning-text",
    };
    label = t("vulns.badge.stale_db.label");
  } else {
    const known = state !== "vulnerable" && state in STATES;
    const key = known ? state : "unavailable";
    style = STATES[key as keyof typeof STATES];
    label = t(`vulns.badge.${key}.label`);
  }
  const Glyph = style.icon;

  return (
    <Badge variant="outline" className={className}>
      <Glyph
        className={cn(style.tone)}
        aria-hidden="true"
        data-testid={`vuln-icon-${style.iconId}`}
      />
      {label}
    </Badge>
  );
}
