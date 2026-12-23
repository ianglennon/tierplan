// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { type QueryClient, queryOptions, useMutation, useQueryClient } from "@tanstack/react-query";

import { api } from "@/api/client";
import { DETAIL_REFETCH_MS, detailRetry } from "@/api/container-detail";
import { BULK_CHUNK } from "@/api/containers";
import { isNoAnswer, isProblemBody, type ProblemField, readProblem } from "@/api/problem";
import { listKey } from "@/api/resources";
import type { components } from "@/api/schema";

export type ImageDetail = components["schemas"]["ImageDetailBody"];
export type ImageName = components["schemas"]["ImageNameBody"];
export type ImageNode = components["schemas"]["ImageNodeBody"];

// ImageLoadError is a detail read the server refused or could not answer. The status and
// the problem type tell an image no reporting node has any more (404 image_not_found) from
// every other failure.
export class ImageLoadError extends Error {
  readonly status: number;
  readonly type?: string;
  constructor(status: number, type?: string) {
    super(`GET image failed (${status})`);
    this.name = "ImageLoadError";
    this.status = status;
    this.type = type;
  }
}

// isImageGone says whether the error is the server answering that no node has the image:
// it was removed, or its tag moved to another image.
export function isImageGone(error: unknown): boolean {
  return (
    error instanceof ImageLoadError && error.status === 404 && error.type === "image_not_found"
  );
}

// The key of one image's detail. It extends the images list key, so the events feed and
// every write, which refresh that key, refresh an open detail page too.
export function imageDetailKey(envId: string, imageId: string, node: string | undefined) {
  return [...listKey(envId, "images"), "detail", node ?? "", imageId] as const;
}

// One image, with the nodes that have it. node limits the read to one node by its ID.
export function imageQuery(envId: string, imageId: string, node?: string) {
  return queryOptions({
    queryKey: imageDetailKey(envId, imageId, node),
    queryFn: async () => {
      const res = await api.GET("/api/env/{envId}/images/{imageId}", {
        params: { path: { envId, imageId }, query: node ? { node } : undefined },
      });
      if (!res.data) {
        const problem = readProblem(res.error, res.response);
        throw new ImageLoadError(problem.status, problem.type);
      }
      return res.data;
    },
    // An image that does not exist will not exist on a second try.
    retry: (count, error) => !isImageGone(error) && count < detailRetry.attempts,
    refetchInterval: DETAIL_REFETCH_MS,
  });
}

export type ImageInspect = components["schemas"]["ImageInspectBody"];

// The raw inspect document of one image, under the key of its detail, so the events feed and
// every write refresh an open Inspect tab with the page. The server has already replaced the
// values of the image's configuration environment unless the caller may reveal secrets.
export function imageInspectQuery(envId: string, imageId: string, node?: string) {
  return queryOptions({
    queryKey: [...imageDetailKey(envId, imageId, node), "inspect"] as const,
    queryFn: async () => {
      const res = await api.GET("/api/env/{envId}/images/{imageId}/inspect", {
        params: { path: { envId, imageId }, query: node ? { node } : undefined },
      });
      if (!res.data) {
        const problem = readProblem(res.error, res.response);
        throw new ImageLoadError(problem.status, problem.type);
      }
      return res.data;
    },
    retry: (count, error) => !isImageGone(error) && count < detailRetry.attempts,
    refetchInterval: DETAIL_REFETCH_MS,
  });
}

export type ImageHistory = components["schemas"]["ImageHistoryBody"];
export type ImageLayer = components["schemas"]["ImageLayerBody"];

// isAgentTooOld says whether the error is the node's agent refusing the history route by its
// own policy, which is what an agent older than the server does for a route it does not know.
export function isAgentTooOld(error: unknown): boolean {
  return error instanceof ImageLoadError && error.type === "agent_policy_denied";
}

// The layers of one image, under the key of its detail.
export function imageHistoryQuery(envId: string, imageId: string, node?: string) {
  return queryOptions({
    queryKey: [...imageDetailKey(envId, imageId, node), "history"] as const,
    queryFn: async () => {
      const res = await api.GET("/api/env/{envId}/images/{imageId}/history", {
        params: { path: { envId, imageId }, query: node ? { node } : undefined },
      });
      if (!res.data) {
        const problem = readProblem(res.error, res.response);
        throw new ImageLoadError(problem.status, problem.type);
      }
      return res.data;
    },
    // Neither an image that is gone nor an agent that is too old gets better on a second try.
    retry: (count, error) =>
      !isImageGone(error) && !isAgentTooOld(error) && count < detailRetry.attempts,
    refetchInterval: DETAIL_REFETCH_MS,
  });
}

export type ImageUsedBy = components["schemas"]["ImageUsedByBody"];
export type ImageUsedByItem = components["schemas"]["ImageUsedByItem"];

// What uses one image: its containers on the nodes that have it and the swarm services whose
// spec names it, under the key of its detail, so the events feed and every write refresh an
// open Used by tab with the page.
export function imageUsedByQuery(envId: string, imageId: string, node?: string) {
  return queryOptions({
    queryKey: [...imageDetailKey(envId, imageId, node), "used-by"] as const,
    queryFn: async () => {
      const res = await api.GET("/api/env/{envId}/images/{imageId}/used-by", {
        params: { path: { envId, imageId }, query: node ? { node } : undefined },
      });
      if (!res.data) {
        const problem = readProblem(res.error, res.response);
        throw new ImageLoadError(problem.status, problem.type);
      }
      return res.data;
    },
    retry: (count, error) => !isImageGone(error) && count < detailRetry.attempts,
    refetchInterval: DETAIL_REFETCH_MS,
  });
}

export type ImageRemoveTarget = components["schemas"]["ImageRemoveTarget"];
export type ImageRemoveResult = components["schemas"]["ImageRemoveResult"];
export type ImageRemoveCode = NonNullable<ImageRemoveResult["code"]>;

// One target's answer. locked is the client's own: the target went in a later chunk that the
// server refused because another operation holds the environment, so nothing was done to it.
// refused is the client's own too: the target's chunk came back with no result for it for any
// other reason, or with none at all, and this says which. unsent: its chunk never went out.
export type ImageRemoveAnswer = ImageRemoveResult & {
  locked?: boolean;
  refused?: ImageRemoveError;
  unsent?: true;
};

// The results of a remove, one per target in the order asked. bulkId is the ID the audit rows
// of the operation are grouped under: the one sent, or the one the server made. A single target
// with none sent has no bulk. lost says the first chunk got no answer, after which nothing
// more was sent.
export type ImageRemoveResults = ImageRemoveAnswer[] & { bulkId?: string; lost?: true };

// ImageRemoveError is a remove or an untag the server refused as a whole (permission lost, a
// server fault) or that got no answer. An image that failed is not this; it is a result. The
// status is 0 when the server could not be reached.
export class ImageRemoveError extends Error {
  readonly status: number;
  // The problem type the server named (forbidden, agent_policy_denied, image_not_found ...).
  readonly type?: string;
  readonly fields: ProblemField[];
  // Nothing is known of what the request did (isNoAnswer). answered says that the body was one
  // of TierPlan's problems.
  readonly lost: boolean;
  constructor(
    status: number,
    type?: string,
    fields: ProblemField[] = [],
    answered = type !== undefined,
  ) {
    super(`POST images remove failed (${status})`);
    this.name = "ImageRemoveError";
    this.status = status;
    this.type = type;
    this.fields = fields;
    this.lost = isNoAnswer(status, answered);
  }

  // fieldOf is what the problem named at a location, empty when it named none.
  fieldOf(location: string): string {
    return this.fields.find((f) => f.location === location)?.message ?? "";
  }

  get operationLocked(): boolean {
    return this.status === 409 && this.type === "operation_locked";
  }
}

// How long after an answer the lists are read once more, in case the Docker event that
// confirms the change is late.
const SETTLE_RECHECK_MS = 2000;

// refreshImages reads the images list, and with it every open image page, and the summary
// again now and once more a moment later, whatever the answer was.
function refreshImages(queryClient: QueryClient, envId: string) {
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: listKey(envId, "images") });
    void queryClient.invalidateQueries({ queryKey: ["env", envId, "summary"] });
  };
  refresh();
  setTimeout(refresh, SETTLE_RECHECK_MS);
}

type ImageRemoveRequest = components["schemas"]["ImageRemoveRequest"];

// What a remove may remove: "dangling", the server's default, or "unused", which judges every
// target against what may still use it.
export type ImageRemoveScope = ImageRemoveRequest["scope"];

async function postRemove(
  envId: string,
  targets: ImageRemoveTarget[],
  bulkId: string | undefined,
  scope: ImageRemoveScope | undefined,
): Promise<{ bulkId?: string; results: ImageRemoveResult[] }> {
  try {
    const res = await api.POST("/api/env/{envId}/images/remove", {
      params: { path: { envId } },
      // The cast is for the generated type, which makes a field with a default required although
      // the server takes a body without it. Without a scope none is sent.
      body: { targets, bulkId, ...(scope ? { scope } : {}) } as ImageRemoveRequest,
    });
    if (!res.data) {
      const problem = readProblem(res.error, res.response);
      const answered = isProblemBody(res.error);
      throw new ImageRemoveError(problem.status, problem.type, problem.fields, answered);
    }
    return { bulkId: res.data.bulkId, results: res.data.results ?? [] };
  } catch (e) {
    // A network failure has no status.
    throw e instanceof ImageRemoveError ? e : new ImageRemoveError(0);
  }
}

export interface ImageRemoveOptions {
  // Sent with every chunk. Without one none is sent.
  scope?: ImageRemoveScope | undefined;
  // The caller's own ID for the whole operation, on every chunk, the first included, also for
  // one target. Without one the later chunks carry the ID the first one was answered with.
  bulkId?: string | undefined;
  // Called after each chunk with how many targets are answered so far.
  onProgress?: ((done: number) => void) | undefined;
}

// removeImages removes any number of image copies. The server takes 25 at a time, so a longer
// list goes out in chunks one after the other, all under one bulk ID, so all the audit rows of
// one operation share it. The results are merged in the order asked. If the first chunk is
// refused as a whole, that is thrown; if a later one is, its targets are answered as failed and
// the earlier chunks stand. One refused by the environment's operation lock says so in locked
// (each chunk takes the lock on its own), any other carries the error in refused. It never
// retries: a remove whose answer was lost may have happened (P2 D-42). One exception to the
// first chunk: in a bulk delete (with a bulk ID of the caller's own) one with no answer is not
// thrown. Its targets carry that in refused, the rest are unsent, and nothing more goes out.
export async function removeImages(
  envId: string,
  targets: ImageRemoveTarget[],
  options: ImageRemoveOptions = {},
): Promise<ImageRemoveResults> {
  const results: ImageRemoveResults = [];
  let { bulkId } = options;
  for (let at = 0; at < targets.length; at += BULK_CHUNK) {
    const chunk = targets.slice(at, at + BULK_CHUNK);
    try {
      const answer = await postRemove(envId, chunk, bulkId, options.scope);
      bulkId ??= answer.bulkId;
      results.push(...answer.results);
    } catch (e) {
      // postRemove throws nothing else.
      const refused = e as ImageRemoveError;
      const lost = at === 0 && refused.lost && options.bulkId !== undefined;
      if (at === 0 && !lost) throw e;
      const why = refused.operationLocked ? { locked: true } : { refused };
      for (const t of chunk) {
        results.push({ ...t, result: "failed", code: "action_failed", ...why });
      }
      if (lost) {
        for (const t of targets.slice(chunk.length)) {
          results.push({ ...t, result: "failed", code: "action_failed", unsent: true });
        }
        results.lost = true;
        break;
      }
    }
    options.onProgress?.(at + chunk.length);
  }
  if (bulkId !== undefined) results.bulkId = bulkId;
  return results;
}

// What useRemoveImages is asked to remove: the targets, or the targets with the bulk's own ID
// and what to tell as the chunks are answered.
export type ImageRemoveVariables =
  | ImageRemoveTarget[]
  | ({ targets: ImageRemoveTarget[] } & Pick<ImageRemoveOptions, "bulkId" | "onProgress">);

// useRemoveImages is the mutation behind the remove and bulk delete dialogs. A scope, when given,
// goes with every chunk. It does not retry, and reads the lists again whatever the answer.
export function useRemoveImages(envId: string, scope?: ImageRemoveScope) {
  const queryClient = useQueryClient();
  return useMutation<ImageRemoveResults, ImageRemoveError, ImageRemoveVariables>({
    mutationFn: (variables) => {
      const { targets, ...options } = Array.isArray(variables) ? { targets: variables } : variables;
      return removeImages(envId, targets, { ...options, scope });
    },
    retry: false,
    onSettled: () => refreshImages(queryClient, envId),
  });
}

export type ImageUntagResult = components["schemas"]["ImageUntagResult"];

// The results of an untag, one per node, with the bulk ID the server grouped the audit rows
// under when more than one node was asked.
export type ImageUntagResults = ImageUntagResult[] & { bulkId?: string };

// useUntagImage is the mutation behind the untag dialog: one name off an image on the nodes
// chosen. It does not retry, and reads the lists again whatever the answer.
export function useUntagImage(envId: string) {
  const queryClient = useQueryClient();
  return useMutation<
    ImageUntagResults,
    ImageRemoveError,
    { imageId: string; ref: string; nodeIds: string[] }
  >({
    mutationFn: async ({ imageId, ref, nodeIds }) => {
      try {
        const res = await api.POST("/api/env/{envId}/images/untag", {
          params: { path: { envId } },
          body: { imageId, ref, nodeIds },
        });
        if (!res.data) {
          const problem = readProblem(res.error, res.response);
          throw new ImageRemoveError(problem.status, problem.type, [], isProblemBody(res.error));
        }
        const results: ImageUntagResults = [...(res.data.results ?? [])];
        if (res.data.bulkId !== undefined) results.bulkId = res.data.bulkId;
        return results;
      } catch (e) {
        throw e instanceof ImageRemoveError ? e : new ImageRemoveError(0);
      }
    },
    retry: false,
    onSettled: () => refreshImages(queryClient, envId),
  });
}
