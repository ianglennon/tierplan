// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { Unplug } from "lucide-react";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { hasAnyEnvironmentPermission, hasPermission, useMe } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The notices that say an environment cannot be scanned until it has an agent (SCAN-06, D-10, UI-
// SPEC S3). The wording is the server's word made readable: the environment is reached through
// TierPlan's own Docker socket, so the scanner has no agent beside it. It never says the host has
// no agent anywhere (RESEARCH Pitfall 9), and the browser never decides an environment is local:
// every caller passes what the server said (kind === "local", or the agentNeeded list).

// How many environments the page notice names before it says "and N more".
export const NAMED_ENVIRONMENTS = 5;

const LINK_CLASS =
  "rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none max-md:inline-flex max-md:min-h-11 max-md:items-center";

// AddAgentButton opens the Add environment dialog (research G5). It is drawn only for someone who
// may configure the environment (or any environment when none is named) and who may create one,
// because the dialog it opens needs environments.create and the button never leads to a page that
// refuses it. The permission only decides what to show; the server checks every step.
export function AddAgentButton({ envId }: { envId?: string }) {
  const t = useT();
  const { data: me } = useMe();
  const canConfigure =
    envId === undefined
      ? hasAnyEnvironmentPermission(me, "environments.configure")
      : hasPermission(me, "environments.configure", envId);
  if (!canConfigure || !hasPermission(me, "environments.create")) return null;
  return (
    <Button asChild variant="outline" size="sm" className="w-fit max-md:h-11">
      <Link to="/environments" search={{ add: 1 }}>
        {t("vulns.agent.add")}
      </Link>
    </Button>
  );
}

// AgentNeededAlert sits under the header of a local environment's dashboard.
export function AgentNeededAlert({ envId }: { envId: string }) {
  const t = useT();
  return (
    <Alert>
      <Unplug aria-hidden="true" />
      <AlertTitle>{t("vulns.agent.dashboardTitle")}</AlertTitle>
      <AlertDescription className="flex flex-col gap-2">
        <span>{t("vulns.agent.dashboardBody")}</span>
        <AddAgentButton envId={envId} />
      </AlertDescription>
    </Alert>
  );
}

// AgentNeededStrip is the one line above a local environment's image list, so an empty badge
// column is explained.
export function AgentNeededStrip({ envId }: { envId: string }) {
  const t = useT();
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm text-muted-foreground">
      <Unplug className="size-4 shrink-0" aria-hidden="true" />
      <span>{t("vulns.agent.strip")}</span>
      <AddAgentButton envId={envId} />
    </div>
  );
}

export interface AgentNeededEnvironment {
  envId: string;
  envName: string;
}

// AgentNeededNotice is the Vulnerabilities page's notice: it names the environments the server
// listed as needing an agent, as links to their pages, the first five and then "and N more".
export function AgentNeededNotice({ environments }: { environments: AgentNeededEnvironment[] }) {
  const t = useT();
  if (environments.length === 0) return null;
  const named = environments.slice(0, NAMED_ENVIRONMENTS);
  const more = environments.length - named.length;
  return (
    <Alert>
      <Unplug aria-hidden="true" />
      <AlertTitle>{t("vulns.agent.pageTitle", { count: environments.length })}</AlertTitle>
      <AlertDescription className="flex flex-col gap-2">
        <span className="wrap-anywhere">
          {named.map((e, i) => (
            <span key={e.envId}>
              {i > 0 ? ", " : null}
              <Link
                to="/env/$envId"
                params={{ envId: e.envId }}
                className={`font-mono ${LINK_CLASS}`}
              >
                {e.envName}
              </Link>
            </span>
          ))}
          {more > 0 ? <span> {t("vulns.agent.andMore", { n: more })}</span> : null}
        </span>
        <span>{t("vulns.agent.pageBody")}</span>
        <AddAgentButton />
      </AlertDescription>
    </Alert>
  );
}

// AgentNeededSentence is what the environment's settings card shows in place of the switches. It
// carries no control: there is nothing to set until an agent is added.
export function AgentNeededSentence() {
  const t = useT();
  return <p className="text-sm text-muted-foreground">{t("vulns.agent.settingsSentence")}</p>;
}
