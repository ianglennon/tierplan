// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleDashed, History, type LucideIcon, Unplug } from "lucide-react";

import { type EnvironmentItem, environmentsQuery } from "@/api/environments";
import {
  useEnvVulnDB,
  useRefreshVulnDB,
  useVulnDBStatus,
  type VulnDBMirrorSchema,
  type VulnDBStatus,
} from "@/api/vuln-db";
import { NeedsTooltip } from "@/components/needs-tooltip";
import { RelativeTime, useNow } from "@/components/relative-time";
import { Button } from "@/components/ui/button";
import { Item, ItemGroup } from "@/components/ui/item";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { SettingsCard } from "@/features/environments/settings-card";
import { hasPermission, useMe } from "@/hooks/use-me";
import { useIsMobile } from "@/hooks/use-mobile";
import { useNeeds } from "@/hooks/use-needs";
import { keyExists, useT } from "@/i18n/use-t";
import { formatRelative } from "@/lib/format";
import { cn } from "@/lib/utils";

const DAY_SECONDS = 24 * 60 * 60;
const SKELETON_ROWS = 3;
const DASH = "—";

type Translate = (key: string, options?: Record<string, unknown>) => string;

// The facts of the mirror, rolled up over the schemas it holds. The browser does not know which schema
// the scanner pins, and normally there is one; with more, the newest build and the newest good refresh
// are the honest answer to "how current is the mirror", and the first error is the one worth reading.
interface MirrorFacts {
  builtAt?: string;
  refreshedAt?: string;
  errorCode?: string;
}

function later(a: string | undefined, b: string | undefined): string | undefined {
  if (!a) return b;
  if (!b) return a;
  return new Date(a).getTime() >= new Date(b).getTime() ? a : b;
}

// refreshedOf is when the schema was last checked successfully. A check that failed says nothing about
// success, so then the time of the last download is the latest sign of a good refresh.
function refreshedOf(s: VulnDBMirrorSchema): string | undefined {
  return s.lastErrorCode ? s.fetchedAt : (s.lastCheckAt ?? s.fetchedAt);
}

function mirrorFacts(status: VulnDBStatus): MirrorFacts {
  const facts: MirrorFacts = {};
  for (const s of status.schemas ?? []) {
    facts.builtAt = later(facts.builtAt, s.builtAt);
    facts.refreshedAt = later(facts.refreshedAt, refreshedOf(s));
    if (!facts.errorCode && s.lastErrorCode) facts.errorCode = s.lastErrorCode;
  }
  return facts;
}

// errorText maps the server's code to words; a code this build does not know reads as the generic line.
function errorText(t: Translate, code: string): string {
  const key = `vulns.db.errors.${code}`;
  return keyExists(key) ? t(key) : t("vulns.db.errors.unknown");
}

// What a state cell draws: the word, its icon and its tone. The level is the server's; nothing here
// compares an age with a number of days.
interface StateView {
  word: string;
  icon: LucideIcon;
  tone: string;
}

function stateView(
  t: Translate,
  local: boolean,
  level: "none" | "current" | "stale" | "escalated" | undefined,
): StateView | undefined {
  if (local)
    return { word: t("vulns.db.state.agentNeeded"), icon: Unplug, tone: "text-muted-foreground" };
  switch (level) {
    case "current":
      return {
        word: t("vulns.db.state.current"),
        icon: CircleCheck,
        tone: "text-muted-foreground",
      };
    case "stale":
      return {
        word: t("vulns.db.state.outOfDate"),
        icon: History,
        tone: "text-status-warning-text",
      };
    case "escalated":
      return {
        word: t("vulns.db.state.outOfDateLong"),
        icon: History,
        tone: "text-status-offline-text",
      };
    case "none":
      return { word: t("vulns.db.state.none"), icon: CircleDashed, tone: "text-muted-foreground" };
    default:
      return undefined;
  }
}

// ageText is the whole days of the DB's age, "Less than a day" under one, and a dash when the
// environment has none.
function ageText(t: Translate, ageSeconds: number | undefined): string {
  if (ageSeconds === undefined) return DASH;
  const days = Math.floor(ageSeconds / DAY_SECONDS);
  return days < 1 ? t("vulns.db.ageUnderDay") : t("vulns.db.age", { count: days });
}

function StateCell({ view, failed }: { view: StateView | undefined; failed: boolean }) {
  const t = useT();
  if (failed) return <span className="text-muted-foreground">{t("vulns.db.rowFailed")}</span>;
  if (!view) return <Skeleton className="h-4 w-24" />;
  const Icon = view.icon;
  return (
    <span className={cn("inline-flex items-center gap-1.5", view.tone)}>
      <Icon className="size-4 shrink-0" aria-hidden="true" />
      {view.word}
    </span>
  );
}

// One environment's DB, from its own route. A local environment has no agent and so no DB route: it is
// not asked.
function EnvDBRow({ env, mobile }: { env: EnvironmentItem; mobile: boolean }) {
  const t = useT();
  const local = env.kind === "local";
  const db = useEnvVulnDB(env.id, !local);
  const view = stateView(t, local, db.data?.level);
  const age = local ? DASH : ageText(t, db.data?.ageSeconds);
  const updated = local ? undefined : db.data?.builtAt;
  const failed = !local && db.isError;

  if (mobile) {
    return (
      <Item role="listitem" variant="outline" className="flex-col flex-nowrap items-stretch gap-1">
        <span className="font-medium break-words">{env.name}</span>
        <StateCell view={view} failed={failed} />
        <p className="text-sm text-muted-foreground">
          {t("vulns.db.columns.age")}: {age}
        </p>
        <p className="text-sm text-muted-foreground">
          {t("vulns.db.columns.updated")}: <RelativeTime value={updated} />
        </p>
      </Item>
    );
  }
  return (
    <TableRow>
      <TableCell className="font-medium">{env.name}</TableCell>
      <TableCell>{age}</TableCell>
      <TableCell>
        <StateCell view={view} failed={failed} />
      </TableCell>
      <TableCell className="text-muted-foreground">
        <RelativeTime value={updated} />
      </TableCell>
    </TableRow>
  );
}

function EnvDBTable({ environments }: { environments: EnvironmentItem[] }) {
  const t = useT();
  const mobile = useIsMobile();
  if (mobile) {
    return (
      <ItemGroup className="gap-2" aria-label={t("vulns.db.tableLabel")}>
        {environments.map((env) => (
          <EnvDBRow key={env.id} env={env} mobile />
        ))}
      </ItemGroup>
    );
  }
  return (
    <div className="overflow-x-auto rounded-xl ring-1 ring-foreground/10">
      <Table aria-label={t("vulns.db.tableLabel")}>
        <TableHeader>
          <TableRow>
            <TableHead>{t("vulns.db.columns.environment")}</TableHead>
            <TableHead>{t("vulns.db.columns.age")}</TableHead>
            <TableHead>{t("vulns.db.columns.state")}</TableHead>
            <TableHead>{t("vulns.db.columns.updated")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {environments.map((env) => (
            <EnvDBRow key={env.id} env={env} mobile={false} />
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function MirrorBuilt({ at }: { at: string | undefined }) {
  const t = useT();
  const now = useNow();
  const when = at ? formatRelative(at, new Date(now), t) : "";
  return <>{when ? t("vulns.db.built", { when }) : t("vulns.db.neverBuilt")}</>;
}

function MirrorRefreshed({ at }: { at: string | undefined }) {
  const t = useT();
  const now = useNow();
  const when = at ? formatRelative(at, new Date(now), t) : "";
  return <>{when ? t("vulns.db.refreshed", { when }) : t("vulns.db.neverRefreshed")}</>;
}

function RefreshButton({ refreshing }: { refreshing: boolean }) {
  const t = useT();
  const needs = useNeeds("settings.write");
  const refresh = useRefreshVulnDB();
  const busy = refreshing || refresh.isPending;
  const reason = needs.allowed ? undefined : (needs.reason ?? t("needs.instance"));
  return (
    <NeedsTooltip reason={reason}>
      <Button
        type="button"
        variant="outline"
        size="sm"
        className="w-fit max-md:h-11"
        aria-busy={busy || undefined}
        disabled={busy && needs.allowed}
        onClick={() => refresh.mutate()}
      >
        {busy ? <Spinner aria-hidden="true" role="presentation" /> : null}
        {busy ? t("vulns.db.refreshing") : t("vulns.db.refresh")}
      </Button>
    </NeedsTooltip>
  );
}

// VulnDBCard is the "Vulnerability database" card of Settings > Vulnerabilities (D-11 card 2): the
// mirror's build time, last refresh and last error, "Refresh now", and how old the database is in each
// environment the person can read. The words for each environment follow the server's staleness level
// (research G8); the browser holds no day thresholds.
export function VulnDBCard() {
  const t = useT();
  const { data: me } = useMe();
  const status = useVulnDBStatus();
  const environments = useQuery(environmentsQuery);
  const readable = (environments.data?.items ?? []).filter((env) =>
    hasPermission(me, "environments.read", env.id),
  );
  const facts = status.data ? mirrorFacts(status.data) : undefined;

  return (
    <SettingsCard title={t("vulns.db.title")}>
      <p className="text-sm text-muted-foreground">{t("vulns.db.description")}</p>

      {status.isError ? (
        <p role="alert" className="text-sm text-status-offline-text">
          {t("vulns.db.statusFailed")}
        </p>
      ) : !facts ? (
        <div className="flex flex-col gap-2" aria-busy="true">
          <Skeleton className="h-4 w-48" />
          <Skeleton className="h-4 w-56" />
          <Skeleton className="h-4 w-40" />
        </div>
      ) : (
        <dl className="grid min-w-0 gap-2 text-sm md:grid-cols-2">
          <div>
            <dt className="sr-only">{t("vulns.db.builtLabel")}</dt>
            <dd>
              <MirrorBuilt at={facts.builtAt} />
            </dd>
          </div>
          <div>
            <dt className="sr-only">{t("vulns.db.refreshedLabel")}</dt>
            <dd>
              <MirrorRefreshed at={facts.refreshedAt} />
            </dd>
          </div>
          <div className="min-w-0 md:col-span-2">
            <dt className="text-xs text-muted-foreground">{t("vulns.db.lastError")}</dt>
            <dd className="break-words">
              {facts.errorCode ? errorText(t, facts.errorCode) : t("vulns.db.noError")}
            </dd>
          </div>
        </dl>
      )}

      <RefreshButton refreshing={status.data?.refreshing === true} />

      {environments.isPending ? (
        <div className="flex flex-col gap-2" aria-busy="true">
          {Array.from({ length: SKELETON_ROWS }, (_, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: a fixed count of identical placeholders
            <Skeleton key={i} className="h-9 w-full" />
          ))}
        </div>
      ) : readable.length === 0 ? (
        <p className="text-sm text-muted-foreground">{t("vulns.db.empty")}</p>
      ) : (
        <EnvDBTable environments={readable} />
      )}
    </SettingsCard>
  );
}
