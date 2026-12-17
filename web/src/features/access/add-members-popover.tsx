// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Check } from "lucide-react";
import { useRef, useState } from "react";

import { serviceAccountsQuery } from "@/api/service-accounts";
import { addTeamMembers, type TeamDetail, teamsQuery } from "@/api/teams";
import { usersQuery } from "@/api/users";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import {
  Command,
  CommandEmpty,
  CommandInput,
  CommandItem,
  CommandList,
} from "@/components/ui/command";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { useT } from "@/i18n/use-t";
import { toastSuccess } from "@/lib/toast";
import { cn } from "@/lib/utils";

// 44px targets under 768px (D-64), the dense 32px size from there up.
const TOUCH_HEIGHT = "h-11 md:h-8";

// One row of the list: a person or a service account, whichever the team can take.
interface Candidate {
  id: string;
  name: string;
  // The display name of a person, the description of a service account.
  subtitle: string;
  service: boolean;
}

interface AddMembersPopoverProps {
  team: TeamDetail;
}

// AddMembersPopover is "Add members" (D-25): a list of the users and service
// accounts who are not in the team yet, sorted together by name and searched in
// the browser, with a check mark on each one picked and a footer button that
// adds them all in one request. A service account carries the badge and its
// description (AM-04, D-15). The list scrolls inside 320px however many there
// are. Both lists are read when it opens; the service accounts never hold the
// users back, so a slow or failed read of them leaves the users working.
export function AddMembersPopover({ team }: AddMembersPopoverProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const [open, setOpen] = useState(false);
  const [picked, setPicked] = useState<string[]>([]);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A second click can land before the pending state has rendered.
  const inFlight = useRef(false);
  const users = useQuery({ ...usersQuery, enabled: open });
  const serviceAccounts = useQuery({ ...serviceAccountsQuery, enabled: open });

  const members = new Set((team.members ?? []).map((m) => m.userId));
  const serviceIds = new Set((serviceAccounts.data ?? []).map((a) => a.id));
  const candidates: Candidate[] = [
    ...(users.data ?? [])
      .filter((u) => !serviceIds.has(u.id))
      .map((u) => ({ id: u.id, name: u.username, subtitle: u.displayName ?? "", service: false })),
    ...(serviceAccounts.data ?? []).map((a) => ({
      id: a.id,
      name: a.name,
      subtitle: a.description,
      service: true,
    })),
  ]
    .filter((c) => !members.has(c.id))
    .sort((a, b) => a.name.localeCompare(b.name));

  function toggle(id: string) {
    setPicked((now) => (now.includes(id) ? now.filter((p) => p !== id) : [...now, id]));
  }

  function change(next: boolean) {
    if (pending) return;
    setOpen(next);
    if (!next) {
      setPicked([]);
      setError(null);
    }
  }

  async function add() {
    if (inFlight.current || picked.length === 0) return;
    inFlight.current = true;
    setPending(true);
    setError(null);
    try {
      const result = await addTeamMembers(team.id, picked);
      if (result.kind === "ok") {
        toastSuccess(
          result.added === 0
            ? t("teams.members.add.doneNone", { team: team.name })
            : t("teams.members.add.done", { count: result.added, team: team.name }),
        );
        setOpen(false);
        setPicked([]);
      } else {
        setError(
          result.kind === "not_found" ? t("teams.members.add.gone") : t("teams.members.add.failed"),
        );
      }
      // Whatever happened, the screen reads the team and the users again.
      void queryClient.invalidateQueries({ queryKey: teamsQuery.queryKey });
      void queryClient.invalidateQueries({ queryKey: usersQuery.queryKey });
      void queryClient.invalidateQueries({ queryKey: serviceAccountsQuery.queryKey });
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }

  return (
    <Popover open={open} onOpenChange={change}>
      <PopoverTrigger asChild>
        <Button type="button" variant="outline" className={`${TOUCH_HEIGHT} max-md:w-full`}>
          {t("teams.members.add.trigger")}
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="w-80 max-w-[calc(100vw-2rem)] gap-0 p-0">
        <Command label={t("teams.members.add.list")} loop vimBindings={false} className="p-0">
          <CommandInput placeholder={t("teams.members.add.search")} />
          <CommandList
            label={t("teams.members.add.list")}
            className="max-h-80"
            aria-busy={users.isPending || undefined}
          >
            {users.isPending ? (
              <div className="p-1" role="status" aria-label={t("teams.members.add.list")}>
                <Skeleton className="h-8 w-full max-md:h-11" />
              </div>
            ) : null}
            {users.isError ? (
              <p role="alert" className="px-3 py-2 text-sm text-destructive">
                {t("teams.members.add.failed")}
              </p>
            ) : null}
            {users.data && !serviceAccounts.isPending && candidates.length === 0 ? (
              <p className="px-3 py-3 text-sm text-muted-foreground">
                {t("teams.members.add.none")}
              </p>
            ) : null}
            {candidates.length > 0 ? (
              <CommandEmpty>{t("teams.members.add.noMatch")}</CommandEmpty>
            ) : null}
            {candidates.map((u) => {
              const checked = picked.includes(u.id);
              return (
                <CommandItem
                  key={u.id}
                  value={u.name}
                  keywords={u.subtitle ? [u.subtitle] : undefined}
                  data-checked={checked ? "true" : undefined}
                  aria-checked={checked}
                  onSelect={() => toggle(u.id)}
                  className="max-md:min-h-11"
                >
                  <span
                    aria-hidden="true"
                    className={cn(
                      "flex size-4 shrink-0 items-center justify-center rounded-sm border",
                      checked && "border-primary bg-primary text-primary-foreground",
                    )}
                  >
                    {checked ? <Check className="size-3" /> : null}
                  </span>
                  <span className="flex min-w-0 flex-1 flex-col">
                    <span className="truncate" title={u.name}>
                      {u.name}
                    </span>
                    {u.subtitle ? (
                      <span className="truncate text-xs text-muted-foreground">{u.subtitle}</span>
                    ) : null}
                  </span>
                  {u.service ? <ServiceAccountBadge /> : null}
                </CommandItem>
              );
            })}
          </CommandList>
        </Command>
        <div className="flex flex-col gap-2 border-t p-2">
          {error ? (
            <Alert variant="destructive" role="alert">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : null}
          <Button
            type="button"
            className={`${TOUCH_HEIGHT} w-full`}
            disabled={picked.length === 0 || pending}
            onClick={() => void add()}
          >
            {pending ? (
              <>
                <Spinner aria-hidden="true" />
                {t("teams.members.add.pending")}
              </>
            ) : (
              t(picked.length === 0 ? "teams.members.add.pick" : "teams.members.add.submit", {
                count: picked.length,
              })
            )}
          </Button>
        </div>
      </PopoverContent>
    </Popover>
  );
}
