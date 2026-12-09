// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute } from "@tanstack/react-router";

import { NoPermission } from "@/components/full-page-state";
import { VulnsSettingsPage } from "@/features/vulns/vulns-settings-page";
import { useDocumentTitle, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// Settings > Vulnerabilities (D-11): the scanning defaults, the database, the ignores that apply to
// every environment and the About the scanner card. Opening it needs settings.read; each card checks
// what it changes, and the server checks every route again.
function VulnerabilitiesTab() {
  const t = useT();
  useDocumentTitle(t("settings.tabs.vulnerabilities"));
  const allowed = usePermission("settings.read");
  if (!allowed) return <NoPermission />;
  return <VulnsSettingsPage />;
}

export const Route = createFileRoute("/_app/settings/vulnerabilities")({
  component: VulnerabilitiesTab,
});
