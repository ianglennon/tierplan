// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import {
  CircleDashed,
  CircleOff,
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
import { type ReactNode, useId, useState } from "react";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { BAND_STYLE, BANDS, type Band, notifyCounts, worstBand } from "@/features/vulns/severity";
import { bandOfThreshold, formatThreshold } from "@/features/vulns/thresholds";
import type { VulnCoverage, VulnRollup, VulnState, VulnVerdict } from "@/features/vulns/types";
import { keyExists, useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { cn } from "@/lib/utils";

// What a badge can say: one of the server's states, "unavailable" when the summary could not be read, or
// "no_images" when a stack holds no container on the engine (D-27: the chip rates only what the stack
// runs). Neither is a server state. "Loading" is not a state: a cell draws a Skeleton while the answer is
// on its way.
export type VulnBadgeState = VulnState | "unavailable" | "no_images";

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
  no_images: { icon: CircleOff, iconId: "CircleOff", tone: "text-muted-foreground" },
};

// How many bands the long words of a vulnerable badge name before they say "+n".
const LONG_BANDS = 2;

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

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

// thresholdText words the notify threshold: a band and its floor ("Medium (4.0)") when it sits on one, the
// score alone ("5.5") when it does not.
export function thresholdText(t: Translate, min: number | undefined): string {
  if (min === undefined) return t("dashboard.time.missing");
  const band = bandOfThreshold(min);
  const score = formatThreshold(min);
  return band === "custom"
    ? t("vulns.badge.threshold.custom", { score })
    : t("vulns.badge.threshold.band", { band: t(`vulns.severity.${band}`), score });
}

// retryText words when a failed scan is tried again: the server's time, drawn as a distance from now.
function retryText(t: Translate, nextRetry: string, now: number): string {
  const diff = Date.parse(nextRetry) - now;
  if (Number.isNaN(diff) || diff < MINUTE) return t("vulns.badge.next.soon");
  if (diff < HOUR) return t("vulns.badge.next.minutes", { count: Math.floor(diff / MINUTE) });
  if (diff < DAY) return t("vulns.badge.next.hours", { count: Math.floor(diff / HOUR) });
  return t("vulns.badge.next.days", { count: Math.floor(diff / DAY) });
}

// failReasonText maps the server's failure code to words. A code this build has no words for reads as
// "the scanner gave no reason": the scanner's own text is never drawn.
function failReasonText(t: Translate, code: string | undefined): string {
  const known =
    code !== undefined && /^[a-z_]+$/.test(code) && keyExists(`vulns.failReason.${code}`);
  return t(`vulns.failReason.${known ? code : "unknown"}`);
}

export interface VulnBadgeProps {
  // What the server says: its state, never derived here.
  state: VulnBadgeState;
  // Why the host cannot be scanned, for unscannable.
  reason?: string;
  // The verdict of the image or group: the per-band notify counts, the threshold, the block and unscored
  // counts.
  verdict?: VulnVerdict;
  // What keeps the images behind a group from a clean answer, for the lines under a vulnerable tooltip.
  coverage?: VulnCoverage;
  // The failure code and the next retry of a failed scan.
  failCode?: string;
  nextRetry?: string;
  // The staleness of the vulnerability DB behind the result and its age in days.
  dbLevel?: VulnRollup["dbLevel"];
  dbAgeDays?: number;
  // When the result was produced (the oldest, for a group).
  scannedAt?: string;
  // How many distinct images a stack, service, container or environment uses. Absent for one image.
  images?: number;
  // The environment the badge links to and the search text of the page it opens.
  envId?: string;
  q?: string;
  // "long" words the counts, "short" gives the sum with the long words as its accessible name.
  form?: "long" | "short";
  // Whether the person may read Settings, for the link in a stale database tooltip.
  canReadSettings?: boolean;
  // Whether the person may start a scan, for the hint under a not-scanned tooltip.
  canScan?: boolean;
  // Make clean a link too, as the detail headers do.
  linkClean?: boolean;
  className?: string;
}

interface View {
  style: StateStyle;
  label: string;
  // The short form of a vulnerable badge: the sum. The other states read the same in both forms.
  shortLabel: string;
  // The tooltip, line by line, and whether it ends with the sentence that points to Settings.
  lines: string[];
  settings: boolean;
  // Whether the badge opens the Vulnerabilities page.
  link: boolean;
}

// coverageLines words the gaps behind a vulnerable group: findings are never hidden by them, so they
// are added to the tooltip.
function coverageLines(t: Translate, p: VulnBadgeProps, whenScanned: string): string[] {
  const out: string[] = [];
  const c = p.coverage;
  if (c) {
    const scanning = c.scanning + c.queued;
    if (scanning > 0) out.push(t("vulns.badge.lines.scanning", { count: scanning }));
    if (c.failed > 0) out.push(t("vulns.badge.lines.failedCounts", { when: whenScanned }));
  }
  if (p.dbLevel === "stale" || p.dbLevel === "escalated") {
    out.push(t("vulns.badge.lines.staleDb", { count: p.dbAgeDays ?? 0 }));
  }
  if (c) {
    const unscanned = c.notScanned + c.revoked;
    if (unscanned > 0) out.push(t("vulns.badge.lines.notScanned", { count: unscanned }));
  }
  return out;
}

// viewOf maps the server's state and fields to the words, the icon and the tooltip of a badge. It works
// out no band, verdict or staleness of its own: it reads the counts and levels the server sent.
function viewOf(t: Translate, p: VulnBadgeProps, now: number): View {
  const when = p.scannedAt
    ? formatRelative(p.scannedAt, new Date(now), t)
    : t("dashboard.time.missing");
  const verdict = p.verdict;
  const counts = verdict ? notifyCounts(verdict) : undefined;
  const worst = counts ? worstBand(counts) : undefined;

  const plain = (style: StateStyle, key: string, lines: string[], extra?: Partial<View>): View => {
    const label = t(`vulns.badge.${key}.label`);
    return {
      style,
      label,
      shortLabel: label,
      lines,
      settings: false,
      link: false,
      ...extra,
    };
  };

  if (p.state === "vulnerable" && verdict && counts && worst) {
    const band = BAND_STYLE[worst];
    const lines = [
      t("vulns.badge.vulnerable.tooltip", {
        count: verdict.notify,
        threshold: thresholdText(t, verdict.notifyMin),
        breakdown: breakdownText(t, counts),
        when,
      }),
    ];
    if (verdict.block > 0) lines.push(t("vulns.badge.lines.block", { count: verdict.block }));
    if (verdict.unscored > 0) {
      lines.push(t("vulns.badge.lines.unscored", { count: verdict.unscored }));
    }
    lines.push(...coverageLines(t, p, when));
    if (p.images !== undefined) lines.push(t("vulns.badge.lines.across", { count: p.images }));
    return {
      style: { icon: band.icon, iconId: band.iconId, tone: band.tone },
      label: t("vulns.badge.vulnerable.label", { breakdown: breakdownText(t, counts, LONG_BANDS) }),
      shortLabel: t("vulns.badge.vulnerable.short", { count: verdict.notify }),
      lines,
      settings: false,
      link: true,
    };
  }

  switch (p.state) {
    case "clean": {
      const lines = [
        t("vulns.badge.clean.tooltip", { threshold: thresholdText(t, verdict?.notifyMin), when }),
      ];
      if (verdict && verdict.unscored > 0) {
        lines.push(t("vulns.badge.lines.unscored", { count: verdict.unscored }));
      }
      return plain(STATES.clean, "clean", lines, { link: p.linkClean === true });
    }
    case "not_scanned": {
      const unscanned = p.coverage ? p.coverage.notScanned + p.coverage.revoked : 0;
      const lines = [
        p.images !== undefined && unscanned > 0
          ? t("vulns.badge.not_scanned.tooltipStack", { count: unscanned })
          : t("vulns.badge.not_scanned.tooltip"),
      ];
      if (p.canScan) lines.push(t("vulns.badge.lines.scanHint"));
      return plain(STATES.not_scanned, "not_scanned", lines);
    }
    case "no_images":
      return plain(STATES.no_images, "no_images", [t("vulns.badge.no_images.tooltip")]);
    case "queued":
      return plain(STATES.queued, "queued", [t("vulns.badge.queued.tooltip")]);
    case "scanning":
      return plain(STATES.scanning, "scanning", [t("vulns.badge.scanning.tooltip")]);
    case "failed": {
      const reason = failReasonText(t, p.failCode);
      return plain(STATES.failed, "failed", [
        p.nextRetry
          ? t("vulns.badge.failed.tooltip", { reason, next: retryText(t, p.nextRetry, now) })
          : t("vulns.badge.failed.tooltipWhenChanged", { reason }),
      ]);
    }
    case "stale_db": {
      const escalated = p.dbLevel === "escalated";
      const key = escalated ? "tooltipEscalated" : "tooltipStale";
      return plain(
        {
          icon: History,
          iconId: "History",
          tone: escalated ? "text-status-offline-text" : "text-status-warning-text",
        },
        "stale_db",
        [t(`vulns.badge.stale_db.${key}`, { count: p.dbAgeDays ?? 0 })],
        { settings: escalated },
      );
    }
    case "unscannable": {
      const key =
        p.reason === "agent_needs_update"
          ? "tooltipAgentNeedsUpdate"
          : p.reason === "disabled_by_host"
            ? "tooltipDisabledByHost"
            : "tooltipOther";
      return plain(STATES.unscannable, "unscannable", [t(`vulns.badge.unscannable.${key}`)]);
    }
    case "agent_needed":
      return plain(STATES.agent_needed, "agent_needed", [t("vulns.badge.agent_needed.tooltip")]);
    default:
      // Unavailable, and anything this build has no words for (a vulnerable state with no counts too):
      // never clean.
      return plain(STATES.unavailable, "unavailable", [t("vulns.badge.unavailable.tooltip")]);
  }
}

// VulnBadge is the one place a vulnerability state is drawn (D-07): an outline badge with an icon and
// words, from the server's state and fields alone. It fetches nothing and works out no band, verdict
// or staleness; the tone sits on the icon only. The tooltip is also the description a keyboard or
// screen-reader user gets (aria-describedby), and a tap opens it in a popover, since a tooltip ignores
// touch. Only a vulnerable badge (and clean, where the header asks) is a link, to the Vulnerabilities page
// filtered to the environment; the rest are focusable spans.
export function VulnBadge(props: VulnBadgeProps) {
  const t = useT();
  const now = useNow();
  const descriptionId = useId();
  const [tip, setTip] = useState(false);
  const [pop, setPop] = useState(false);
  const view = viewOf(t, props, now);
  const Glyph = view.style.icon;
  const short = props.form === "short" && view.shortLabel !== view.label;
  const glyph = (
    <Glyph
      className={cn(view.style.tone)}
      aria-hidden="true"
      data-testid={`vuln-icon-${view.style.iconId}`}
    />
  );
  const settingsText = t("vulns.badge.stale_db.checkSettings");
  // One string for the description: the lines in their order, with the Settings sentence last.
  const description = [...view.lines, ...(view.settings ? [settingsText] : [])].join(" ");

  const lines = (): ReactNode => (
    <>
      {view.lines.map((line) => (
        <span key={line} className="block">
          {line}
        </span>
      ))}
      {view.settings ? (
        <span className="block">
          {props.canReadSettings ? (
            <Link to="/settings/vulnerabilities" className="underline underline-offset-2">
              {settingsText}
            </Link>
          ) : (
            settingsText
          )}
        </span>
      ) : null}
    </>
  );

  if (view.link) {
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <Badge
            asChild
            variant="outline"
            className={cn("cursor-pointer hover:bg-muted", props.className)}
          >
            <Link
              to="/vulnerabilities"
              search={{ env: props.envId, q: props.q }}
              aria-describedby={descriptionId}
              aria-label={short ? view.label : undefined}
              data-testid="vuln-badge"
            >
              {glyph}
              {short ? view.shortLabel : view.label}
            </Link>
          </Badge>
        </TooltipTrigger>
        <TooltipContent className="flex-col items-start break-words">{lines()}</TooltipContent>
        <span id={descriptionId} className="sr-only">
          {description}
        </span>
      </Tooltip>
    );
  }

  const quiet = props.state === "clean";
  const trigger = quiet ? (
    <span
      // biome-ignore lint/a11y/noNoninteractiveTabindex: the tooltip must open on keyboard focus (UI-SPEC accessibility)
      tabIndex={0}
      className={cn(
        "inline-flex items-center gap-1 rounded-sm text-xs whitespace-nowrap focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none",
        props.className,
      )}
      aria-describedby={descriptionId}
      data-testid="vuln-badge"
    >
      {glyph}
      {view.label}
    </span>
  ) : (
    <Badge
      variant="outline"
      tabIndex={0}
      className={props.className}
      aria-describedby={descriptionId}
      data-testid="vuln-badge"
    >
      {glyph}
      {view.label}
    </Badge>
  );

  return (
    <Popover open={pop} onOpenChange={setPop}>
      <Tooltip open={tip && !pop} onOpenChange={setTip}>
        <TooltipTrigger asChild>
          <PopoverTrigger asChild>{trigger}</PopoverTrigger>
        </TooltipTrigger>
        <TooltipContent className="flex-col items-start break-words">{lines()}</TooltipContent>
        <span id={descriptionId} className="sr-only">
          {description}
        </span>
      </Tooltip>
      <PopoverContent className="w-64 gap-1 p-2 text-xs">{lines()}</PopoverContent>
    </Popover>
  );
}
