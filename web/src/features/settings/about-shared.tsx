// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";

// What the sections of Settings > About share.

// Links use the accent ink with a 2px focus ring (UI-SPEC Color, accent use 3).
export const linkClass =
  "text-accent-ink underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-sm";

// The alert of a section whose data could not be read.
export function LoadFailed({
  message,
  retry,
  busy,
  onRetry,
  buttonClassName,
}: {
  message: string;
  retry: string;
  busy: boolean;
  onRetry: () => void;
  buttonClassName?: string;
}) {
  return (
    <Alert variant="destructive">
      <AlertDescription className="flex flex-wrap items-center gap-3">
        <span>{message}</span>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className={buttonClassName}
          disabled={busy}
          onClick={onRetry}
        >
          {retry}
        </Button>
      </AlertDescription>
    </Alert>
  );
}
