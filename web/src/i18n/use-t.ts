// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useTranslation } from "react-i18next";

import i18n, { resources } from "@/i18n";
import { isPaused, usePaused } from "@/lib/updating";

type Options = Record<string, unknown>;

// The general failures, which forms draw inside themselves. They are known by their English words,
// so a new form's sentence is covered without being listed here.
const GENERAL =
  /check the TierPlan logs if it keeps happening\.$|^Something went wrong\. Try again\.$/;

function isGeneralFailure(key: string): boolean {
  const words: unknown = i18n.getResource("en", key.split(".")[0] ?? "", key);
  return typeof words === "string" && GENERAL.test(words);
}

// useT returns a translate function that finds the namespace from the first
// segment of the key: "auth.login.error" is read from auth.json, and
// "common.errors.unreachable" from common.json. Each namespace file nests its
// keys under its own name, so one function serves every screen and a key never
// has to say which file it lives in twice.
export function useT(): (key: string, options?: Options) => string {
  const { t } = useTranslation(Object.keys(resources.en));
  // Draws the caller again when the pause begins and ends.
  usePaused();
  return (key, options) => {
    // While TierPlan is updated the reason for a general failure is known, and it is said instead
    // (D-44). The pause is read at the call: a handler may be older than the answer that began it.
    const name = isPaused() && isGeneralFailure(key) ? "common.updating.toast" : key;
    return String(t(name, { ...options, ns: name.split(".")[0] }));
  };
}

// keyExists says whether the text has words for a key, read from the namespace its first segment names
// as useT does. It lets a screen choose between a specific sentence and the general one.
export function keyExists(key: string): boolean {
  return i18n.exists(key, { ns: key.split(".")[0] });
}
