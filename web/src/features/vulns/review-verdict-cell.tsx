// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Ban } from "lucide-react";
import { useId, useState } from "react";

import type { StackReviewImage } from "@/api/stacks";
import { Badge } from "@/components/ui/badge";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Skeleton } from "@/components/ui/skeleton";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { thresholdText, VulnBadge } from "@/features/vulns/vuln-badge";
import { useBadgePermissions } from "@/features/vulns/vuln-cells";
import { useT } from "@/i18n/use-t";

// What the review says about one incoming image: the server's stored answer, never scanned or pulled
// for it.
export type ReviewVuln = NonNullable<StackReviewImage["vuln"]>;

interface ReviewVerdictCellProps {
  // The row's stored verdict. Absent when scanning is off or the API gave none: the cell says Not checked.
  vuln?: ReviewVuln;
  // The environment the badge links to and reads permissions in.
  envId: string;
  // The review is on its way: a placeholder, not a state.
  loading?: boolean;
  // The environment's gate, from the review: whether findings at or above the threshold refuse a deploy. Absent
  // for a review that is never gated (roll back, restore), which then draws no marker.
  blocking?: boolean;
  // The block threshold as a score, for the marker's tooltip.
  threshold?: number;
}

// WouldBlockMarker is the outline "Would be blocked" mark beside the badge (UI-SPEC S5, D-25). It is the
// server's advisory flag for the stored verdict; the deploy's own scan decides. The tooltip is also the
// description a keyboard user gets, and a tap opens it in a popover, since a tooltip ignores touch.
function WouldBlockMarker({ threshold }: { threshold?: number }) {
  const t = useT();
  const descriptionId = useId();
  const [tip, setTip] = useState(false);
  const [pop, setPop] = useState(false);
  const text = t("vulnsGate.review.wouldBlockTooltip", { threshold: thresholdText(t, threshold) });
  return (
    <Popover open={pop} onOpenChange={setPop}>
      <Tooltip open={tip && !pop} onOpenChange={setTip}>
        <TooltipTrigger asChild>
          <PopoverTrigger asChild>
            <Badge
              variant="outline"
              tabIndex={0}
              aria-describedby={descriptionId}
              data-testid="would-block-marker"
            >
              <Ban aria-hidden="true" className="text-status-offline-text" />
              {t("vulnsGate.review.wouldBlock")}
            </Badge>
          </PopoverTrigger>
        </TooltipTrigger>
        <TooltipContent className="flex-col items-start break-words">{text}</TooltipContent>
        <span id={descriptionId} className="sr-only">
          {text}
        </span>
      </Tooltip>
      <PopoverContent className="w-64 gap-1 p-2 text-xs">{text}</PopoverContent>
    </Popover>
  );
}

// The caption under the badge, by the server's state: what will happen at the switch. A verdict, a stale
// database and an unavailable read have no caption of their own (the badge's words and tooltip say it).
function captionKey(state: ReviewVuln["state"], blocking: boolean): string | undefined {
  switch (state) {
    case "not_scanned":
      return "vulnsGate.review.notScanned";
    case "agent_needed":
      return "vulnsGate.review.agentNeeded";
    case "unscannable":
      // With blocking on the switch is refused unless overridden; with it off the deploy tries again.
      return blocking ? "vulnsGate.review.couldntScanBlocking" : "vulnsGate.review.couldntScan";
    case "failed":
      return "vulnsGate.review.couldntScan";
    default:
      return undefined;
  }
}

// ReviewVerdictCell is the Vulnerabilities cell of a review row (UI-SPEC S5). It draws the long-form
// badge of the Vulnerabilities page from the server's state and fields, and a plain sentence under it. It
// works out no state or count of its own.
export function ReviewVerdictCell({
  vuln,
  envId,
  loading,
  blocking,
  threshold,
}: ReviewVerdictCellProps) {
  const t = useT();
  const perms = useBadgePermissions(envId);
  if (loading) return <Skeleton aria-hidden="true" className="h-4 w-16" />;
  if (!vuln) {
    return (
      <span className="text-xs text-muted-foreground">{t("vulnsGate.review.notChecked")}</span>
    );
  }
  if (vuln.state === "unchanged") {
    return <span className="text-xs text-muted-foreground">{t("vulnsGate.review.unchanged")}</span>;
  }
  const key = captionKey(vuln.state, blocking === true);
  return (
    <div className="flex min-w-0 flex-col items-start gap-1">
      <div className="flex min-w-0 flex-wrap items-center gap-1">
        <VulnBadge
          // An unreadable stored state is never drawn as anything else.
          state={vuln.state === "unavailable" ? "unavailable" : vuln.badge.state}
          reason={vuln.badge.reason}
          verdict={vuln.verdict}
          dbLevel={vuln.badge.dbLevel}
          dbAgeDays={vuln.badge.dbAgeDays}
          scannedAt={vuln.scannedAt}
          envId={envId}
          form="long"
          {...perms}
        />
        {blocking && vuln.wouldBlock ? <WouldBlockMarker threshold={threshold} /> : null}
      </div>
      {key ? (
        <span className="min-w-0 text-xs break-words whitespace-normal text-muted-foreground">
          {t(key)}
        </span>
      ) : null}
    </div>
  );
}
