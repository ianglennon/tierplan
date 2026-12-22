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
  exceptions: RuleSentence[];
}

function sentence(name: string, values?: Record<string, number>): RuleSentence {
  return values ? { key: `${KEY}.${name}`, values } : { key: `${KEY}.${name}` };
}

// The five things that change the answer, in the order grace, restarts, nodes, keep, removed
// service.
function exceptionsOf(graceHours?: number, ownNodes = 0): RuleSentence[] {
  return [
    graceHours === undefined
      ? sentence("exceptions.graceNoNumbers")
      : sentence("exceptions.grace", { hours: graceHours }),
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
      exceptions: exceptionsOf(),
    };
  }
  const sentences = policy.enabled
    ? janitorOn(limit, policy.keepN)
    : janitorOff(limit, policy.keepN);
  return {
    ...sentences,
    exceptions: exceptionsOf(policy.graceHours, policy.nodesWithOwnSettings),
  };
}
