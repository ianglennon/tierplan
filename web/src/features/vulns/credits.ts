// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// The credits for the vulnerability data TierPlan mirrors (FIND-05, D-01, D-04). This is the one
// list: Settings > About renders it, and credits.test.ts fails when docs/vulnerabilities.md does not
// carry every name and the NVD sentence. The strings are legal text and identifiers, so they stay
// here word for word and are never i18n keys and never anything the server sends.

// Build-time source URL (Vite define), as in docs-link.tsx.
declare const __TIERPLAN_SOURCE_URL__: string;

export interface Credit {
  readonly name: string;
  readonly url: string;
  readonly licence: string;
  readonly licenceUrl: string;
  readonly notice: string;
}

// The NVD's own wording for a service that uses its data. Shown above the list, not as a row.
export const NVD_NOTICE =
  "This product uses data from the NVD API but is not endorsed or certified by the NVD.";

const CC_BY = "https://creativecommons.org/licenses/by/4.0/";
const CC_BY_SA = "https://creativecommons.org/licenses/by-sa/4.0/";
const MIT = "https://opensource.org/license/mit";
const APACHE = "https://www.apache.org/licenses/LICENSE-2.0";
const CHAINGUARD_LICENCE =
  "https://www.chainguard.dev/legal/chainguard-license-for-commercial-scanners";

// The order is the order the About block draws and the test pins.
export const CREDITS: readonly Credit[] = [
  {
    name: "Aqua Security trivy-db",
    url: "https://github.com/aquasecurity/trivy-db",
    licence: "Apache-2.0",
    licenceUrl: APACHE,
    notice:
      "Vulnerability database built and published by Aqua Security (https://github.com/aquasecurity/trivy-db), mirrored unmodified by TierPlan.",
  },
  {
    name: "GitHub Advisory Database",
    url: "https://github.com/advisories",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "Contains data from the GitHub Advisory Database (https://github.com/advisories), licensed under CC BY 4.0 (https://creativecommons.org/licenses/by/4.0/).",
  },
  {
    name: "Go Vulnerability Database",
    url: "https://pkg.go.dev/vuln/",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "Contains data from the Go Vulnerability Database (https://pkg.go.dev/vuln/), (c) The Go Authors, licensed under CC BY 4.0.",
  },
  {
    name: "Red Hat security data",
    url: "https://access.redhat.com/security/data",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "Contains Red Hat security data, (c) Red Hat, Inc., licensed under CC BY 4.0. Original: https://access.redhat.com/security/data",
  },
  {
    name: "SUSE security data",
    url: "https://www.suse.com/support/security/",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "SUSE security data (c) SUSE, licensed under CC BY 4.0, https://www.suse.com/support/security/.",
  },
  {
    name: "Julia advisories",
    url: "https://github.com/JuliaLang/SecurityAdvisories.jl",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "Julia ecosystem advisories, JuliaLang/SecurityAdvisories.jl, licensed under CC BY 4.0.",
  },
  {
    name: "Official Kubernetes CVE feed",
    url: "https://kubernetes.io/docs/reference/issues-security/official-cve-feed/",
    licence: "CC BY 4.0",
    licenceUrl: CC_BY,
    notice:
      "(c) The Kubernetes Authors, Official Kubernetes CVE Feed, CC BY 4.0, https://kubernetes.io/docs/reference/issues-security/official-cve-feed/",
  },
  {
    name: "Alpine Linux secdb",
    url: "https://secdb.alpinelinux.org/",
    licence: "CC BY-SA 4.0",
    licenceUrl: "https://secdb.alpinelinux.org/license.txt",
    notice:
      "Alpine Linux secdb, https://secdb.alpinelinux.org/, licensed under CC BY-SA 4.0 (https://secdb.alpinelinux.org/license.txt).",
  },
  {
    name: "Ubuntu CVE Tracker",
    url: "https://git.launchpad.net/ubuntu-cve-tracker",
    licence: "CC BY-SA 4.0",
    licenceUrl: CC_BY_SA,
    notice:
      "Ubuntu CVE data (c) Canonical Ltd., https://git.launchpad.net/ubuntu-cve-tracker; the tracker software is GPL-2.0-or-later. The feed is listed as CC BY-SA 4.0.",
  },
  {
    name: "Node.js Ecosystem Security Working Group",
    url: "https://github.com/nodejs/security-wg",
    licence: "MIT",
    licenceUrl: MIT,
    notice: "Copyright (c) Node.js Foundation",
  },
  {
    name: "GitLab Advisory Database Community",
    url: "https://gitlab.com/gitlab-org/advisories-community",
    licence: "MIT",
    licenceUrl: MIT,
    notice: "Copyright (c) 2020 GitLab B.V.",
  },
  {
    name: "Azure Linux Vulnerability Data",
    url: "https://github.com/microsoft/AzureLinuxVulnerabilityData",
    licence: "MIT",
    licenceUrl: MIT,
    notice: "Copyright (c) Microsoft Corporation",
  },
  {
    name: "Bitnami Vulnerability Database",
    url: "https://github.com/bitnami/vulndb",
    licence: "Apache-2.0",
    licenceUrl: APACHE,
    notice: "Copyright 2025 Broadcom",
  },
  {
    name: "Aqua vuln-list-aqua",
    url: "https://github.com/aquasecurity/vuln-list-aqua",
    licence: "Apache-2.0",
    licenceUrl: APACHE,
    notice:
      "Vulnerability data published by Aqua Security (https://github.com/aquasecurity/vuln-list-aqua), licensed under Apache-2.0.",
  },
  {
    name: "Wolfi and Chainguard security data",
    url: "https://images.chainguard.dev/security",
    licence: "Chainguard licence (2026-09-01)",
    licenceUrl: CHAINGUARD_LICENCE,
    notice:
      "Contains Wolfi and Chainguard security data created by Chainguard (https://packages.wolfi.dev/os/security.json, https://packages.cgr.dev/chainguard/security.json), subject to the Chainguard License for Commercial Scanners dated 2026-09-01 (https://www.chainguard.dev/legal/chainguard-license-for-commercial-scanners).",
  },
];

// The docs section that holds the same list and the licence texts.
export const CREDITS_DOCS_HASH = "data-sources-and-credits";

// creditsDocsUrl is the docs link, built from the build-time source URL and a fixed path, never from
// anything the server sends.
export function creditsDocsUrl(): string {
  return `${__TIERPLAN_SOURCE_URL__}/blob/main/docs/vulnerabilities.md#${CREDITS_DOCS_HASH}`;
}
