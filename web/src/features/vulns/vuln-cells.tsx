// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMemo } from "react";

import {
  imageSelector,
  rollupSelector,
  useVulnImages,
  useVulnSummary,
  type VulnImage,
  type VulnRollup,
} from "@/api/vulns";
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

// What a badge needs from the person looking at it: whether they may read Settings (the link in a stale
// database tooltip) and scan the environment (the hint under Not scanned). The server checks both again.
export function useBadgePermissions(envId: string) {
  return {
    canReadSettings: usePermission("settings.read"),
    canScan: usePermission("vulns.scan", envId),
  };
}

// RollupBadge draws a row of the summary: the row's own fields, or not scanned when the server listed none.
function RollupBadge({
  envId,
  row,
  form,
  linkClean,
}: {
  envId: string;
  row: VulnRollup | null;
  form: "long" | "short";
  linkClean?: boolean;
}) {
  const perms = useBadgePermissions(envId);
  if (!row) return <VulnBadge state="not_scanned" form={form} {...perms} />;
  return (
    <VulnBadge
      state={row.state}
      reason={row.reason}
      verdict={row.verdict}
      coverage={row.coverage}
      failCode={row.failCode}
      nextRetry={row.nextRetry}
      dbLevel={row.dbLevel}
      dbAgeDays={row.dbAgeDays}
      scannedAt={row.scannedAt}
      images={row.images}
      envId={envId}
      form={form}
      linkClean={linkClean}
      {...perms}
    />
  );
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
  // The long words of the counts, or the sum in a narrow cell.
  form?: "long" | "short";
  // Make a clean badge a link to the Vulnerabilities page too, as the detail headers do.
  linkClean?: boolean;
}

// VulnRollupCell is the badge of a stack, a service or a container row, from the environment's summary.
// Someone who may not read images on the environment sees a dash, since the summary is not theirs to ask for.
export function VulnRollupCell({
  envId,
  kind,
  name,
  id,
  form = "long",
  linkClean,
}: VulnRollupCellProps) {
  const allowed = usePermission("images.read", envId);
  const select = useMemo(() => rollupSelector(kind, name, id), [kind, name, id]);
  const summary = useVulnSummary(envId, select, { enabled: allowed });
  if (!allowed) return <span className="text-muted-foreground">{DASH}</span>;
  if (summary.isError) return <VulnBadge state="unavailable" />;
  if (!summary.data) return <LoadingBadge />;
  return <RollupBadge envId={envId} row={summary.data.row} form={form} linkClean={linkClean} />;
}

// The environment's own badge, from the same summary the rows read: the dashboard's tile and the page
// headers mount it. The roll-up covers the images containers use.
export function VulnEnvironmentBadge({
  envId,
  form = "long",
}: {
  envId: string;
  form?: "long" | "short";
}) {
  const allowed = usePermission("images.read", envId);
  const select = useMemo(() => rollupSelector("environment"), []);
  const summary = useVulnSummary(envId, select, { enabled: allowed });
  if (!allowed) return <span className="text-muted-foreground">{DASH}</span>;
  if (summary.isError) return <VulnBadge state="unavailable" />;
  if (!summary.data) return <LoadingBadge />;
  return <RollupBadge envId={envId} row={summary.data.row} form={form} />;
}

// ImageBadge draws an image of the list: its badge state and the fields the server gave it. An image the
// list does not hold reads not scanned.
function ImageBadge({
  envId,
  image,
  form,
  linkClean,
  q,
}: {
  envId: string;
  image: VulnImage | null;
  form: "long" | "short";
  linkClean?: boolean;
  q?: string;
}) {
  const perms = useBadgePermissions(envId);
  if (!image) return <VulnBadge state="not_scanned" form={form} {...perms} />;
  return (
    <VulnBadge
      state={image.badge.state}
      reason={image.badge.reason || image.reason}
      verdict={image.verdict}
      failCode={image.code}
      nextRetry={image.nextRetry}
      dbLevel={image.badge.dbLevel}
      dbAgeDays={image.badge.dbAgeDays}
      scannedAt={image.scannedAt}
      envId={envId}
      q={q}
      form={form}
      linkClean={linkClean}
      {...perms}
    />
  );
}

// VulnImageCell is the badge of a row of the image list: the image whose engine IDs include imageId,
// picked from the environment's one list of images. Every row of the list shares that request.
export function VulnImageCell({
  envId,
  imageId,
  form = "long",
  linkClean,
  q,
}: {
  envId: string;
  imageId: string;
  form?: "long" | "short";
  // Make a clean badge a link too, as the detail header does, and the search text the page opens with.
  linkClean?: boolean;
  q?: string;
}) {
  const allowed = usePermission("images.read", envId);
  const select = useMemo(() => imageSelector(imageId), [imageId]);
  const images = useVulnImages(envId, select, { enabled: allowed });
  if (!allowed) return <span className="text-muted-foreground">{DASH}</span>;
  if (images.isError) return <VulnBadge state="unavailable" />;
  if (!images.data) return <LoadingBadge />;
  return (
    <ImageBadge envId={envId} image={images.data.image} form={form} linkClean={linkClean} q={q} />
  );
}
