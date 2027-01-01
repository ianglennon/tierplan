// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import type { components } from "@/api/schema";

// The words of a one-click update, as text keys of the settings namespace (52-UI-SPEC, "Reasons",
// "Start refusals", "Download failures" and "Last update"; D-04, D-41, D-72). The dialog, the waiting screen, the bell
// and Last update tell the same things, and they take them from here. A code without words gets the
// last row of its table: never the code, and never a key.

const KEY = "settings.about.update";

type Last = components["schemas"]["SelfUpdateLastBody"];

// The reasons of an update that did not end as updated (proto/selfupdatewire, a closed list). The
// server says unknown for one that it does not know itself.
const REASONS: readonly string[] = [
  "snapshot_failed",
  "helper_unclaimed",
  "server_stopped",
  "stop_failed",
  "create_failed",
  "connect_failed",
  "config_differs",
  "start_failed",
  "exited",
  "restarted",
  "unhealthy",
  "ready_timeout",
  "restore_failed",
  "old_unhealthy",
  "state_changed",
];

// The reasons that a swarm service words its own way: there a person finds no old and new container,
// but one service and what swarm or somebody else did with it (D-07, D-17, D-18).
const SERVICE_REASONS: readonly string[] = [
  "stop_failed",
  "create_failed",
  "start_failed",
  "config_differs",
  "state_changed",
];

// service is whether the update was of a swarm service; where the server does not say, the words are
// a container's.
export function reasonKey(code: string, service: boolean | undefined): string {
  if (service && SERVICE_REASONS.includes(code)) return `${KEY}.reasonService.${code}`;
  return `${KEY}.reason.${REASONS.includes(code) ? code : "other"}`;
}

// The sentence of each refusal of a start, by the problem's type. Two are about the password field:
// password_empty is the page's own, which sends no request then, and current_password_incorrect is
// the server's word on body.currentPassword of a 422. A server that holds changes already answers
// updating. A Map, so that no name an object has by itself passes for a code.
const REFUSALS = new Map([
  ["password_empty", "password_empty"],
  ["current_password_incorrect", "password_wrong"],
  ["rate_limited", "rate_limited"],
  ["offer_changed", "offer_changed"],
  ["update_in_progress", "already_running"],
  ["updating", "already_running"],
  ["rollout_running", "rollout_running"],
  ["not_ready", "not_ready"],
  ["busy", "busy"],
  // Its sentence names {{version}}.
  ["release_not_verified", "not_verified"],
  ["shape_unsupported", "shape_unsupported"],
  ["install_unreadable", "install_unreadable"],
  ["image_settings_unreadable", "image_settings_unreadable"],
  ["data_volume_unsupported", "data_volume_unsupported"],
]);

// Every sentence but the password's says that nothing was started, so this is for an answer of
// TierPlan only: a request that got none says nothing of what it did (isNoAnswer). A 403 is told by
// its status, since its type says which check of the router refused.
export function refusalKey(type: string | undefined, status?: number): string {
  if (status === 403) return `${KEY}.refusal.not_allowed`;
  return `${KEY}.refusal.${REFUSALS.get(type ?? "") ?? "other"}`;
}

// The four ways an update can have ended.
export type OutcomeKind = "updated" | "rolledBack" | "unchanged" | "failed";

// An outcome that this page does not know is the one that says the least.
export function outcomeKind(last: Pick<Last, "outcome" | "nothingChanged">): OutcomeKind {
  if (last.outcome === "updated") return "updated";
  if (last.outcome === "rolled_back") return "rolledBack";
  return last.outcome === "failed" && last.nothingChanged ? "unchanged" : "failed";
}

// The outcome's sentence. It names {{from}} and {{to}}.
export function outcomeKey(last: Pick<Last, "outcome" | "nothingChanged">): string {
  return `${KEY}.outcome.${outcomeKind(last)}`;
}

// What is said of the data, from the server's two statements and never from the reason (D-72): with
// neither of them it is not known that anything is as it was. Null after a good update, which says
// nothing of it.
export function dataKey(
  last: Pick<Last, "outcome" | "nothingChanged" | "dataRestored">,
): string | null {
  const kind = outcomeKind(last);
  if (kind === "updated") return null;
  if (last.dataRestored) return `${KEY}.data.restored`;
  return `${KEY}.data.${kind === "unchanged" ? "unchanged" : "unsure"}`;
}

// Why a job of a download ended as it did, by its item's code: the signature, the pull, the host and a
// restart. A rate_limited here is the registry's.
const DOWNLOAD_FAILURES = new Map([
  ["not_verified", "not_verified"],
  ["signature_unavailable", "signature_unavailable"],
  ["offer_changed", "offer_changed"],
  ["image_not_found", "image_not_found"],
  ["rate_limited", "registry_limit"],
  ["registry_unreachable", "registry_unreachable"],
  ["registry_tls", "registry_tls"],
  ["pull_denied", "registry_refused"],
  ["pull_unauthorized", "registry_refused"],
  ["no_space", "no_space"],
  ["engine_unreachable", "engine_unreachable"],
  ["interrupted", "interrupted"],
]);

// Why the request for a download was refused, by the problem's type. No job ran then.
const DOWNLOAD_REFUSALS = new Map([
  ["shape_unsupported", "shape_unsupported"],
  ["install_unreadable", "install_unreadable"],
  ["offer_changed", "offer_changed"],
  ["update_in_progress", "update_running"],
  ["updating", "update_running"],
  ["self_update_unavailable", "unavailable"],
  ["too_many_jobs", "too_many_jobs"],
  ["jobs_unavailable", "jobs_unavailable"],
]);

// The second sentence of "Couldn't download {{version}}.": of a job's code, or with the status of the
// answer, of a refused request. A 403 is told by its status, as for a start.
export function downloadKey(code: string, status?: number): string {
  if (status === 403) return `${KEY}.download.why.not_allowed`;
  const words = status === undefined ? DOWNLOAD_FAILURES : DOWNLOAD_REFUSALS;
  return `${KEY}.download.why.${words.get(code) ?? "other"}`;
}
