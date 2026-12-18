// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute } from "@tanstack/react-router";

import { adminTokensSearchSchema } from "@/features/access/admin-tokens-search";
import { AdminTokensTable } from "@/features/access/admin-tokens-table";
import { useDocumentTitle } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// Settings > Access > API tokens: every token on the server. The parent route has already refused
// anyone without users.manage, and the server refuses the list again. The filters are the
// validated search params, so a filtered view is a link.
function AdminTokensTab() {
  const t = useT();
  useDocumentTitle(t("adminTokens.tabTitle"));
  return <AdminTokensTable />;
}

export const Route = createFileRoute("/_app/settings/access/tokens")({
  validateSearch: adminTokensSearchSchema,
  component: AdminTokensTab,
});
