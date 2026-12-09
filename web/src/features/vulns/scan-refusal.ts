// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { StackJobItem } from "@/api/stacks";
import type { RefusedImage } from "@/features/vulns/scan-refusal-alert";
import { SCAN_STEP } from "@/features/vulns/scan-step-rows";
import { thresholdText } from "@/features/vulns/vuln-badge";
import type { OverrideKey } from "@/features/vulns/vuln-override-dialog";

// What a job's scan step says when the gate refused it (GATE-02, GATE-03, S3). The server decided: the
// step failed with vuln_blocked or vuln_unverified, its result echoes the switches and every key the
// refusal is about, and the sub-rows say which image and platform each key belongs to. This only reads that
// into the shape the refusal Alert and the override dialog take. It counts nothing and judges nothing.

type Translate = (key: string, options?: Record<string, unknown>) => string;

export const VULN_BLOCKED = "vuln_blocked";
export const VULN_UNVERIFIED = "vuln_unverified";

export interface ScanRefusal {
  code: typeof VULN_BLOCKED | typeof VULN_UNVERIFIED;
  // The refused images in the order the sub-rows list them, once each however many platforms are refused.
  images: RefusedImage[];
  // The block threshold as a score, from the refused sub-rows.
  threshold: number | undefined;
  blocking: boolean;
  overrideAllowed: boolean;
  // The server said nobody started the job.
  automatic: boolean;
  // The refusal's own keys, in the form the server gave them. An override must name every one.
  keys: string[];
  rows: StackJobItem[];
  // The image the step's result names, for the announcement.
  image: string;
}

// isScanRefusalCode says whether a failure code is the gate's refusal.
export function isScanRefusalCode(code: string | undefined): boolean {
  return code === VULN_BLOCKED || code === VULN_UNVERIFIED;
}

// imageOfRow is the image reference a refused sub-row is for.
function imageOfRow(row: StackJobItem): string {
  return row.result?.image || row.id.slice(`${SCAN_STEP}:`.length).split("|")[0] || row.label;
}

function numberOf(raw: string | undefined): number | undefined {
  if (raw === undefined || raw === "") return undefined;
  const n = Number(raw);
  return Number.isFinite(n) ? n : undefined;
}

// keysOf reads the step's keys, a JSON array of text. Anything else reads as none.
function keysOf(raw: string | undefined): string[] {
  if (!raw) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    return Array.isArray(parsed)
      ? parsed.filter((k): k is string => typeof k === "string" && k !== "")
      : [];
  } catch {
    return [];
  }
}

// tokenOf is a key in the one form two spellings share: the hex of the digest, then the platform parts joined
// with underscores. The step lists keys as "sha256:<hex> os/arch" and a sub-row as the token form.
function tokenOf(key: string): string {
  const space = key.indexOf(" ");
  if (space < 0) return key;
  return `${key.slice(0, space).replace(/^sha256:/, "")}_${key.slice(space + 1).replace(/\//g, "_")}`;
}

// scanRefusalOf is the refusal a job's items record, or undefined when the scan step did not fail with one.
export function scanRefusalOf(
  items: readonly StackJobItem[] | null | undefined,
): ScanRefusal | undefined {
  const all = items ?? [];
  const step = all.find((i) => i.id === SCAN_STEP);
  if (step?.state !== "failed" || !isScanRefusalCode(step.code)) return undefined;
  const result = step.result ?? {};
  const rows = all.filter(
    (i) =>
      i.id.startsWith(`${SCAN_STEP}:`) &&
      (i.result?.outcome === "blocked" || i.result?.outcome === "unverified"),
  );
  const stepImage = result.image ?? "";
  // The images the refusal is about, one for each image and not for each platform of it, and only those the
  // refusal's own code names: a blocked refusal counts the images with findings, an unverified one the images
  // that could not be checked. The server's own message counts images the same way.
  const named = rows.filter(
    (r) => r.result?.outcome === (step.code === VULN_BLOCKED ? "blocked" : "unverified"),
  );
  const images: RefusedImage[] = [];
  const seen = new Set<string>();
  for (const r of named.length > 0 ? named : rows) {
    const image = imageOfRow(r);
    if (seen.has(image)) continue;
    seen.add(image);
    images.push({
      image,
      platform: r.result?.platform || undefined,
      reasonCode: r.result?.reasonCode || undefined,
    });
  }
  if (images.length === 0 && stepImage) images.push({ image: stepImage });
  const threshold = rows.map((r) => numberOf(r.result?.threshold)).find((n) => n !== undefined);
  let keys = keysOf(result.keys);
  // A step that carries no list of its own (an older job) is covered by the sub-rows' keys.
  if (keys.length === 0) {
    keys = rows.flatMap((r) => (r.result?.key ?? "").split(",").filter((k) => k !== ""));
  }
  return {
    code: step.code as ScanRefusal["code"],
    images,
    threshold,
    blocking: result.blocking === "true",
    overrideAllowed: result.overrideAllowed === "true",
    automatic: result.automatic === "true",
    keys: [...new Set(keys)],
    rows,
    image: images[0]?.image ?? stepImage,
  };
}

// overrideKeysOf is every key an override must name, each with the image it belongs to and what is wrong with
// it: how many findings block it, or why it could not be checked. A key no sub-row owns still counts, under
// the image the step names, so the override never leaves a refused key out.
export function overrideKeysOf(t: Translate, refusal: ScanRefusal): OverrideKey[] {
  const owner = new Map<string, StackJobItem>();
  for (const row of refusal.rows) {
    for (const token of (row.result?.key ?? "").split(",")) {
      if (token !== "" && !owner.has(token)) owner.set(token, row);
    }
  }
  return refusal.keys.map((key): OverrideKey => {
    const row = owner.get(tokenOf(key));
    if (!row) return { key, image: refusal.image };
    const result = row.result ?? {};
    const image = imageOfRow(row) || refusal.image;
    const base = { key, image, platform: result.platform || undefined };
    if (result.outcome === "unverified") return { ...base, reason: result.reasonCode || "unknown" };
    const count = numberOf(result.blockCount);
    return count === undefined
      ? base
      : {
          ...base,
          breakdown: t("vulnsGate.review.blockCount", {
            count,
            threshold: thresholdText(t, numberOf(result.threshold) ?? refusal.threshold),
          }),
        };
  });
}
