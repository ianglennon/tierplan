// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { SettingsCard } from "@/features/environments/settings-card";
import { VulnsDocsLink } from "@/features/vulns/docs-link";
import { useT } from "@/i18n/use-t";

// AboutScannerCard says what is scanned, where the scanner runs and what it can miss offline (D-11
// card 4). Body text and the docs link only: nothing here is a setting.
export function AboutScannerCard() {
  const t = useT();
  return (
    <SettingsCard title={t("vulns.about.title")}>
      <p className="text-sm">{t("vulns.about.body")}</p>
      <p className="text-sm">
        <VulnsDocsLink />
      </p>
    </SettingsCard>
  );
}
