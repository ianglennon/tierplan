// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { ListFilter } from "lucide-react";
import { useId, useState } from "react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
  SheetTrigger,
} from "@/components/ui/sheet";
import { activeFilterCount, anyFilterOn, CLEAR_FILTERS } from "@/features/vulns/findings-search";
import {
  EnvironmentPicker,
  type FindingsToolbarProps,
  FixSelect,
  SeverityChips,
  ShowIgnoredSwitch,
} from "@/features/vulns/findings-toolbar";
import { useT } from "@/i18n/use-t";

export type FindingsFilterSheetProps = FindingsToolbarProps;

// FindingsFilterSheet is the phone's filters (D-05, UI-SPEC S1): a Filters button with the number of
// filters that are on, and the sheet it opens with Environments, Severity, Fix and Show ignored stacked.
// Every control writes the URL as it changes, so the page behind the sheet is already the new list and
// the count on the button is live; Show results only closes the sheet, which gives the focus back to the
// button.
export function FindingsFilterSheet({ search, answer, onChange }: FindingsFilterSheetProps) {
  const t = useT();
  const id = useId();
  const [open, setOpen] = useState(false);
  const active = activeFilterCount(search);

  return (
    <Sheet open={open} onOpenChange={setOpen}>
      <SheetTrigger asChild>
        <Button
          variant="outline"
          className="h-11 shrink-0"
          aria-label={
            active > 0 ? t("vulns.page.filtersActive", { count: active }) : t("vulns.page.filters")
          }
        >
          <ListFilter aria-hidden="true" data-icon="inline-start" />
          {t("vulns.page.filters")}
          {active > 0 ? <Badge aria-hidden="true">{active}</Badge> : null}
        </Button>
      </SheetTrigger>
      <SheetContent side="bottom" className="max-h-[90svh] gap-0 overflow-y-auto">
        <SheetHeader className="border-b pe-12">
          <SheetTitle>{t("vulns.page.filters")}</SheetTitle>
          <SheetDescription>{t("vulns.page.filtersHelp")}</SheetDescription>
        </SheetHeader>
        <div className="flex flex-col gap-4 p-4">
          <div className="flex flex-col gap-2">
            <Label className="text-sm text-muted-foreground">
              {t("vulns.page.environments.heading")}
            </Label>
            <EnvironmentPicker
              value={search.env}
              onChange={(env) => onChange({ env })}
              className="w-full"
            />
          </div>
          <div className="flex flex-col gap-2">
            <span className="text-sm text-muted-foreground">{t("vulns.page.severity.label")}</span>
            <SeverityChips
              value={search.severity}
              counts={answer?.chips}
              onChange={(severity) => onChange({ severity })}
              className="w-full"
            />
          </div>
          <div className="flex flex-col gap-2">
            <Label htmlFor={`${id}-fix`} className="text-sm text-muted-foreground">
              {t("vulns.page.fix.label")}
            </Label>
            <FixSelect
              id={`${id}-fix`}
              value={search.fixable}
              onChange={(fixable) => onChange({ fixable })}
              className="w-full"
            />
          </div>
          <ShowIgnoredSwitch
            checked={search.showIgnored === true}
            onChange={(on) => onChange({ showIgnored: on ? true : undefined })}
          />
        </div>
        <SheetFooter className="border-t">
          <Button className="h-11" onClick={() => setOpen(false)}>
            {t("vulns.page.showResults")}
          </Button>
          <Button
            variant="outline"
            className="h-11"
            disabled={!anyFilterOn(search)}
            onClick={() => onChange(CLEAR_FILTERS)}
          >
            {t("vulns.page.clearFilters")}
          </Button>
        </SheetFooter>
      </SheetContent>
    </Sheet>
  );
}
