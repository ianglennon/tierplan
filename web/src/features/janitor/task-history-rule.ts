// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Which exited task containers stay on a swarm (CLEAN-04, D-24, D-25). Two numbers decide it:
// Docker's task history limit L, which counts the current task of each slot (each node for a global
// service), and the janitor's keep count N, which counts exited containers only. So Docker keeps
// max(L, 1) - 1 old containers, and what stays is the smaller of that and N. With L = -1 Docker
// trims nothing and only N applies.

const KEY = "janitorNodes.taskHistory.rule";

// The saved policy values the rule uses, never what is typed and not yet saved.
export interface SavedRulePolicy {
  enabled: boolean;
  keepN: number;
  graceHours: number;
  nodesWithOwnSettings: number;
}

export interface TaskHistoryRuleInput {
  // The limit as a manager reports it; absent when it is not known.
  limit?: number;
  // Absent when the policy is not known.
  policy?: SavedRulePolicy;
}

// A sentence of the block: its i18n key and what goes into it.
export interface RuleSentence {
  key: string;
  values?: Record<string, number>;
}

export interface TaskHistoryExplanation {
  lead: RuleSentence;
  explanation: RuleSentence;
  // Set when the keep count is more than Docker keeps, and so is never reached.
  larger?: RuleSentence;
  // What changes the answer. The grace period is among them only where it can.
  exceptions: RuleSentence[];
}

function sentence(name: string, values?: Record<string, number>): RuleSentence {
  return values ? { key: `${KEY}.${name}`, values } : { key: `${KEY}.${name}` };
}

// "Within the grace period, more can be present" holds only when it is the janitor that brings the
// number down: it is on, and it keeps fewer than Docker does. Where Docker's limit binds (a limit of
// 0 or 1, a keep count at or above what Docker keeps, the janitor off) a container goes with its
// record whatever the grace period is, and the sentence would contradict the lead above it (D-25).
function graceApplies(limit: number, { enabled, keepN }: SavedRulePolicy): boolean {
  return enabled && (limit < 0 || keepN < Math.max(limit, 1) - 1);
}

// What changes the answer, in the order grace, restarts, nodes, keep, removed service.
function exceptionsOf(grace: RuleSentence | undefined, ownNodes = 0): RuleSentence[] {
  return [
    ...(grace ? [grace] : []),
    sentence("exceptions.restarts"),
    ownNodes > 0
      ? sentence("exceptions.nodesSet", { count: ownNodes })
      : sentence("exceptions.nodes"),
    sentence("exceptions.keep"),
    sentence("exceptions.removedService"),
  ];
}

type Sentences = Omit<TaskHistoryExplanation, "exceptions">;

function janitorOff(limit: number, keep: number): Sentences {
  const lead = sentence("off.lead");
  if (limit < 0) return { lead, explanation: sentence("off.keepsAll", { keep }) };
  const old = Math.max(limit, 1) - 1;
  if (old === 0) return { lead, explanation: sentence("off.limitNone", { limit }) };
  return { lead, explanation: sentence("off.explanation", { count: old, keep }) };
}

function janitorOn(limit: number, keep: number): Sentences {
  if (limit < 0) {
    return keep === 0
      ? { lead: sentence("noneKept.lead"), explanation: sentence("keepsAll.explanationNone") }
      : {
          lead: sentence("keepsAll.lead", { count: keep }),
          explanation: sentence("keepsAll.explanation"),
        };
  }
  const old = Math.max(limit, 1) - 1;
  const larger = keep > old ? sentence("larger", { keep, raised: keep + 1 }) : undefined;
  if (old === 0) {
    return {
      lead: sentence("limitNone.lead"),
      explanation: sentence("limitNone.explanation", { limit }),
      larger,
    };
  }
  if (keep === 0) {
    return { lead: sentence("noneKept.lead"), explanation: sentence("noneKept.explanation") };
  }
  return {
    lead: sentence("numbers.lead", { count: Math.min(old, keep) }),
    explanation: sentence("numbers.explanation", { limit, old, keep }),
    larger,
  };
}

// explainTaskHistory gives the sentences of the block on the Janitor page. Without the limit or the
// policy it explains the rule and names no number.
export function explainTaskHistory({
  limit,
  policy,
}: TaskHistoryRuleInput): TaskHistoryExplanation {
  if (limit === undefined || !policy) {
    return {
      lead: sentence("noNumbers.lead"),
      explanation: sentence("noNumbers.explanation"),
      exceptions: exceptionsOf(sentence("exceptions.graceNoNumbers")),
    };
  }
  const sentences = policy.enabled
    ? janitorOn(limit, policy.keepN)
    : janitorOff(limit, policy.keepN);
  const grace = graceApplies(limit, policy)
    ? sentence("exceptions.grace", { hours: policy.graceHours })
    : undefined;
  return { ...sentences, exceptions: exceptionsOf(grace, policy.nodesWithOwnSettings) };
}
