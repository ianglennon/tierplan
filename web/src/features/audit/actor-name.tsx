// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { TruncatedText } from "@/features/resources/resource-table";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

interface ActorNameProps {
  name: string;
  // True when the user behind the name has since been deleted (D-22c).
  deleted: boolean;
  // True when the principal is a service account (D-15): the badge follows the name.
  service?: boolean;
  mono?: boolean;
  // The name truncates inside a button; the table cell wraps it in a tooltip.
  bare?: boolean;
}

// ActorName is a user name as the audit page shows it. A deleted user reads
// "{username} (deleted)" with "(deleted)" in muted text, in the rows and in the
// User filter alike (UI-SPEC populated: deleted users). The space between the
// two is real text, so the whole thing reads as one name to a screen reader.
export function ActorName({ name, deleted, service, mono, bare }: ActorNameProps) {
  const t = useT();
  const text = bare ? (
    <span className={cn("truncate", mono && "font-mono text-xs")}>{name}</span>
  ) : (
    <TruncatedText mono={mono}>{name}</TruncatedText>
  );
  if (!deleted && !service) return text;
  // Name, then the badge, then "(deleted)" when both apply (D-15). The name truncates first:
  // the badge and the deletion note are shrink-0.
  return (
    <span className={cn("flex min-w-0 gap-1", service ? "items-center" : "items-baseline")}>
      {text}
      {service ? (
        <>
          {" "}
          <ServiceAccountBadge />
        </>
      ) : null}
      {deleted ? (
        <>
          {" "}
          <span className="shrink-0 text-muted-foreground">{t("audit.deleted")}</span>
        </>
      ) : null}
    </span>
  );
}
