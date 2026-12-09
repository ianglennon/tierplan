// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { CircleX } from "lucide-react";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { thresholdText } from "@/features/vulns/vuln-badge";
import { usePermission } from "@/hooks/use-me";
import { useT } from "@/i18n/use-t";

// The refusal of a deploy or an update by the scan gate (GATE-02, GATE-03, UI-SPEC S3). It says how many
// images were refused and names the first, and offers exactly one next step: the override, or the reason
// there is none. The findings and reasons of each image are in the step's sub-rows above, so this repeats
// only the count. It decides nothing about the refusal: the server did, and sends the code, the images and
// the switches. The browser decides one thing, which action case to draw.

export interface RefusedImage {
  // The image reference as the sub-row shows it.
  image: string;
  platform?: string;
  // The server's failure code of an unverified image.
  reasonCode?: string;
}

export interface ScanRefusalAlertProps {
  kind: "deploy" | "update";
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
  envId: string;
  envName: string;
  // The stack or workload the update is for.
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
  envId,
  name,
  onOverride,
}: ScanRefusalAlertProps) {
  const t = useT();
  const mayOverride = usePermission("vulns.override", envId);
  // Without blocking nothing was refused: there is no refusal to draw.
  if (!blocking) return null;
  const first = refusedImages[0]?.image ?? "";
  const count = refusedImages.length;
  const thresholdWords = thresholdText(t, threshold);
  const showOverride = mayOverride && overrideAllowed && !automatic;
  return (
    <Alert variant="destructive" role="alert" className="break-words">
      <CircleX aria-hidden="true" />
      <AlertTitle>{t(`vulnsGate.refusal.${kind}.${bodyCase(code)}.title`)}</AlertTitle>
      <AlertDescription className="flex flex-col gap-2">
        <p>
          {kind === "deploy"
            ? t("vulnsGate.refusal.deploy.blocked.body", {
                count,
                image: first,
                threshold: thresholdWords,
              })
            : t("vulnsGate.refusal.update.blocked.body", { name })}
        </p>
        {automatic ? <p>{t("vulnsGate.refusal.automatic")}</p> : null}
        {showOverride ? (
          <div>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={onOverride}>
              {t(
                kind === "deploy"
                  ? "vulnsGate.refusal.overrideDeploy"
                  : "vulnsGate.refusal.overrideUpdate",
              )}
            </Button>
          </div>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}

// bodyCase is the key segment of the refusal's words: unverified for the code of an image that could not be
// checked, and blocked for everything else.
function bodyCase(code: string): "blocked" | "unverified" {
  return code === "vuln_unverified" ? "unverified" : "blocked";
}
