// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { TriangleAlert } from "lucide-react";

import type { components } from "@/api/schema";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { useT } from "@/i18n/use-t";

// How many of the stacks get a link.
const LINKED = 3;

interface ImageListNoticesProps {
  envId: string;
  // The environment's stacks whose images cannot be worked out, from the list answer.
  unreadableStacks?: readonly components["schemas"]["UnreadableStackBody"][] | null | undefined;
  // Set when the swarm's services could not be read.
  servicesUnread?: boolean | undefined;
}

// ImageListNotices is what stands above the images table when nothing in the environment can be
// told to be unused: a stack whose images cannot be worked out, or a swarm no manager has
// answered for (D-05). A stack can be in that state while its draft still opens in the editor, so
// the words say what cannot be worked out, not that a file cannot be opened. It draws nothing
// when there is nothing to say. Stack names are text, and each link is built by the router from
// the stack's ID (T-48-37).
export function ImageListNotices({
  envId,
  unreadableStacks,
  servicesUnread,
}: ImageListNoticesProps) {
  const t = useT();
  const stacks = unreadableStacks ?? [];
  return (
    <>
      {stacks.length > 0 ? (
        <Alert variant="warning">
          <TriangleAlert aria-hidden="true" />
          <AlertDescription className="text-foreground">
            <p className="break-words">
              {t("images.list.notice.stacks", {
                count: stacks.length,
                name: stacks[0]?.name,
                names: stacks.map((s) => s.name).join(", "),
              })}
            </p>
            <ul className="flex flex-wrap gap-x-4">
              {stacks.slice(0, LINKED).map((s) => (
                <li key={s.id} className="min-w-0">
                  <Link
                    to="/env/$envId/stacks/$stackId"
                    params={{ envId, stackId: s.id }}
                    className="inline-flex items-center rounded-sm break-all text-accent-ink hover:underline focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:min-h-11"
                  >
                    {t("images.list.notice.open", { name: s.name })}
                  </Link>
                </li>
              ))}
            </ul>
          </AlertDescription>
        </Alert>
      ) : null}
      {servicesUnread ? (
        <Alert variant="warning">
          <TriangleAlert aria-hidden="true" />
          <AlertDescription className="text-foreground">
            {t("images.list.notice.services")}
          </AlertDescription>
        </Alert>
      ) : null}
    </>
  );
}
