// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Info } from "lucide-react";

import { stackQuery } from "@/api/stacks";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n/use-t";

interface ManagedByStackNoticeProps {
  envId: string;
  // The stack the service belongs to. It is text from Docker, drawn as text.
  stack: string;
  // The TierPlan stack it is, when the server says TierPlan manages it: empty for a stack made some other
  // way, which stays text.
  tierplanStackId?: string;
}

// ManagedByStackNotice says a service belongs to a stack, so a change made here would be
// overwritten by the next deploy (D-05, UI-SPEC default 10). It is information, not a warning:
// scaling, forcing an update and rolling back stay possible. For a stack TierPlan manages it offers
// Open stack (the Overview) and Edit in stack (the Editor), where the change is made (UI-SPEC "Links on
// other pages"); a foreign stack has no page here and gets no link. The stack TierPlan runs in isn't deployed from
// here (D-55), so for its other services the notice says that instead, and offers no Edit in stack.
export function ManagedByStackNotice({ envId, stack, tierplanStackId }: ManagedByStackNoticeProps) {
  const t = useT();
  // Only the stack's page says whether TierPlan runs in it; a stack it doesn't manage is not read.
  const read = useQuery({
    ...stackQuery(envId, tierplanStackId ?? ""),
    enabled: Boolean(tierplanStackId),
  });
  const own = read.data?.own === true;
  return (
    <Alert>
      <Info aria-hidden="true" />
      {/* A stack's name has no place to break it in, and a title that only breaks words would widen the notice. */}
      <AlertTitle className="wrap-anywhere">
        {t("servicedetail.stackOwned.title", { stack })}
      </AlertTitle>
      <AlertDescription>
        {t(own ? "ownSelf.stack.neighbour" : "servicedetail.stackOwned.body")}
      </AlertDescription>
      {tierplanStackId ? (
        <div className="col-start-2 mt-2 flex flex-wrap gap-2">
          <Button asChild variant="outline" size="sm" className="max-md:h-11">
            <Link to="/env/$envId/stacks/$stackId" params={{ envId, stackId: tierplanStackId }}>
              {t("stackLinks.open")}
            </Link>
          </Button>
          {own ? null : (
            <Button asChild variant="outline" size="sm" className="max-md:h-11">
              <Link
                to="/env/$envId/stacks/$stackId/editor"
                params={{ envId, stackId: tierplanStackId }}
              >
                {t("stackLinks.edit")}
              </Link>
            </Button>
          )}
        </div>
      ) : null}
    </Alert>
  );
}
