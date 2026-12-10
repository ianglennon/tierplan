// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { Link } from "@tanstack/react-router";
import { CircleX } from "lucide-react";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { reasonClause } from "@/features/vulns/scan-step-rows";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The refusal of a deploy, an update, or a service create or edit by the scan gate (GATE-02, GATE-03,
// UI-SPEC S3). It says how many images were refused and names the first, and offers exactly one next
// step: the override, or the reason there is none. The findings and reasons of each image are in the
// step's sub-rows above, so this repeats only the count. It decides nothing about the refusal: the
// server did, and sends the code, the images and the switches. The browser decides one thing, which
// action case to draw.

export interface RefusedImage {
  // The image reference as the sub-row shows it.
  image: string;
  platform?: string;
  // The server's failure code of an unverified image.
  reasonCode?: string;
}

export interface ScanRefusalAlertProps {
  kind: "deploy" | "update" | "create" | "edit";
  // vuln_blocked or vuln_unverified, the code the job ended with.
  code: string;
  refusedImages: readonly RefusedImage[];
  // The block threshold as a score, for the sentence of a blocked image.
  threshold?: number;
  // The result's own fields: blocking was on (it is what refuses), the environment allows overrides, and the
  // job was started by nobody (a webhook or a schedule).
  blocking: boolean;
  overrideAllowed: boolean;
  automatic: boolean;
  // The refusal names at least one key an override could cover. An override must name a key, so one that
  // names none is never offered: the Alert says no more than why it refused. Omitted, it is true.
  overridable?: boolean;
  envId: string;
  envName: string;
  // The stack or workload the update is for, or the service a create or edit is for.
  name: string;
  // Opens the override dialog with every refused key.
  onOverride: () => void;
}

export function ScanRefusalAlert({
  kind,
  code,
  refusedImages,
  threshold,
  blocking,
  overrideAllowed,
  automatic,
  overridable = true,
  envId,
  envName,
  name,
  onOverride,
}: ScanRefusalAlertProps) {
  const t = useT();
  const mayOverride = usePermission("vulns.override", envId);
  const mayChangePolicy = usePermission("vulns.policy", envId);
  // Without blocking nothing was refused: there is no refusal to draw.
  if (!blocking) return null;
  const unverified = code === "vuln_unverified";
  const first = refusedImages[0];
  const count = refusedImages.length;
  // The scanner's own text is never drawn: the code maps to TierPlan's words, and a sentence loses its stop
  // so it reads inside this one.
  const reason = unverified ? reasonClause(t, first?.reasonCode, first?.platform ?? "") : "";
  const image = first?.image ?? "";
  const body = unverified
    ? kind === "deploy"
      ? t("vulnsGate.refusal.deploy.unverified.body", { count, image, reason })
      : t(`vulnsGate.refusal.${kind}.unverified.body`, { name, image, reason })
    : kind === "deploy"
      ? t("vulnsGate.refusal.deploy.blocked.body", {
          count,
          image,
          threshold: thresholdText(t, threshold),
        })
      : t(`vulnsGate.refusal.${kind}.blocked.body`, {
          name,
          image,
          threshold: thresholdText(t, threshold),
        });
  return (
    <Alert variant="destructive" role="alert" className="break-words">
      <CircleX aria-hidden="true" />
      <AlertTitle>
        {t(`vulnsGate.refusal.${kind}.${unverified ? "unverified" : "blocked"}.title`)}
      </AlertTitle>
      <AlertDescription className="flex flex-col gap-2">
        <p>{body}</p>
        {/* Exactly one action case: an automatic job is never overridden, a refusal with no key to name has
            nothing to override, then overrides off for the environment, then the permission, and only then
            the button. */}
        {automatic ? (
          <p>{t("vulnsGate.refusal.automatic")}</p>
        ) : !overridable ? null : !overrideAllowed ? (
          <>
            <p>{t("vulnsGate.refusal.overridesOff", { environment: envName })}</p>
            {mayChangePolicy ? (
              <Link
                to="/settings/environments/$envId"
                params={{ envId }}
                className="w-fit rounded-sm text-accent-ink underline underline-offset-3 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              >
                {t("vulnsGate.refusal.openSettings")}
              </Link>
            ) : null}
          </>
        ) : !mayOverride ? (
          <p>
            {t("vulnsGate.refusal.noPermission", {
              permission: t("grants.extra.vulnsOverride.label"),
            })}
          </p>
        ) : (
          <div>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onOverride}>
              {t(`vulnsGate.refusal.override${kind[0]?.toUpperCase()}${kind.slice(1)}`)}
            </Button>
          </div>
        )}
      </AlertDescription>
    </Alert>
  );
}
