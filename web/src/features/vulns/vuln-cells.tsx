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

// stackHasNoContainers says whether a stack's own engine read shows no container of it (D-27: the chip
// rates only what the stack runs). servicesTotal is the engine's count of the stack's services, left out
// when the stack has had no operation or the engine could not be read, so an unread engine never gives
// true. not_deployed means no deploy has put anything on the engine, or a removal took it all off. A
// stopped stack keeps its services (scaled to 0) or its exited containers, so its servicesTotal stays
// above 0 and it never reads true. servicesRunning is not used: it counts only services with every task
// running, so 0 does not mean no container runs.
//
// The not_deployed branch is the one place this rests on TierPlan's own record rather than an engine
// count, and the server does not read the engine for such a stack. The residual assumption: nothing
// outside TierPlan has started a container under the stack's namespace or project label, with an image
// the summary does not list, since the stack's creation or removal (create refuses a clashing name, and a
// foreign stack comes in only through adoption, which reads deployed until TierPlan removes it). If one
// has, the stack reads "No running images" until its next operation.
export function stackHasNoContainers(stack: { state: string; servicesTotal?: number }): boolean {
  return stack.state === "not_deployed" || stack.servicesTotal === 0;
}

// RollupBadge draws a row of the summary: the row's own fields, as the server sent them. When the server
// listed none, the badge reads "No running images" if the caller's own data says the stack holds no
// container, and not scanned otherwise.
function RollupBadge({
  envId,
  row,
  form,
  linkClean,
  noContainers,
}: {
  envId: string;
  row: VulnRollup | null;
  form: "long" | "short";
  linkClean?: boolean;
  noContainers?: boolean;
}) {
  const perms = useBadgePermissions(envId);
  if (!row) {
    return <VulnBadge state={noContainers ? "no_images" : "not_scanned"} form={form} {...perms} />;
  }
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
  // Only a stack passes it: the stack's own engine read shows no container (stackHasNoContainers), so
  // with no row the badge reads "No running images". A service or a container with no row reads not
  // scanned, since a service whose images the summary leaves out can still run tasks.
  noContainers?: boolean;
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
  noContainers,
}: VulnRollupCellProps) {
  const allowed = usePermission("images.read", envId);
  const select = useMemo(() => rollupSelector(kind, name, id), [kind, name, id]);
  const summary = useVulnSummary(envId, select, { enabled: allowed });
  if (!allowed) return <span className="text-muted-foreground">{DASH}</span>;
  if (summary.isError) return <VulnBadge state="unavailable" />;
  if (!summary.data) return <LoadingBadge />;
  return (
    <RollupBadge
      envId={envId}
      row={summary.data.row}
      form={form}
      linkClean={linkClean}
      noContainers={kind === "stack" && noContainers}
    />
  );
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
