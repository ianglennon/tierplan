// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { EllipsisVertical } from "lucide-react";
import { useState } from "react";

import type { VulnIgnore } from "@/api/vuln-ignores";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Item, ItemGroup } from "@/components/ui/item";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { categoryLabelKey } from "@/features/vulns/ignore-dialog";
import { RemoveIgnoreDialog } from "@/features/vulns/remove-ignore-dialog";
import { useIsMobile } from "@/hooks/use-mobile";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

type Translate = (key: string, options?: Record<string, unknown>) => string;

interface IgnoreListProps {
  ignores: readonly VulnIgnore[];
  // What the list says when there are no ignores.
  emptyText: string;
  // Whether the signed-in user may change these ignores (vulns.ignore, or vulns.ignore_all for the
  // list of every environment). The server checks again.
  canEdit: boolean;
  // Why the actions are unavailable when canEdit is false, in the words of the disabled-with-reason
  // pattern. Without it the actions are not drawn at all.
  needsReason?: string;
  // Rows that can be read and not changed here, such as the all-environments ignores listed under an
  // environment's own: no actions at all.
  readOnly?: boolean;
  // Opens the edit dialog for an ignore. The list never fetches or writes except the removal it
  // confirms itself.
  onEdit?: (ignore: VulnIgnore) => void;
  // The name of the environment the list belongs to, shown in the scope of an ignore that names one.
  environmentName?: string;
  className?: string;
}

const dateFormat = () => new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });

// whoAdded is the name the server sends, or "Someone" when that person is gone.
function whoAdded(ignore: VulnIgnore, t: Translate): string {
  return ignore.createdBy || t("vulns.ignore.someone");
}

// scopeText is "{repository or All images} · {environment or All environments}".
function scopeText(ignore: VulnIgnore, environmentName: string | undefined, t: Translate): string {
  return t("vulns.ignore.scope", {
    images: ignore.repository || t("vulns.ignore.allImages"),
    environments: ignore.envId
      ? (environmentName ?? ignore.envId)
      : t("vulns.ignore.allEnvironments"),
  });
}

// expiryText is the date, "Never", or "Expired {date}" for an ignore the server says has expired.
function expiryText(ignore: VulnIgnore, t: Translate): string {
  if (!ignore.expiresAt) return t("vulns.ignore.neverExpires");
  const date = dateFormat().format(new Date(ignore.expiresAt));
  return ignore.expired ? t("vulns.ignore.expired", { date }) : t("vulns.ignore.expires", { date });
}

const addedOn = (ignore: VulnIgnore) => dateFormat().format(new Date(ignore.createdAt));

interface RowActionsProps {
  ignore: VulnIgnore;
  canEdit: boolean;
  needsReason?: string;
  onEdit?: (ignore: VulnIgnore) => void;
  onRemove: (ignore: VulnIgnore) => void;
}

// RowActions is the "Actions for {{name}}" menu of one ignore: Edit ignore and Remove ignore. Without
// the permission the button is unavailable with its reason, or not drawn when there is none.
function RowActions({ ignore, canEdit, needsReason, onEdit, onRemove }: RowActionsProps) {
  const t = useT();
  const label = t("vulns.ignore.actionsFor", { name: ignore.vulnId });
  if (!canEdit) {
    if (!needsReason) return null;
    return (
      <NeedsTooltip reason={needsReason}>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="max-md:size-11"
          aria-label={label}
        >
          <EllipsisVertical aria-hidden="true" />
        </Button>
      </NeedsTooltip>
    );
  }
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          className="max-md:size-11"
          aria-label={label}
        >
          <EllipsisVertical aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {onEdit ? (
          <DropdownMenuItem className="max-md:min-h-11" onSelect={() => onEdit(ignore)}>
            {t("vulns.ignore.edit")}
          </DropdownMenuItem>
        ) : null}
        <DropdownMenuItem className="max-md:min-h-11" onSelect={() => onRemove(ignore)}>
          {t("vulns.ignore.remove")}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// IgnoreList lists ignores with who added each one, when, why and until when (D-13): a Table from
// 768px and stacked Item cards below it. The reason is shown whole and wraps. An expired ignore is
// muted with "Expired {date}" and stays listed until the server removes it. It takes its ignores as
// props and draws them as the server sent them; it decides nothing about what an ignore matches.
export function IgnoreList({
  ignores,
  emptyText,
  canEdit,
  needsReason,
  readOnly,
  onEdit,
  environmentName,
  className,
}: IgnoreListProps) {
  const t = useT();
  const mobile = useIsMobile();
  const [removing, setRemoving] = useState<VulnIgnore | null>(null);
  const showActions = !readOnly;

  if (ignores.length === 0) {
    return <p className={cn("text-sm text-muted-foreground", className)}>{emptyText}</p>;
  }

  const actions = (ignore: VulnIgnore) =>
    showActions ? (
      <RowActions
        ignore={ignore}
        canEdit={canEdit}
        needsReason={needsReason}
        onEdit={onEdit}
        onRemove={setRemoving}
      />
    ) : null;

  return (
    <div className={className}>
      {mobile ? (
        <ItemGroup className="gap-2">
          {ignores.map((ignore) => (
            <Item
              key={ignore.id}
              role="listitem"
              variant="outline"
              data-expired={ignore.expired || undefined}
              className={cn(
                "flex-col flex-nowrap items-stretch gap-1",
                ignore.expired && "text-muted-foreground",
              )}
            >
              <div className="flex items-start justify-between gap-2">
                <span className="min-w-0 font-mono font-semibold break-all">{ignore.vulnId}</span>
                {actions(ignore)}
              </div>
              <p className="font-mono text-sm break-all">
                {ignore.pkg || t("vulns.ignore.anyPackage")}
              </p>
              <p className="text-sm break-all">{scopeText(ignore, environmentName, t)}</p>
              <p className="text-sm">{t(categoryLabelKey(ignore.category))}</p>
              <p className="text-sm break-words whitespace-pre-wrap">{ignore.reason}</p>
              <p className="text-xs text-muted-foreground">
                {t("vulns.ignore.columns.addedBy")}: {whoAdded(ignore, t)}, {addedOn(ignore)}
              </p>
              <p className="text-xs">{expiryText(ignore, t)}</p>
            </Item>
          ))}
        </ItemGroup>
      ) : (
        <div className="overflow-x-auto rounded-xl ring-1 ring-foreground/10">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("vulns.ignore.columns.vulnerability")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.package")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.scope")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.why")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.reason")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.addedBy")}</TableHead>
                <TableHead>{t("vulns.ignore.columns.expires")}</TableHead>
                {showActions ? (
                  <TableHead className="w-10">
                    <span className="sr-only">{t("vulns.ignore.columns.actions")}</span>
                  </TableHead>
                ) : null}
              </TableRow>
            </TableHeader>
            <TableBody>
              {ignores.map((ignore) => (
                <TableRow
                  key={ignore.id}
                  data-expired={ignore.expired || undefined}
                  className={cn("align-top", ignore.expired && "text-muted-foreground")}
                >
                  <TableCell className="py-2 font-mono font-semibold break-all whitespace-normal">
                    {ignore.vulnId}
                  </TableCell>
                  <TableCell className="py-2 font-mono break-all whitespace-normal">
                    {ignore.pkg || t("vulns.ignore.anyPackage")}
                  </TableCell>
                  <TableCell className="py-2 break-all whitespace-normal">
                    {scopeText(ignore, environmentName, t)}
                  </TableCell>
                  <TableCell className="py-2">{t(categoryLabelKey(ignore.category))}</TableCell>
                  <TableCell className="min-w-48 py-2 break-words whitespace-pre-wrap">
                    {ignore.reason}
                  </TableCell>
                  <TableCell className="py-2 whitespace-normal">
                    <span className="block">{whoAdded(ignore, t)}</span>
                    <span className="block text-xs text-muted-foreground">{addedOn(ignore)}</span>
                  </TableCell>
                  <TableCell className="py-2">{expiryText(ignore, t)}</TableCell>
                  {showActions ? <TableCell className="py-1">{actions(ignore)}</TableCell> : null}
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      <RemoveIgnoreDialog ignore={removing} onOpenChange={(open) => !open && setRemoving(null)} />
    </div>
  );
}
