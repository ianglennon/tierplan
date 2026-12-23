// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Ellipsis, TriangleAlert } from "lucide-react";
import { type ReactNode, useEffect, useId, useMemo, useRef, useState } from "react";

import { environmentsQuery } from "@/api/environments";
import { useAllReadOnly } from "@/api/pulls";
import { type ImageFilters, type ImageRow, imagesQuery } from "@/api/resources";
import { NoPermission } from "@/components/full-page-state";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { NewItemsPill } from "@/components/new-items-pill";
import { RelativeTime } from "@/components/relative-time";
import { StatusDot } from "@/components/status-dot";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyTitle,
} from "@/components/ui/empty";
import { Label } from "@/components/ui/label";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { type BulkReport, BulkResultDialog } from "@/features/containers/bulk-result-dialog";
import { SearchBox } from "@/features/containers/container-list";
import { MAX_QUERY } from "@/features/containers/list-search";
import { PendingContext, usePendingRows } from "@/features/containers/pending";
import { NodesBanner } from "@/features/environments/nodes-banner";
import { DeleteImagesDialog, type DeleteImageTarget } from "@/features/images/delete-images-dialog";
import { firstHeld, heldFull, heldShort } from "@/features/images/held-reason";
import { ImageNodesCell } from "@/features/images/image-nodes-cell";
import { inUseWhat } from "@/features/images/in-use";
import { ImageListNotices } from "@/features/images/list-notices";
import { RemoveImageDialog } from "@/features/images/remove-image-dialog";
import { UntagDialog } from "@/features/images/untag-dialog";
import { usedWhat } from "@/features/images/used-by";
import { PullDialog, PullImageButton } from "@/features/pulls/pull-dialog";
import { BulkBar } from "@/features/resources/bulk-bar";
import { useFrozenRows } from "@/features/resources/frozen-rows";
import {
  type Column,
  NodeSelect,
  ResourceTable,
  type RowState,
  SelectCheckbox,
  type TableSelect,
  TruncatedText,
} from "@/features/resources/resource-table";
import { useChosenKeys, useSelection } from "@/features/resources/selection";
import { STATUS_CHIP_ROW } from "@/features/resources/status-chips";
import {
  nodeRowKey,
  nodeSearchSchema,
  useEnvIsSwarm,
  useNodeColumn,
} from "@/features/resources/swarm-lists";
import { useEnvName } from "@/features/resources/use-env-name";
import { AgentNeededStrip } from "@/features/vulns/agent-needed";
import { VulnImageCell } from "@/features/vulns/vuln-cells";
import { usePermission } from "@/hooks/use-me";
import { useNeeds } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";
import { everyPage } from "@/lib/every-page";
import { formatBytes } from "@/lib/format";
import { toastError, toastInfo } from "@/lib/toast";
import { z } from "@/lib/zod-config";

// A chip that is on. A router reads `dangling=1` as the number 1, so both it and the text are
// taken.
const chipSchema = z
  .union([z.literal(1), z.literal("1")])
  .transform(() => 1 as const)
  .optional()
  .catch(undefined);

// The images route's search (UI-SPEC "Screens"): the node, the search text, the Dangling and
// Unused chips and how a swarm's rows are grouped. Every value that does not fit is dropped,
// not sent.
export const imageSearchSchema = nodeSearchSchema.extend({
  q: z.string().min(1).max(MAX_QUERY).optional().catch(undefined),
  dangling: chipSchema,
  unused: chipSchema,
  view: z
    .enum(["merged", "node"])
    .transform((v) => (v === "node" ? ("node" as const) : undefined))
    .optional()
    .catch(undefined),
});

export type ImageSearch = z.output<typeof imageSearchSchema>;

// A change to the search: a key set to undefined leaves the URL.
export type ImageSearchPatch = { [K in keyof ImageSearch]?: ImageSearch[K] | undefined };

// The engine reports an untagged image as "<none>" or "<none>:<none>".
const isNone = (tag: string) => tag === "<none>" || tag === "<none>:<none>";

// The key of a row in the list: a merged swarm row has no node of its own.
const rowKeyOf = (i: ImageRow) => nodeRowKey(i.nodeId, i.id);

// What the pending mark compares: it differs once the list shows the row changed (a node lost
// the image, or something started using it).
const pendingFingerprint = (i: ImageRow) =>
  `${(i.nodes ?? []).map((n) => n.nodeId).join(",")}|${i.usedByContainers}|${i.usedByServices}`;

// What the frozen list compares to see a row changed in place, the reason a copy is held
// included.
const fingerprintOf = (i: ImageRow) =>
  [
    (i.repoTags ?? []).join(","),
    i.size,
    i.usedByContainers,
    i.usedByServices,
    (i.nodes ?? []).map((n) => `${n.nodeId}:${n.containers}:${n.blocked?.code ?? ""}`).join(","),
  ].join("|");

// A row can go in a bulk delete when at least one of its copies can, tagged or dangling (D-12).
// Which copies those are is the server's word: it sends blocked on the ones it would keep.
const selectable = (i: ImageRow) => (i.nodes ?? []).some((n) => !n.blocked);

type Translate = ReturnType<typeof useT>;

// Why a row that cannot be ticked is held, in full. When its nodes are held for different
// reasons it says the first in D-01's order and on which node.
function heldSentence(t: Translate, item: ImageRow): string | undefined {
  const first = firstHeld(item);
  if (!first) return undefined;
  // The sentences without their node, which is what tells two reasons apart.
  const reasons = new Set(
    (item.nodes ?? []).map((n) => (n.blocked ? heldFull(t, n.blocked, "") : "")),
  );
  const reason = heldFull(t, first.held, first.node);
  return reasons.size > 1 ? t("images.list.heldOn", { node: first.node, reason }) : reason;
}

// The short reason under Used by, of a row that cannot be ticked. Nothing when the first line
// already counts the container or the service that holds it.
function heldLine(t: Translate, item: ImageRow): string | undefined {
  if (selectable(item)) return undefined;
  const held = firstHeld(item)?.held;
  if (!held) return undefined;
  const kind = held.code === "image_in_use" ? held.users?.[0]?.kind : undefined;
  if (kind === "container" && item.usedByContainers > 0) return undefined;
  if (kind === "service" && item.usedByServices > 0) return undefined;
  return heldShort(t, held);
}

// checkedOf is a checkbox's state from a selection's.
function checkedOf(state: "checked" | "mixed" | "unchecked"): boolean | "indeterminate" {
  return state === "checked" ? true : state === "mixed" ? "indeterminate" : false;
}

// ReadOnlyAlert is the warning above the table when the owner of every node's host turned
// writes off: images can be looked at, not pulled or removed (D-30).
function ReadOnlyAlert({ envId }: { envId: string }) {
  const t = useT();
  if (!useAllReadOnly(envId)) return null;
  return (
    <Alert variant="warning">
      <TriangleAlert aria-hidden="true" />
      <AlertDescription className="text-foreground">{t("pulls.readOnly.alert")}</AlertDescription>
    </Alert>
  );
}

// ImageCell is the first tag in mono, then "+n" with a tooltip listing the rest; an untagged
// image is Untagged in muted with the outline badge Dangling. The whole cell opens the image's
// page, which reads every node that has it.
function ImageCell({ envId, item, perNode }: { envId: string; item: ImageRow; perNode: boolean }) {
  const t = useT();
  const tags = (item.repoTags ?? []).filter((tag) => !isNone(tag));
  const [first, ...rest] = tags;
  return (
    <span className="flex min-w-0 items-center gap-2">
      <Link
        to="/env/$envId/images/$imageId"
        params={{ envId, imageId: item.id }}
        search={{ node: perNode ? item.nodeId || undefined : undefined }}
        className="block min-w-0 rounded-sm text-accent-ink hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
      >
        {first ? (
          <TruncatedText mono className="max-w-80">
            {first}
          </TruncatedText>
        ) : (
          <span className="text-muted-foreground">{t("images.list.untagged")}</span>
        )}
      </Link>
      {first === undefined ? (
        <Badge variant="outline" className="shrink-0">
          {t("images.list.dangling.badge")}
        </Badge>
      ) : null}
      {rest.length > 0 ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <button
              type="button"
              className="shrink-0 cursor-help rounded-sm text-xs text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              aria-label={t("images.list.moreNames", { names: rest.join(", ") })}
            >
              {t("images.list.more", { count: rest.length })}
            </button>
          </TooltipTrigger>
          <TooltipContent className="flex flex-col gap-0.5 font-mono text-xs break-all">
            {rest.map((name) => (
              <span key={name}>{name}</span>
            ))}
          </TooltipContent>
        </Tooltip>
      ) : null}
    </span>
  );
}

// ImageRowActions is the row's menu: Open, Pull again…, Remove… and, when the image has two or
// more names, Untag…. Remove… is unavailable, with the reason, for a caller who may not, on a
// read-only host, and while something uses the image on every node that has it; Untag… is
// allowed while the image is in use, because the image stays under its other names (D-28,
// D-29, D-30).
function ImageRowActions({
  envId,
  item,
  swarm,
  perNode,
  hostName,
  disabled,
  onOpenChange,
}: {
  envId: string;
  item: ImageRow;
  swarm: boolean;
  perNode: boolean;
  hostName: string;
  // The row is waiting on a removal: its menu cannot be opened.
  disabled?: boolean;
  // Told whether a menu or a dialog of the row is open, so the list holds still under it.
  onOpenChange?: (open: boolean) => void;
}) {
  const t = useT();
  const remove = useNeeds("images.delete", envId);
  const pull = useNeeds("images.pull", envId);
  const tags = (item.repoTags ?? []).filter((tag) => !isNone(tag));
  const short = item.shortId || item.id.replace(/^sha256:/, "").slice(0, 12);
  const name = tags[0] ?? short;
  const holders = item.nodes ?? [];
  const blockedEverywhere =
    item.usedByServices > 0 || (holders.length > 0 && holders.every((n) => n.containers > 0));
  const changeReason = remove.reason ?? (item.readOnly ? t("pulls.readOnly.reason") : undefined);
  const removeReason =
    changeReason ??
    (blockedEverywhere
      ? t("images.remove.inUseReason", {
          what: inUseWhat(t, item.usedByContainers, item.usedByServices),
        })
      : undefined);
  const pullReason = pull.reason ?? (item.readOnly ? t("pulls.readOnly.reason") : undefined);
  const [menuOpen, setMenuOpen] = useState(false);
  const [dialog, setDialog] = useState<"pull" | "remove" | "untag" | null>(null);
  // Set when an item was chosen, so the menu does not hand focus back to its button before the
  // dialog has opened.
  const chose = useRef(false);
  const canUntag = tags.length > 1;
  const reportOpen = useRef(onOpenChange);
  reportOpen.current = onOpenChange;
  const open = menuOpen || dialog !== null;
  useEffect(() => {
    reportOpen.current?.(open);
    return () => reportOpen.current?.(false);
  }, [open]);

  function choose(which: "pull" | "remove" | "untag") {
    chose.current = true;
    setDialog(which);
  }

  const item_ = (label: string, onSelect: () => void, destructive = false) => (
    <DropdownMenuItem
      className="max-md:min-h-11"
      variant={destructive ? "destructive" : "default"}
      onSelect={onSelect}
    >
      {label}
    </DropdownMenuItem>
  );

  return (
    <>
      <DropdownMenu open={menuOpen} onOpenChange={setMenuOpen}>
        <DropdownMenuTrigger asChild>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="max-md:size-11"
            disabled={disabled}
            aria-label={t("actions.menu.label", { name })}
          >
            <Ellipsis aria-hidden="true" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent
          align="end"
          onCloseAutoFocus={(event) => {
            if (!chose.current) return;
            chose.current = false;
            event.preventDefault();
          }}
        >
          <DropdownMenuItem asChild className="max-md:min-h-11">
            <Link
              to="/env/$envId/images/$imageId"
              params={{ envId, imageId: item.id }}
              search={{ node: perNode ? item.nodeId || undefined : undefined }}
            >
              {t("actions.menu.open")}
            </Link>
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          {tags.length > 0 ? (
            <NeedsTooltip reason={pullReason}>
              {item_(t("images.menu.pull"), () => choose("pull"))}
            </NeedsTooltip>
          ) : null}
          <NeedsTooltip reason={removeReason}>
            {item_(t("images.remove.action"), () => choose("remove"), true)}
          </NeedsTooltip>
          {canUntag ? (
            <NeedsTooltip reason={changeReason}>
              {item_(t("images.untag.action"), () => choose("untag"))}
            </NeedsTooltip>
          ) : null}
        </DropdownMenuContent>
      </DropdownMenu>
      {remove.allowed ? (
        <RemoveImageDialog
          envId={envId}
          imageId={item.id}
          name={name}
          nodes={holders.map((n) => ({ nodeId: n.nodeId, name: n.name }))}
          swarm={swarm}
          open={dialog === "remove"}
          onClose={() => setDialog(null)}
        />
      ) : null}
      {remove.allowed && canUntag ? (
        <UntagDialog
          envId={envId}
          imageId={item.id}
          names={tags}
          // The row knows the names of the image, not which node has which; a node without a
          // name answers not found for it.
          nodes={holders.map((n) => ({ nodeId: n.nodeId, name: n.name, tags }))}
          swarm={swarm}
          open={dialog === "untag"}
          onClose={() => setDialog(null)}
        />
      ) : null}
      {pull.allowed && tags.length > 0 ? (
        <PullDialog
          envId={envId}
          open={dialog === "pull"}
          onOpenChange={(open) => setDialog(open ? "pull" : null)}
          initialRef={name}
          hostName={hostName}
          swarm={swarm}
        />
      ) : null}
    </>
  );
}

interface ImageListProps {
  envId: string;
  // The route's validated search, and the way to change it: a key set to undefined leaves the
  // URL. Changes replace the history entry.
  search: ImageSearch;
  onSearchChange: (patch: ImageSearchPatch) => void;
}

// ImageList is the images list of an environment. On a swarm it merges the node copies of an
// image by its ID, with a Nodes cell that says where it is, or lists one row per node copy
// (Group by node); the search, the chips and the node filter run on the server before its
// 500-row cap, and each row says what uses the image and, when a bulk delete would keep it, why
// (D-12, D-13, RES-09).
export function ImageList({ envId, search, onSearchChange }: ImageListProps) {
  const t = useT();
  const key = "dashboard.lists.images";
  const viewId = useId();
  const allowed = usePermission("images.read", envId);
  const swarm = useEnvIsSwarm(envId);
  const nodeColumn = useNodeColumn<ImageRow>();
  const node = swarm ? search.node : undefined;
  const perNode = swarm && search.view === "node";
  const dangling = search.dangling !== undefined;
  const unused = search.unused !== undefined;
  const query = useQuery({
    ...imagesQuery(envId, {
      node,
      q: search.q,
      dangling,
      unused,
      view: perNode ? "node" : "merged",
    }),
    enabled: allowed,
  });
  const data = query.data;
  const envName = useEnvName(envId);
  // Whether the server's own socket is the whole environment: the scanner has no agent beside it, so the
  // badges read Agent needed and the strip says why. Nothing is drawn until the environment is known, and
  // a failed read of it draws nothing, so the strip never flashes or guesses (T-34-37).
  const { data: environments } = useQuery(environmentsQuery);
  const localHost = environments?.items?.find((e) => e.id === envId)?.kind === "local";
  const missing = t("dashboard.time.missing");
  const filtered = Boolean(search.q) || dangling || unused || node !== undefined;
  const clearFilters = () =>
    onSearchChange({ q: undefined, dangling: undefined, unused: undefined, node: undefined });
  const queryClient = useQueryClient();
  const view = perNode ? "node" : "merged";
  const remove = useNeeds("images.delete", envId);

  // Rows with a menu or a dialog open hold the list still, and so do rows chosen for a bulk
  // delete (D-05): a row that moved between choosing it and pressing the button would be the
  // wrong one. Changed rows still update in place; new ones wait behind the pill.
  const [openRows, setOpenRows] = useState<ReadonlySet<string>>(() => new Set());
  const setRowOpen = (key: string, isOpen: boolean) =>
    setOpenRows((prev) => {
      if (prev.has(key) === isOpen) return prev;
      const next = new Set(prev);
      if (isOpen) next.add(key);
      else next.delete(key);
      return next;
    });
  const chosen = useChosenKeys<string>();
  const sorted = useMemo(() => data?.items ?? [], [data]);
  const resetKey = [envId, node, search.q, dangling, unused, view].join("\u0000");
  const frozen = useFrozenRows(sorted, {
    frozen: openRows.size > 0 || chosen[0].size > 0,
    getKey: rowKeyOf,
    fingerprint: fingerprintOf,
    // Rows of the previous filters, kept on screen while the new ones load, are not an
    // earlier answer to this question.
    ready: data !== undefined && !query.isPlaceholderData,
    resetKey,
  });
  const shownRows = useMemo(() => frozen.rows.map((r) => r.row), [frozen.rows]);
  const rowStates = useMemo(() => {
    const out = new Map<string, RowState>();
    for (const r of frozen.rows) {
      if (r.changed || r.added || r.removed) {
        out.set(rowKeyOf(r.row), {
          changed: r.changed,
          added: r.added,
          removed: r.removed,
          leaving: r.leaving,
        });
      }
    }
    return out;
  }, [frozen.rows]);
  const {
    pending,
    api: pendingApi,
    announcement,
  } = usePendingRows(shownRows, { getKey: rowKeyOf, fingerprint: pendingFingerprint });

  // The rows "Select all" read that the list does not show, past its 500-row cap or waiting
  // behind the pill. They belong to the filters they were read with.
  const [extra, setExtra] = useState<ImageRow[]>([]);
  // The keys that read found, chosen once the selection knows their rows.
  const wanted = useRef<string[]>([]);
  useEffect(() => {
    // A different list: what was read for the last one is no longer its.
    void resetKey;
    wanted.current = [];
    setExtra((prev) => (prev.length > 0 ? [] : prev));
  }, [resetKey]);

  // Which rows can be chosen: one with a copy that can go, not gone, not waiting on a removal.
  // A row already chosen stays chosen when its last free copy becomes held: the dialog then
  // lists it as skipped and sends nothing for it. The order a Shift range follows is the order
  // on screen.
  const byKey = useMemo(() => {
    const out = new Map(extra.map((r) => [rowKeyOf(r), r]));
    for (const r of shownRows) out.set(rowKeyOf(r), r);
    return out;
  }, [shownRows, extra]);
  const orderedKeys = useMemo(() => shownRows.map(rowKeyOf), [shownRows]);
  const selection = useSelection(
    {
      orderedKeys,
      isEligible: (key) => {
        const r = byKey.get(key);
        return (
          r !== undefined &&
          (selectable(r) || chosen[0].has(key)) &&
          !rowStates.get(key)?.removed &&
          !pending.has(key)
        );
      },
    },
    chosen,
  );
  const selectionRef = useRef(selection);
  selectionRef.current = selection;
  useEffect(() => {
    if (extra.length === 0 && wanted.current.length === 0) return;
    selectionRef.current.selectEvery(wanted.current);
    wanted.current = [];
  }, [extra]);

  // What the read below needs to know about the list as it is when the answer arrives, not as
  // it was when "Select all" was pressed.
  const latest = useRef({ resetKey, shownRows, rowStates, pending, openRows });
  latest.current = { resetKey, shownRows, rowStates, pending, openRows };
  const unmounted = useRef(false);
  useEffect(() => {
    unmounted.current = false;
    return () => {
      unmounted.current = true;
    };
  }, []);
  const reading = useRef(false);
  const [loadingAll, setLoadingAll] = useState(false);

  const [dialog, setDialog] = useState<{ rows: DeleteImageTarget[]; open: boolean }>({
    rows: [],
    open: false,
  });
  const [report, setReport] = useState<BulkReport | null>(null);
  const clearSelection = () => {
    selection.clear();
    setExtra([]);
  };
  // The chosen rows: those on screen in their order, then those the list does not show.
  const shownKeys = new Set(orderedKeys);
  const selectedRows = [...shownRows, ...extra.filter((r) => !shownKeys.has(rowKeyOf(r)))].filter(
    (r) => selection.isSelected(rowKeyOf(r)),
  );
  function openDelete(picked: readonly ImageRow[]) {
    setDialog({
      open: true,
      rows: picked.map((r) => ({
        rowKey: rowKeyOf(r),
        imageId: r.id,
        shortId: r.shortId || r.id.replace(/^sha256:/, "").slice(0, 12),
        names: (r.repoTags ?? []).filter((tag) => !isNone(tag)),
        fingerprint: pendingFingerprint(r),
        nodes: (r.nodes ?? []).map((n) => ({
          nodeId: n.nodeId,
          name: n.name,
          ...(n.blocked ? { blocked: n.blocked } : {}),
        })),
      })),
    });
  }
  // staleFrom says, of a read started now, whether its answer is no longer wanted: nobody is
  // looking at the list, it is another list, or the person has changed the selection since.
  const staleFrom = (started: number) => () =>
    unmounted.current ||
    latest.current.resetKey !== resetKey ||
    selectionRef.current.changes() !== started;
  // One page of the images, read now. A page that fails is not tried again: the reads that use
  // this take all pages or none.
  const readPage = (filters: ImageFilters) =>
    queryClient.fetchQuery({
      ...imagesQuery(envId, filters),
      staleTime: 0,
      gcTime: 0,
      retry: false,
    });
  // What tells a row from another when both were read at different times: merged, a swarm's row
  // is one image, and its key changes with the number of its copies.
  const identityOf = (i: ImageRow) => (perNode ? rowKeyOf(i) : i.id);

  // Remove… on rows the list does not show reads the pages again and builds the dialog from
  // that answer (D-13): gone rows drop out, and names and holds are the present ones. It reads
  // without the search and the chips, so a row they no longer match is there with its new name
  // or hold. A read that fails opens nothing.
  const preparing = useRef(false);
  const [readingAgain, setReadingAgain] = useState(false);
  async function startDelete() {
    const picked = selectedRows;
    if (picked.every((r) => shownKeys.has(rowKeyOf(r)))) {
      openDelete(picked);
      return;
    }
    if (preparing.current) return;
    preparing.current = true;
    setReadingAgain(true);
    const changed = staleFrom(selection.changes());
    // A menu or dialog of a row is where the person is now.
    const stale = () => changed() || latest.current.openRows.size > 0;
    try {
      const all = await everyPage(async (offset) => {
        if (stale()) throw new Error("the list changed");
        return readPage({ node, view, offset });
      }, rowKeyOf);
      if (stale()) return;
      const fresh = new Map(all.map((r) => [identityOf(r), r]));
      const now = picked.flatMap((r) => fresh.get(identityOf(r)) ?? []);
      const shown = new Set(latest.current.shownRows.map(rowKeyOf));
      // A row whose key changed stays chosen under its new one.
      wanted.current = now.map(rowKeyOf);
      setExtra(now.filter((r) => !shown.has(rowKeyOf(r))));
      if (now.length === 0) toastInfo(t("images.bulk.gone"));
      else openDelete(now);
    } catch {
      if (!stale()) toastError(t("images.bulk.readAgain"));
    } finally {
      preparing.current = false;
      setReadingAgain(false);
    }
  }

  // selectEvery adds every row that matches the filters and has a copy that can go to the
  // selection, the ones the list does not show included (D-12). It reads every page first, one
  // at a time, and chooses nothing from a read that did not finish.
  async function selectEvery() {
    if (reading.current) return;
    reading.current = true;
    setLoadingAll(true);
    // A change the person made to the selection while this read was out wins over it.
    const stale = staleFrom(selection.changes());
    try {
      const all = await everyPage(async (offset) => {
        // No further pages of a list nobody is looking at.
        if (stale()) throw new Error("the list changed");
        return readPage({ node, q: search.q, dangling, unused, view, offset });
      }, rowKeyOf);
      if (stale()) return;
      const now = latest.current;
      const keys = all
        .filter(selectable)
        .map(rowKeyOf)
        .filter((k) => !now.rowStates.get(k)?.removed && !now.pending.has(k));
      const shown = new Set(now.shownRows.map(rowKeyOf));
      // What was chosen before stays chosen, so its row is kept too when it is not shown.
      const keep = new Set([...selectionRef.current.selected, ...keys]);
      wanted.current = keys;
      setExtra(all.filter((r) => keep.has(rowKeyOf(r)) && !shown.has(rowKeyOf(r))));
    } catch {
      if (!stale()) toastError(t("images.bulk.selectEvery"));
    } finally {
      reading.current = false;
      setLoadingAll(false);
    }
  }
  const changesWaiting = frozen.heldCount + frozen.removedCount;

  const nodesColumn: Column<ImageRow> | null = !swarm
    ? null
    : perNode
      ? nodeColumn
      : {
          id: "nodes",
          header: t("images.list.columns.nodes"),
          className: "w-36 min-w-36",
          cell: (i) => {
            const copies = i.nodes ?? [];
            const free = copies.filter((n) => !n.blocked).length;
            return (
              <>
                <ImageNodesCell
                  item={i}
                  nodeRefs={data?.nodeRefs ?? []}
                  nodeCount={data?.nodeCount ?? 0}
                  notReporting={data?.notReporting}
                />
                {free > 0 && free < copies.length ? (
                  <span className="block text-xs text-muted-foreground">
                    {t("images.list.someCopies", { free, total: copies.length })}
                  </span>
                ) : null}
              </>
            );
          },
        };

  const columns: Column<ImageRow>[] = [
    {
      id: "image",
      header: t("images.list.columns.image"),
      className: "min-w-[240px]",
      cell: (i) => <ImageCell envId={envId} item={i} perNode={perNode} />,
    },
    {
      id: "id",
      header: t(`${key}.columns.id`),
      className: "w-32 min-w-32",
      cell: (i) => {
        const short = i.shortId || i.id.replace(/^sha256:/, "").slice(0, 12);
        return short ? <span className="font-mono text-xs">{short}</span> : missing;
      },
    },
    ...(nodesColumn ? [nodesColumn] : []),
    {
      id: "usedBy",
      header: t("images.list.columns.usedBy"),
      className: "w-48 min-w-48",
      cell: (i) => {
        if (pending.has(rowKeyOf(i))) {
          return (
            <span className="inline-flex items-center whitespace-nowrap" data-pending="remove">
              <StatusDot state="reconnecting" label={t("actions.pending.remove")} />
            </span>
          );
        }
        const held = heldLine(t, i);
        return (
          <>
            {i.usedByContainers + i.usedByServices > 0 ? (
              usedWhat(t, i.usedByContainers, i.usedByServices, swarm)
            ) : (
              <span className="text-muted-foreground">{t("images.notInUse")}</span>
            )}
            {held ? (
              <TruncatedText className="max-w-44 text-xs text-muted-foreground">
                {held}
              </TruncatedText>
            ) : null}
          </>
        );
      },
    },
    {
      id: "vulns",
      header: t("vulns.column"),
      className: "w-44 min-w-44",
      cell: (i) => <VulnImageCell envId={envId} imageId={i.id} form="long" />,
    },
    {
      id: "size",
      header: t(`${key}.columns.size`),
      className: "w-28 min-w-28 text-right",
      cell: (i) => <span className="tabular-nums">{i.size ? formatBytes(i.size) : missing}</span>,
    },
    {
      id: "created",
      header: t(`${key}.columns.created`),
      className: "w-[120px]",
      cell: (i) => <RelativeTime value={i.created} />,
    },
    {
      id: "actions",
      header: <span className="sr-only">{t("actions.column")}</span>,
      className: "w-11 px-1 text-end",
      cell: (i) => (
        <ImageRowActions
          envId={envId}
          item={i}
          swarm={swarm}
          perNode={perNode}
          hostName={envName}
          disabled={pending.has(rowKeyOf(i)) || Boolean(rowStates.get(rowKeyOf(i))?.removed)}
          onOpenChange={(isOpen) => setRowOpen(rowKeyOf(i), isOpen)}
        />
      ),
    },
  ];

  // The caption names the view: images, or on a swarm images across the nodes, or the copies
  // across the nodes; with a search or filter, how many of how many.
  const nodeTotal = data?.nodeCount ?? 0;
  let caption: string | undefined;
  if (data) {
    if (filtered) {
      caption = t("images.list.caption.filtered", {
        count: data.total,
        total: data.unfilteredTotal,
      });
    } else if (swarm && nodeTotal > 0) {
      caption = t(perNode ? "images.list.caption.perNode" : "images.list.caption.merged", {
        what: t(perNode ? "images.list.copies" : `${key}.count`, { count: data.total }),
        nodes: t("aggregate.caption.across", { count: nodeTotal }),
      });
    }
  }

  const pull = <PullImageButton envId={envId} hostName={envName} swarm={swarm} />;
  // The empty states: none at all, a chip or both on, a search, and a node with none.
  let empty: ReactNode;
  if (search.q) {
    empty = (
      <Empty className="min-h-[30svh] border">
        <EmptyHeader>
          <EmptyTitle role="heading" aria-level={2} className="text-base">
            {t("images.list.empty.search", { query: search.q })}
          </EmptyTitle>
        </EmptyHeader>
        <EmptyContent>
          <Button
            variant="outline"
            className="max-md:h-11"
            onClick={() => onSearchChange({ q: undefined })}
          >
            {t("images.list.empty.clearSearch")}
          </Button>
        </EmptyContent>
      </Empty>
    );
  } else if (unused) {
    empty = (
      <Empty className="min-h-[30svh] border">
        <EmptyHeader>
          <EmptyTitle role="heading" aria-level={2} className="text-base">
            {t(dangling ? "images.list.empty.both.title" : "images.list.empty.unused.title")}
          </EmptyTitle>
          <EmptyDescription>{t("images.list.empty.unused.body")}</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          <Button variant="outline" className="max-md:h-11" onClick={clearFilters}>
            {t("images.list.clearFilters")}
          </Button>
        </EmptyContent>
      </Empty>
    );
  } else if (dangling) {
    empty = (
      <Empty className="min-h-[30svh] border">
        <EmptyHeader>
          <EmptyTitle role="heading" aria-level={2} className="text-base">
            {t("images.list.empty.dangling.title")}
          </EmptyTitle>
          <EmptyDescription>{t("images.list.empty.dangling.body")}</EmptyDescription>
        </EmptyHeader>
      </Empty>
    );
  } else if (node !== undefined) {
    empty = (
      <Empty className="min-h-[30svh] border">
        <EmptyHeader>
          <EmptyTitle role="heading" aria-level={2} className="text-base">
            {t("images.list.empty.node", { node })}
          </EmptyTitle>
        </EmptyHeader>
        <EmptyContent>
          <Button variant="outline" className="max-md:h-11" onClick={clearFilters}>
            {t("images.list.clearFilters")}
          </Button>
        </EmptyContent>
      </Empty>
    );
  } else {
    empty = (
      <Empty className="min-h-[30svh] border">
        <EmptyHeader>
          <EmptyTitle role="heading" aria-level={2} className="text-base">
            {t(`${key}.empty`)}
          </EmptyTitle>
          <EmptyDescription>{t("dashboard.lists.emptyBody", { name: envName })}</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>{pull}</EmptyContent>
      </Empty>
    );
  }
  const noneAtAll = !filtered && data !== undefined && data.total === 0;

  const toolbar = (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-2 max-md:[&>*]:min-w-0">
        <SearchBox
          value={search.q}
          onCommit={(q) => onSearchChange({ q })}
          label={t("images.list.search.label")}
          placeholder={t("images.list.search.placeholder")}
          clearLabel={t("images.list.search.clear")}
        />
        {swarm ? (
          <NodeSelect
            value={node}
            onChange={(n) => onSearchChange({ node: n })}
            nodes={data?.nodes ?? []}
          />
        ) : null}
        {filtered ? (
          <Button variant="ghost" className="max-md:h-11" onClick={clearFilters}>
            {t("images.list.clearFilters")}
          </Button>
        ) : null}
      </div>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        <ToggleGroup
          type="multiple"
          // The chips are toggle buttons in a labelled group, not a toolbar.
          role="group"
          variant="outline"
          size="sm"
          spacing={2}
          aria-label={t("images.list.filter.label")}
          value={[...(dangling ? ["dangling"] : []), ...(unused ? ["unused"] : [])]}
          onValueChange={(v) => {
            // Only the chip that was pressed is written.
            const patch: ImageSearchPatch = {};
            if (v.includes("dangling") !== dangling) patch.dangling = dangling ? undefined : 1;
            if (v.includes("unused") !== unused) patch.unused = unused ? undefined : 1;
            onSearchChange(patch);
          }}
          className={STATUS_CHIP_ROW}
        >
          {(
            [
              ["dangling", data?.danglingCount],
              ["unused", data?.unusedCount],
            ] as const
          ).map(([chip, count]) => (
            <ToggleGroupItem
              key={chip}
              value={chip}
              // A group of many renders aria-pressed, not aria-checked.
              className="aria-pressed:border-ring aria-pressed:text-ring max-md:h-11"
            >
              {count === undefined
                ? t(`images.list.filter.${chip}`)
                : t(`images.list.filter.${chip}Count`, { count })}
            </ToggleGroupItem>
          ))}
        </ToggleGroup>
        {swarm ? (
          <div className="flex items-center gap-2">
            <Label id={viewId} className="text-sm text-muted-foreground">
              {t("images.list.view.label")}
            </Label>
            <ToggleGroup
              type="single"
              role="group"
              variant="outline"
              size="sm"
              spacing={2}
              aria-labelledby={viewId}
              value={perNode ? "node" : "merged"}
              onValueChange={(v) => {
                // Choosing the chosen one again is not a choice.
                if (v) onSearchChange({ view: v === "node" ? "node" : undefined });
              }}
            >
              {(["merged", "node"] as const).map((v) => (
                <ToggleGroupItem
                  key={v}
                  value={v}
                  className="aria-checked:border-ring aria-checked:text-ring max-md:h-11"
                >
                  {t(`images.list.view.${v}`)}
                </ToggleGroupItem>
              ))}
            </ToggleGroup>
          </div>
        ) : null}
      </div>
    </div>
  );

  // The table shows the rows as the frozen list holds them.
  const tableQuery = useMemo(
    () => ({ ...query, data: data ? { ...data, items: shownRows } : undefined }),
    [query, data, shownRows],
  );

  // The checkbox column. A row that cannot go in a bulk keeps a checkbox that cannot be ticked
  // and says why (D-13); one already ticked can still be unticked.
  const select: TableSelect<ImageRow> = {
    header: (
      <SelectCheckbox
        checked={checkedOf(selection.allState)}
        label={t("images.bulk.selectAll")}
        disabled={selection.eligibleCount === 0}
        onToggle={() => selection.selectAll()}
      />
    ),
    cell: (i) => {
      const key = rowKeyOf(i);
      const short = i.shortId || i.id.replace(/^sha256:/, "").slice(0, 12);
      const waiting = pending.has(key) || Boolean(rowStates.get(key)?.removed);
      return (
        <SelectCheckbox
          checked={selection.isSelected(key)}
          label={t("actions.select.row", { name: (i.repoTags ?? [])[0] ?? short })}
          disabled={waiting}
          reason={
            waiting || selectable(i) || selection.isSelected(key) ? undefined : heldSentence(t, i)
          }
          onToggle={(shift) => selection.toggle(key, { shift })}
        />
      );
    },
    onEscape: selection.selected.size > 0 ? clearSelection : undefined,
  };

  const readOnlyAll = selectedRows.length > 0 && selectedRows.every((r) => r.readOnly);
  const bulkReason = remove.reason ?? (readOnlyAll ? t("pulls.readOnly.reason") : undefined);
  const moreExist =
    data !== undefined &&
    selection.allState === "checked" &&
    data.deletableCount > selection.selected.size;

  if (!allowed) return <NoPermission />;
  return (
    <PendingContext.Provider value={pendingApi}>
      <div className="sr-only" role="status">
        {announcement
          ? t("actions.announce.remove", { names: announcement.names.join(", ") })
          : null}
      </div>
      {remove.allowed ? (
        <DeleteImagesDialog
          envId={envId}
          rows={dialog.rows}
          swarm={swarm}
          open={dialog.open}
          onClose={() => setDialog((d) => ({ ...d, open: false }))}
          onConfirm={selection.touch}
          onDone={clearSelection}
          onDetails={setReport}
        />
      ) : null}
      <BulkResultDialog envId={envId} report={report} stacked onClose={() => setReport(null)} />
      <ResourceTable
        resource="images"
        columns={columns}
        query={tableQuery}
        capNote={data ? t("images.list.cap", { total: data.total }) : undefined}
        rowStates={rowStates}
        select={select}
        bulkBar={
          selection.selected.size > 0 ? (
            <BulkBar
              count={selection.selected.size}
              actions={[
                {
                  id: "remove",
                  label: t("images.bulk.remove"),
                  destructive: true,
                  reason: bulkReason,
                  pending: readingAgain,
                  onClick: bulkReason ? () => {} : () => void startDelete(),
                },
              ]}
              onClear={clearSelection}
              // Stays while the pages are read, so it keeps the focus it was pressed with.
              selectAll={
                data !== undefined && (moreExist || loadingAll)
                  ? {
                      count: data.deletableCount,
                      pending: loadingAll,
                      onSelect: () => void selectEvery(),
                    }
                  : undefined
              }
            />
          ) : undefined
        }
        envName={envName}
        toolbar={toolbar}
        empty={empty}
        caption={caption}
        banner={
          <>
            {swarm ? <NodesBanner notReporting={data?.notReporting} /> : null}
            <ImageListNotices
              envId={envId}
              unreadableStacks={data?.unreadableStacks}
              servicesUnread={data?.servicesUnread}
            />
            {localHost ? <AgentNeededStrip envId={envId} /> : null}
            <ReadOnlyAlert envId={envId} />
          </>
        }
        getRowKey={(i) => nodeRowKey(i.nodeId, i.id)}
        captionExtra={
          <>
            <NewItemsPill
              count={changesWaiting}
              label={t("images.bulk.changes", { count: changesWaiting })}
              action={t("images.bulk.showChanges")}
              onClick={frozen.release}
            />
            {noneAtAll ? null : (
              <div className="ml-auto flex flex-wrap items-center gap-2">{pull}</div>
            )}
          </>
        }
      />
    </PendingContext.Provider>
  );
}
