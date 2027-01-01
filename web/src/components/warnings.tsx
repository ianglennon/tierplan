// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Bell, CircleArrowUp, CircleCheck, CircleMinus, TriangleAlert } from "lucide-react";
import { type ReactNode, useRef, useState } from "react";

import { api } from "@/api/client";
import { type CredentialAlert, credentialAlertsQuery } from "@/api/registries";
import { dismissRollout } from "@/api/rollout";
import type { components } from "@/api/schema";
import { ENV_WARNINGS_KEY, TOKEN_WARNINGS_KEY, WARNINGS_KEY } from "@/api/warnings";
import { FileOutdatedItem, hasFileWords } from "@/components/file-outdated-item";
import { useNow } from "@/components/relative-time";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Item,
  ItemActions,
  ItemContent,
  ItemDescription,
  ItemGroup,
  ItemMedia,
  ItemTitle,
} from "@/components/ui/item";
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from "@/components/ui/popover";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Skeleton } from "@/components/ui/skeleton";
import { UpdateOutcomeItem, updateSeverity } from "@/components/update-outcome-item";
import { TokensDialog } from "@/features/account/tokens-dialog";
import { InstallDialog } from "@/features/environments/install-dialog";
import { ReasonText } from "@/features/environments/reason-text";
import { errorClassOf, errorCopy } from "@/features/https/copy";
import { UpdateProgressLink } from "@/features/settings/about-shared";
import { reasonSentence } from "@/features/stack-git/sync-status";
import { hasPermission, useAnyEnvironmentPermission, useMe, usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { formatClock, formatOffsetWords, formatRelative } from "@/lib/format";
import { toastError } from "@/lib/toast";
import { cn } from "@/lib/utils";

// Build-time source URL (Vite define). The proxy warning's docs link points at the
// project's own pages.
declare const __TIERPLAN_SOURCE_URL__: string;

export type Warning = components["schemas"]["WarningBody"];

// The reverse proxy warnings (D-53) and where their copy lives in the bell
// namespace. The page they point to ships with the source, so the link is built
// from the same source URL the footer uses.
const PROXY_COPY = {
  proxy_untrusted_forwarded: "untrustedForwarded",
  proxy_url_mismatch: "urlMismatch",
  proxy_websocket_failing: "webSocketFailing",
} as const;
const PROXY_DOCS_PATH = "/blob/main/docs/reverse-proxy.md";

function proxyCopy(id: Warning["id"]): (typeof PROXY_COPY)[keyof typeof PROXY_COPY] | undefined {
  return id in PROXY_COPY ? PROXY_COPY[id as keyof typeof PROXY_COPY] : undefined;
}
const REFETCH_MS = 60_000;
// The environment problems are polled this often whatever the stream says: the
// health stream carries no frame for an update that failed or a certificate that
// ran short, and it may be down (D-36).
const ENV_REFETCH_MS = 30_000;
// More offline environments than this collapse into one item, and the badge
// shows this many at most before it reads "9+" (UI-SPEC UI Considerations).
const COLLAPSE_OFFLINE_ABOVE = 5;
const BADGE_CAP = 9;

export type EnvWarning = components["schemas"]["EnvWarningBody"];
export type TokenWarning = components["schemas"]["TokenWarningBody"];

// What the server says of an update of the proxies, virtual IPs and agents (D-33): that it is stopped at a failure, or
// that it has finished or was ended. It lists at most one of the three.
const ROLLOUT_IDS = ["rollout_stopped", "rollout_finished", "rollout_ended"] as const;
type RolloutKind = (typeof ROLLOUT_IDS)[number];
type RolloutFacts = NonNullable<Warning["rollout"]>;
const isRolloutKind = (id: string): id is RolloutKind =>
  (ROLLOUT_IDS as readonly string[]).includes(id);

// A stopped update, and a finished one that left something for a person to do, are warnings; the rest is information.
const rolloutSeverity = (kind: RolloutKind, r: RolloutFacts): "warning" | "info" =>
  kind === "rollout_stopped" || (kind === "rollout_finished" && r.needsAttention === true)
    ? "warning"
    : "info";

// useRegistryAlerts reads the credentials that expire within 7 days, have expired or were
// refused by their registry (D-07). The server lists a credential only to the people who
// can manage it, so the query runs only for an instance administrator and for an Admin of
// at least one environment; for everyone else it never runs and the list stays empty. A
// refresh that fails keeps the last items. The key sits under the registries key, so an
// edit, a test or a delete of a credential reads the alerts again.
export function useRegistryAlerts(): {
  items: CredentialAlert[];
  allowed: boolean;
  loading: boolean;
} {
  const instance = usePermission("registries.instance");
  const environment = useAnyEnvironmentPermission("registries.manage");
  const allowed = instance || environment;
  const { data, isPending } = useQuery({ ...credentialAlertsQuery, enabled: allowed });
  return { items: allowed ? (data ?? []) : [], allowed, loading: allowed && isPending };
}

// useWarnings reads the instance warnings the server knows about: the data
// directory is not persisted, and the generated encryption key has not been
// backed up. Only an admin may ask (settings.read), so for anyone else the
// query never runs and the list stays empty (D-59). loading is true until the
// first answer, so the bell never claims there is nothing before it knows.
export function useWarnings(): { items: Warning[]; allowed: boolean; loading: boolean } {
  const allowed = usePermission("settings.read");
  const { data, isPending } = useQuery({
    queryKey: WARNINGS_KEY,
    enabled: allowed,
    refetchInterval: REFETCH_MS,
    queryFn: async () => {
      const { data: body } = await api.GET("/api/warnings");
      if (!body) throw new Error("GET /api/warnings failed");
      return body.items ?? [];
    },
  });
  return { items: allowed ? (data ?? []) : [], allowed, loading: allowed && isPending };
}

// useEnvWarnings reads the environment problems (D-37, D-39): offline
// environments, certificates, clocks, updates, long-pending environments, re-initialised
// swarms and the fold offer. The server filters them to the environments the caller may
// read, so the query runs for anyone who may read one. A refresh that fails keeps the
// last items, and the list is read again every 30 seconds and whenever the health
// stream reports a change (it invalidates this key).
export function useEnvWarnings(): { items: EnvWarning[]; allowed: boolean; loading: boolean } {
  const allowed = useAnyEnvironmentPermission("environments.read");
  const { data, isPending } = useQuery({
    queryKey: ENV_WARNINGS_KEY,
    enabled: allowed,
    refetchInterval: ENV_REFETCH_MS,
    queryFn: async () => {
      const { data: body } = await api.GET("/api/environments/warnings");
      if (!body) throw new Error("GET /api/environments/warnings failed");
      return body.items ?? [];
    },
  });
  return { items: allowed ? (data ?? []) : [], allowed, loading: allowed && isPending };
}

// useTokenWarnings reads the signed-in person's own API tokens that are about to expire or
// have just expired (D-12, D-13), and for an active instance admin the service accounts'
// too. It needs no permission: anyone who is signed in owns tokens, so it runs as soon as
// /api/me has answered. A refresh that fails keeps the last items, and the list is read
// again every 60 seconds. loading is true until the first read has answered or has failed for
// good, so the bell never claims there is nothing before it knows. failed is true when the
// first read failed for good and nothing has answered since: the bell then says so, and the
// next refresh (a minute on) may still replace it. Nothing is stored about an item in the
// browser: there is no dismissal.
export function useTokenWarnings(): {
  items: TokenWarning[];
  allowed: boolean;
  loading: boolean;
  failed: boolean;
} {
  const { data: me } = useMe();
  const allowed = !!me;
  const { data, isError } = useQuery({
    queryKey: TOKEN_WARNINGS_KEY,
    enabled: allowed,
    refetchInterval: REFETCH_MS,
    queryFn: async () => {
      const { data: body } = await api.GET("/api/me/warnings");
      if (!body) throw new Error("GET /api/me/warnings failed");
      return body.items ?? [];
    },
  });
  const unanswered = allowed && data === undefined;
  return {
    items: allowed ? (data ?? []) : [],
    allowed,
    loading: unanswered && !isError,
    failed: unanswered && isError,
  };
}

// One line of the bell. Environment items, the collapsed offline item and the
// instance items all have a severity and, where it is known, when they began. The severity
// info is something to know and no fault: a newer TierPlan release (D-43).
type Entry =
  | { kind: "keyBackup"; key: string; severity: "warning"; since?: string }
  | { kind: "proxy"; key: string; severity: "warning"; since?: string; w: Warning }
  | { kind: "refusalBurst"; key: string; severity: "warning"; since?: string; w: Warning }
  | { kind: "backupFailed"; key: string; severity: "warning"; since?: string; w: Warning }
  | { kind: "unknownAgents"; key: string; severity: "warning"; since?: string; w: Warning }
  | { kind: "https"; key: string; severity: "error" | "warning"; since?: string; w: Warning }
  | { kind: "ingress"; key: string; severity: "warning"; since?: string; w: Warning }
  | { kind: "vulnDbStale"; key: string; severity: "error" | "warning"; since?: string; w: Warning }
  | { kind: "env"; key: string; severity: EnvWarning["severity"]; since?: string; w: EnvWarning }
  | {
      kind: "update_outcome";
      key: string;
      // A good update is information, every other end of one a warning (D-40).
      severity: "warning" | "info";
      since?: string;
      update: NonNullable<Warning["update"]>;
    }
  | {
      kind: "file";
      key: string;
      severity: "warning";
      since?: string;
      file: NonNullable<Warning["file"]>;
    }
  | { kind: "release"; key: string; severity: "info"; since?: string; version: string }
  | {
      kind: RolloutKind;
      key: string;
      severity: "warning" | "info";
      since?: string;
      rollout: RolloutFacts;
    }
  | {
      kind: "tokenExpiry";
      key: string;
      severity: "error" | "warning";
      since?: string;
      w: TokenWarning;
    }
  | {
      kind: "tokenExpiryMany";
      key: string;
      severity: "error" | "warning";
      since?: string;
      // The stage the service-account tokens share: the threshold the server reached.
      threshold: TokenWarning["threshold"];
      count: number;
    }
  | {
      kind: "registry";
      key: string;
      severity: EnvWarning["severity"];
      since?: string;
      alertKind: CredentialAlert["kind"];
      alerts: CredentialAlert[];
    }
  | { kind: "manyOffline"; key: string; severity: "error"; since?: string; count: number }
  | {
      kind: "manyGitSync";
      key: string;
      severity: "error";
      since?: string;
      envId: string;
      envName: string;
      count: number;
    }
  | {
      kind: "manyAutoDeploy";
      key: string;
      severity: "warning";
      since?: string;
      // Which of the three auto-deploy notices several stacks of one environment have.
      autoKind: AutoDeployKind;
      envId: string;
      envName: string;
      count: number;
    }
  | {
      kind: "manyLoops" | "manyContainerLoops";
      key: string;
      severity: "error";
      since?: string;
      envId: string;
      envName: string;
      count: number;
    };

// The three notices an automatic deploy raises (09-26): a commit held back, drift that was put back, and a pause. Several of
// one kind in one environment collapse into one item with a count, as the other per-stack notices do.
const AUTO_DEPLOY_KINDS = [
  "git_autodeploy_skipped",
  "git_autodeploy_reverted",
  "git_autodeploy_paused",
] as const;
type AutoDeployKind = (typeof AUTO_DEPLOY_KINDS)[number];
const isAutoDeployKind = (id: string): id is AutoDeployKind =>
  (AUTO_DEPLOY_KINDS as readonly string[]).includes(id);

// The HTTPS items, in the order the bell lists them (D-04): the fallback first, then the failed
// renewal, the pause, the clock, the certificate that runs short and the TXT record left behind.
// The ingress items, in the order the bell lists them (D-10, D-29, D-32): a proxy configuration that could not
// be rendered first, then the install-wide certificate pause, failing renewals, and certificates that expire soon.
const INGRESS_ORDER = [
  "ingress_render_failed",
  "ingress_certs_paused",
  "ingress_cert_renewal_failed",
  "ingress_cert_expiring",
] as const;

const HTTPS_ORDER = [
  "https_cert_fallback",
  "https_renewal_failed",
  "https_acme_paused",
  "https_clock_off",
  "https_cert_expiring",
  "https_txt_left",
] as const;

// The registry credential items, most severe first (D-07).
const REGISTRY_KINDS = ["expired", "auth_failed", "expiring"] as const;

const entryKey = (w: EnvWarning) =>
  `${w.id}:${w.envId ?? ""}:${w.agentId ?? w.node ?? w.serviceId ?? w.containerId ?? w.stackId ?? w.vuln?.repository ?? ""}`;

// How an API token item is told, from the threshold the server reached: 14 and 7 days are
// warnings, 1 day and expired are errors (D-14). since is when that stage began, which
// is what puts the newest first inside a severity.
function tokenStage(threshold: TokenWarning["threshold"]): {
  id: "api_token_expiring" | "api_token_expired";
  severity: "error" | "warning";
} {
  if (threshold === 0) return { id: "api_token_expired", severity: "error" };
  return { id: "api_token_expiring", severity: threshold === 1 ? "error" : "warning" };
}

function tokenSince(w: TokenWarning): string | undefined {
  const at = Date.parse(w.expiresAt);
  if (Number.isNaN(at)) return undefined;
  return new Date(at - w.threshold * 86_400_000).toISOString();
}

// bellEntries is what the bell lists, in order: errors, then warnings, then information, each
// newest first, and what has no time after what has, in the order it came. More than five
// offline environments are one item. now (milliseconds) decides whether a served
// certificate has already expired.
export function bellEntries(
  env: EnvWarning[],
  instance: {
    keyBackup: boolean;
    proxy: Warning[];
    bursts?: Warning[];
    backupFailed?: Warning[];
    unknownAgents?: Warning[];
    registry?: CredentialAlert[];
    https?: Warning[];
    ingress?: Warning[];
    vulnDb?: Warning[];
    tokens?: TokenWarning[];
    updateOutcome?: Warning[];
    rollout?: Warning[];
    file?: Warning[];
    release?: Warning[];
  },
  now: number = Date.now(),
): Entry[] {
  const offline = env.filter((w) => w.id === "env_offline");
  const collapse = offline.length > COLLAPSE_OFFLINE_ABOVE;
  const entries: Entry[] = [];
  if (collapse) {
    const newest =
      offline
        .map((w) => w.since ?? "")
        .sort()
        .at(-1) || undefined;
    entries.push({
      kind: "manyOffline",
      key: "many-offline",
      severity: "error",
      since: newest,
      count: offline.length,
    });
  }
  // Restart loops: one named item for one service, one item for several in the same
  // environment (UI-SPEC "Restart loop"), so a stack that is meant to fail does not fill the bell.
  // Standalone containers that keep restarting are told the same way, apart from the services.
  const loops = new Map<string, EnvWarning[]>();
  const containerLoops = new Map<string, EnvWarning[]>();
  // Git stacks that cannot sync: one named item for one stack, one item per environment for several (UI-SPEC "Bell").
  const gitSync = new Map<string, EnvWarning[]>();
  // An auto-deploy that was skipped is also a stack that cannot sync (its commit is waiting). The skipped notice says
  // more (the commit, and that it waits for a fix or a review), so the sync error of the same stack is not told twice.
  const skippedStacks = new Set(
    env.filter((w) => w.id === "git_autodeploy_skipped").map((w) => `${w.envId}:${w.stackId}`),
  );
  const autoDeploy = new Map<string, EnvWarning[]>();
  for (const w of env) {
    if (w.id === "git_sync_error") {
      if (skippedStacks.has(`${w.envId}:${w.stackId}`)) continue;
      gitSync.set(w.envId ?? "", [...(gitSync.get(w.envId ?? "") ?? []), w]);
      continue;
    }
    if (isAutoDeployKind(w.id)) {
      const group = `${w.id}:${w.envId ?? ""}`;
      autoDeploy.set(group, [...(autoDeploy.get(group) ?? []), w]);
      continue;
    }
    if (w.id === "restart_loop") {
      loops.set(w.envId ?? "", [...(loops.get(w.envId ?? "") ?? []), w]);
      continue;
    }
    if (w.id === "restart_loop_container") {
      containerLoops.set(w.envId ?? "", [...(containerLoops.get(w.envId ?? "") ?? []), w]);
      continue;
    }
    if (collapse && w.id === "env_offline") continue;
    entries.push({ kind: "env", key: entryKey(w), severity: w.severity, since: w.since, w });
  }
  for (const [kind, groups] of [
    ["manyLoops", loops],
    ["manyContainerLoops", containerLoops],
  ] as const) {
    for (const [envId, ws] of groups) {
      const [first] = ws;
      if (!first) continue;
      if (ws.length === 1) {
        entries.push({
          kind: "env",
          key: entryKey(first),
          severity: first.severity,
          since: first.since,
          w: first,
        });
        continue;
      }
      const newest =
        ws
          .map((w) => w.since ?? "")
          .sort()
          .at(-1) || undefined;
      entries.push({
        kind,
        key: `${kind === "manyLoops" ? "restart_loops" : "restart_loop_containers"}:${envId}`,
        severity: "error",
        since: newest,
        envId,
        envName: first.envName ?? "",
        count: ws.length,
      });
    }
  }
  for (const [envId, ws] of gitSync) {
    const [first] = ws;
    if (!first) continue;
    if (ws.length === 1) {
      entries.push({
        kind: "env",
        key: entryKey(first),
        severity: first.severity,
        since: first.since,
        w: first,
      });
      continue;
    }
    const newest =
      ws
        .map((w) => w.since ?? "")
        .sort()
        .at(-1) || undefined;
    entries.push({
      kind: "manyGitSync",
      key: `git_sync_errors:${envId}`,
      severity: "error",
      since: newest,
      envId,
      envName: first.envName ?? "",
      count: ws.length,
    });
  }
  for (const [group, ws] of autoDeploy) {
    const [first] = ws;
    if (!first || !isAutoDeployKind(first.id)) continue;
    if (ws.length === 1) {
      entries.push({
        kind: "env",
        key: entryKey(first),
        severity: first.severity,
        since: first.since,
        w: first,
      });
      continue;
    }
    entries.push({
      kind: "manyAutoDeploy",
      key: `auto_deploy:${group}`,
      severity: "warning",
      since:
        ws
          .map((w) => w.since ?? "")
          .sort()
          .at(-1) || undefined,
      autoKind: first.id,
      envId: first.envId ?? "",
      envName: first.envName ?? "",
      count: ws.length,
    });
  }
  // One item per kind, in the D-04 order. They carry no since, so they keep that order among the
  // undated items. The fallback is an error, and so is a served certificate that has already expired
  // (certificate files that were not replaced: browsers refuse the site), which lists them before every
  // warning; a certificate that only expires soon is a warning.
  const httpsRank = (w: Warning) => HTTPS_ORDER.findIndex((id) => id === w.id);
  const httpsError = (w: Warning) =>
    w.id === "https_cert_fallback" ||
    (w.id === "https_cert_expiring" && Date.parse(w.https?.notAfter ?? "") <= now);
  for (const w of [...(instance.https ?? [])].sort((a, b) => httpsRank(a) - httpsRank(b))) {
    entries.push({
      kind: "https",
      key: w.id,
      severity: httpsError(w) ? "error" : "warning",
      w,
    });
  }
  // Ingress certificate items follow the HTTPS ones: one per kind, each with its one link (D-41).
  const ingressRank = (w: Warning) => INGRESS_ORDER.findIndex((id) => id === w.id);
  for (const w of [...(instance.ingress ?? [])].sort((a, b) => ingressRank(a) - ingressRank(b))) {
    entries.push({ kind: "ingress", key: w.id, severity: "warning", w });
  }
  // The vulnerability DB mirror items (D-20): one per schema, undated like the other computed items. The
  // server picks the level; the bell keeps it, so an escalated item lists before every warning.
  for (const w of instance.vulnDb ?? []) {
    entries.push({
      kind: "vulnDbStale",
      key: `${w.id}:${w.vulnDb?.schema ?? ""}`,
      severity: w.vulnDb?.level === "error" ? "error" : "warning",
      w,
    });
  }
  for (const w of instance.proxy) {
    entries.push({ kind: "proxy", key: w.id, severity: "warning", w });
  }
  for (const w of instance.bursts ?? []) {
    entries.push({
      kind: "refusalBurst",
      key: `refusal_burst:${w.subject ?? ""}`,
      severity: "warning",
      w,
    });
  }
  // Not dated by the failure: since is the last good backup, which says nothing
  // about when this began, so it sorts with the undated items.
  for (const w of instance.backupFailed ?? []) {
    entries.push({ kind: "backupFailed", key: "backup_failed", severity: "warning", w });
  }
  for (const w of instance.unknownAgents ?? []) {
    entries.push({ kind: "unknownAgents", key: "unknown_agents", severity: "warning", w });
  }
  // One item per kind. A credential has at most one alert (the most severe), so the
  // items never repeat a credential, and several of a kind collapse into one.
  for (const alertKind of REGISTRY_KINDS) {
    const alerts = (instance.registry ?? []).filter((a) => a.kind === alertKind);
    if (alerts.length === 0) continue;
    entries.push({
      kind: "registry",
      key: `registry:${alertKind}`,
      severity: alertKind === "expired" ? "error" : "warning",
      alertKind,
      alerts,
    });
  }
  // One item per token, at the tightest stage it has reached (D-14). A personal token is always its
  // own item. Service-account tokens at the same stage are one counted item when there are two or
  // more, so ten accounts running out together take one line (D-19); one alone is named.
  const tightest = new Map<string, TokenWarning>();
  for (const w of instance.tokens ?? []) {
    const seen = tightest.get(w.tokenId);
    if (!seen || w.threshold < seen.threshold) tightest.set(w.tokenId, w);
  }
  const serviceByStage = new Map<TokenWarning["threshold"], TokenWarning[]>();
  const namedToken = (w: TokenWarning) =>
    entries.push({
      kind: "tokenExpiry",
      key: `${w.tokenId}:${w.threshold}`,
      severity: tokenStage(w.threshold).severity,
      since: tokenSince(w),
      w,
    });
  for (const w of tightest.values()) {
    if (w.ownerKind !== "service") {
      namedToken(w);
      continue;
    }
    serviceByStage.set(w.threshold, [...(serviceByStage.get(w.threshold) ?? []), w]);
  }
  for (const [threshold, ws] of serviceByStage) {
    const [first] = ws;
    if (!first) continue;
    if (ws.length === 1) {
      namedToken(first);
      continue;
    }
    entries.push({
      kind: "tokenExpiryMany",
      key: `service_tokens:${threshold}`,
      severity: tokenStage(threshold).severity,
      since:
        ws
          .map((w) => tokenSince(w) ?? "")
          .sort()
          .at(-1) || undefined,
      threshold,
      count: ws.length,
    });
  }
  if (instance.keyBackup)
    entries.push({ kind: "keyBackup", key: "key_backup", severity: "warning" });
  // How the last update of TierPlan ended, dated by when it did. The server lists at most one, and a
  // success goes before the release, which stays last.
  for (const { update } of instance.updateOutcome ?? []) {
    if (!update) continue;
    entries.push({
      kind: "update_outcome",
      // An entry of its own per outcome, so that a button never passes to a newer one: a newer
      // update's, or the failure that the same update's rollback turned into.
      key: `update_outcome:${update.updateId}:${update.outcome}`,
      severity: updateSeverity(update),
      since: update.finishedAt,
      update,
    });
  }
  // The update of the proxies, virtual IPs and agents, dated by when it stopped or ended.
  for (const { id, since, rollout } of instance.rollout ?? []) {
    if (!rollout || !isRolloutKind(id)) continue;
    entries.push({
      kind: id,
      // An entry of its own per update, so that a button never passes to a newer one.
      key: `${id}:${rollout.runId ?? ""}`,
      severity: rolloutSeverity(id, rollout),
      since,
      rollout,
    });
  }
  // A compose or stack file that names an older or another TierPlan (D-30). It has no time, and is
  // pushed after all that has none, so it is the last of the warnings. There is at most one, and one
  // that has no words here is neither listed nor counted.
  const file = (instance.file ?? []).find((w) => w.file && hasFileWords(w.file))?.file;
  if (file) entries.push({ kind: "file", key: "file_outdated", severity: "warning", file });
  for (const w of instance.release ?? []) {
    const version = w.release?.version;
    if (version) entries.push({ kind: "release", key: w.id, severity: "info", version });
  }

  const byNewest = (a: Entry, b: Entry) => Date.parse(b.since ?? "") - Date.parse(a.since ?? "");
  const group = (severity: Entry["severity"]) => {
    const all = entries.filter((e) => e.severity === severity);
    const dated = all.filter((e) => e.since && !Number.isNaN(Date.parse(e.since)));
    return [...dated.sort(byNewest), ...all.filter((e) => !dated.includes(e))];
  };
  return [...group("error"), ...group("warning"), ...group("info")];
}

const linkClass =
  "text-accent-ink underline-offset-2 hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-sm";

const touchLink = "max-md:inline-flex max-md:min-h-11 max-md:items-center";

// The ways an environment item can act, so the item stays a plain description of one.
interface ItemActionsProps {
  // Closes the popover, which a link inside it does when it is followed.
  close: () => void;
  // Opens the install dialog of an environment in its "Show install command" form.
  finishSetup: (envId: string, from: HTMLElement) => void;
  canFinishSetup: (envId: string) => boolean;
}

// The time left on a certificate, as a person says it: "in 6 days", "in 3 hours".
function untilText(iso: string, nowMs: number): string {
  const left = Date.parse(iso) - nowMs;
  const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: "always" });
  const hour = 3_600_000;
  if (left >= 24 * hour) return rtf.format(Math.floor(left / (24 * hour)), "day");
  if (left >= hour) return rtf.format(Math.floor(left / hour), "hour");
  return rtf.format(Math.max(1, Math.floor(left / 60_000)), "minute");
}

// One bell item: a title that truncates with its whole text on hover, then its
// description. A title whose distinguishing part comes last, such as a repository,
// wraps instead (wrap). Everything an agent supplied is a React string, never
// markup (D-39).
function BellItem({
  id,
  title,
  wrap = false,
  children,
}: {
  id: string;
  title: string;
  wrap?: boolean;
  children: ReactNode;
}) {
  return (
    <Item variant="outline" size="sm" role="listitem" data-warning={id}>
      <ItemContent className="min-w-0">
        <ItemTitle
          className={wrap ? "block max-w-full wrap-anywhere" : "block max-w-full truncate"}
          title={title}
        >
          {title}
        </ItemTitle>
        {children}
      </ItemContent>
    </Item>
  );
}

// A newer TierPlan release (D-21, D-43). It is information and no fault, which its words and
// its icon say, and there is nothing to do here but read About, where a version can be skipped.
function ReleaseEntry({
  version,
  close,
}: {
  version: string;
  // sameTab is false for a click that opens About in another tab or window.
  close: (sameTab: boolean) => void;
}) {
  const t = useT();
  const title = t("bell.release.title", { version });
  return (
    <Item variant="outline" size="sm" role="listitem" data-warning="release_available">
      <ItemMedia variant="icon">
        <CircleArrowUp aria-hidden="true" className="text-muted-foreground" />
      </ItemMedia>
      <ItemContent className="min-w-0">
        <ItemTitle className="block max-w-full truncate" title={title}>
          {title}
        </ItemTitle>
        <ItemDescription className="line-clamp-none wrap-anywhere">
          {t("bell.release.body")}
        </ItemDescription>
        <Link
          to="/settings/about"
          hash="tierplan-updates"
          className={`${linkClass} text-sm ${touchLink}`}
          onClick={(e) => close(!(e.ctrlKey || e.metaKey || e.shiftKey))}
        >
          {t("bell.release.view")}
        </Link>
      </ItemContent>
    </Item>
  );
}

// The icon, the title and the body of the entry about an update of the proxies, virtual IPs and agents.
function rolloutWords(kind: RolloutKind, r: RolloutFacts, t: Translate) {
  const to = { to: r.to };
  if (kind === "rollout_stopped") {
    const names = r.environments ?? [];
    return {
      Icon: TriangleAlert,
      colour: "text-status-warning-text",
      title: t("bell.rollout.stopped.title"),
      body: t("bell.rollout.stopped.body", {
        ...to,
        count: r.count ?? names.length,
        environment: names[0] ?? "",
      }),
    };
  }
  if (kind === "rollout_ended") {
    return {
      Icon: CircleMinus,
      colour: "text-muted-foreground",
      title: t("bell.rollout.ended.title", to),
      body: r.endedBy
        ? t("bell.rollout.ended.body", { name: r.endedBy })
        : t("bell.rollout.ended.bodyNoName"),
    };
  }
  const left = r.notUpdated ?? 0;
  if (r.needsAttention) {
    return {
      Icon: CircleMinus,
      colour: "text-status-warning-text",
      title: t("bell.rollout.finished.title", to),
      body: t("bell.rollout.finished.body", { count: left }),
    };
  }
  return {
    Icon: CircleCheck,
    colour: "text-muted-foreground",
    title: t(left > 0 ? "bell.rollout.finished.title" : "bell.rollout.updated.title", to),
    body:
      left > 0 ? t("bell.rollout.finished.body", { count: left }) : t("bell.rollout.updated.body"),
  };
}

// The update of what TierPlan runs beside itself (D-31, D-33): what stands, the way to the progress page and, once it
// has finished or was ended, Dismiss, which takes the entry away for the whole install. A stopped one stays until it
// goes on or ends. It says no reason and no node's name.
function RolloutEntry({
  kind,
  rollout,
  close,
  onDismissed,
}: {
  kind: RolloutKind;
  rollout: RolloutFacts;
  // sameTab is false for a click that opens the page in another tab or window.
  close: (sameTab: boolean) => void;
  // The entry is about to go: whoever holds it takes the focus.
  onDismissed: () => void;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  // Set at the press itself: the state reaches the button one render later, and a double click must
  // send one request.
  const sending = useRef(false);
  const [busy, setBusy] = useState(false);
  const { Icon, colour, title, body } = rolloutWords(kind, rollout, t);
  const { runId } = rollout;

  async function dismiss() {
    if (!runId || sending.current) return;
    sending.current = true;
    setBusy(true);
    const answer = await dismissRollout({ runId });
    // Another update's end, or a later state of this one: the list is read again and says which.
    const movedOn = answer.kind === "refused" && answer.type === "rollout_moved_on";
    if (answer.kind === "done" || movedOn) {
      onDismissed();
      // Gone at once, whatever comes of the read that follows.
      if (!movedOn) {
        queryClient.setQueryData<Warning[]>(WARNINGS_KEY, (items) =>
          items?.filter((w) => w.rollout?.runId !== runId),
        );
      }
      await queryClient.invalidateQueries({ queryKey: WARNINGS_KEY });
    } else {
      toastError(t("bell.rollout.dismissFailed"));
    }
    sending.current = false;
    setBusy(false);
  }

  return (
    <Item variant="outline" size="sm" role="listitem" data-warning={kind}>
      <ItemMedia variant="icon">
        <Icon aria-hidden="true" className={colour} />
      </ItemMedia>
      <ItemContent className="min-w-0">
        <ItemTitle className="line-clamp-none block max-w-full wrap-anywhere">{title}</ItemTitle>
        <ItemDescription className="line-clamp-none wrap-anywhere">{body}</ItemDescription>
        <div className="flex flex-wrap items-center justify-between gap-x-2">
          <UpdateProgressLink
            label={t("bell.rollout.view")}
            onClick={(e) => close(!(e.ctrlKey || e.metaKey || e.shiftKey))}
          />
          {kind === "rollout_stopped" ? null : (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="ml-auto max-md:h-11 aria-disabled:opacity-50"
              aria-label={t("bell.rollout.dismissName")}
              aria-disabled={busy || undefined}
              onClick={dismiss}
            >
              {t("bell.rollout.dismiss")}
            </Button>
          )}
        </div>
      </ItemContent>
    </Item>
  );
}

// An API token that is about to stop working, or has (D-14, D-16, D-19): its name, the time
// left and one action. The time left comes last in the title, so it wraps. Names are React
// text, never markup.
function TokenExpiryEntry({
  w,
  close,
  openTokens,
}: {
  w: TokenWarning;
  close: () => void;
  openTokens: () => void;
}) {
  const t = useT();
  const now = useNow();
  const stage = tokenStage(w.threshold);
  const expired = w.threshold === 0;
  const when = expired
    ? formatRelative(w.expiresAt, new Date(now), t)
    : untilText(w.expiresAt, now);
  const body = expired ? "expired" : w.threshold === 1 ? "tomorrow" : "soon";
  const service = w.ownerKind === "service";
  return (
    <BellItem
      id={stage.id}
      wrap
      title={t(expired ? "bell.tokens.titleExpired" : "bell.tokens.titleExpires", {
        name: w.name,
        when,
      })}
    >
      <ItemDescription className="line-clamp-none wrap-anywhere">
        {service
          ? t(`bell.tokens.service.${body}`, { account: w.ownerName })
          : t(`bell.tokens.personal.${body}`)}
      </ItemDescription>
      {service ? (
        // A service account's token is rotated on the account's page, at its tokens card (D-19).
        <Link
          to="/settings/access/service-accounts/$id"
          params={{ id: w.ownerId }}
          hash="tokens"
          className={`${linkClass} text-sm ${touchLink}`}
          onClick={close}
        >
          {t("bell.tokens.service.open")}
        </Link>
      ) : (
        // A person's own token goes nowhere: the action opens the dialog where they rotate it.
        <button
          type="button"
          className={`${linkClass} w-fit text-left text-sm ${touchLink}`}
          onClick={openTokens}
        >
          {t("bell.tokens.personal.open")}
        </button>
      )}
    </BellItem>
  );
}

// Two or more service-account tokens at one stage (D-19, UC-44-30): a count and one action to the
// admin list filtered to service accounts. Personal tokens are never part of it.
function TokenExpiryManyEntry({
  threshold,
  count,
  close,
}: {
  threshold: TokenWarning["threshold"];
  count: number;
  close: () => void;
}) {
  const t = useT();
  const stage = tokenStage(threshold);
  const when = threshold <= 0 ? "expired" : threshold <= 1 ? "d1" : threshold <= 7 ? "d7" : "d14";
  const body = threshold <= 0 ? "gone" : threshold <= 1 ? "tomorrow" : "soon";
  return (
    <BellItem id={`${stage.id}_many`} wrap title={t(`bell.tokens.many.${when}.title`, { count })}>
      <ItemDescription className="line-clamp-none wrap-anywhere">
        {t(`bell.tokens.many.${body}`, { count })}
      </ItemDescription>
      <Link
        to="/settings/access/tokens"
        search={{ kind: "service" }}
        className={`${linkClass} text-sm ${touchLink}`}
        onClick={close}
      >
        {t("bell.tokens.many.open")}
      </Link>
    </BellItem>
  );
}

// The scheduled backup failed (D-32): why, and when the last good one finished. It
// is derived from the newest run, so there is nothing to dismiss; it ends when a
// later run works.
function BackupFailedEntry({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const now = useNow();
  const reason = (w.subject ?? "").replace(/\.+$/, "");
  const time = w.since ? formatRelative(w.since, new Date(now), t) : "";
  return (
    <BellItem id="backup_failed" title={t("bell.backupFailed.title")}>
      <ItemDescription className="line-clamp-none wrap-anywhere">
        {time
          ? t("bell.backupFailed.description", { reason, time })
          : t("bell.backupFailed.descriptionNoTime", { reason })}
      </ItemDescription>
      <Link to="/settings/backup" className={`${linkClass} text-sm ${touchLink}`} onClick={close}>
        {t("bell.backupFailed.link")}
      </Link>
    </BellItem>
  );
}

type Translate = ReturnType<typeof useT>;

// The title and body of one HTTPS item (D-03), or null for an id this build has no words for. The
// server sends facts, never sentences: a failed renewal is worded with the HTTPS page's own copy
// (errorCopy), so the bell never invents a second wording for a class. Every value is plain text.
function httpsItemCopy(
  w: Warning,
  t: Translate,
  now: number,
): { title: string; body: string } | null {
  const h = w.https;
  switch (w.id) {
    case "https_renewal_failed": {
      const time = formatClock(h?.nextAttemptAt);
      const { headline, fix } = errorCopy(t, h?.class, {
        host: h?.host || t("https.acme.publicHostFallback"),
        port: h?.port ?? "",
        profile: h?.profile ?? "",
        url: h?.termsUrl ?? "",
        zone: h?.zone ?? "",
        target: h?.target ?? "",
        resolvers: h?.resolvers?.length
          ? h.resolvers.join(", ")
          : t("https.error.resolversDefault"),
        time,
      });
      // These classes' fix already names the time of the next attempt.
      const namesTime = [
        "rate_limited",
        "dns_rate_limited",
        "ca_unavailable",
        "dns_unavailable",
        "internal",
      ];
      const parts = [headline, fix];
      if (time !== undefined && !namesTime.includes(errorClassOf(h?.class))) {
        parts.push(t("bell.https.renewalFailed.next", { time }));
      }
      return {
        title: t(
          h?.noCertificate
            ? "bell.https.renewalFailed.titleIssue"
            : "bell.https.renewalFailed.title",
        ),
        body: parts.join(" "),
      };
    }
    case "https_cert_fallback":
      return {
        title: t("bell.https.fallback.title"),
        body: t("bell.https.fallback.body", {
          when: formatRelative(h?.notAfter ?? "", new Date(now), t),
        }),
      };
    case "https_acme_paused": {
      const time = formatClock(h?.until);
      let body: string;
      if (h?.reason === "restore") body = t("bell.https.paused.restore");
      else if (h?.reason === "failure_guard") {
        body =
          time === undefined
            ? t("bell.https.paused.failureGuardNoTime")
            : t("bell.https.paused.failureGuard", { time });
      } else {
        body =
          time === undefined
            ? t("bell.https.paused.toldToWaitNoTime")
            : t("bell.https.paused.toldToWait", { time });
      }
      return { title: t("bell.https.paused.title"), body };
    }
    case "https_clock_off": {
      const seconds = h?.offsetSeconds ?? 0;
      return {
        title: t("bell.https.clock.title"),
        body: t(seconds > 0 ? "bell.https.clock.bodyAhead" : "bell.https.clock.bodyBehind", {
          offset: formatOffsetWords(seconds),
        }),
      };
    }
    case "https_cert_expiring": {
      // Before the end the certificate "expires in 6 days"; after it, "expired 2 d ago", with a
      // title and a body that say so.
      const expired = Date.parse(h?.notAfter ?? "") <= now;
      const when = expired
        ? formatRelative(h?.notAfter ?? "", new Date(now), t)
        : untilText(h?.notAfter ?? "", now);
      const source =
        h?.source === "lets_encrypt" || h?.source === "cert_files" ? h.source : "other";
      const key = {
        lets_encrypt: "letsEncrypt",
        cert_files: "certFiles",
        other: "other",
      }[source];
      return {
        title: t(expired ? "bell.https.expiring.titleExpired" : "bell.https.expiring.title"),
        body: t(`bell.https.expiring.${key}${expired ? "Expired" : ""}`, { when }),
      };
    }
    case "https_txt_left": {
      const more = h?.more ?? 0;
      const record = h?.record ?? "";
      const body = t(h?.retryPaused ? "bell.https.txtLeft.bodyPaused" : "bell.https.txtLeft.body", {
        record,
      });
      return {
        title: t("bell.https.txtLeft.title"),
        body: more > 0 ? `${body} ${t("bell.https.txtLeft.bodyMore", { count: more })}` : body,
      };
    }
    default:
      return null;
  }
}

// One HTTPS item: the title and body the kind words, then the one link to Settings > HTTPS. The link
// is here, not in each kind's copy, so no kind can leave it off (D-03, UI-SPEC J3). The item derives
// from live state and ends when its cause does, so there is nothing to dismiss.
function HttpsEntry({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const now = useNow();
  const copy = httpsItemCopy(w, t, now);
  if (!copy) return null;
  return (
    <BellItem id={w.id} title={copy.title}>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      <Link to="/settings/https" className={`${linkClass} text-sm ${touchLink}`} onClick={close}>
        {t("bell.https.link")}
      </Link>
    </BellItem>
  );
}

// A date and a date with its time, in the reader's locale, for a certificate's end and the next attempt.
function certDate(iso: string | undefined): string {
  const ms = Date.parse(iso ?? "");
  if (Number.isNaN(ms)) return "";
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(ms);
}
function certDateTime(iso: string | undefined): string {
  const ms = Date.parse(iso ?? "");
  if (Number.isNaN(ms)) return "";
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(ms);
}

// The failure classes the certificate order can report, each with a phrase of its own in bell.json.
// A class this build does not know gets the generic phrase.
const INGRESS_CLASSES = [
  "rate_limited",
  "validation_unreachable",
  "validation_dns",
  "validation_txt",
  "caa_forbids",
  "identifier_rejected",
  "contact_invalid",
  "tos_action_required",
  "account_gone",
  "profile_invalid",
  "ca_unavailable",
  "ca_untrusted",
  "internal",
  "dns_token_invalid",
  "dns_token_scope",
  "dns_zone_not_found",
  "dns_delegation_target",
  "dns_not_visible",
  "dns_rate_limited",
  "dns_unavailable",
] as const;

// The codes a render failure can carry, each with a reason of its own in bell.json. A code this build
// does not know gets the generic reason.
const INGRESS_RENDER_CODES = [
  "ingress_render_unsafe_value",
  "ingress_render_strip_root",
  "ingress_render_template_delimiter",
  "ingress_render_name_collision",
  "ingress_render_read_failed",
  "ingress_render_failed",
  "ingress_schema_unsupported",
] as const;

// The title and body of one ingress item (D-10, D-29, D-32, D-41, D-45), or null for an id this
// build has no words for. The server sends facts, never sentences. Every value is plain text. The
// item's link and the "nothing to dismiss" rule live in IngressEntry, not here.
function ingressItemCopy(w: Warning, t: Translate): { title: string; body: string } | null {
  const g = w.ingress;
  const hostname = g?.hostname ?? "";
  const r = w.ingressRender;
  const more = g?.more ?? r?.more ?? 0;
  const withMore = (body: string) =>
    more > 0 ? `${body} ${t("bell.ingress.more", { count: more })}` : body;
  switch (w.id) {
    case "ingress_render_failed": {
      const code = INGRESS_RENDER_CODES.find((c) => c === r?.code);
      const reason = t(
        code ? `bell.ingress.render.reason.${code}` : "bell.ingress.render.reason.generic",
      );
      const route = r?.hostname ? `${r.hostname}${r.path ?? ""}` : "";
      return {
        title: t("bell.ingress.render.title"),
        body: withMore(
          route
            ? t("bell.ingress.render.body", { route, reason })
            : t("bell.ingress.render.bodyNoRoute", { reason }),
        ),
      };
    }
    case "ingress_cert_expiring": {
      const urgent = g?.days === 7;
      const kind = g?.source === "upload" ? "Upload" : "Acme";
      return {
        title: t(urgent ? "bell.ingress.expiring.titleUrgent" : "bell.ingress.expiring.title"),
        body: withMore(
          t(`bell.ingress.expiring.body${kind}${urgent ? "Urgent" : ""}`, {
            hostname,
            date: certDate(g?.notAfter),
          }),
        ),
      };
    }
    case "ingress_cert_renewal_failed": {
      const cls = INGRESS_CLASSES.find((c) => c === g?.class);
      const reason = t(cls ? `bell.ingress.class.${cls}` : "bell.ingress.class.generic");
      const staging = g?.issuer === "staging";
      const time = certDateTime(g?.nextAttemptAt);
      const sentence = t(
        staging ? "bell.ingress.renewalFailed.bodyStaging" : "bell.ingress.renewalFailed.body",
        { hostname, reason },
      );
      const next = time ? ` ${t("bell.ingress.renewalFailed.next", { time })}` : "";
      return {
        title: t(
          staging ? "bell.ingress.renewalFailed.titleStaging" : "bell.ingress.renewalFailed.title",
        ),
        body: withMore(`${sentence}${next}`),
      };
    }
    case "ingress_certs_paused":
      return {
        title: t("bell.ingress.paused.title"),
        body: t(
          g?.reason === "restore" ? "bell.ingress.paused.restore" : "bell.ingress.paused.other",
        ),
      };
    default:
      return null;
  }
}

// The one link of an ingress item, or null when it has nothing to follow. The link is chosen here, not in
// ingressItemCopy, so no id can leave it off (like HttpsEntry's). A certificate item opens its environment's
// Certificates tab filtered to the named hostname; a render failure opens its environment's Routes tab; the
// install-wide pause has no environment, so it opens Settings > HTTPS, where the Ingress certificates card
// resumes issuing. A certificate or render item the server sent without an environment gets no link, rather
// than an href with an empty ID. An id this build has no copy for draws nothing at all (IngressEntry).
function IngressLink({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const className = `${linkClass} text-sm ${touchLink}`;
  switch (w.id) {
    case "ingress_cert_expiring":
    case "ingress_cert_renewal_failed": {
      const envId = w.ingress?.envId;
      if (!envId) return null;
      const host = w.ingress?.hostname;
      return (
        <Link
          to="/env/$envId/ingress/certificates"
          params={{ envId }}
          search={host ? { host } : {}}
          className={className}
          onClick={close}
        >
          {t("bell.ingress.link.certificate")}
        </Link>
      );
    }
    case "ingress_render_failed": {
      const envId = w.ingressRender?.envId;
      if (!envId) return null;
      return (
        <Link to="/env/$envId/ingress" params={{ envId }} className={className} onClick={close}>
          {t("bell.ingress.link.routes")}
        </Link>
      );
    }
    case "ingress_certs_paused":
      return (
        <Link to="/settings/https" className={className} onClick={close}>
          {t("bell.https.link")}
        </Link>
      );
    default:
      return null;
  }
}

// One ingress item: the title and body the kind words, then its one link, and nothing to dismiss. It derives from
// live state and ends when its cause does.
function IngressEntry({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const copy = ingressItemCopy(w, t);
  if (!copy) return null;
  return (
    <BellItem id={w.id} title={copy.title}>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      <IngressLink w={w} close={close} />
    </BellItem>
  );
}

// The codes a vulnerability DB transfer can fail with: the ten the server's mirror raises, then the eight only an
// agent raises. Each has a sentence of its own in bell.json (bell.vulndb.error.*); a code this build does not know
// gets the generic one, so an error is never left out or shown as a raw code (T-31-57).
const VULNDB_MIRROR_CODES = [
  "fetch_failed",
  "digest_mismatch",
  "truncated",
  "bad_layout",
  "size_out_of_band",
  "wrong_schema",
  "older_build",
  "bad_db_file",
  "signature_invalid",
  "no_space",
] as const;
const VULNDB_AGENT_CODES = [
  ...VULNDB_MIRROR_CODES,
  "busy",
  "insecure_session",
  "invalid_offer",
  "scanner_unavailable",
  "disabled_by_host",
  "stopped",
  "install_failed",
  "protocol",
] as const;

// The sentence for a failed DB transfer: the code's own, or the generic one for a code not in known.
const vulnDbReason = (code: string | undefined, known: readonly string[], t: Translate): string =>
  t(code && known.includes(code) ? `bell.vulndb.error.${code}` : "bell.vulndb.error.generic");

// Whole days in a number of seconds, rounded down: 2 days 23 hours is 2 days, never 3.
const wholeDays = (seconds: number) => Math.max(0, Math.floor(seconds / 86_400));

// The title and body of the install-wide stale mirror item (D-20). The server sends facts: the level, the age
// (absent when the mirror was never filled, so no age is ever told then) and the last error code. The item only
// describes; the entry links to settings and nothing waits on it (VDB-03).
function vulnDbStaleCopy(w: Warning, t: Translate): { title: string; body: string } {
  const v = w.vulnDb;
  const schema = v?.schema ?? 0;
  const age = v?.ageSeconds;
  const failure = v?.lastErrorCode
    ? ` ${t("bell.vulndb.stale.lastError", { reason: vulnDbReason(v.lastErrorCode, VULNDB_MIRROR_CODES, t) })}`
    : "";
  if (v?.neverFilled || age === undefined) {
    return {
      title: t("bell.vulndb.stale.titleNever"),
      body: `${t("bell.vulndb.stale.bodyNever", { schema })}${failure}`,
    };
  }
  return {
    title: t(v?.level === "error" ? "bell.vulndb.stale.titleError" : "bell.vulndb.stale.title"),
    body: `${t("bell.vulndb.stale.body", { schema, count: wholeDays(age) })}${failure}`,
  };
}

// One stale mirror item: the sentence, then the link to settings. Nothing to dismiss; it ends when the mirror
// catches up.
function VulnDbStaleEntry({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const copy = vulnDbStaleCopy(w, t);
  return (
    <BellItem id={w.id} title={copy.title}>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      <Link to="/settings/general" className={`${linkClass} text-sm ${touchLink}`} onClick={close}>
        {t("bell.vulndb.stale.link")}
      </Link>
    </BellItem>
  );
}

// The title and body of the environment's DB-behind item (D-20). The server names the worst agent and says how many
// are behind; the age is counted here from the DB's build time against the bell's clock, and an agent with no DB
// has no build time, so no age is ever told for it. Plain text throughout (T-31-57).
function vulnDbBehindCopy(
  w: EnvWarning,
  t: Translate,
  now: number,
): { title: string; body: string } {
  const env = w.envName ?? "";
  const node = w.node || w.agentId || "";
  const absent = w.dbState === "absent";
  const built = w.dbBuiltAt ? Date.parse(w.dbBuiltAt) : Number.NaN;
  const failure = w.dbError
    ? ` ${t("bell.vulndb.behind.lastError", { reason: vulnDbReason(w.dbError, VULNDB_AGENT_CODES, t) })}`
    : "";
  const others = (w.count ?? 1) - 1;
  const more = others > 0 ? ` ${t("bell.vulndb.behind.more", { count: others })}` : "";
  const title = t(
    w.severity === "error"
      ? "bell.vulndb.behind.titleError"
      : absent
        ? "bell.vulndb.behind.titleAbsent"
        : "bell.vulndb.behind.title",
    { env },
  );
  const lead =
    absent || Number.isNaN(built)
      ? t("bell.vulndb.behind.bodyAbsent", { node })
      : t("bell.vulndb.behind.body", { node, count: wholeDays((now - built) / 1000) });
  return { title, body: `${lead}${failure}${more}` };
}

// One DB-behind item: the sentence, then one link to the environment. Nothing to dismiss, and nothing is blocked
// while it stands (VDB-03).
function VulnDbBehindEntry({ w, close }: { w: EnvWarning; close: () => void }) {
  const t = useT();
  const now = useNow();
  const copy = vulnDbBehindCopy(w, t, now);
  return (
    <BellItem id={w.id} title={copy.title}>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      {w.envId ? (
        <Link
          to="/env/$envId"
          params={{ envId: w.envId }}
          className={`${linkClass} text-sm ${touchLink}`}
          onClick={close}
        >
          {t("bell.vulndb.behind.link")}
        </Link>
      ) : null}
    </BellItem>
  );
}

// The findings items (Phase 33, D-16): drawn from the item's vuln facts alone, as React text. An ignore's reason is
// never part of an item, so there is none to draw (D-11, D-16d).
const VULN_BANDS = ["critical", "high", "medium", "low"] as const;

function vulnBandList(v: NonNullable<EnvWarning["vuln"]>, t: Translate): string {
  const parts = VULN_BANDS.filter((band) => (v[band] ?? 0) > 0).map((band) =>
    t(`bell.vulnfindings.band.${band}`, { count: v[band] ?? 0 }),
  );
  if (parts.length <= 1) return parts.join("");
  const last = parts[parts.length - 1] ?? "";
  if (parts.length === 2)
    return t("bell.vulnfindings.list.pair", { first: parts[0], second: last });
  return t("bell.vulnfindings.list.last", { rest: parts.slice(0, -1).join(", "), last });
}

function vulnFindingsCopy(w: EnvWarning, t: Translate): { title: string; body: string } {
  const env = w.envName ?? "";
  const v = w.vuln ?? {};
  if (w.id === "vuln_findings_baseline") {
    return {
      title: t("bell.vulnfindings.baseline.title", { env }),
      body: t("bell.vulnfindings.baseline.body", {
        counts: vulnBandList(v, t),
        count: v.images ?? 0,
      }),
    };
  }
  const repositories = v.repositoryCount ?? 1;
  const title =
    repositories > 1
      ? t("bell.vulnfindings.new.titleCollapsed", { count: repositories })
      : t("bell.vulnfindings.new.title", {
          repository: v.repository || t("bell.vulnfindings.new.noName"),
        });
  const noFix = v.noFixCount ?? 0;
  const ids = (v.vulnIds ?? []).join(", ");
  const parts = [
    t("bell.vulnfindings.new.body", {
      count: v.newCount ?? w.count ?? 0,
      env,
      score: (v.worstScore ?? 0).toFixed(1),
    }),
    noFix > 0 ? t("bell.vulnfindings.new.noFix", { count: noFix }) : "",
    ids ? t("bell.vulnfindings.new.ids", { ids }) : "",
  ];
  return { title, body: parts.filter(Boolean).join(" ") };
}

function VulnFindingsEntry({ w, close }: { w: EnvWarning; close: () => void }) {
  const t = useT();
  const copy = vulnFindingsCopy(w, t);
  return (
    <BellItem id={w.id} title={copy.title} wrap>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      {w.envId ? (
        <Link
          to="/env/$envId"
          params={{ envId: w.envId }}
          className={`${linkClass} text-sm ${touchLink}`}
          onClick={close}
        >
          {t("bell.vulnfindings.link")}
        </Link>
      ) : null}
    </BellItem>
  );
}

// The reasons a move of the virtual IP can carry, each with a sentence of its own in bell.json. A reason this
// build does not know gets the "couldn't tell why" sentence.
const VIP_MOVE_REASONS = ["holder_failed", "probe_failing", "drain_handoff", "unknown"] as const;

// A sentence with a fact left out reads cleanly: no run of spaces and no space before a full stop.
const tidy = (text: string) =>
  text
    .replace(/\s+([.,])/g, "$1")
    .replace(/\s{2,}/g, " ")
    .trim();

// The title and body of one virtual IP item (Phase 26, UI-SPEC S4), or null for an id that is not one. The
// server sends facts, never sentences; a fact it does not have (no sender, no offset, no node on a move) picks
// the wording that does not need it, so nothing reads blank. Every value is plain text, and the item carries
// no link: VipEntry draws the one link, to the environment's ingress Nodes tab. There is nothing to dismiss: it
// ends when its cause does.
function vipItemCopy(
  w: EnvWarning,
  t: Translate,
  now: number,
): { title: string; body: string } | null {
  const v = w.vip;
  const env = w.envName ?? "";
  const address = v?.address ?? "";
  const time = w.since ? formatRelative(w.since, new Date(now), t) : "";
  switch (w.id) {
    case "vip_no_holder":
      return {
        title: t("bell.vip.noHolder.title", { env }),
        body: tidy(t("bell.vip.noHolder.body", { address, time })),
      };
    case "vip_multiple_holders":
      return {
        title: t("bell.vip.multipleHolders.title", { env }),
        body: t("bell.vip.multipleHolders.body", { count: w.count ?? 0, address }),
      };
    case "vip_holder_unheard":
      return {
        title: t("bell.vip.holderUnheard.title", { env }),
        body: tidy(t("bell.vip.holderUnheard.body", { node: w.node ?? "", address, time })),
      };
    case "vip_moved": {
      const count = w.count ?? 1;
      const noNode = t("bell.vip.moved.noNode");
      const reason = VIP_MOVE_REASONS.find((r) => r === v?.moveReason) ?? "unknown";
      const params = {
        count,
        env,
        from: v?.from || noNode,
        to: v?.to || noNode,
        time,
        reason: t(`bell.vip.moved.reason.${reason}`),
      };
      return {
        title:
          count > 1 ? t("bell.vip.moved.titleMany", params) : t("bell.vip.moved.title", params),
        body: tidy(
          count > 1 ? t("bell.vip.moved.bodyMany", params) : t("bell.vip.moved.body", params),
        ),
      };
    }
    case "vip_foreign_router": {
      const params = { routerId: v?.routerId ?? "", sender: v?.sender ?? "" };
      return {
        title: t("bell.vip.foreignRouter.title", { env }),
        body: t(
          v?.sender ? "bell.vip.foreignRouter.bodySender" : "bell.vip.foreignRouter.body",
          params,
        ),
      };
    }
    case "vip_clock_skew": {
      const node = w.node ?? "";
      const known = w.offsetSeconds !== undefined;
      return {
        title: t("bell.vip.clock.title", { node }),
        body: t(known ? "bell.vip.clock.body" : "bell.vip.clock.bodyNoOffset", {
          node,
          env,
          offset: `${Math.abs(Math.trunc(w.offsetSeconds ?? 0))} s`,
          window: `${v?.windowSeconds ?? 30} s`,
        }),
      };
    }
    case "vip_privileged_lost": {
      const count = w.count ?? 1;
      return {
        title: t("bell.vip.privilegedLost.title", { env }),
        body: t("bell.vip.privilegedLost.body", { count, node: w.node ?? "" }),
      };
    }
    default:
      return null;
  }
}

// One virtual IP item: the title and body the kind words, then one link to the environment's ingress Nodes tab,
// where the virtual IP status card and the moves are. The link lives here, not in the copy, so no id can leave it
// off. The server sends these items only to holders of ingress.manage, so the target never shows them the
// no-permission page. Nothing to dismiss.
function VipEntry({ w, close }: { w: EnvWarning; close: () => void }) {
  const t = useT();
  const now = useNow();
  const copy = vipItemCopy(w, t, now);
  if (!copy) return null;
  return (
    <BellItem id={w.id} title={copy.title}>
      <ItemDescription className="line-clamp-none wrap-anywhere">{copy.body}</ItemDescription>
      {w.envId ? (
        <Link
          to="/env/$envId/ingress/nodes"
          params={{ envId: w.envId }}
          className={`${linkClass} text-sm ${touchLink}`}
          onClick={close}
        >
          {t("bell.vip.link")}
        </Link>
      ) : null}
    </BellItem>
  );
}

// Agents that were installed after the backup this TierPlan was restored from keep
// trying and are refused (D-31). The server derives it from what agents tried in the
// last 24 hours, so there is nothing to dismiss: it ends when they are reinstalled.
function UnknownAgentsEntry({ w, close }: { w: Warning; close: () => void }) {
  const t = useT();
  const count = w.count ?? 0;
  return (
    <BellItem id="unknown_agents" title={t("bell.unknownAgents.title", { count })}>
      <ItemDescription className="line-clamp-none wrap-anywhere">
        {t("bell.unknownAgents.description", { count })}
      </ItemDescription>
      <Link
        to="/settings/environments"
        className={`${linkClass} text-sm ${touchLink}`}
        onClick={close}
      >
        {t("bell.unknownAgents.link")}
      </Link>
    </BellItem>
  );
}

// The scope a credential applies to, as the bell words it.
function scopeText(alert: CredentialAlert, t: ReturnType<typeof useT>): string {
  if (alert.scope.kind === "instance") return t("bell.registry.scope.instance");
  return alert.scope.envName || t("bell.registry.scope.unnamed");
}

// A credential that needs its managers' attention (D-07): about to stop working, expired,
// or refused by its registry. One credential reads with its name and links to its sheet;
// several of a kind read as a count and link to the Registries page filtered to them. The
// names and hosts were typed by people, so they are React strings; the title truncates with
// its whole text on hover and the description wraps, so a long one never widens the popover.
function RegistryEntry({
  alertKind,
  alerts,
  close,
}: {
  alertKind: CredentialAlert["kind"];
  alerts: CredentialAlert[];
  close: () => void;
}) {
  const t = useT();
  const now = useNow();
  const [first] = alerts;
  if (!first) return null;
  const base = `bell.registry.${alertKind}`;
  const className = `${linkClass} text-sm ${touchLink}`;

  if (alerts.length > 1) {
    return (
      <BellItem
        id={`registry_${alertKind}`}
        title={t(`${base}.titleMany`, { count: alerts.length })}
      >
        <ItemDescription className="line-clamp-none wrap-anywhere">
          {t(`${base}.descriptionMany`)}
        </ItemDescription>
        <Link to="/registries" search={{ alert: alertKind }} className={className} onClick={close}>
          {t("bell.registry.link")}
        </Link>
      </BellItem>
    );
  }

  const params = {
    name: first.name,
    host: first.host,
    scope: scopeText(first, t),
    time: formatRelative(first.at, new Date(now), t),
    // Only the expiry reads a number of days, so only it has plural forms.
    ...(alertKind === "expiring" ? { count: first.days ?? 1 } : {}),
  };
  return (
    <BellItem id={`registry_${alertKind}`} title={t(`${base}.title`, params)}>
      <ItemDescription className="line-clamp-none wrap-anywhere">
        {t(`${base}.description`, params)}
      </ItemDescription>
      <Link
        to="/registries"
        search={{ credential: first.credentialId }}
        className={className}
        onClick={close}
      >
        {t(alertKind === "auth_failed" ? "bell.registry.test" : "bell.registry.link")}
      </Link>
    </BellItem>
  );
}

function EnvEntry({ w, close, finishSetup, canFinishSetup }: { w: EnvWarning } & ItemActionsProps) {
  const t = useT();
  const now = useNow();
  const envId = w.envId ?? "";
  const name = w.envName ?? "";
  // The agent on the folded node is a standby: say so wherever its node is named (D-19).
  const node = w.standby ? t("bell.env.standbyNode", { node: w.node ?? "" }) : (w.node ?? "");

  switch (w.id) {
    case "env_offline": {
      const time = formatClock(w.since);
      const lead = time ? t("bell.env.offline.lead", { time }) : t("bell.env.offline.leadNoTime");
      return (
        <BellItem id={w.id} title={t("bell.env.offline.title", { name })}>
          {w.reason ? (
            <ReasonText
              variant="compact"
              code={w.reason}
              lead={lead}
              params={{ environment: name }}
              className="wrap-anywhere [&>p:first-child]:text-muted-foreground"
            />
          ) : (
            <ItemDescription className="line-clamp-none wrap-anywhere">{lead}</ItemDescription>
          )}
          <Link
            to="/env/$envId"
            params={{ envId }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.offline.view")}
          </Link>
        </BellItem>
      );
    }
    case "cert_not_renewing": {
      const expired = Date.parse(w.expiresAt ?? "") <= now;
      const when = expired
        ? formatRelative(w.expiresAt ?? "", new Date(now), t)
        : untilText(w.expiresAt ?? "", now);
      return (
        <BellItem id={w.id} title={t("bell.env.cert.title")}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t(expired ? "bell.env.cert.bodyExpired" : "bell.env.cert.body", {
              node,
              env: name,
              when,
            })}
          </ItemDescription>
          <Link
            to="/settings/environments/$envId"
            params={{ envId }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.cert.view")}
          </Link>
        </BellItem>
      );
    }
    case "manual_update_needed":
      return (
        <BellItem
          id={w.id}
          title={t(
            w.standby ? "bell.env.manualUpdate.titleStandby" : "bell.env.manualUpdate.title",
            {
              count: w.count ?? 0,
            },
          )}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.manualUpdate.body")}
          </ItemDescription>
          {envId ? (
            <Link
              to="/settings/environments/$envId"
              params={{ envId }}
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t("bell.env.manualUpdate.view")}
            </Link>
          ) : (
            <Link
              to="/settings/environments"
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t("bell.env.manualUpdate.view")}
            </Link>
          )}
        </BellItem>
      );
    case "restart_loop": {
      const window = t("restartLoop.minutes", { count: w.windowMinutes ?? 0 });
      const params = { count: w.count ?? 0, window, error: w.latestError ?? "" };
      return (
        <BellItem
          id={w.id}
          title={t("restartLoop.bell.title", { env: name, name: w.service ?? "" })}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {w.latestError
              ? t("restartLoop.alert.latest", params)
              : t("restartLoop.alert.body", params)}
          </ItemDescription>
          <Link
            to="/env/$envId/services/$serviceId"
            params={{ envId, serviceId: w.serviceId ?? "" }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("restartLoop.bell.open")}
          </Link>
        </BellItem>
      );
    }
    case "restart_loop_container": {
      const window = t("restartLoop.minutes", { count: w.windowMinutes ?? 0 });
      return (
        <BellItem
          id={w.id}
          title={t("restartLoop.container.bell.title", { env: name, name: w.container ?? "" })}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("restartLoop.container.bell.body", {
              count: w.count ?? 0,
              window,
              code: w.lastExitCode ?? "",
            })}
          </ItemDescription>
          <Link
            to="/env/$envId/containers/$containerId"
            params={{ envId, containerId: w.containerId ?? w.container ?? "" }}
            search={{ node: w.nodeId }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("restartLoop.container.bell.open")}
          </Link>
        </BellItem>
      );
    }
    case "git_sync_error": {
      // The reason in the words of the Sync error reasons; the bell knows the code and the server's sentence and not the
      // ref or the host, so a sentence that would name them says it plainly. A code this build has no words for gives
      // the server's own sentence, drawn as text.
      const reason =
        reasonSentence(t, w.reasonCode, { detail: w.reasonDetail }) ??
        w.reasonDetail ??
        t("stackGit.badge.errorTip");
      return (
        <BellItem id={w.id} title={t("bell.env.gitSync.title", { name: w.stackName ?? "" })}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.gitSync.body", { reason })}
          </ItemDescription>
          <Link
            to="/env/$envId/stacks/$stackId"
            params={{ envId, stackId: w.stackId ?? "" }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.gitSync.open")}
          </Link>
        </BellItem>
      );
    }
    case "git_autodeploy_skipped":
      return (
        <BellItem
          id={w.id}
          title={t("bell.env.autoDeploySkipped.title", { name: w.stackName ?? "" })}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.autoDeploySkipped.body", {
              reason: w.reasonDetail ?? t("stackGit.badge.errorTip"),
              commit: w.commit ?? "",
            })}
          </ItemDescription>
          <Link
            to="/env/$envId/stacks/$stackId"
            params={{ envId, stackId: w.stackId ?? "" }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.autoDeploySkipped.open")}
          </Link>
        </BellItem>
      );
    case "git_autodeploy_reverted":
      return (
        <BellItem
          id={w.id}
          title={t("bell.env.autoDeployReverted.title", { name: w.stackName ?? "" })}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.autoDeployReverted.body", {
              count: w.count ?? 0,
              example: w.example ?? "",
            })}
          </ItemDescription>
          <Link
            to="/env/$envId/stacks/$stackId/history"
            params={{ envId, stackId: w.stackId ?? "" }}
            search={{ rev: w.revision }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.autoDeployReverted.open")}
          </Link>
        </BellItem>
      );
    case "git_autodeploy_paused": {
      // A roll back paused it, or the person it runs for no longer holds the permission to deploy here.
      const body =
        w.reasonCode === "rollback"
          ? t("bell.env.autoDeployPaused.rollback", { revision: w.revision ?? 0 })
          : w.owner
            ? t("bell.env.autoDeployPaused.owner", { user: w.owner })
            : t("bell.env.autoDeployPaused.ownerGone");
      return (
        <BellItem
          id={w.id}
          title={t("bell.env.autoDeployPaused.title", { name: w.stackName ?? "" })}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">{body}</ItemDescription>
          <Link
            to="/env/$envId/stacks/$stackId"
            params={{ envId, stackId: w.stackId ?? "" }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.autoDeployPaused.open")}
          </Link>
        </BellItem>
      );
    }
    case "update_rolled_back":
    case "update_rollback_failed": {
      // An image update that failed (IMG-07): one put back, one whose put-back failed too, or, past five
      // put back in one environment, one item with a count. The server withdraws the item when a newer
      // version appears or a good update clears it. An update whose image could not be pulled changed
      // nothing, so it says that and never that anything was rolled back. Names and digests are text.
      const failed = w.id === "update_rollback_failed";
      const key = failed ? "updateRollbackFailed" : "updateRolledBack";
      const workload = w.service ?? w.container ?? "";
      if (!failed && w.count !== undefined && !workload) {
        return (
          <BellItem id={w.id} title={t("bell.env.updateRolledBack.manyTitle", { count: w.count })}>
            <ItemDescription className="line-clamp-none wrap-anywhere">
              {t("bell.env.updateRolledBack.manyBody", { environment: name })}
            </ItemDescription>
            <Link
              to="/env/$envId/services"
              params={{ envId }}
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t("bell.env.updateRolledBack.manyOpen")}
            </Link>
          </BellItem>
        );
      }
      const pulled = !failed && w.reason === "pull_failed";
      const params = { name: workload, digest: w.digest ?? "", environment: name };
      return (
        <BellItem
          id={w.id}
          title={t(
            pulled ? "bell.env.updateRolledBack.pullTitle" : `bell.env.${key}.title`,
            params,
          )}
        >
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t(pulled ? "bell.env.updateRolledBack.pullBody" : `bell.env.${key}.body`, params)}
          </ItemDescription>
          {w.container ? (
            <Link
              to="/env/$envId/containers/$containerId"
              params={{ envId, containerId: w.containerId ?? w.container }}
              search={{ node: w.nodeId }}
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t(`bell.env.${key}.open`)}
            </Link>
          ) : (
            <Link
              to="/env/$envId/services/$serviceId"
              params={{ envId, serviceId: w.serviceId ?? w.service ?? "" }}
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t(`bell.env.${key}.open`)}
            </Link>
          )}
        </BellItem>
      );
    }
    case "clock_skew":
      return (
        <BellItem id={w.id} title={t("bell.env.clock.title", { node })}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.clock.body", {
              node,
              env: name,
              offset: `${Math.abs(Math.trunc(w.offsetSeconds ?? 0))} s`,
            })}
          </ItemDescription>
          <Link
            to="/settings/environments/$envId"
            params={{ envId }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.clock.view")}
          </Link>
        </BellItem>
      );
    case "pending_long":
      return (
        <BellItem id={w.id} title={t("bell.env.pending.title", { name })}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.pending.body", { count: w.days ?? 0 })}
          </ItemDescription>
          {canFinishSetup(envId) ? (
            <button
              type="button"
              className={`${linkClass} w-fit text-sm ${touchLink}`}
              onClick={(event) => finishSetup(envId, event.currentTarget)}
            >
              {t("bell.env.pending.finish")}
            </button>
          ) : (
            <Link
              to="/env/$envId"
              params={{ envId }}
              className={`${linkClass} text-sm ${touchLink}`}
              onClick={close}
            >
              {t("bell.env.pending.view")}
            </Link>
          )}
        </BellItem>
      );
    case "cluster_changed":
      return (
        <BellItem id={w.id} title={t("bell.env.clusterChanged.title", { name })}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.clusterChanged.body")}
          </ItemDescription>
          <Link
            to="/env/$envId"
            params={{ envId }}
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.clusterChanged.view")}
          </Link>
        </BellItem>
      );
    case "fold_offered":
      return (
        <BellItem id={w.id} title={t("bell.env.fold.title", { swarm: name })}>
          <ItemDescription className="line-clamp-none wrap-anywhere">
            {t("bell.env.fold.body")}
          </ItemDescription>
          <Link
            to="/settings/environments/$envId"
            params={{ envId }}
            hash="fold"
            className={`${linkClass} text-sm ${touchLink}`}
            onClick={close}
          >
            {t("bell.env.fold.review")}
          </Link>
        </BellItem>
      );
    case "vip_no_holder":
    case "vip_multiple_holders":
    case "vip_holder_unheard":
    case "vip_moved":
    case "vip_foreign_router":
    case "vip_clock_skew":
    case "vip_privileged_lost":
      return <VipEntry w={w} close={close} />;
    case "vuln_db_behind":
      return <VulnDbBehindEntry w={w} close={close} />;
    case "vuln_findings_new":
    case "vuln_findings_baseline":
      return <VulnFindingsEntry w={w} close={close} />;
    default:
      // A problem this build has no wording for says nothing rather than something wrong.
      return null;
  }
}

// HealthBell is the header bell: a count of what needs attention and a
// "Warnings" popover that lists it (D-59). It merges the instance warnings (an
// admin's), the reverse proxy problems and the environment problems of every
// environment the caller may read (D-39). The data-not-persisted warning has its own
// banner, so it is not repeated here. A file of the person's that names an older TierPlan is the last
// of the warnings. A newer release is listed last, and a good update of
// TierPlan before it: neither is counted beside anything that is wrong; alone, they have a
// neutral badge and the popover is "Notices".
export function HealthBell() {
  const t = useT();
  const queryClient = useQueryClient();
  const { data: me } = useMe();
  const { items, allowed: instanceAllowed, loading: instanceLoading } = useWarnings();
  const { items: envItems, allowed: envAllowed, loading: envLoading } = useEnvWarnings();
  const {
    items: registryItems,
    allowed: registryAllowed,
    loading: registryLoading,
  } = useRegistryAlerts();
  const { items: tokenItems, loading: tokenLoading, failed: tokenFailed } = useTokenWarnings();
  const [acknowledging, setAcknowledging] = useState(false);
  const [open, setOpen] = useState(false);
  const [install, setInstall] = useState<{ open: boolean; envId?: string }>({ open: false });
  const [tokensOpen, setTokensOpen] = useState(false);
  const bell = useRef<HTMLButtonElement>(null);
  const returnFocus = useRef<HTMLElement | null>(null);
  const popover = useRef<HTMLDivElement>(null);

  const keyBackup = items.some((w) => w.id === "key_backup");
  const proxyItems = items.filter((w) => proxyCopy(w.id) !== undefined);
  const bursts = items.filter((w) => w.id === "refusal_burst");
  const backupFailed = items.filter((w) => w.id === "backup_failed");
  const unknownAgents = items.filter((w) => w.id === "unknown_agents");
  const httpsItems = items.filter((w) => HTTPS_ORDER.some((id) => id === w.id));
  const ingressItems = items.filter((w) => INGRESS_ORDER.some((id) => id === w.id));
  const vulnDbItems = items.filter((w) => w.id === "vuln_db_stale");
  const updateOutcome = items.filter((w) => w.id === "update_outcome");
  const fileItems = items.filter((w) => w.id === "file_outdated");
  const releaseItems = items.filter((w) => w.id === "release_available");
  // The progress page is for who may start an update: nobody else is shown a way to it.
  const mayFollowUpdate = usePermission("self_update.manage");
  const rolloutItems = mayFollowUpdate ? items.filter((w) => isRolloutKind(w.id)) : [];
  const now = useNow();
  const entries = bellEntries(
    envItems,
    {
      keyBackup,
      proxy: proxyItems,
      bursts,
      backupFailed,
      unknownAgents,
      registry: registryItems,
      https: httpsItems,
      ingress: ingressItems,
      vulnDb: vulnDbItems,
      tokens: tokenItems,
      updateOutcome,
      rollout: rolloutItems,
      file: fileItems,
      release: releaseItems,
    },
    now,
  );
  // The token source holds the bell's skeleton only for a person it is the only source of
  // (no settings, environment or registry access), so the bell never says "No warnings"
  // before it knows. Once its first read has failed for good, that person sees a line saying
  // the tokens could not be checked, in place of the skeleton and of "No warnings", until a
  // read succeeds. Anyone else sees what the other sources know at once, and a slow or
  // failed token read adds nothing to the count and takes nothing from it (D-12, UC-44-25).
  const onlyTokens = !instanceAllowed && !envAllowed && !registryAllowed;
  const loading = instanceLoading || envLoading || registryLoading || (onlyTokens && tokenLoading);
  const tokensUnreadable = onlyTokens && tokenFailed;
  // What is wrong and what is only worth knowing are counted apart: the badge is the number of
  // faults, and the number of notices only when there are none (D-43).
  const listedEntries = loading ? [] : entries;
  const notices = listedEntries.filter((e) => e.severity === "info").length;
  const faults = listedEntries.length - notices;
  const count = faults > 0 ? faults : notices;
  const noticesOnly = faults === 0 && notices > 0;
  // The names say which notices there are: a good update of TierPlan, a newer release or both.
  const updated = listedEntries.some(
    (e) => e.severity === "info" && (e.kind === "update_outcome" || isRolloutKind(e.kind)),
  );
  const release = listedEntries.some((e) => e.kind === "release");
  let bellName = t("shell.warnings.bell");
  if (noticesOnly) {
    if (!updated) bellName = t("shell.warnings.noticeOnly");
    else if (release) bellName = t("shell.warnings.noticeUpdateAndRelease");
    else bellName = t("shell.warnings.noticeUpdate");
  } else if (faults > 0) {
    if (updated && release) {
      bellName = t("shell.warnings.bellCountAndUpdateAndRelease", { count: faults });
    } else if (updated) bellName = t("shell.warnings.bellCountAndUpdate", { count: faults });
    else if (release) bellName = t("shell.warnings.bellCountAndRelease", { count: faults });
    else bellName = t("shell.warnings.bellCount", { count: faults });
  }

  async function acknowledge() {
    setAcknowledging(true);
    try {
      const { response } = await api.POST("/api/warnings/key-backup/ack");
      if (!response.ok) {
        toastError(t("common.mutationFailed"));
        return;
      }
      await queryClient.invalidateQueries({ queryKey: WARNINGS_KEY });
    } catch {
      toastError(t("common.mutationFailed"));
    } finally {
      setAcknowledging(false);
    }
  }

  // Set while a link is followed to a place that takes the focus itself: the closing popover must
  // not hand the focus back to the bell after it.
  const leaving = useRef(false);

  // The tokens dialog hands focus back to what opened it; the popover is gone by then, so
  // that is the bell. It holds even after a rotate or a revoke removed the item.
  function openTokens() {
    returnFocus.current = bell.current;
    setOpen(false);
    setTokensOpen(true);
  }

  // A link to About or to the progress page takes the focus there, unless it opens another tab or window.
  const closeForAbout = (sameTab: boolean) => {
    leaving.current = sameTab;
    setOpen(false);
  };

  const actions: ItemActionsProps = {
    close: () => setOpen(false),
    finishSetup: (envId, from) => {
      // The dialog hands focus back to what opened it; the popover is gone by
      // then, so that is the bell.
      returnFocus.current = bell.current ?? from;
      setOpen(false);
      setInstall({ open: true, envId });
    },
    canFinishSetup: () => hasPermission(me, "environments.token"),
  };

  return (
    <>
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <Button ref={bell} variant="ghost" size="icon" className="relative" aria-label={bellName}>
            <Bell aria-hidden="true" />
            {count > 0 ? (
              <Badge
                aria-hidden="true"
                className={cn(
                  "absolute -top-0.5 -right-0.5 h-4 min-w-4 justify-center rounded-full px-1 leading-none",
                  noticesOnly
                    ? "bg-muted-foreground text-background"
                    : "bg-status-warning text-neutral-950",
                )}
              >
                {count > BADGE_CAP ? `${BADGE_CAP}+` : count}
              </Badge>
            ) : null}
          </Button>
        </PopoverTrigger>
        <PopoverContent
          ref={popover}
          align="end"
          className="w-80"
          onCloseAutoFocus={(event) => {
            if (leaving.current) event.preventDefault();
            leaving.current = false;
          }}
          onOpenAutoFocus={(event) => {
            // The popover takes focus itself, so Tab reaches the first item. Left to
            // itself it focuses the first button in the list, which is wherever a
            // "Finish setup" happens to be.
            event.preventDefault();
            if (event.currentTarget instanceof HTMLElement) event.currentTarget.focus();
          }}
        >
          <PopoverTitle>
            {t(noticesOnly ? "shell.warnings.noticesTitle" : "shell.warnings.title")}
          </PopoverTitle>
          {loading ? (
            <Item variant="outline" size="sm" aria-hidden="true" data-loading="true">
              <ItemContent className="min-w-0">
                <Skeleton className="h-4 w-3/4" />
                <Skeleton className="h-4 w-full" />
              </ItemContent>
            </Item>
          ) : entries.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              {tokensUnreadable ? t("bell.tokens.readFailed") : t("shell.warnings.empty")}
            </p>
          ) : (
            // The list scrolls inside 320px (UI-SPEC). The viewport's own wrapper is a
            // table, which would widen to its longest line; as a block it wraps.
            <ScrollArea className="[&_[data-slot=scroll-area-viewport]]:max-h-80 [&_[data-slot=scroll-area-viewport]>div]:block!">
              <ItemGroup className="gap-2">
                {entries.map((entry) => {
                  switch (entry.kind) {
                    case "env":
                      return <EnvEntry key={entry.key} w={entry.w} {...actions} />;
                    case "release":
                      return (
                        <ReleaseEntry
                          key={entry.key}
                          version={entry.version}
                          close={closeForAbout}
                        />
                      );
                    case "file":
                      return (
                        <FileOutdatedItem key={entry.key} file={entry.file} close={closeForAbout} />
                      );
                    case "update_outcome":
                      return (
                        <UpdateOutcomeItem
                          key={entry.key}
                          update={entry.update}
                          close={closeForAbout}
                          onDismissed={() => popover.current?.focus()}
                        />
                      );
                    case "rollout_stopped":
                    case "rollout_finished":
                    case "rollout_ended":
                      return (
                        <RolloutEntry
                          key={entry.key}
                          kind={entry.kind}
                          rollout={entry.rollout}
                          close={closeForAbout}
                          onDismissed={() => popover.current?.focus()}
                        />
                      );
                    case "tokenExpiry":
                      return (
                        <TokenExpiryEntry
                          key={entry.key}
                          w={entry.w}
                          close={actions.close}
                          openTokens={openTokens}
                        />
                      );
                    case "tokenExpiryMany":
                      return (
                        <TokenExpiryManyEntry
                          key={entry.key}
                          threshold={entry.threshold}
                          count={entry.count}
                          close={actions.close}
                        />
                      );
                    case "manyOffline":
                      return (
                        <BellItem
                          key={entry.key}
                          id="many_offline"
                          title={t("bell.env.manyOffline.title", { count: entry.count })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t("bell.env.manyOffline.body")}
                          </ItemDescription>
                          <Link
                            to="/environments"
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("bell.env.manyOffline.view")}
                          </Link>
                        </BellItem>
                      );
                    case "manyGitSync":
                      return (
                        <BellItem
                          key={entry.key}
                          id="git_sync_error"
                          title={t("bell.env.gitSync.manyTitle", { count: entry.count })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t("bell.env.gitSync.manyBody", { env: entry.envName })}
                          </ItemDescription>
                          <Link
                            to="/env/$envId/stacks"
                            params={{ envId: entry.envId }}
                            search={{ status: "sync-error" }}
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("bell.env.gitSync.manyOpen")}
                          </Link>
                        </BellItem>
                      );
                    case "manyAutoDeploy":
                      return (
                        <BellItem
                          key={entry.key}
                          id={entry.autoKind}
                          title={t(`bell.env.autoDeployMany.${entry.autoKind}.title`, {
                            count: entry.count,
                          })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t(`bell.env.autoDeployMany.${entry.autoKind}.body`, {
                              env: entry.envName,
                            })}
                          </ItemDescription>
                          <Link
                            to="/env/$envId/stacks"
                            params={{ envId: entry.envId }}
                            search={
                              entry.autoKind === "git_autodeploy_skipped"
                                ? { status: "sync-error" }
                                : undefined
                            }
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("bell.env.autoDeployMany.open")}
                          </Link>
                        </BellItem>
                      );
                    case "manyLoops":
                      return (
                        <BellItem
                          key={entry.key}
                          id="restart_loop"
                          title={t("restartLoop.bell.manyTitle", {
                            env: entry.envName,
                            count: entry.count,
                          })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t("restartLoop.bell.manyBody")}
                          </ItemDescription>
                          <Link
                            to="/env/$envId/services"
                            params={{ envId: entry.envId }}
                            search={{ status: "loop" }}
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("restartLoop.bell.manyShow")}
                          </Link>
                        </BellItem>
                      );
                    case "manyContainerLoops":
                      return (
                        <BellItem
                          key={entry.key}
                          id="restart_loop_container"
                          title={t("restartLoop.container.bell.manyTitle", {
                            env: entry.envName,
                            count: entry.count,
                          })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t("restartLoop.bell.manyBody")}
                          </ItemDescription>
                          <Link
                            to="/env/$envId/containers"
                            params={{ envId: entry.envId }}
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("restartLoop.container.bell.manyShow")}
                          </Link>
                        </BellItem>
                      );
                    case "proxy": {
                      const key = proxyCopy(entry.w.id);
                      if (!key) return null;
                      return (
                        <Item
                          key={entry.key}
                          variant="outline"
                          size="sm"
                          role="listitem"
                          data-warning={entry.w.id}
                        >
                          <ItemContent className="min-w-0">
                            <ItemTitle>{t(`bell.proxy.${key}.title`)}</ItemTitle>
                            <ItemDescription className="line-clamp-none wrap-anywhere">
                              {t(`bell.proxy.${key}.body`, {
                                ip: entry.w.ip ?? "",
                                host: entry.w.host ?? "",
                                scheme: entry.w.scheme ?? "",
                                url: entry.w.url ?? "",
                              })}
                            </ItemDescription>
                            <a
                              href={`${__TIERPLAN_SOURCE_URL__}${PROXY_DOCS_PATH}`}
                              target="_blank"
                              rel="noopener noreferrer"
                              className={`${linkClass} text-sm`}
                            >
                              {t("bell.proxy.docs")}
                            </a>
                          </ItemContent>
                        </Item>
                      );
                    }
                    case "refusalBurst":
                      return (
                        <BellItem
                          key={entry.key}
                          id="refusal_burst"
                          title={t("bell.refusalBurst.title", { count: entry.w.count ?? 0 })}
                        >
                          <ItemDescription className="line-clamp-none wrap-anywhere">
                            {t("bell.refusalBurst.description", {
                              user: entry.w.subject ?? "",
                              count: entry.w.count ?? 0,
                            })}
                          </ItemDescription>
                          <Link
                            to="/audit"
                            search={{ action: "permission.denied" }}
                            className={`${linkClass} text-sm ${touchLink}`}
                            onClick={actions.close}
                          >
                            {t("bell.refusalBurst.link")}
                          </Link>
                        </BellItem>
                      );
                    case "registry":
                      return (
                        <RegistryEntry
                          key={entry.key}
                          alertKind={entry.alertKind}
                          alerts={entry.alerts}
                          close={actions.close}
                        />
                      );
                    case "backupFailed":
                      return (
                        <BackupFailedEntry key={entry.key} w={entry.w} close={actions.close} />
                      );
                    case "unknownAgents":
                      return (
                        <UnknownAgentsEntry key={entry.key} w={entry.w} close={actions.close} />
                      );
                    case "https":
                      return <HttpsEntry key={entry.key} w={entry.w} close={actions.close} />;
                    case "ingress":
                      return <IngressEntry key={entry.key} w={entry.w} close={actions.close} />;
                    case "vulnDbStale":
                      return <VulnDbStaleEntry key={entry.key} w={entry.w} close={actions.close} />;
                    case "keyBackup":
                      return (
                        <Item
                          key={entry.key}
                          variant="outline"
                          size="sm"
                          role="listitem"
                          data-warning="key_backup"
                        >
                          <ItemContent className="min-w-0">
                            <ItemTitle>{t("shell.warnings.keyBackup.title")}</ItemTitle>
                            <ItemDescription>{t("shell.warnings.keyBackup.body")}</ItemDescription>
                          </ItemContent>
                          <ItemActions className="w-full justify-end">
                            <Button
                              size="sm"
                              variant="outline"
                              className="max-md:h-11"
                              disabled={acknowledging}
                              onClick={acknowledge}
                            >
                              {t("shell.warnings.keyBackup.ack")}
                            </Button>
                          </ItemActions>
                        </Item>
                      );
                    default:
                      return null;
                  }
                })}
              </ItemGroup>
            </ScrollArea>
          )}
        </PopoverContent>
      </Popover>
      <InstallDialog
        open={install.open}
        mode="rotate"
        envId={install.envId}
        returnFocusRef={returnFocus}
        onOpenChange={(next) => setInstall((current) => ({ ...current, open: next }))}
      />
      <TokensDialog open={tokensOpen} onOpenChange={setTokensOpen} returnFocusRef={bell} />
    </>
  );
}

// DataNotPersistedBanner is the full-width strip above the header while the
// data directory would be lost with the container (D-15). It cannot be
// dismissed: the only fix is to mount a volume. Only admins see it.
export function DataNotPersistedBanner() {
  const t = useT();
  const { items } = useWarnings();
  if (!items.some((w) => w.id === "data_not_persisted")) return null;
  return (
    <div
      role="status"
      className="flex items-start gap-2 border-b border-status-warning bg-status-warning/15 px-4 py-2 text-sm text-status-warning-text md:px-6"
    >
      <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
      <p>{t("shell.warnings.banner")}</p>
    </div>
  );
}
