// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useT } from "@/i18n/use-t";

// Build-time source URL (Vite define). The docs ship with the source, so the link is the constant and
// a fixed path, never anything the server sends.
declare const __TIERPLAN_SOURCE_URL__: string;
const SCANNING_DOCS_PATH = "/blob/main/docs/vulnerabilities.md";

// VulnsDocsLink is the "How scanning works" link to docs/vulnerabilities.md. It opens in a new tab and
// is drawn after a body whose text does not carry it (vulns.docsLink in the i18n notes).
export function VulnsDocsLink({ className }: { className?: string }) {
  const t = useT();
  return (
    <a
      href={`${__TIERPLAN_SOURCE_URL__}${SCANNING_DOCS_PATH}`}
      target="_blank"
      rel="noopener noreferrer"
      className={[
        "rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none",
        className,
      ]
        .filter(Boolean)
        .join(" ")}
    >
      {t("vulns.docsLink")}
    </a>
  );
}
