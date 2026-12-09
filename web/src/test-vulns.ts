// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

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
