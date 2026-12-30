// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { Lock } from "lucide-react";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { linkClass } from "@/features/settings/about-shared";
import type { Needs } from "@/hooks/use-needs";
import { useT } from "@/i18n/use-t";

// ownNeeds is why a service that TierPlan itself owns takes no change from here, one rule for the list, the page and the
// menu: TierPlan's ingress proxy (D-29) and the service TierPlan runs in (D-55), whatever the caller's role. It is
// undefined for every other service, whose own permission then decides. The server refuses each write anyway.
export function ownNeeds(
  t: (key: string) => string,
  service: { ingress?: boolean; own?: boolean },
): Needs | undefined {
  if (service.own) return { allowed: false, reason: t("ownSelf.service.reason") };
  if (service.ingress) return { allowed: false, reason: t("ingress.owned.reason") };
  return undefined;
}

// OwnServiceNotice says on the page of the service TierPlan runs in why nothing is changed there, and links to where
// TierPlan is updated. Somebody who may not update reads the same words: About is a page everybody may read.
export function OwnServiceNotice() {
  const t = useT();
  return (
    // Plain status, not a warning and not announced as an alert, as for the ingress proxy (U-03).
    <Alert role="status">
      <Lock aria-hidden="true" />
      <AlertTitle>{t("ownSelf.service.alertTitle")}</AlertTitle>
      <AlertDescription>
        {t("ownSelf.service.body")}{" "}
        <Link to="/settings/about" className={linkClass}>
          {t("ownSelf.aboutLink")}
        </Link>
      </AlertDescription>
    </Alert>
  );
}
