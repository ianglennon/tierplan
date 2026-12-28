// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { CircleCheck, TriangleAlert, Undo2 } from "lucide-react";
import { useRef, useState } from "react";

import type { components } from "@/api/schema";
import { dismissUpdateOutcome, WARNINGS_KEY } from "@/api/warnings";
import { Button } from "@/components/ui/button";
import { Item, ItemContent, ItemDescription, ItemMedia, ItemTitle } from "@/components/ui/item";
import { dataKey, type OutcomeKind, outcomeKind } from "@/features/settings/update-words";
import { useT } from "@/i18n/use-t";
import { toastError } from "@/lib/toast";

type Update = components["schemas"]["WarningUpdate"];
type Warning = components["schemas"]["WarningBody"];

const KEY = "bell.update";

// The icon of each end and its colour, here and in Last update on About.
export const OUTCOME_LOOKS: Record<OutcomeKind, [typeof CircleCheck, string]> = {
  updated: [CircleCheck, "text-muted-foreground"],
  rolledBack: [Undo2, "text-status-warning-text"],
  unchanged: [TriangleAlert, "text-status-warning-text"],
  failed: [TriangleAlert, "text-status-warning-text"],
};

// A good update is something to know and no fault; every other end of one is a warning (D-40). An
// outcome this page does not know is one of those.
export function updateSeverity(update: Update): "info" | "warning" {
  return outcomeKind(update) === "updated" ? "info" : "warning";
}

// How the last update of TierPlan ended (D-40, D-63, D-71): what came of it, the way to About, which
// keeps the record, and Dismiss, which puts the notice away for the whole install. It says neither
// why an update failed nor anything from a log. What it says of the data is About's own sentence.
export function UpdateOutcomeItem({
  update,
  close,
  onDismissed,
}: {
  update: Update;
  // sameTab is false for a click that opens About in another tab or window.
  close: (sameTab: boolean) => void;
  // The entry is about to go, for good or for a newer one: whoever holds it takes the focus.
  onDismissed: () => void;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  // Set at the press itself: the state reaches the button one render later, and a double click must
  // send one request.
  const sending = useRef(false);
  const [busy, setBusy] = useState(false);
  const kind = outcomeKind(update);
  const [Icon, colour] = OUTCOME_LOOKS[kind];
  const versions = { from: update.from, to: update.to };
  const data = dataKey(update);
  // A good update has one thing to add, who started it, and nothing when that is not known.
  let body = "";
  if (kind !== "updated") {
    body = `${t(`${KEY}.${kind}.body`, versions)}${data ? ` ${t(data)}` : ""}`;
  } else if (update.startedBy) {
    body = t(`${KEY}.updated.body`, { name: update.startedBy });
  }

  async function dismiss() {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    const answer = await dismissUpdateOutcome(update);
    if (answer === "failed") {
      toastError(t(`${KEY}.dismissFailed`));
    } else {
      onDismissed();
      // Gone at once, whatever comes of the read that follows.
      if (answer === "dismissed") {
        queryClient.setQueryData<Warning[]>(WARNINGS_KEY, (items) =>
          items?.filter(
            (w) => w.update?.updateId !== update.updateId || w.update.outcome !== update.outcome,
          ),
        );
      }
      await queryClient.invalidateQueries({ queryKey: WARNINGS_KEY });
    }
    sending.current = false;
    setBusy(false);
  }

  return (
    <Item variant="outline" size="sm" role="listitem" data-warning="update_outcome">
      <ItemMedia variant="icon">
        <Icon aria-hidden="true" className={colour} />
      </ItemMedia>
      <ItemContent className="min-w-0">
        <ItemTitle className="line-clamp-none block max-w-full wrap-anywhere">
          {t(`${KEY}.${kind}.title`, versions)}
        </ItemTitle>
        {body ? (
          <ItemDescription className="line-clamp-none wrap-anywhere">{body}</ItemDescription>
        ) : null}
        <div className="flex flex-wrap items-center justify-between gap-x-2">
          <Link
            to="/settings/about"
            hash="last-update"
            className="rounded-sm text-sm text-accent-ink underline-offset-2 hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:inline-flex max-md:min-h-11 max-md:items-center"
            onClick={(e) => close(!(e.ctrlKey || e.metaKey || e.shiftKey))}
          >
            {t(`${KEY}.view`)}
          </Link>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="ml-auto max-md:h-11 aria-disabled:opacity-50"
            aria-label={t(`${KEY}.dismissName`)}
            aria-disabled={busy || undefined}
            onClick={dismiss}
          >
            {t(`${KEY}.dismiss`)}
          </Button>
        </div>
      </ItemContent>
    </Item>
  );
}
