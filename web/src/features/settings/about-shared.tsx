// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import type { MouseEvent } from "react";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

declare const __TIERPLAN_SOURCE_URL__: string;

// What the sections of Settings > About share.

// Links use the accent ink with a 2px focus ring (UI-SPEC Color, accent use 3).
export const linkClass =
  "text-accent-ink underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-sm";

// The way to the progress page of an update. Its hash is what makes the page give the focus to its
// heading on arrival.
export function UpdateProgressLink({
  label,
  onClick,
}: {
  label: string;
  onClick?: (event: MouseEvent) => void;
}) {
  return (
    <Link
      to="/settings/about/update-progress"
      hash="update-progress"
      className={cn(linkClass, "inline-flex min-h-11 items-center self-start md:min-h-8")}
      onClick={onClick}
    >
      {label}
    </Link>
  );
}

// The heading that the project's upgrade guide has for an update that stays unfinished. The link
// works with TierPlan down.
export const UNFINISHED_GUIDE = `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/upgrade.md#if-a-one-click-update-does-not-finish`;

// The alert of a section whose data could not be read. With keepFocus, Try again stays in the tab
// order while its read is out (aria-disabled, not disabled).
export function LoadFailed({
  message,
  retry,
  busy,
  onRetry,
  buttonClassName,
  keepFocus = false,
}: {
  message: string;
  retry: string;
  busy: boolean;
  onRetry: () => void;
  buttonClassName?: string;
  keepFocus?: boolean;
}) {
  return (
    <Alert variant="destructive">
      <AlertDescription className="flex flex-wrap items-center gap-3">
        <span>{message}</span>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className={cn("aria-disabled:opacity-50", buttonClassName)}
          disabled={!keepFocus && busy}
          aria-disabled={(keepFocus && busy) || undefined}
          onClick={() => {
            if (!busy) onRetry();
          }}
        >
          {retry}
        </Button>
      </AlertDescription>
    </Alert>
  );
}
