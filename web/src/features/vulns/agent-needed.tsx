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
