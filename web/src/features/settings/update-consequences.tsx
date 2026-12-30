// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { TriangleAlert } from "lucide-react";
import type { ReactNode } from "react";

import type { ReadinessInfo } from "@/api/selfupdate";
import { useT } from "@/i18n/use-t";

// What the dialog says of an update before it is started: what happens, what is lost if it goes
// wrong, what the compose or stack file will name afterwards and what not to do meanwhile (SELF-03,
// SELF-06, SELF-07; D-07, D-24, D-33, D-44, D-47, D-52). What differs by how TierPlan was installed
// goes by the server's words, from the readiness answer whose confirmation the start is sent with.
// The page compares no versions.

const KEY = "settings.about.update.dialog";

// The installs that come from a file, and what can be said of one afterwards. "none" says nothing.
const WITH_FILE: ReadonlySet<string> = new Set(["compose", "swarm_stack"]);
const AFTERWARDS: ReadonlySet<string> = new Set(["older", "stays", "unknown"]);
// The installs that have a line of their own in the warning box.
const SHAPES: ReadonlySet<string> = new Set([
  "docker_run",
  "compose",
  "swarm_stack",
  "swarm_service",
]);

// The warning box of the manual steps. It is part of the text, not an alert.
export function Warning({ children }: { children: ReactNode }) {
  return (
    <div className="flex gap-2 rounded-md border p-4">
      <TriangleAlert
        aria-hidden="true"
        className="mt-0.5 size-4 shrink-0 text-status-warning-text"
      />
      <div className="flex min-w-0 flex-col gap-1 font-semibold wrap-anywhere">{children}</div>
    </div>
  );
}

function Part({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1">
      <h3 className="font-semibold">{title}</h3>
      {children}
    </div>
  );
}

export function UpdateConsequences({
  version,
  from,
  shape,
  fileAfter,
}: {
  // The version to update to and the one that runs.
  version: string;
  from: string;
  // Both undefined while readiness has not answered.
  shape?: ReadinessInfo["shape"];
  fileAfter?: ReadinessInfo["fileAfter"];
}) {
  const t = useT();
  const values = { version, from };
  let file: ReactNode = null;
  if (shape && WITH_FILE.has(shape) && fileAfter && fileAfter.state !== "none") {
    // A word the page does not have says the most careful thing there is.
    const state = AFTERWARDS.has(fileAfter.state) ? fileAfter.state : "unknown";
    file = (
      <Part title={t(`${KEY}.fileAfter.${shape}.heading`)}>
        <p>{t(`${KEY}.fileAfter.${shape}.${state}`, { version, tag: fileAfter.tag })}</p>
      </Part>
    );
  }
  const meanwhile = shape && SHAPES.has(shape) ? shape : "unknown";
  return (
    <>
      <Part title={t(`${KEY}.happensHeading`)}>
        <ul className="list-disc pl-5">
          {["restarts", "keepsRunning", "sessions", "paused"].map((name) => (
            <li key={name}>{t(`${KEY}.happens.${name}`, values)}</li>
          ))}
        </ul>
      </Part>
      <Part title={t(`${KEY}.wrongHeading`)}>
        <p>{t(`${KEY}.wrong.back`, values)}</p>
        <p>{t(`${KEY}.wrong.refused`)}</p>
      </Part>
      {file}
      <Warning>
        <p>{t(`${KEY}.oneWay.final`, values)}</p>
        <p>{t(`${KEY}.oneWay.containers.${meanwhile}`)}</p>
      </Warning>
    </>
  );
}
