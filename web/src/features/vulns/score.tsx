// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { EyeOff } from "lucide-react";
import { useId, useState } from "react";

import type { VulnFindingEffective, VulnFindingIgnore } from "@/api/vuln-findings";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { BAND_STYLE, type Band } from "@/features/vulns/severity";
import { useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { cn } from "@/lib/utils";

// SeverityMark is a finding's band as an icon and its word. The band is the server's: an empty one is
// an unscored finding. Colour sits on the icon only, so the word always carries the meaning.
export function SeverityMark({ band }: { band: Band | "" }) {
  const t = useT();
  const style = BAND_STYLE[band === "" ? "unscored" : band];
  const Icon = style.icon;
  return (
    <span className="inline-flex items-center gap-1">
      <Icon
        className={cn("size-4 shrink-0", style.tone)}
        aria-hidden="true"
        data-testid={`vuln-icon-${style.iconId}`}
      />
      <span>{t(`vulns.severity.${band === "" ? "unscored" : band}`)}</span>
    </span>
  );
}

// oneDecimal is the score as the server returned it: exactly one decimal, and no comparison.
function oneDecimal(score: number): string {
  return score.toFixed(1);
}

const FOCUS = "rounded-sm focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none";

// ScoreText draws the effective score of a finding: "9.8 · v3.x · nvd" with its version and source, or
// "7.0 est." with a tooltip that says it was estimated from the severity word, or the word Unscored.
export function ScoreText({ effective }: { effective: VulnFindingEffective }) {
  const t = useT();
  const descriptionId = useId();
  if (effective.kind === "unscored") {
    return <span className="text-muted-foreground">{t("vulns.severity.unscored")}</span>;
  }
  if (effective.kind === "estimated") {
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <span
            // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC accessibility)
            tabIndex={0}
            aria-describedby={descriptionId}
            className={cn("font-mono", FOCUS)}
          >
            {t("vulns.score.estimated", { score: oneDecimal(effective.score) })}
          </span>
        </TooltipTrigger>
        <TooltipContent>{t("vulns.score.estTooltip")}</TooltipContent>
        <span id={descriptionId} className="sr-only">
          {t("vulns.score.estTooltip")}
        </span>
      </Tooltip>
    );
  }
  const score = oneDecimal(effective.score);
  const text =
    effective.version && effective.source
      ? t("vulns.score.line", { score, version: effective.version, source: effective.source })
      : score;
  return <span className="font-mono">{text}</span>;
}

const CATEGORY_KEY: Record<string, string> = {
  not_affected: "notAffected",
  accepted_risk: "acceptedRisk",
  mitigated: "mitigated",
};

// IgnoredMarker is the muted "Ignored" badge of an ignored finding. Its tooltip, and on a phone a
// Popover with the same words, says who ignored it, when, why and until when.
export function IgnoredMarker({ ignore }: { ignore?: VulnFindingIgnore }) {
  const t = useT();
  const now = useNow();
  const descriptionId = useId();
  const [tip, setTip] = useState(false);
  const [pop, setPop] = useState(false);
  const marker = t("vulns.page.ignored.marker");
  let text = "";
  if (ignore) {
    const category = CATEGORY_KEY[ignore.category];
    const date = ignore.expiresAt
      ? new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(
          new Date(ignore.expiresAt),
        )
      : "";
    text = t("vulns.page.ignored.tooltip", {
      user: ignore.createdBy || t("vulns.ignore.someone"),
      when: ignore.createdAt
        ? formatRelative(ignore.createdAt, new Date(now), t)
        : t("vulns.page.ignored.earlier"),
      category: category ? t(`vulns.page.ignored.${category}`) : ignore.category,
      reason: ignore.reason,
      expiry: ignore.expiresAt
        ? t("vulns.page.ignored.expires", { date })
        : t("vulns.page.ignored.never"),
    });
  }
  const badge = (
    <Badge variant="outline" tabIndex={0} aria-describedby={text ? descriptionId : undefined}>
      <EyeOff aria-hidden="true" />
      {marker}
    </Badge>
  );
  if (!text) return badge;
  return (
    <Popover open={pop} onOpenChange={setPop}>
      <Tooltip open={tip && !pop} onOpenChange={setTip}>
        <TooltipTrigger asChild>
          <PopoverTrigger asChild>{badge}</PopoverTrigger>
        </TooltipTrigger>
        <TooltipContent className="break-words">{text}</TooltipContent>
        <span id={descriptionId} className="sr-only">
          {text}
        </span>
      </Tooltip>
      <PopoverContent className="w-64 p-2 text-xs break-words">{text}</PopoverContent>
    </Popover>
  );
}
