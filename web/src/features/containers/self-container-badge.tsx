// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Lock } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import type { OwnKind } from "@/features/containers/eligibility";
import { useT } from "@/i18n/use-t";

interface SelfContainerBadgeProps {
  // server for the container TierPlan runs in, agent for an agent's container, and
  // agent-service for the swarm service whose tasks are the agents, ingress for what the
  // ingress proxy is made of (its service, network, volumes, secret and tasks), and ingress_vip
  // for a task of the virtual IP service, which reads the same as the proxy's (U-03), scanner
  // for the vulnerability scanner container or volume TierPlan's agent runs on a host (D-20), and
  // update_helper for the container that carries out an update of TierPlan itself (D-23).
  kind: OwnKind | "agent-service";
}

// SelfContainerBadge marks a container TierPlan itself depends on: a neutral
// outline badge with a lock, "TierPlan (this instance)" or "TierPlan agent".
// Acting on one asks for more care (D-11), and the lock says so before anyone
// opens the menu. It is never coloured.
export function SelfContainerBadge({ kind }: SelfContainerBadgeProps) {
  const t = useT();
  return (
    <Badge variant="outline" className="shrink-0">
      <Lock aria-hidden="true" data-icon="inline-start" />
      {kind === "agent-service"
        ? t("services.list.self.agentService")
        : t(`containers.list.self.${kind}`)}
    </Badge>
  );
}
