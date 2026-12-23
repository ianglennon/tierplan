// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { NeedsTooltip } from "@/components/needs-tooltip";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useT } from "@/i18n/use-t";

interface SelectAllStoppedProps {
  // How many stopped containers match the filters, the server's word. Absent while the list loads.
  count?: number;
  // How many stopped containers are chosen.
  selected: number;
  // Set while they are being read, page by page.
  pending: boolean;
  // Whether a search or a filter narrows the list, which words why there is none.
  filtered: boolean;
  onSelect: () => void;
}

// SelectAllStopped is the button that selects every stopped container matching the filters,
// whatever the list shows (D-18). It is never disabled outright: it keeps its place in the tab
// order, and where there is something to say, it says why it cannot be used.
export function SelectAllStopped({
  count,
  selected,
  pending,
  filtered,
  onSelect,
}: SelectAllStoppedProps) {
  const t = useT();
  const waiting = pending || count === undefined;
  let reason: string | undefined;
  if (!pending && count !== undefined) {
    if (count === 0) {
      reason = t(
        filtered ? "containers.list.stopped.noneFiltered" : "containers.list.stopped.none",
      );
    } else if (selected >= count) {
      reason = t("containers.list.stopped.all");
    }
  }

  // Steady: the press itself brings a reason, and the button must keep the focus it was
  // pressed with without its tooltip opening over the page.
  return (
    <NeedsTooltip reason={reason} steady>
      <Button
        type="button"
        variant="outline"
        size="sm"
        className="max-md:h-11 aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
        aria-disabled={waiting || undefined}
        onClick={() => {
          if (!waiting) onSelect();
        }}
      >
        {pending ? (
          <>
            <Spinner aria-hidden="true" />
            {t("containers.list.stopped.selecting")}
          </>
        ) : count === undefined ? (
          t("containers.list.stopped.label")
        ) : (
          t("containers.list.stopped.labelCount", { count })
        )}
      </Button>
    </NeedsTooltip>
  );
}
