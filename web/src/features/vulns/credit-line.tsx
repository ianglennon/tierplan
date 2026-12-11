// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";

import { creditsDocsUrl } from "@/features/vulns/credits";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The About block's section id (web/src/routes/_app/settings/about.tsx). Not CREDITS_DOCS_HASH, which
// is the anchor of the docs section.
const ABOUT_HASH = "vulnerability-data";

// Same look as VulnsDocsLink: the accent link with the 2px focus ring.
const LINK_CLASS =
  "rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none";

// VulnsCreditLine is the one muted line at the foot of the Vulnerabilities page that credits the data
// (FIND-05, D-03). It does not repeat the credit list or the NVD sentence; the full notice is in
// Settings > About and the docs. With settings.read the link goes to the About block, and without it
// to the docs section in a new tab, so it never lands on a page that would answer "no permission".
// The target is decided by the permission alone, never by anything the server sends.
export function VulnsCreditLine() {
  const t = useT();
  const canReadSettings = usePermission("settings.read");
  return (
    <p className="text-xs text-muted-foreground">
      {t("vulns.credit.line")}{" "}
      {canReadSettings ? (
        <Link to="/settings/about" hash={ABOUT_HASH} className={LINK_CLASS}>
          {t("vulns.credit.link")}
        </Link>
      ) : (
        <a
          href={creditsDocsUrl()}
          target="_blank"
          rel="noopener noreferrer"
          aria-label={t("vulns.credit.linkNewTab")}
          className={LINK_CLASS}
        >
          {t("vulns.credit.link")}
        </a>
      )}
    </p>
  );
}
