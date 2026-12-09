// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { StackJobItem, StackReviewImage } from "@/api/stacks";
import type {
  VulnFinding,
  VulnFindingAffected,
  VulnFindingCve,
  VulnFindings,
  VulnFindingsGroup,
  VulnFindingsImage,
} from "@/api/vuln-findings";
import type { VulnCoverage, VulnImage, VulnRollup, VulnSummary, VulnVerdict } from "@/api/vulns";

// A verdict with nothing in it, at the default thresholds (notify at Medium, block at Critical). A test
// sets the counts it cares about; notify is set with them, as the server's four notify counts add up to it.
export function vulnVerdict(over: Partial<VulnVerdict> = {}): VulnVerdict {
  const notifyCritical = over.notifyCritical ?? 0;
  const notifyHigh = over.notifyHigh ?? 0;
  const notifyMedium = over.notifyMedium ?? 0;
  const notifyLow = over.notifyLow ?? 0;
  return {
    block: 0,
    blockMin: 9,
    critical: notifyCritical,
    estimated: 0,
    fixable: 0,
    high: notifyHigh,
    ignored: 0,
    low: notifyLow,
    medium: notifyMedium,
    noFix: 0,
    notify: notifyCritical + notifyHigh + notifyMedium + notifyLow,
    notifyCritical,
    notifyHigh,
    notifyLow,
    notifyMedium,
    notifyMin: 4,
    unscored: 0,
    worstScore: 0,
    ...over,
  };
}

// A coverage tally with every image covered.
export function vulnCoverage(over: Partial<VulnCoverage> = {}): VulnCoverage {
  return {
    agentNeeded: 0,
    failed: 0,
    notScanned: 0,
    queued: 0,
    revoked: 0,
    scanning: 0,
    stale: 0,
    unscannable: 0,
    ...over,
  };
}

// One roll-up row of the summary: a stack, a service, a container or the environment. Clean and fully
// covered by default.
export function vulnRollup(over: Partial<VulnRollup> = {}): VulnRollup {
  return {
    coverage: vulnCoverage(),
    dbAgeDays: 0,
    dbLevel: "current",
    failCode: "",
    id: "",
    images: 1,
    name: "web",
    nodeId: "",
    reason: "",
    scannedAt: "2026-12-09T10:00:00Z",
    state: "clean",
    unscanned: 0,
    verdict: vulnVerdict(),
    ...over,
  };
}

// The summary answer of an environment: the thresholds and the roll-ups, with an environment row that is
// clean. A test lists the rows it wants in stacks, services and containers.
export function vulnSummary(over: Partial<VulnSummary> = {}): VulnSummary {
  return {
    blockMin: 9,
    containers: [],
    environment: vulnRollup({ name: "" }),
    local: false,
    notifyMin: 4,
    scanOn: true,
    scans: [],
    services: [],
    stacks: [],
    ...over,
  };
}

// One image of the image list with a scanned, clean result. A test sets the state, the verdict or the
// failure it wants to see.
export function vulnImage(over: Partial<VulnImage> = {}): VulnImage {
  return {
    badge: { dbAgeDays: 0, dbLevel: "current", reason: "", state: "clean" },
    code: "",
    counts: { critical: 0, high: 0, low: 0, medium: 0, unknown: 0 },
    dbSchema: 2,
    hasResult: true,
    imageIds: ["sha256:aaa"],
    key: "aaa_linux_amd64",
    names: ["nginx:1.27"],
    nodes: 1,
    platform: "linux/amd64",
    reason: "",
    repositories: ["nginx"],
    scannedAt: "2026-12-09T10:00:00Z",
    stacks: [],
    state: "scanned",
    used: true,
    verdict: vulnVerdict(),
    via: "full",
    ...over,
  };
}

// One finding line of an image: a scored critical finding with a fix, by default.
export function vulnFinding(over: Partial<VulnFinding> = {}): VulnFinding {
  return {
    band: "critical",
    block: false,
    dataSource: "nvd",
    effective: { kind: "scored", score: 9.8, source: "nvd", version: "3.x" },
    fixable: true,
    fixed: "3.0.2",
    ignored: false,
    installed: "3.0.1",
    notify: true,
    pkg: "openssl",
    pkgType: "os",
    severity: "CRITICAL",
    status: "fixed",
    vulnId: "CVE-2026-0001",
    ...over,
  };
}

// One image row of the findings answer: nginx in environment e1 with two critical and one high line,
// three of them fixable, run by one container of the stack web.
export function vulnFindingsImage(over: Partial<VulnFindingsImage> = {}): VulnFindingsImage {
  return {
    containers: [{ id: "c1", name: "web_app.1", nodeId: "n1", service: "web_app", stack: "web" }],
    counts: { critical: 2, high: 1, low: 0, medium: 0 },
    envId: "e1",
    envName: "e1",
    fixable: 3,
    imageIds: ["sha256:aaa"],
    key: "aaa_linux_amd64",
    muted: false,
    names: ["nginx:1.27"],
    platform: "linux/amd64",
    repositories: ["nginx"],
    repository: "nginx",
    scannedAt: "2026-12-09T10:00:00Z",
    services: ["web_app"],
    stacks: ["web"],
    unscored: 0,
    used: true,
    worstScore: 9.8,
    ...over,
  };
}

// One environment group of the findings answer, holding the images it is given.
export function vulnFindingsGroup(over: Partial<VulnFindingsGroup> = {}): VulnFindingsGroup {
  return {
    envId: "e1",
    envName: "e1",
    images: [vulnFindingsImage()],
    lastScanAt: "2026-12-09T10:00:00Z",
    ...over,
  };
}

// The answer of the findings route: one environment with one vulnerable image, scanning complete and no
// notice. A test sets the groups, notices and coverage it wants to see.
export function vulnFindings(over: Partial<VulnFindings> = {}): VulnFindings {
  const groups = over.groups ?? [vulnFindingsGroup()];
  const images = groups.reduce((n, g) => n + (g.images?.length ?? 0), 0);
  return {
    agentNeeded: [],
    chips: { all: 3, critical: 2, high: 3, medium: 3 },
    coverage: "complete",
    cves: [],
    failedEnvironments: [],
    groups,
    notScanned: [],
    scanOff: [],
    total: images,
    truncated: false,
    unscannedImages: 0,
    unscored: { cves: [], images: [], total: 0, truncated: false },
    ...over,
  };
}

// One image a vulnerability is found in: nginx in environment e1 with one line, in the openssl package.
export function vulnAffected(over: Partial<VulnFindingAffected> = {}): VulnFindingAffected {
  return {
    envId: "e1",
    envName: "e1",
    findings: [vulnFinding()],
    imageIds: ["sha256:aaa"],
    key: "aaa_linux_amd64",
    names: ["nginx:1.27"],
    platform: "linux/amd64",
    repositories: ["nginx"],
    worstScore: 9.8,
    ...over,
  };
}

// One vulnerability row of the By CVE answer: found in one image of one environment.
export function vulnCveRow(over: Partial<VulnFindingCve> = {}): VulnFindingCve {
  return {
    affected: [vulnAffected()],
    band: "critical",
    environments: 1,
    fixable: 1,
    images: 1,
    moreAffected: 0,
    vulnId: "CVE-2026-0001",
    worstScore: 9.8,
    ...over,
  };
}

// The scan step of a deploy as the server reports it: done, with the result it sets. A test gives the
// skip or the outcome it wants in over.result.
export function scanStepItem(over: Partial<StackJobItem> = {}): StackJobItem {
  return {
    code: "",
    current: 0,
    detail: "",
    id: "scan",
    kind: "step",
    label: "Check for vulnerabilities",
    message: "",
    parent: "",
    state: "done",
    total: 0,
    unit: "",
    ...over,
    result: { ...over.result },
  };
}

// One sub-row of the scan step, for an image and platform key: waiting, with the node and image a test
// then overrides. Its result keys are the server's (phase, node, startedAt, source, outcome, badge, ...).
export function scanSubRow(over: Partial<StackJobItem> = {}): StackJobItem {
  return {
    code: "",
    current: 0,
    detail: "",
    id: "scan:nginx@sha256:aaa",
    kind: "step",
    label: "nginx@sha256:aaa",
    message: "",
    parent: "scan",
    state: "waiting",
    total: 0,
    unit: "",
    ...over,
    result: { phase: "waiting", image: "nginx@sha256:aaa", repository: "nginx", ...over.result },
  };
}

// The stored verdict of a review row: a clean, scanned image at the default thresholds. A test sets the
// state, the badge and the verdict it wants to see. Rows that are not scanned carry the badge the server
// gives them (not_scanned, agent_needed, ...).
export function reviewVuln(
  over: Partial<NonNullable<StackReviewImage["vuln"]>> = {},
): NonNullable<StackReviewImage["vuln"]> {
  return {
    badge: { dbAgeDays: 0, dbLevel: "current", reason: "", state: "clean" },
    keys: ["aaa_linux_amd64"],
    scannedAt: "2026-12-09T10:00:00Z",
    state: "verdict",
    verdict: vulnVerdict(),
    wouldBlock: false,
    ...over,
  };
}

// One image a switch was refused for, as ScanRefusalAlert is given it: a blocked nginx by default.
export function refusedImage(
  over: Partial<{ image: string; platform: string; reasonCode: string }> = {},
): { image: string; platform?: string; reasonCode?: string } {
  return { image: "docker.io/library/nginx:1.27", ...over };
}
