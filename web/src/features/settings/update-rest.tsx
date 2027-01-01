// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { ChevronDown, ChevronRight, TriangleAlert } from "lucide-react";
import { type ReactNode, useState } from "react";

import { type RolloutPlan, rolloutPlanQuery } from "@/api/rollout";
import { CopyableCode } from "@/components/copyable-code";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { manualKey, skippedKey } from "@/features/rollout/words";
import { useT } from "@/i18n/use-t";

// What an update covers beside TierPlan itself, told before the click (FLEET-01, FLEET-02; D-08, D-10, D-19; the UI
// spec's "What else gets updated"). The dialog owns the read, so that what it offers and what is listed here never
// disagree.

const KEY = "settings.about.update.dialog.rest";
const READINESS = "settings.about.readiness";

// With more environment items than this in the two steps together, the steps are closed behind a button.
const OPEN_UP_TO = 6;

// The list of one release on offer. turn counts how often another one was offered while the dialog was open, and each
// has a read of its own: what was read for an earlier one is never shown, and nothing else reads the hosts again.
export function useRestPlan(turn: number) {
  return useQuery({ ...rolloutPlanQuery, queryKey: [...rolloutPlanQuery.queryKey, String(turn)] });
}

type Environment = RolloutPlan["environments"][number];

interface Line {
  key: string;
  name: string;
  words: string;
  more?: ReactNode;
}

function Items({ lines }: { lines: Line[] }) {
  return (
    <ul className="flex min-w-0 flex-col gap-2">
      {lines.map((line) => (
        <li key={line.key} className="flex min-w-0 flex-col gap-1">
          <p className="wrap-anywhere">{line.name}</p>
          <p className="text-muted-foreground wrap-anywhere">{line.words}</p>
          {line.more}
        </li>
      ))}
    </ul>
  );
}

function Section({ heading, children }: { heading: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <h4 className="font-semibold">{heading}</h4>
      {children}
    </div>
  );
}

// Keys for entries that carry no ID. Two hosts of a swarm can have one name.
function keyed<T>(entries: T[], name: (entry: T) => string): [string, T][] {
  const seen = new Map<string, number>();
  return entries.map((entry) => {
    const base = name(entry);
    const before = seen.get(base) ?? 0;
    seen.set(base, before + 1);
    return [`${base}\n${before}`, entry];
  });
}

// The order in which the server updates agents. environments has that of the proxies, where TierPlan's own goes last.
function byName(a: Environment, b: Environment): number {
  const [x, y] = [a.name.toLowerCase(), b.name.toLowerCase()];
  if (x !== y) return x < y ? -1 : 1;
  return a.id < b.id ? -1 : 1;
}

function Listed({ plan }: { plan: RolloutPlan }) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const { environments, skipped, manual } = plan;
  if (environments.length === 0 && skipped.length === 0 && manual.length === 0) {
    return <p>{t(`${KEY}.nothing`)}</p>;
  }
  const proxies = environments.filter((e) => e.proxyNodes > 0 || e.vip);
  const agents = environments.filter((e) => e.agentNodes > 0).sort(byName);

  const proxyWords = (e: Environment) =>
    e.proxyNodes > 0
      ? t(`${KEY}.${e.vip ? "proxyAndVip" : "proxy"}`, { count: e.proxyNodes })
      : t(`${KEY}.vip`);
  const proxyMore = (e: Environment) => (
    <>
      {e.vipSingleNode ? (
        <p className="flex gap-2 text-muted-foreground">
          <TriangleAlert
            aria-hidden="true"
            className="mt-0.5 size-4 shrink-0 text-status-warning-text"
          />
          <span className="min-w-0 wrap-anywhere">{t(`${KEY}.vipSingleNode`)}</span>
        </p>
      ) : null}
      {e.servesTierplan ? (
        <p className="text-muted-foreground">{t(`${KEY}.servesTierplan`)}</p>
      ) : null}
    </>
  );
  const step = (heading: string, list: Environment[], line: (e: Environment) => Line) => (
    <Section heading={heading}>
      {list.length === 0 ? (
        <p className="text-muted-foreground">{t(`${KEY}.nothingHere`)}</p>
      ) : (
        <Items lines={list.map(line)} />
      )}
    </Section>
  );
  const steps = (
    <>
      {step(t(`${KEY}.proxiesHeading`), proxies, (e) => ({
        key: e.id,
        name: e.name,
        words: proxyWords(e),
        more: proxyMore(e),
      }))}
      {step(t(`${KEY}.agentsHeading`), agents, (e) => ({
        key: e.id,
        name: e.name,
        words: t(`${KEY}.agents`, { count: e.agentNodes }),
      }))}
    </>
  );

  const nameOf = (environment: string, node: string | undefined) =>
    node ? t(`${KEY}.nodeName`, { environment, node }) : environment;

  return (
    <>
      <p>{t(`${KEY}.intro`)}</p>
      {proxies.length + agents.length > OPEN_UP_TO ? (
        <Collapsible open={open} onOpenChange={setOpen} className="flex min-w-0 flex-col gap-2">
          <p>{t(`${KEY}.proxiesIn`, { count: proxies.length })}</p>
          <p>{t(`${KEY}.agentsIn`, { count: agents.length })}</p>
          <CollapsibleTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              className="h-auto min-h-11 max-w-full shrink justify-start gap-2 self-start whitespace-normal md:min-h-8"
            >
              {open ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
              {t(`${KEY}.${open ? "hide" : "show"}`)}
            </Button>
          </CollapsibleTrigger>
          <CollapsibleContent className="flex min-w-0 flex-col gap-3">{steps}</CollapsibleContent>
        </Collapsible>
      ) : (
        steps
      )}
      {skipped.length > 0 ? (
        <Section heading={t(`${KEY}.skippedHeading`)}>
          <Items
            lines={keyed(skipped, (e) => `${e.environment}\n${e.node ?? ""}\n${e.reason}`).map(
              ([key, e]) => ({
                key,
                name: nameOf(e.environment, e.node),
                words: t(skippedKey(e.reason, false)),
              }),
            )}
          />
        </Section>
      ) : null}
      {manual.length > 0 ? (
        <Section heading={t(`${KEY}.manualHeading`)}>
          <p className="text-muted-foreground">{t(`${KEY}.manualIntro`)}</p>
          <Items
            lines={keyed(manual, (e) => `${e.environment}\n${e.node}\n${e.reason}`).map(
              ([key, e]) => ({
                key,
                name: nameOf(e.environment, e.node),
                words: t(manualKey(e.reason)),
                more: e.command ? (
                  <div className="min-w-0">
                    <CopyableCode
                      code={e.command}
                      label={t(`${KEY}.${e.node ? "command" : "commandAll"}`, {
                        node: e.node,
                        environment: e.environment,
                      })}
                    />
                  </div>
                ) : null,
              }),
            )}
          />
        </Section>
      ) : null}
      <p className="text-muted-foreground">{t(`${KEY}.asOfNow`)}</p>
    </>
  );
}

export function WhatElseGetsUpdated({
  plan,
  failed,
  reading,
  onAgain,
}: {
  // Undefined while there is none.
  plan: RolloutPlan | undefined;
  failed: boolean;
  // A read that Check again asked for is out.
  reading: boolean;
  // Reads the list and the readiness again.
  onAgain: () => void;
}) {
  const t = useT();
  let body: ReactNode;
  if (failed) {
    body = (
      <>
        <Alert variant="destructive">
          <AlertDescription>{t(`${KEY}.failed`)}</AlertDescription>
        </Alert>
        <Button
          type="button"
          variant="outline"
          className="h-11 self-start md:h-8"
          aria-disabled={reading || undefined}
          onClick={onAgain}
        >
          {reading ? <Spinner aria-hidden="true" /> : null}
          {t(reading ? `${READINESS}.checking` : `${READINESS}.again`)}
        </Button>
      </>
    );
  } else if (!plan) {
    body = (
      <div aria-busy="true" className="flex flex-col gap-2">
        <p className="text-muted-foreground">{t(`${KEY}.loading`)}</p>
        {[0, 1, 2].map((n) => (
          <Skeleton key={n} className="h-5 w-full" />
        ))}
      </div>
    );
  } else {
    body = <Listed plan={plan} />;
  }
  return (
    <div data-slot="update-rest" className="flex min-w-0 flex-col gap-3">
      <h3 className="font-semibold">{t(`${KEY}.heading`)}</h3>
      {body}
    </div>
  );
}
