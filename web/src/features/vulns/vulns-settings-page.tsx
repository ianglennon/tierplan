// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { AboutScannerCard } from "@/features/vulns/about-scanner-card";
import { AllIgnoresCard } from "@/features/vulns/all-ignores-card";
import { ScanDefaultsCard } from "@/features/vulns/scan-defaults-card";
import { VulnDBCard } from "@/features/vulns/vuln-db-card";

// VulnsSettingsPage is the card stack of Settings > Vulnerabilities (UI-SPEC S5), 24px apart and
// 16px under 768px. The cards sit in this order, and a later plan inserts its card at its place and
// touches nothing else here:
//
//   1. Scanning defaults (34-21)
//   2. Vulnerability database (34-12)
//   3. Ignores for all environments (34-12), drawn only with vulns.ignore_all
//   4. About the scanner (this plan)
export function VulnsSettingsPage() {
  return (
    <div className="flex flex-col gap-4 md:gap-6">
      <ScanDefaultsCard />
      <VulnDBCard />
      <AllIgnoresCard />
      <AboutScannerCard />
    </div>
  );
}
