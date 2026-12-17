// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute } from "@tanstack/react-router";

import { ServiceAccountsTable } from "@/features/access/service-accounts-table";
import { useDocumentTitle } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// Settings > Access > Service accounts. The parent route has already refused
// anyone without users.manage, and the server refuses the list again.
function ServiceAccountsTab() {
  const t = useT();
  useDocumentTitle(t("serviceAccounts.tabTitle"));
  return <ServiceAccountsTable />;
}

export const Route = createFileRoute("/_app/settings/access/service-accounts")({
  component: ServiceAccountsTab,
});
