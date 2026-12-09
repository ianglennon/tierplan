// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMemo } from "react";

import { rollupSelector, useVulnSummary, type VulnRollup } from "@/api/vulns";
import { Skeleton } from "@/components/ui/skeleton";
import { VulnBadge } from "@/features/vulns/vuln-badge";
import { usePermission } from "@/hooks/use-me";

// The cells of a list read their badge from the one summary of the environment (D-09), pick their row
// with a select, and hand the server's fields to VulnBadge. While the answer is on its way the cell is a
// Skeleton, and when it failed the cell says unavailable: neither is ever drawn as clean.

const DASH = "—";

// LoadingBadge stands in for a badge whose summary is on its way: no words, hidden from assistive technology.
function LoadingBadge() {
  return <Skeleton className="h-4 w-16" aria-hidden="true" data-testid="vuln-badge-loading" />;
}

// RollupBadge draws a row of the summary: the row's own fields, or not scanned when the server listed none.
function RollupBadge({ row }: { row: VulnRollup | null }) {
  if (!row) return <VulnBadge state="not_scanned" />;
  return <VulnBadge state={row.state} verdict={row.verdict} dbLevel={row.dbLevel} />;
}

interface VulnRollupCellProps {
  // The environment the row is on: the cross-environment lists carry it on every row, so the cells of
  // one environment share one request.
  envId: string;
  kind: "stack" | "service" | "container";
  // The stack's or service's name.
  name?: string;
  // The container's ID.
  id?: string;
}

// VulnRollupCell is the badge of a stack, a service or a container row, from the environment's summary.
// Someone who may not read images on the environment sees a dash, since the summary is not theirs to ask for.
export function VulnRollupCell({ envId, kind, name, id }: VulnRollupCellProps) {
  const allowed = usePermission("images.read", envId);
  const select = useMemo(() => rollupSelector(kind, name, id), [kind, name, id]);
  const summary = useVulnSummary(envId, select, { enabled: allowed });
  if (!allowed) return <span className="text-muted-foreground">{DASH}</span>;
  if (summary.isError) return <VulnBadge state="unavailable" />;
  if (!summary.data) return <LoadingBadge />;
  return <RollupBadge row={summary.data.row} />;
}
