// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useMutation, useQueryClient } from "@tanstack/react-query";

import { api } from "@/api/client";
import { isNoAnswer, isProblemBody, readProblem } from "@/api/problem";
import { type ContainerFilters, ContainersLoadError, listKey } from "@/api/resources";
import type { components } from "@/api/schema";

export type ContainerActionResult = components["schemas"]["ContainerActionResult"];
export type ContainerActionRequest = components["schemas"]["ContainerActionRequest"];
export type ContainerRemoveRequest = components["schemas"]["ContainerRemoveRequest"];
export type ContainerActionTarget = components["schemas"]["ContainerActionTarget"];
export type ContainerAction = ContainerActionRequest["action"];
export type ContainerActionCode = NonNullable<ContainerActionResult["code"]>;

// How long after an answer the lists are read once more, in case the Docker
// event that confirms the change is late (UI-SPEC pending state, D-13).
export const SETTLE_RECHECK_MS = 2000;

// ActionRequestError is a request that got no per-container answer at all: the
// server refused it as a whole (permission lost, a bad body, a server fault) or
// could not be reached. A container that failed is not this; it is a result.
export class ActionRequestError extends Error {
  readonly status: number;
  // The problem type the server named (confirmation_required, forbidden,
  // agent_policy_denied ...), when it answered with one.
  readonly type?: string;
  // Nothing is known of what the request did (isNoAnswer). answered says that the body was one
  // of TierPlan's problems.
  readonly lost: boolean;
  constructor(status: number, type?: string, answered = type !== undefined) {
    super(`POST containers/actions failed (${status})`);
    this.name = "ActionRequestError";
    this.status = status;
    this.type = type;
    this.lost = isNoAnswer(status, answered);
  }
}

// ContainerActionAnswer is one target's answer. refused and unsent are the client's own.
// refused: the target's request came back with no result for it, and this says what it came to.
// unsent: the target's request never went out.
export type ContainerActionAnswer = ContainerActionResult & {
  refused?: ActionRequestError;
  unsent?: true;
};

// The most targets one request takes (the server refuses more with 422).
export const BULK_CHUNK = 25;

// BulkAnswer is what one request answers: the results in the order asked, and
// the bulk ID the server recorded in the audit rows.
export interface BulkAnswer {
  bulkId?: string;
  results: ContainerActionResult[];
}

// The body of a request apart from its targets and its bulk ID, which runBulk
// sets for each chunk.
export type BulkBody =
  | ({ kind: "action" } & Omit<ContainerActionRequest, "targets" | "bulkId">)
  | ({ kind: "remove" } & Omit<ContainerRemoveRequest, "targets" | "bulkId">);

async function post(
  envId: string,
  body: BulkBody,
  targets: ContainerActionTarget[],
  bulkId: string | undefined,
): Promise<BulkAnswer> {
  try {
    const { kind, ...rest } = body;
    const res =
      kind === "remove"
        ? await api.POST("/api/env/{envId}/containers/remove", {
            params: { path: { envId } },
            body: { ...(rest as Omit<ContainerRemoveRequest, "targets">), targets, bulkId },
          })
        : await api.POST("/api/env/{envId}/containers/actions", {
            params: { path: { envId } },
            body: { ...(rest as Omit<ContainerActionRequest, "targets">), targets, bulkId },
          });
    if (!res.data) {
      const problem = readProblem(res.error, res.response);
      throw new ActionRequestError(problem.status, problem.type, isProblemBody(res.error));
    }
    return { bulkId: res.data.bulkId, results: res.data.results ?? [] };
  } catch (e) {
    // A network failure has no status.
    throw e instanceof ActionRequestError ? e : new ActionRequestError(0);
  }
}

// readContainersPage reads one page of the filtered list, from the offset on. Select all
// stopped reads every page with it (D-12), so it is not cached: what is selected is what the
// server says now.
export async function readContainersPage(envId: string, filters: ContainerFilters, offset: number) {
  const { node, q, status, updates } = filters;
  const { data, error, response } = await api.GET("/api/env/{envId}/containers", {
    params: {
      path: { envId },
      // A filter that is not set is left out of the query.
      query: {
        node: node || undefined,
        q: q || undefined,
        status: status || undefined,
        updates,
        offset,
      },
    },
  });
  if (!data) {
    const problem = readProblem(error, response);
    throw new ContainersLoadError(problem.status, problem.type);
  }
  return data;
}

// postContainerAction asks for one action on up to 25 containers and returns
// one result per target, in the order asked. It never retries: a write whose
// answer was lost may have happened (P2 D-42).
export async function postContainerAction(
  envId: string,
  body: ContainerActionRequest,
): Promise<ContainerActionResult[]> {
  const { targets, bulkId, ...rest } = body;
  const answer = await post(envId, { kind: "action", ...rest }, targets ?? [], bulkId);
  return answer.results;
}

// The results of a bulk, one per target in the order asked. bulkId is the ID the
// server grouped the audit rows of the operation under (D-14), when it made one:
// a single target with none sent has no bulk. lost says the first request got no answer, after
// which nothing more was sent.
export type BulkResults = ContainerActionAnswer[] & { bulkId?: string; lost?: true };

// runBulk runs one action (or a remove) on any number of containers. The server
// takes 25 at a time, so a longer list goes out in chunks one after the other
// (the node and overall limits are the server's), and every chunk after the
// first carries the bulk ID the first one was answered with, so all the audit
// rows of one operation share it (D-14). A bulk ID given goes on every chunk,
// the first included: it is what makes a remove of one container a bulk, which
// the server holds to the bulk rules (D-22). The results are merged in the order
// asked. If the first chunk is refused as a whole, that is thrown; if a later
// one is, its targets are answered as failed, with what the request came to, and
// the earlier chunks stand. One exception: a bulk remove (with a bulk ID of the
// caller's own) whose first chunk gets no answer is not thrown. Its targets are
// answered with that, the rest as unsent, and nothing more goes out.
//
// onProgress is told, after each request, how many targets are answered so far.
//
// force is one flag for a whole request. forced says, target by target, which of them
// a forced bulk remove means: the others go in requests of their own without it, so a
// container that has started since the list was read is refused and not stopped (D-19).
export function runBulk(
  envId: string,
  body: BulkBody,
  targets: ContainerActionTarget[],
  bulkId?: string,
  forced?: readonly boolean[],
  onProgress?: (done: number) => void,
): Promise<BulkResults> {
  return runChunks(envId, body, targets, bulkId, forced, onProgress);
}

// chunksOf splits the targets into requests, each as the positions of its targets.
function chunksOf(
  body: BulkBody,
  count: number,
  forced: readonly boolean[] | undefined,
): { body: BulkBody; at: number[] }[] {
  const all = Array.from({ length: count }, (_, i) => i);
  const groups =
    body.kind === "remove" && body.force && forced
      ? [
          { body: { ...body, force: false }, at: all.filter((i) => !forced[i]) },
          { body, at: all.filter((i) => forced[i]) },
        ]
      : [{ body, at: all }];
  return groups.flatMap((g) =>
    Array.from({ length: Math.ceil(g.at.length / BULK_CHUNK) }, (_, n) => ({
      body: g.body,
      at: g.at.slice(n * BULK_CHUNK, (n + 1) * BULK_CHUNK),
    })),
  );
}

async function runChunks(
  envId: string,
  body: BulkBody,
  targets: ContainerActionTarget[],
  own: string | undefined,
  forced: readonly boolean[] | undefined,
  onProgress: ((done: number) => void) | undefined,
): Promise<BulkResults> {
  const results: BulkResults = [];
  let bulkId = own;
  let first = true;
  let done = 0;
  const chunks = chunksOf(body, targets.length, forced);
  const unanswered = (i: number, mark: Partial<ContainerActionAnswer>): ContainerActionAnswer => {
    const t = targets[i] as ContainerActionTarget;
    return {
      nodeId: t.nodeId,
      id: t.id,
      name: t.id,
      result: "failed",
      code: "action_failed",
      ...mark,
    };
  };
  for (const [c, chunk] of chunks.entries()) {
    const asked = chunk.at.map((i) => targets[i] as ContainerActionTarget);
    try {
      const answer = await post(envId, chunk.body, asked, bulkId);
      bulkId ??= answer.bulkId;
      chunk.at.forEach((i, n) => {
        const r = answer.results[n];
        if (r) results[i] = r;
      });
    } catch (e) {
      // post throws nothing else.
      const refused = e as ActionRequestError;
      const lost = first && refused.lost && body.kind === "remove" && own !== undefined;
      if (first && !lost) throw e;
      for (const i of chunk.at) results[i] = unanswered(i, { refused });
      if (lost) {
        for (const later of chunks.slice(c + 1)) {
          for (const i of later.at) results[i] = unanswered(i, { unsent: true });
        }
        results.lost = true;
        break;
      }
    }
    first = false;
    done += chunk.at.length;
    onProgress?.(done);
  }
  if (bulkId !== undefined) results.bulkId = bulkId;
  return results;
}

// The refresh that follows every write: the lists and the summary are read
// again at once, and once more SETTLE_RECHECK_MS later in case the Docker event
// that confirms the change is late.
function refreshAfter(queryClient: ReturnType<typeof useQueryClient>, envId: string) {
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: listKey(envId, "containers") });
    void queryClient.invalidateQueries({ queryKey: ["env", envId, "summary"] });
  };
  refresh();
  setTimeout(refresh, SETTLE_RECHECK_MS);
}

export interface BulkVariables {
  body: BulkBody;
  targets: ContainerActionTarget[];
  // The caller's own ID for the operation, for a bulk of any size.
  bulkId?: string;
  // Which targets a forced bulk remove forces; see runBulk.
  forced?: readonly boolean[];
  // Told after each request how many targets are answered.
  onProgress?: (done: number) => void;
}

// useBulkAction is the mutation behind the dialogs and the bulk bar. It does not
// retry, and refreshes the lists whatever the answer.
export function useBulkAction(envId: string) {
  const queryClient = useQueryClient();
  return useMutation<BulkResults, ActionRequestError, BulkVariables>({
    mutationFn: ({ body, targets, bulkId, forced, onProgress }) =>
      runBulk(envId, body, targets, bulkId, forced, onProgress),
    retry: false,
    onSettled: () => refreshAfter(queryClient, envId),
  });
}

// useContainerAction is the mutation behind the row menu's immediate actions.
// It does not retry. Whatever the answer, the containers list and the summary
// are read again at once, and once more SETTLE_RECHECK_MS later.
export function useContainerAction(envId: string) {
  const queryClient = useQueryClient();
  return useMutation<ContainerActionResult[], ActionRequestError, ContainerActionRequest>({
    mutationFn: (body) => postContainerAction(envId, body),
    retry: false,
    onSettled: () => refreshAfter(queryClient, envId),
  });
}
