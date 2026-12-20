// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Bot } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { useT } from "@/i18n/use-t";

// ServiceAccountBadge marks a principal that cannot sign in (D-15). It never truncates: the text is
// the whole signal, the icon only decoration, and it is a label, never a button.
export function ServiceAccountBadge() {
  const t = useT();
  return (
    <Badge variant="outline" className="shrink-0">
      <Bot aria-hidden="true" />
      {t("serviceAccounts.badge")}
    </Badge>
  );
}
