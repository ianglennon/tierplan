// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { FileWarning } from "lucide-react";

import type { components } from "@/api/schema";
import { Item, ItemContent, ItemDescription, ItemMedia, ItemTitle } from "@/components/ui/item";
import { useT } from "@/i18n/use-t";

type File = components["schemas"]["WarningFile"];

const KEY = "bell.file";

// The words are kept by kind and state. A kind or a state of a newer server has none.
export function hasFileWords(file: File): boolean {
  return (
    (file.kind === "compose" || file.kind === "stack") &&
    (file.state === "older" || file.state === "other_image")
  );
}

// The person's compose or stack file named an older or another TierPlan when it was last applied
// (D-30). It says no path, command or digest, and the way to About, which has them. There is no
// Dismiss: it goes once a corrected file has been applied.
export function FileOutdatedItem({
  file,
  close,
}: {
  file: File;
  // sameTab is false for a click that opens About in another tab or window.
  close: (sameTab: boolean) => void;
}) {
  const t = useT();
  if (!hasFileWords(file)) return null;
  const own = `${KEY}.${file.kind}.${file.state}`;
  return (
    <Item variant="outline" size="sm" role="listitem" data-warning="file_outdated">
      <ItemMedia variant="icon">
        <FileWarning aria-hidden="true" className="text-status-warning-text" />
      </ItemMedia>
      <ItemContent className="min-w-0">
        <ItemTitle className="line-clamp-none block max-w-full wrap-anywhere">
          {/* The server gives the version the file named without its v. */}
          {t(`${own}.title`, { named: `v${file.named}` })}
        </ItemTitle>
        <ItemDescription className="line-clamp-none wrap-anywhere">
          {t(`${own}.body`)}
        </ItemDescription>
        <Link
          to="/settings/about"
          hash="file-version"
          className="self-start rounded-sm text-sm text-accent-ink underline-offset-2 hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:inline-flex max-md:min-h-11 max-md:items-center"
          onClick={(e) => close(!(e.ctrlKey || e.metaKey || e.shiftKey))}
        >
          {t(`${KEY}.view`)}
        </Link>
      </ItemContent>
    </Item>
  );
}
