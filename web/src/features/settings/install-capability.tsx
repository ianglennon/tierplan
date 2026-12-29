// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";

import { type InstallInfo, selfUpdateQuery } from "@/api/selfupdate";
import { rich } from "@/features/https/sentence";
import { useT } from "@/i18n/use-t";

const KEY = "settings.about.install.capability";
const FIX = "settings.about.install.reasonFix";

type Capability = InstallInfo["capability"];
type Reason = Capability["reasons"][number];

// The reasons against one click that the page has words for, beside unmanaged.
const CODES: readonly string[] = [
  "swarm_worker",
  "swarm_replicas",
  "swarm_not_pinned",
  "other_user",
  "auto_remove",
  "data_not_mounted",
  "data_tmpfs",
  "data_anonymous",
  "data_not_local",
];
// Why an install is unmanaged. One sentence says why one click is out, and each has its own advice.
const UNMANAGED: readonly string[] = ["not_in_container", "no_socket", "container_unknown"];

// The words of a reason: why, and what to do about it. A code without words gets the general pair,
// which names the code.
function wordsOf(code: string, unmanaged: string): [why: string, fix: string] {
  if (code === "unmanaged" && UNMANAGED.includes(unmanaged)) {
    return [`${KEY}.why.unmanaged`, `${FIX}.${unmanaged}`];
  }
  return CODES.includes(code)
    ? [`${KEY}.why.${code}`, `${FIX}.${code}`]
    : [`${KEY}.why.other`, `${FIX}.other`];
}

// A refusal is text: no colour, no icon and no alert.
function Item({
  reason,
  unmanaged,
  socketPath,
}: {
  reason: Reason;
  unmanaged: string;
  socketPath: string;
}) {
  const t = useT();
  const [why, fix] = wordsOf(reason.code, unmanaged);
  const values = { node: reason.node, dir: reason.dir, path: socketPath, code: reason.code };
  return (
    <li className="flex flex-col gap-1 wrap-anywhere">
      <p>{rich(t, why, values)}</p>
      <p className="text-muted-foreground">{rich(t, fix, values)}</p>
    </li>
  );
}

// The blocks of steps that a refusal can point at. An image reference alone is no way to update, and
// a block of a newer server is not known to be one (WR-C2).
const BY_HAND: readonly string[] = ["update", "fresh_install"];

// Whether this install supports one-click updates, and every reason why not, in the server's order
// (D-07, D-08). It is about the install and not about this moment, and it tells nobody to press
// anything (D-09). An install that could be updated, of a shape that this version does not update in
// one click, is told so, by the state of an update (D-73). unmanaged is the reason of the shape, socketPath the socket the server reads,
// manual the steps that follow in the section, and retry the Try again of a section that does not
// show one already.
export function InstallCapability({
  capability,
  unmanaged,
  socketPath,
  manual,
  retry,
}: {
  capability: Capability;
  unmanaged: string;
  socketPath: string;
  manual: InstallInfo["manual"];
  retry: ReactNode;
}) {
  const t = useT();
  const { reasons, partial } = capability;
  // A verdict a newer server sends, which this page has no words for, is one it can't tell.
  const verdict =
    capability.verdict === "yes" || capability.verdict === "no" ? capability.verdict : "unknown";
  const button = useQuery(selfUpdateQuery).data?.button;
  const said = verdict === "yes" && button === "unsupported_shape" ? "unsupportedShape" : verdict;
  const under: string[] = [];
  if (partial) under.push(t(`${KEY}.partial`));
  if (reasons.some((r) => r.code === "swarm_worker")) under.push(t(`${KEY}.worker`));
  if (manual && BY_HAND.includes(manual.block)) {
    under.push(t(`${KEY}.byHand.${manual.block}`, { version: manual.version }));
  }
  return (
    <div className="flex min-w-0 flex-col gap-2">
      <div className="flex flex-col gap-1">
        <h3 className="font-semibold">{t(`${KEY}.heading`)}</h3>
        <p className="font-semibold">{t(`${KEY}.${said}`)}</p>
      </div>
      {verdict === "no" ? (
        <>
          <ul className="flex flex-col gap-3">
            {reasons.map((reason) => (
              <Item
                key={reason.code}
                reason={reason}
                unmanaged={unmanaged}
                socketPath={socketPath}
              />
            ))}
          </ul>
          {under.length > 0 ? (
            <div className="flex flex-col gap-1">
              {under.map((line) => (
                <p key={line}>{line}</p>
              ))}
            </div>
          ) : null}
        </>
      ) : null}
      {verdict === "unknown" ? (
        <>
          <p>{t(`${KEY}.notRead`)}</p>
          {retry ? <div>{retry}</div> : null}
        </>
      ) : null}
    </div>
  );
}
