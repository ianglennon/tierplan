// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useNavigate } from "@tanstack/react-router";

import { UpdateActionError } from "@/api/agents";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";
import { toastError, toastErrorWithAction } from "@/lib/toast";

// The problem type of an update by hand of an agent that the update of TierPlan has not reached yet (D-07).
export const UPDATE_WAITS = "agent_update_waits";

// The problem types a refused update request answers with (409), each with a
// sentence of its own under envsettings.updateErrors. Anything else is general.
const KNOWN = new Set([
  "agent_offline",
  "no_manager_connected",
  "self_update_disabled",
  "agent_up_to_date",
  "update_in_progress",
  UPDATE_WAITS,
]);

// updateProblemKey is the i18n key of what to tell the person about a failed
// update request, from the problem type the server gave. mayFollow says whether
// the person may open the progress page of an update of TierPlan: who may not is
// told whom to ask.
export function updateProblemKey(type: string | undefined, mayFollow: boolean): string {
  if (type === UPDATE_WAITS && !mayFollow) return `envsettings.updateErrors.${type}_ask`;
  return type && KNOWN.has(type)
    ? `envsettings.updateErrors.${type}`
    : "envsettings.updateErrors.failed";
}

// useRefusedUpdate tells of an update of agents that was not started, in a toast.
// A refusal that waits for the update of TierPlan leads an instance admin to its
// progress page. waits says that this was the refusal, and mayFollow whether the
// person is given the way there; nobody else gets it, whatever the answer says.
export function useRefusedUpdate() {
  const t = useT();
  const navigate = useNavigate();
  const mayFollow = usePermission("self_update.manage");
  const tell = (error: unknown): { waits: boolean } => {
    const type = error instanceof UpdateActionError ? error.type : undefined;
    const waits = type === UPDATE_WAITS;
    const message = t(updateProblemKey(type, mayFollow));
    if (waits && mayFollow) {
      toastErrorWithAction(message, t("envsettings.updateErrors.viewProgress"), () => {
        void navigate({ to: "/settings/about/update-progress", hash: "update-progress" });
      });
    } else {
      toastError(message);
    }
    return { waits };
  };
  return { tell, mayFollow };
}
