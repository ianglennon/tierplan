// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { StackReviewImage } from "@/api/stacks";
import { Skeleton } from "@/components/ui/skeleton";
import { VulnBadge } from "@/features/vulns/vuln-badge";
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
}

// The caption under the badge, by the server's state: what will happen at the switch. A verdict, a stale
// database and an unavailable read have no caption of their own (the badge's words and tooltip say it).
function captionKey(state: ReviewVuln["state"]): string | undefined {
  switch (state) {
    case "not_scanned":
      return "vulnsGate.review.notScanned";
    case "agent_needed":
      return "vulnsGate.review.agentNeeded";
    case "failed":
    case "unscannable":
      return "vulnsGate.review.couldntScan";
    default:
      return undefined;
  }
}

// ReviewVerdictCell is the Vulnerabilities cell of a review row (UI-SPEC S5). It draws the long-form
// badge of the Vulnerabilities page from the server's state and fields, and a plain sentence under it. It
// works out no state or count of its own.
export function ReviewVerdictCell({ vuln, envId, loading }: ReviewVerdictCellProps) {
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
  const key = captionKey(vuln.state);
  return (
    <div className="flex min-w-0 flex-col items-start gap-1">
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
      {key ? (
        <span className="min-w-0 text-xs break-words whitespace-normal text-muted-foreground">
          {t(key)}
        </span>
      ) : null}
    </div>
  );
}
