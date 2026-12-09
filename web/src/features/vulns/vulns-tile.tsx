// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useVulnSummary, type VulnSummary } from "@/api/vulns";
import { CountTile } from "@/components/count-tile";
import { BANDS, notifyCounts } from "@/features/vulns/severity";
import { useT } from "@/i18n/use-t";

// How many bands the tile's subline names.
const SUBLINE_BANDS = 2;

interface VulnsTileProps {
  envId: string;
}

// VulnsTile is the environment dashboard's "Vulnerabilities" tile (UI-SPEC S4). Its value is the
// server's count of findings at or above the notify threshold over the images containers use, the
// bell's own count (33 D-24); the browser adds nothing up. Whenever that number cannot be trusted the
// value is a dash with the reason in the subline, and "0" appears only for the server's clean state: a
// local environment, scanning off, an environment nothing was scanned in, a failed, queued or running
// scan and an out-of-date database are never zero.
export function VulnsTile({ envId }: VulnsTileProps) {
  const t = useT();
  const summary = useVulnSummary(envId);
  const data: VulnSummary | undefined = summary.data;
  const loading = summary.isPending;
  const failed = summary.isError;
  const common = {
    label: t("vulns.tile.label"),
    to: "/vulnerabilities" as const,
    search: { env: envId },
    loading,
    error: failed,
  };
  if (!data) return <CountTile {...common} />;

  const env = data.environment;
  const verdict = env.verdict;

  // A local environment is scanned only through an agent: never a count, never zero.
  if (data.local || env.state === "agent_needed") {
    return <CountTile {...common} subline={t("vulns.tile.agentNeeded")} />;
  }

  // The server decided there are findings at or above the notify threshold.
  if (env.state === "vulnerable" && verdict.notify > 0) {
    const counts = notifyCounts(verdict);
    const named = BANDS.filter((band) => counts[band] > 0)
      .slice(0, SUBLINE_BANDS)
      .map((band) =>
        t("vulns.badge.vulnerable.band", {
          count: counts[band],
          severity: t(`vulns.severity.${band}`),
        }),
      );
    const subline =
      named.length === 0
        ? undefined
        : named.length === 1
          ? t("vulns.tile.subline", { first: named[0] })
          : t("vulns.tile.sublineTwo", { first: named[0], second: named[1] });
    return <CountTile {...common} value={verdict.notify} subline={subline} />;
  }

  if (!data.scanOn) return <CountTile {...common} subline={t("vulns.tile.scanOff")} />;

  switch (env.state) {
    case "clean":
      return <CountTile {...common} value={0} subline={t("vulns.tile.noneFound")} />;
    case "not_scanned":
      return <CountTile {...common} subline={t("vulns.tile.nothingScanned")} />;
    case "failed":
      return <CountTile {...common} subline={t("vulns.tile.scanFailed")} />;
    case "queued":
    case "scanning":
    case "stale_db":
    case "unscannable":
      return <CountTile {...common} subline={t(`vulns.badge.${env.state}.label`)} />;
    default:
      // A state the browser does not know is not a count of nothing.
      return <CountTile {...common} subline={t("vulns.tile.error")} />;
  }
}
