// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { Lock } from "lucide-react";

import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { useT } from "@/i18n/use-t";

interface OwnServiceStateProps {
  envId: string;
  serviceId: string;
}

// OwnServiceState is what the edit page becomes for the service TierPlan runs in (D-55), which a
// person reaches by its address too: no form, review or apply, only the way to where TierPlan is
// updated and back to the service. The server refuses every change to it.
export function OwnServiceState({ envId, serviceId }: OwnServiceStateProps) {
  const t = useT();
  return (
    <Empty>
      <EmptyHeader>
        <EmptyMedia variant="icon">
          <Lock aria-hidden="true" />
        </EmptyMedia>
        <EmptyTitle role="heading" aria-level={2} className="break-words">
          {t("ownSelf.service.editorTitle")}
        </EmptyTitle>
        <EmptyDescription>{t("ownSelf.service.body")}</EmptyDescription>
      </EmptyHeader>
      <EmptyContent className="flex-row flex-wrap justify-center">
        <Button asChild className="max-md:h-11">
          <Link to="/settings/about">{t("ownSelf.aboutLink")}</Link>
        </Button>
        <Button asChild variant="outline" className="max-md:h-11">
          <Link to="/env/$envId/services/$serviceId" params={{ envId, serviceId }}>
            {t("ownSelf.service.back")}
          </Link>
        </Button>
      </EmptyContent>
    </Empty>
  );
}
