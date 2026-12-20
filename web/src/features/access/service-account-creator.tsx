// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";

interface ServiceAccountCreatorProps {
  // The username of the admin who created the account; empty when none is on record.
  name: string;
  // True when that admin has since been deleted.
  deleted: boolean;
}

// ServiceAccountCreator is who created a service account (UI-SPEC A, "Created by cell"): the
// username as text, then a muted "(deleted)" when that admin is gone, or "—" when no creator is on
// record. Text only, never a link.
export function ServiceAccountCreator({ name, deleted }: ServiceAccountCreatorProps) {
  const t = useT();
  if (name === "") {
    return <span className="text-muted-foreground">{t("serviceAccounts.list.noCreator")}</span>;
  }
  return (
    <span className="flex min-w-0 items-baseline gap-1">
      <TruncatedText>{name}</TruncatedText>
      {deleted ? (
        <span className="shrink-0 text-muted-foreground">{t("audit.deleted")}</span>
      ) : null}
    </span>
  );
}
