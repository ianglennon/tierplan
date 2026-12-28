// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useTranslation } from "react-i18next";

import i18n, { resources } from "@/i18n";
import { pauseReason, usePauseReason } from "@/lib/updating";

type Options = Record<string, unknown>;

// The general failures, which say only that something went wrong. While changes are paused the reason
// is taken to be the pause, and one sentence about that stands in their place. They are listed by key,
// so that a change of wording drops none of them unnoticed; use-t.test.tsx fails for a sentence that
// sounds general and is not listed.
export const GENERAL_FAILURES: ReadonlySet<string> = new Set([
  "actions.refusal.generic",
  "adminTokens.revoke.failed",
  "common.mutationFailed",
  "configs.errors.generic",
  "git.errors.generic",
  "images.remove.errors.generic",
  "install.errors.create",
  "install.errors.rotate",
  "networks.errors.generic",
  "owned.transfer.errors.generic",
  "secrets.errors.generic",
  "serviceAccounts.account.errors.deleteFailed",
  "serviceAccounts.account.errors.disableFailed",
  "serviceAccounts.account.errors.enableFailed",
  "serviceAccounts.details.errors.failed",
  "services.refusal.generic",
  "services.scale.errors.generic",
  "sessions.card.failed",
  "sessions.others.failed",
  "sessions.revokeFailed",
  "stackEditor.discard.errors.generic",
  "stackEditor.save.errors.generic",
  "teams.create.errors.server",
  "teams.delete.failed",
  "teams.general.failed",
  "teams.members.add.failed",
  "teams.remove.failed",
  "teams.userTeams.failed",
  "tokens.revoke.failed",
  "tokens.rotate.errors.failed",
  "userpage.delete.failed",
  "userpage.disable.failed",
  "userpage.enableFailed",
  "userpage.instanceAdmin.failed",
  "userpage.profile.failed",
  "userpage.reset.failed",
  "userpage.unlockFailed",
  "users.create.errors.server",
  "users.link.failed",
  "volumes.errors.generic",
]);

const PAUSE_WORDS = { now: "common.updating.general", before: "common.updating.generalAfter" };

// useT returns a translate function that finds the namespace from the first
// segment of the key: "auth.login.error" is read from auth.json, and
// "common.errors.unreachable" from common.json. Each namespace file nests its
// keys under its own name, so one function serves every screen and a key never
// has to say which file it lives in twice.
export function useT(): (key: string, options?: Options) => string {
  const { t } = useTranslation(Object.keys(resources.en));
  // Draws the caller again when the pause begins and ends.
  usePauseReason();
  return (key, options) => {
    // While TierPlan is updated a general failure is said to be the pause (D-44). The pause is read at
    // the call: a handler may be older than the answer that began it. A failure from before the pause
    // is read this way too, so the sentence says nothing of what became of any request. After the
    // pause a form may still show the refusal, which was no fault of the server.
    const reason = GENERAL_FAILURES.has(key) ? pauseReason() : undefined;
    const name = reason ? PAUSE_WORDS[reason] : key;
    return String(t(name, { ...options, ns: name.split(".")[0] }));
  };
}

// keyExists says whether the text has words for a key, read from the namespace its first segment names
// as useT does. It lets a screen choose between a specific sentence and the general one.
export function keyExists(key: string): boolean {
  return i18n.exists(key, { ns: key.split(".")[0] });
}
