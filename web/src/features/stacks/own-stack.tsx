// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Lock } from "lucide-react";

import { type StackDetail, stackQuery } from "@/api/stacks";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { linkClass } from "@/features/settings/about-shared";
import type { Needs } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

// What tells the swarm stack or compose project TierPlan runs in from any other, and which of the two it is. The server
// marks it (own, D-55); a row of a list, the stack's page and its detail all carry both.
export type OwnStackFacts = Partial<Pick<StackDetail, "own" | "target">>;

// ownStackWords picks the second set of the sentences, which says project where the first says stack: a compose project
// of a standalone host is not called a stack in them.
export function ownStackWords(stack: OwnStackFacts | undefined) {
  return stack?.target === "standalone" ? { context: "standalone" } : undefined;
}

// ownStackNeeds is why the stack TierPlan runs in takes no change from here, one rule for the lists, the page, the review
// and the history (D-55). It is asked before the caller's role, and is undefined for every other stack, whose own
// permission then decides. The server refuses each change anyway.
export function ownStackNeeds(
  t: (key: string, options?: Record<string, unknown>) => string,
  stack: OwnStackFacts | undefined,
): Needs | undefined {
  if (!stack?.own) return undefined;
  return { allowed: false, reason: t("ownSelf.stack.reason", ownStackWords(stack)) };
}

// useInOwnStack says whether a service's stack is the one TierPlan runs in, so the service's pages send a change to the
// person's own file and not to the stack (D-55). Only the stack's page says so: a stack TierPlan doesn't manage has no ID and
// is not read, and the answer is false until the read is there.
export function useInOwnStack(envId: string, tierplanStackId: string | undefined): boolean {
  const read = useQuery({
    ...stackQuery(envId, tierplanStackId ?? ""),
    enabled: Boolean(tierplanStackId),
  });
  return read.data?.own === true;
}

// OwnStackNotice says on the page of the stack TierPlan runs in why nothing is changed there, and links to where TierPlan
// is updated. It draws nothing for any other stack.
export function OwnStackNotice({ stack }: { stack: OwnStackFacts }) {
  const t = useT();
  if (!stack.own) return null;
  const words = ownStackWords(stack);
  return (
    // Plain status, not a warning and not announced as an alert, as for TierPlan's own service.
    <Alert role="status">
      <Lock aria-hidden="true" />
      <AlertTitle>{t("ownSelf.stack.alertTitle", words)}</AlertTitle>
      <AlertDescription>
        {t("ownSelf.stack.body", words)}{" "}
        <Link to="/settings/about" className={linkClass}>
          {t("ownSelf.aboutLink")}
        </Link>
      </AlertDescription>
    </Alert>
  );
}
