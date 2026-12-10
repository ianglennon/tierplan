// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { Check, CircleX, Clock, History, Minus, TriangleAlert } from "lucide-react";
import { useEffect, useState } from "react";

import type { StackJobItem } from "@/api/stacks";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Spinner } from "@/components/ui/spinner";
import { useEnvName } from "@/features/resources/use-env-name";
import { ScoreText } from "@/features/vulns/score";
import type { VulnVerdict } from "@/features/vulns/types";
import { thresholdText, VulnBadge, type VulnBadgeState } from "@/features/vulns/vuln-badge";
import { keyExists, useT } from "@/i18n/use-t";
import { formatBytes, formatRelative } from "@/lib/format";

// The scan step of a deploy and the sub-rows under it (GATE-01, D-09, UI-SPEC S1). Everything here is
// the server's word made readable: the step's skip reason, the phase of each image and platform, the
// node it runs on, the verdict, the findings. The component draws props and fetches nothing of its own;
// it counts no finding, compares no score and decides no outcome.

type Translate = (key: string, options?: Record<string, unknown>) => string;

// The ID of the scan step, and of a sub-row: scan:<image> or scan:<image>|<platform>.
export const SCAN_STEP = "scan";

// The skip the server records when the gate is not wired in: the step is not drawn at all.
export const SKIP_GATE_OFF = "gate_off";

// How many findings a sub-row lists before it says "and n more".
const FINDINGS_SHOWN = 5;

// The failure codes whose words are a whole sentence, not a reason to put after "Couldn't check this
// image:". Every other code reads as a clause.
const SENTENCE_REASONS: ReadonlySet<string> = new Set(["gate_timeout", "no_capable_holder"]);

const LINK_CLASS =
  "rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none";

// scanSkipSentence is the sentence for why a scan step had no work, or undefined for a code this build
// has no words for (and for gate_off, which is drawn as nothing). A skip is never worded as a clean
// result.
export function scanSkipSentence(
  t: Translate,
  skip: string | undefined,
  environment: string,
): string | undefined {
  switch (skip) {
    case "no_image_changes":
    case "rollback":
    case "system":
    case "agent_needed":
      return t(`vulnsGate.skip.${skip}`);
    case "scanning_off":
      return t("vulnsGate.skip.scanning_off", { environment });
    default:
      return undefined;
  }
}

// ScanSkip is the sentence of a scan step that ended with a skip. It reads the environment's name for
// the one skip that names it.
function ScanSkip({ skip, envId }: { skip: string; envId: string }) {
  const t = useT();
  const environment = useEnvName(envId);
  const sentence = scanSkipSentence(t, skip, environment);
  if (!sentence) return null;
  return <p className="ms-6 text-xs text-muted-foreground break-words">{sentence}</p>;
}

// parseJson reads a JSON field of a result. A field that is missing or is not the JSON it should be reads
// as absent: the console never throws on what a result holds.
function parseJson(raw: string | undefined): unknown {
  if (!raw) return undefined;
  try {
    return JSON.parse(raw);
  } catch {
    return undefined;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

// verdictOf is the verdict the server sent with a finished sub-row, or undefined. It is passed to the
// badge as it came: nothing in it is read here.
function verdictOf(raw: string | undefined): VulnVerdict | undefined {
  const value = parseJson(raw);
  return isRecord(value) ? (value as unknown as VulnVerdict) : undefined;
}

interface Finding {
  id: string;
  pkg: string;
  installed: string;
  score: number | undefined;
}

// findingsOf are the finding lines the server sent, at most the five it caps them at, in its order.
export function findingsOf(raw: string | undefined): Finding[] {
  const value = parseJson(raw);
  if (!Array.isArray(value)) return [];
  const out: Finding[] = [];
  for (const entry of value) {
    if (!isRecord(entry) || typeof entry.id !== "string" || entry.id === "") continue;
    const score = Number(entry.score);
    out.push({
      id: entry.id,
      pkg: typeof entry.package === "string" ? entry.package : "",
      installed: typeof entry.installed === "string" ? entry.installed : "",
      score:
        entry.score === undefined || entry.score === "" || Number.isNaN(score) ? undefined : score,
    });
  }
  return out.slice(0, FINDINGS_SHOWN);
}

// Whole numbers a result holds as text, or undefined when it is missing or not a number.
export function numberOf(raw: string | undefined): number | undefined {
  if (raw === undefined || raw === "") return undefined;
  const n = Number(raw);
  return Number.isFinite(n) ? n : undefined;
}

// clockText is the time a scan has run as mm:ss, from the server's startedAt. A time that is missing or
// in the future reads as 00:00.
function clockText(startedAt: string | undefined, now: number): string | undefined {
  const started = startedAt ? Date.parse(startedAt) : Number.NaN;
  if (Number.isNaN(started)) return undefined;
  const seconds = Math.max(0, Math.floor((now - started) / 1000));
  const mm = String(Math.floor(seconds / 60)).padStart(2, "0");
  const ss = String(seconds % 60).padStart(2, "0");
  return `${mm}:${ss}`;
}

// useSecond is the time in milliseconds, advancing each second while the clock is on screen. It is its
// own tick because useNow moves in half a minute and a scan clock would stand still between.
function useSecond(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, []);
  return now;
}

// ScanClock is the sentence of a scan in progress: the node and the time it has run. The digits are
// tabular so the line does not jitter, and the clock continues from the server's startedAt.
function ScanClock({ node, startedAt }: { node: string; startedAt: string | undefined }) {
  const t = useT();
  const now = useSecond();
  const elapsed = clockText(startedAt, now);
  return (
    <span className="tabular-nums">
      {elapsed === undefined
        ? t("vulnsGate.step.scanningNoClock", { node })
        : t("vulnsGate.step.scanning", { node, elapsed })}
    </span>
  );
}

// reasonText maps the server's failure code to TierPlan's own words. The scanner's text is never drawn:
// a code this build has no words for reads as "the scanner gave no reason".
export function reasonText(t: Translate, code: string | undefined, platform: string): string {
  const known =
    code !== undefined && /^[a-z_]+$/.test(code) && keyExists(`vulns.failReason.${code}`);
  return t(`vulns.failReason.${known ? code : "unknown"}`, {
    platform: platform || t("vulnsGate.step.platformFallback"),
  });
}

// reasonClause is the reason as a clause to put after a colon ("Couldn't check this image: ..."): the words
// of reasonText, except that a reason that is a whole sentence reads in its clause form, so it never puts a
// capital letter and a second sentence after the colon.
export function reasonClause(t: Translate, code: string | undefined, platform: string): string {
  if (code !== undefined && SENTENCE_REASONS.has(code)) {
    return t(`vulns.failClause.${code}`, {
      platform: platform || t("vulnsGate.step.platformFallback"),
    });
  }
  return reasonText(t, code, platform).replace(/\.$/, "");
}

// Mark is the mark of one sub-row, from the phase and outcome the server reports.
function Mark({ phase, state, outcome }: { phase: string; state: string; outcome: string }) {
  if (state === "failed") {
    return <CircleX aria-hidden="true" className="size-4 text-destructive" />;
  }
  if (state === "cancelled") {
    return <Minus aria-hidden="true" className="size-4 text-muted-foreground" />;
  }
  switch (phase) {
    case "queued":
      return <Clock aria-hidden="true" className="size-4 text-muted-foreground" />;
    case "pulling":
    case "scanning":
      return <Spinner aria-hidden="true" />;
    case "done":
      // A refused image is the red mark, a switch the gate let through with findings or a failed check the
      // amber one (UI-SPEC "Scan step marks and tones").
      if (outcome === "blocked" || outcome === "unverified") {
        return <CircleX aria-hidden="true" className="size-4 text-destructive" />;
      }
      return outcome === "warned" || outcome === "overridden" ? (
        <TriangleAlert aria-hidden="true" className="size-4 text-status-warning-text" />
      ) : (
        <Check aria-hidden="true" className="size-4 text-status-online-text" />
      );
    default:
      return <Minus aria-hidden="true" className="size-4 text-muted-foreground" />;
  }
}

// phaseOf is the phase of a sub-row: the server's own word, or the one its state implies.
function phaseOf(row: StackJobItem): string {
  const phase = row.result?.phase;
  if (phase) return phase;
  return row.state === "done" ? "done" : "waiting";
}

// imageOf is the image reference a sub-row is for: the server's field, or the id past the prefix.
function imageOf(row: StackJobItem): string {
  return row.result?.image || row.id.slice(`${SCAN_STEP}:`.length).split("|")[0] || row.label;
}

// PhaseSentence is the sentence of a sub-row that has not finished: what it waits for, or does, and on
// which node.
function PhaseSentence({ row, phase }: { row: StackJobItem; phase: string }) {
  const t = useT();
  const result = row.result ?? {};
  const node = result.node || t("vulnsGate.step.nodeFallback");
  switch (phase) {
    case "queued": {
      const ahead = numberOf(result.queuedBehind) ?? 0;
      return (
        <span>
          {ahead > 0
            ? t("vulnsGate.step.queuedBehind", { count: ahead })
            : t("vulnsGate.step.queuedFree", { node })}
        </span>
      );
    }
    case "pulling":
      return (
        <span>
          {t("vulnsGate.step.pulling", { node })}
          {row.total > 0 ? (
            <span className="ms-2 tabular-nums">
              {t("stackPull.progress", {
                done: formatBytes(row.current),
                total: formatBytes(row.total),
              })}
            </span>
          ) : null}
        </span>
      );
    case "scanning":
      return <ScanClock node={node} startedAt={result.startedAt} />;
    case "waiting":
      return <span>{t("vulnsGate.step.waiting")}</span>;
    default:
      // A phase this build has no words for reads as the item's own state.
      return <span>{t(`stackDeploy.state.${row.state}`)}</span>;
  }
}

// VerdictSentence is the sentence after the badge of a finished sub-row: nothing at or above the
// threshold, the findings the deploy went on past, the reason a check could not be made, or the refusal.
function VerdictSentence({ row }: { row: StackJobItem }) {
  const t = useT();
  const result = row.result ?? {};
  const outcome = result.outcome;
  const threshold = numberOf(result.threshold);
  const thresholdWords = threshold === undefined ? undefined : thresholdText(t, threshold);
  const blockCount = numberOf(result.blockCount);
  if (outcome === "warned" && result.reasonCode) {
    const reason = reasonText(t, result.reasonCode, result.platform ?? "");
    return (
      <span>
        {SENTENCE_REASONS.has(result.reasonCode)
          ? t("vulnsGate.step.warnSentence", { reason })
          : t("vulnsGate.step.warnReason", { reason })}
      </span>
    );
  }
  if (outcome === "warned" && blockCount !== undefined && blockCount > 0 && thresholdWords) {
    return (
      <span>
        {t("vulnsGate.step.warnFindings", { count: blockCount, threshold: thresholdWords })}
      </span>
    );
  }
  if (outcome === "unverified") {
    const reason = reasonText(t, result.reasonCode, result.platform ?? "");
    return (
      <span>
        {result.reasonCode && SENTENCE_REASONS.has(result.reasonCode)
          ? t("vulnsGate.step.unverifiedSentence", { reason })
          : t("vulnsGate.step.unverified", { reason })}
      </span>
    );
  }
  if (outcome === "overridden") {
    // The typed reason is in the audit log only; it is never drawn back here (D-16).
    return blockCount !== undefined && blockCount > 0 && thresholdWords ? (
      <span>{t("vulnsGate.step.overridden", { n: blockCount, threshold: thresholdWords })}</span>
    ) : (
      <span>{t("vulnsGate.step.overriddenUnverified")}</span>
    );
  }
  if (outcome === "blocked" && blockCount !== undefined && thresholdWords) {
    return <span>{t("vulnsGate.step.blocked", { n: blockCount, threshold: thresholdWords })}</span>;
  }
  if (outcome === "passed" && (blockCount ?? 0) === 0 && thresholdWords) {
    return <span>{t("vulnsGate.step.clean", { threshold: thresholdWords })}</span>;
  }
  return null;
}

// StaleDbLine is the line about a vulnerability database that is out of date: the badge's own words, with
// the History icon, amber at stale and red at escalated. It never changes the mark and never refuses.
function StaleDbLine({ level, days }: { level: string; days: number }) {
  const t = useT();
  const escalated = level === "escalated";
  return (
    <p
      className={`flex items-start gap-1 ${escalated ? "text-status-offline-text" : "text-status-warning-text"}`}
    >
      <History aria-hidden="true" className="mt-0.5 size-3 shrink-0" />
      <span>
        {t(`vulns.badge.stale_db.${escalated ? "tooltipEscalated" : "tooltipStale"}`, {
          count: days,
        })}
      </span>
    </p>
  );
}

// FindingsList is the findings of a sub-row, open and never collapsed: up to five lines, then a link to
// the rest on the Vulnerabilities page. A name or an ID is drawn as text and wraps; an ID never breaks.
export function FindingsList({
  findings,
  total,
  envId,
  repository,
}: {
  findings: Finding[];
  total: number | undefined;
  envId: string;
  repository: string;
}) {
  const t = useT();
  const more = total === undefined ? 0 : total - findings.length;
  return (
    <>
      <ul
        aria-label={t("vulnsGate.step.findingsLabel")}
        className="flex flex-col gap-0.5 font-mono"
      >
        {findings.map((f) => (
          <li key={`${f.id}|${f.pkg}|${f.installed}`} className="flex flex-wrap gap-x-1">
            <span className="tabular-nums">
              {f.score === undefined ? null : (
                <ScoreText
                  effective={{ kind: "scored", score: f.score, source: "", version: "" }}
                />
              )}
            </span>
            <span aria-hidden="true">·</span>
            <span className="whitespace-nowrap">{f.id}</span>
            <span aria-hidden="true">·</span>
            <span className="min-w-0 break-all">
              {f.pkg} {f.installed}
            </span>
          </li>
        ))}
      </ul>
      {more > 0 ? (
        <Link
          to="/vulnerabilities"
          search={{ env: envId, q: repository || undefined }}
          className={`w-fit ${LINK_CLASS}`}
        >
          {t("vulnsGate.step.more", { n: more })}
        </Link>
      ) : null}
    </>
  );
}

function SubRow({
  row,
  envId,
  platformChip,
}: {
  row: StackJobItem;
  envId: string;
  platformChip: boolean;
}) {
  const t = useT();
  const now = useNow();
  const result = row.result ?? {};
  const phase = phaseOf(row);
  // A refused image keeps its words even when the failed job has marked its item failed.
  const refused = result.outcome === "blocked" || result.outcome === "unverified";
  const done = phase === "done" && (row.state !== "failed" || refused);
  const ended = !done && (row.state === "cancelled" || row.state === "failed");
  const node = result.node || t("vulnsGate.step.nodeFallback");
  const verdict = verdictOf(result.verdict);
  const findings = done ? findingsOf(result.findings) : [];
  const dbDays = numberOf(result.dbAgeDays);
  const stale = done && (result.dbLevel === "stale" || result.dbLevel === "escalated");
  return (
    <li className="flex flex-col gap-1 py-1">
      <span className="flex items-start gap-2">
        <span className="mt-0.5 shrink-0">
          <Mark phase={phase} state={row.state} outcome={result.outcome ?? ""} />
        </span>
        <span className="min-w-0 font-mono text-sm break-all">{imageOf(row)}</span>
        {platformChip && result.platform ? (
          <Badge variant="outline" className="font-mono">
            {result.platform}
          </Badge>
        ) : null}
      </span>
      <div className="ms-6 flex flex-col gap-1 text-xs text-muted-foreground break-words">
        {done ? (
          <>
            {/* Only the verdict path says where the result came from; a check that failed sets no source. */}
            {result.source === "reused" || result.source === "new" ? (
              <p>
                {result.source === "reused"
                  ? t("vulnsGate.step.scannedReused", {
                      when: result.scannedAt
                        ? formatRelative(result.scannedAt, new Date(now), t)
                        : t("dashboard.time.missing"),
                      node,
                    })
                  : t("vulnsGate.step.scannedNew", { node })}
              </p>
            ) : null}
            <p className="flex flex-wrap items-center gap-x-2 gap-y-1">
              {result.badge ? (
                <VulnBadge
                  state={result.badge as VulnBadgeState}
                  verdict={verdict}
                  scannedAt={result.scannedAt}
                  envId={envId}
                  q={result.repository || undefined}
                  failCode={result.reasonCode}
                  // An unscannable image words its tooltip from the reason; the badge reads the code as both.
                  reason={result.reasonCode}
                  form="long"
                />
              ) : null}
              <VerdictSentence row={row} />
            </p>
            {stale ? <StaleDbLine level={result.dbLevel ?? ""} days={dbDays ?? 0} /> : null}
            {findings.length > 0 ? (
              <FindingsList
                findings={findings}
                total={numberOf(result.findingsTotal)}
                envId={envId}
                repository={result.repository ?? ""}
              />
            ) : null}
          </>
        ) : ended ? (
          // A scan the job cancelled or failed keeps the phase it had; its words are the item's state, and
          // no clock runs on it.
          <p>{t(`stackDeploy.state.${row.state}`)}</p>
        ) : (
          <p>
            <PhaseSentence row={row} phase={phase} />
          </p>
        )}
      </div>
    </li>
  );
}

interface ScanStepRowsProps {
  // The scan step itself, and the sub-rows under it.
  step: StackJobItem;
  rows: readonly StackJobItem[];
  envId: string;
}

// ScanStepRows is what sits under the scan step's line: the reason it had no work, or one sub-row for each
// image and platform the gate is judging.
export function ScanStepRows({ step, rows, envId }: ScanStepRowsProps) {
  const t = useT();
  const skip = step.result?.skip;
  if (skip) return <ScanSkip skip={skip} envId={envId} />;
  if (rows.length === 0) return null;
  // An image the step checks on more than one platform names the platform on each of its rows.
  const perImage = new Map<string, number>();
  for (const row of rows) perImage.set(imageOf(row), (perImage.get(imageOf(row)) ?? 0) + 1);
  return (
    <ul aria-label={t("vulnsGate.step.rowsLabel")} className="ms-6 flex flex-col">
      {rows.map((row) => (
        <SubRow
          key={row.id}
          row={row}
          envId={envId}
          platformChip={(perImage.get(imageOf(row)) ?? 0) > 1}
        />
      ))}
    </ul>
  );
}
