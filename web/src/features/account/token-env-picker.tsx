// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery } from "@tanstack/react-query";
import { type Ref, type RefObject, useEffect, useId, useMemo, useRef } from "react";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { FieldError } from "@/components/ui/field";
import { Skeleton } from "@/components/ui/skeleton";
import { useT } from "@/i18n/use-t";
import { selfTokenSource, type TokenSource } from "./token-source";

interface TokenEnvPickerProps {
  // The ticked environment IDs.
  value: string[];
  // A person ticked, unticked, or used Select all or Clear.
  onChange: (ids: string[]) => void;
  // The list changed and some ticked environments are no longer in it: the ticks that are left.
  // Defaults to onChange.
  onDrop?: (ids: string[]) => void;
  // The checklist's error, already translated, or undefined.
  error?: string;
  disabled?: boolean;
  // The first checkbox, so the caller can move focus to it.
  firstRef?: Ref<HTMLButtonElement>;
  // The box itself, focusable, for when there is no checkbox to focus.
  groupRef?: RefObject<HTMLDivElement | null>;
  // Where the environments come from; the signed-in user's own by default.
  source?: TokenSource;
}

// TokenEnvPicker is the checklist of the environments a token can be limited to. Its only source
// is the environments query, which the server already filters to what the owner can see, so the
// form offers nothing it would not show anyway (T-41-53).
export function TokenEnvPicker({
  value,
  onChange,
  onDrop,
  error,
  disabled,
  firstRef,
  groupRef,
  source = selfTokenSource,
}: TokenEnvPickerProps) {
  const t = useT();
  const id = useId();
  const query = useQuery(source.environmentsQuery);
  const items = query.data?.items;
  const listed = useMemo(() => (items ?? []).map((env) => env.id), [items]);

  // Ticks for environments the list no longer has are dropped, so they are never sent (T-41-54).
  // Only an answered list counts: a load that failed says nothing about what exists.
  const latest = useRef({ value, drop: onDrop ?? onChange });
  latest.current = { value, drop: onDrop ?? onChange };
  useEffect(() => {
    if (!query.isSuccess) return;
    const known = new Set(listed);
    const kept = latest.current.value.filter((tick) => known.has(tick));
    if (kept.length !== latest.current.value.length) latest.current.drop(kept);
  }, [query.isSuccess, listed]);

  const known = new Set(listed);
  const ticked = query.isSuccess ? value.filter((tick) => known.has(tick)) : value;
  const errorId = `${id}-error`;

  let body: React.ReactNode;
  if (query.isPending) {
    body = (
      <>
        <span role="status" className="px-2 text-xs text-muted-foreground">
          {t("tokens.create.checklist.loading")}
        </span>
        {[0, 1, 2].map((row) => (
          <Skeleton key={row} className="h-8 w-full max-md:h-11" />
        ))}
      </>
    );
  } else if (query.isError) {
    body = (
      <Alert variant="destructive">
        <AlertDescription className="flex flex-wrap items-center justify-between gap-2">
          <span>{source.copy?.envLoadFailed ?? t("tokens.create.checklist.loadFailed")}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="max-md:h-11"
            onClick={() => void query.refetch()}
          >
            {t("tokens.create.checklist.retry")}
          </Button>
        </AlertDescription>
      </Alert>
    );
  } else {
    body = (items ?? []).map((env, index) => {
      const boxId = `${id}-${env.id}`;
      return (
        <div
          key={env.id}
          className="flex min-h-8 items-center gap-3 rounded-md px-2 hover:bg-muted max-md:min-h-11"
        >
          <Checkbox
            ref={index === 0 ? firstRef : undefined}
            id={boxId}
            checked={ticked.includes(env.id)}
            disabled={disabled}
            aria-labelledby={`${boxId}-label`}
            aria-describedby={error ? errorId : undefined}
            onCheckedChange={(next) =>
              onChange(
                next === true
                  ? [...value.filter((tick) => tick !== env.id), env.id]
                  : value.filter((tick) => tick !== env.id),
              )
            }
          />
          <label
            id={`${boxId}-label`}
            htmlFor={boxId}
            className="min-w-0 flex-1 cursor-pointer truncate py-1 text-sm"
          >
            {env.name}
          </label>
        </div>
      );
    });
  }

  const canTick = query.isSuccess && listed.length > 0 && !disabled;

  return (
    <div className="flex min-w-0 flex-col gap-2">
      <div className="flex items-center justify-between gap-2">
        <span aria-live="polite" className="text-xs text-muted-foreground">
          {t("tokens.create.checklist.counter", { count: ticked.length })}
        </span>
        <div className="flex items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="max-md:h-11"
            aria-label={t("tokens.create.checklist.selectAllLabel")}
            disabled={!canTick}
            onClick={() => onChange(listed)}
          >
            {t("tokens.create.checklist.selectAll")}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="max-md:h-11"
            aria-label={t("tokens.create.checklist.clearLabel")}
            disabled={disabled || ticked.length === 0}
            onClick={() => onChange([])}
          >
            {t("tokens.create.checklist.clear")}
          </Button>
        </div>
      </div>
      {/* biome-ignore lint/a11y/useSemanticElements: a fieldset is not a reliable scroll container, and the box takes focus when it holds no checkbox */}
      <div
        ref={groupRef}
        role="group"
        tabIndex={-1}
        aria-label={t("tokens.create.checklist.label")}
        aria-describedby={error ? errorId : undefined}
        aria-busy={query.isPending}
        className="flex max-h-48 flex-col gap-1 overflow-y-auto rounded-lg border p-2 outline-none focus-visible:ring-3 focus-visible:ring-ring/50"
      >
        {body}
      </div>
      {error ? <FieldError id={errorId}>{error}</FieldError> : null}
    </div>
  );
}
