// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { useInfiniteQuery } from "@tanstack/react-query";
import { getRouteApi, Link } from "@tanstack/react-router";
import { Braces, TriangleAlert } from "lucide-react";
import { type ReactNode, type Ref, useEffect, useId, useRef, useState } from "react";

import { type AdminToken, adminTokensQuery } from "@/api/tokens";
import { RelativeTime } from "@/components/relative-time";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";
import { TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { AdminRevokeTokenDialog } from "@/features/access/admin-revoke-token-dialog";
import {
  ADMIN_TOKEN_KINDS,
  ADMIN_TOKEN_MAX_QUERY,
  ADMIN_TOKEN_STATUSES,
  type AdminTokenKind,
  type AdminTokenStatus,
  type AdminTokensSearch,
} from "@/features/access/admin-tokens-search";
import { ServiceAccountBadge } from "@/features/access/service-account-badge";
import { UserStatusBadge } from "@/features/access/user-status-badge";
import {
  AccessCell,
  EnvironmentsCell,
  ExpiresCell,
  NameCell,
} from "@/features/account/tokens-table";
import { TruncatedText } from "@/features/resources/resource-table";
import { searchTiming, useDebounced } from "@/features/search/use-debounced";
import { useT } from "@/i18n/use-t";
import { cn } from "@/lib/utils";

const route = getRouteApi("/_app/settings/access/tokens");

// The left edge of the pinned Actions column: a one pixel line drawn inside the cell, which a
// collapsed table border would not keep while the cells scroll under it.
const PINNED = "shadow-[inset_1px_0_0_var(--border)]";

// A row is 48px: the Token cell holds two lines, the name over its hint.
const ROW = "h-12";
const CELL = "px-3 py-0";
// A cell that can hold more than two lines (a long environment list).
const TALL_CELL = "px-3 py-2";

// How many skeleton rows keep the layout stable while the first page loads.
const SKELETON_ROWS = 6;

type ColumnId =
  | "token"
  | "owner"
  | "status"
  | "access"
  | "environments"
  | "created"
  | "expires"
  | "lastUsed"
  | "lastIp"
  | "actions";

// What a row's cells can ask of the table: open the confirmation for a token, and hand over the
// Revoke button so the table can put focus back on one after a revoke.
interface RowActions {
  onRevoke: (token: AdminToken) => void;
  buttonRef: (id: string, button: HTMLButtonElement | null) => void;
}

interface Column {
  id: ColumnId;
  // The width from which the column shows. A column without one shows at every width. The header
  // and every cell take the same classes, so a hidden column leaves no gap.
  from?: "md" | "lg" | "xl";
  // The cell's classes, which a row may add to.
  className?: string;
  // Whether this token's cell can hold more than two lines (or a badge over a line), and so takes
  // the taller padding.
  tall?: (token: AdminToken) => boolean;
  cell: (
    token: AdminToken,
    t: (key: string, options?: Record<string, unknown>) => string,
    row: RowActions,
  ) => ReactNode;
}

// Owner is the owner's name as a link to the person or the service account, with the service
// account badge or the Disabled badge after it. An owner who was deleted is plain text with
// "(deleted)" and no link. The name is text, never markup.
function Owner({ owner }: { owner: AdminToken["owner"] }) {
  const t = useT();
  const service = owner.kind === "service";
  if (owner.deleted) {
    return (
      <span className="flex min-w-0 items-baseline gap-1">
        <TruncatedText className="max-w-48">{owner.name}</TruncatedText>
        <span className="shrink-0 text-muted-foreground">{t("audit.deleted")}</span>
      </span>
    );
  }
  const name = <TruncatedText className="max-w-48">{owner.name}</TruncatedText>;
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-2">
      {service ? (
        <Link
          to="/settings/access/service-accounts/$id"
          params={{ id: owner.id }}
          className="min-w-0 rounded-sm text-accent-ink hover:underline"
        >
          {name}
        </Link>
      ) : (
        <Link
          to="/settings/access/users/$userId"
          params={{ userId: owner.id }}
          className="min-w-0 rounded-sm text-accent-ink hover:underline"
        >
          {name}
        </Link>
      )}
      {service ? <ServiceAccountBadge /> : null}
      {owner.disabled ? <UserStatusBadge status="disabled" /> : null}
    </div>
  );
}

// RevokedLine is the second line of the Status cell of a revoked token, at every width: when it
// was revoked and by whom. A revoker the server no longer knows is left out, and then so is "by".
function RevokedLine({ token }: { token: AdminToken }) {
  const t = useT();
  if (!token.revokedAt) return null;
  const by = token.revokedBy?.trim();
  return (
    <span className="flex min-w-0 items-baseline gap-1 text-xs text-muted-foreground">
      <RelativeTime value={token.revokedAt} />
      {by ? (
        <span className="min-w-0 truncate">{t("adminTokens.revokedBy", { name: by })}</span>
      ) : null}
    </span>
  );
}

// ExpiryLine is the second line of the Status cell of every other token. It is there for narrow
// screens, where the Expires column is hidden.
function ExpiryLine({ token }: { token: AdminToken }) {
  const t = useT();
  let text = t("adminTokens.statusLine.neverExpires");
  if (token.expiresAt) {
    const date = new Date(token.expiresAt).toLocaleDateString();
    text = t(
      token.status === "expired"
        ? "adminTokens.statusLine.expired"
        : "adminTokens.statusLine.expires",
      { date },
    );
  }
  return <span className="text-xs text-muted-foreground md:hidden">{text}</span>;
}

// Status is the token's state in words: plain text for Active, a badge with text for the others,
// never colour alone, and a second line under it.
function Status({ token }: { token: AdminToken }) {
  const t = useT();
  return (
    <div className="flex flex-col items-start gap-1">
      {token.status === "active" ? (
        <span>{t("adminTokens.status.active")}</span>
      ) : (
        <Badge variant={token.status === "revoked" ? "secondary" : "outline"}>
          {t(`adminTokens.status.${token.status}`)}
        </Badge>
      )}
      {token.status === "revoked" ? <RevokedLine token={token} /> : <ExpiryLine token={token} />}
    </div>
  );
}

// The columns, in the server's reading order. The header and the body are drawn from this one
// list, so a column is added here and nowhere else.
const COLUMNS: readonly Column[] = [
  {
    id: "token",
    cell: (token) => <NameCell token={{ name: token.name, hint: token.hint }} />,
  },
  {
    id: "owner",
    // A badge sits beside the name and wraps under it on a narrow screen.
    tall: (token) =>
      !token.owner.deleted && (token.owner.kind === "service" || token.owner.disabled),
    cell: (token) => <Owner owner={token.owner} />,
  },
  {
    id: "status",
    // A badge over its second line: when it was revoked and by whom, or the expiry on a phone.
    tall: (token) => token.status !== "active",
    cell: (token) => <Status token={token} />,
  },
  {
    id: "access",
    from: "md",
    cell: (token) => <AccessCell token={{ id: token.id, mode: token.mode }} writesOff={false} />,
  },
  {
    id: "environments",
    from: "lg",
    tall: (token) => token.envScope === "listed",
    cell: (token) => (
      <EnvironmentsCell
        token={{
          envScope: token.envScope,
          // Whether the owner reaches an environment now is not told on this tab.
          envs: token.envs?.map((env) => ({ ...env, reachable: true })),
        }}
      />
    ),
  },
  {
    id: "created",
    from: "xl",
    className: "whitespace-nowrap",
    cell: (token) => <RelativeTime value={token.createdAt} />,
  },
  {
    id: "expires",
    from: "md",
    className: "whitespace-nowrap",
    cell: (token) => (
      <ExpiresCell
        token={{ expiresAt: token.expiresAt, expired: token.status === "expired" }}
        showExpiredBadge={false}
      />
    ),
  },
  {
    id: "lastUsed",
    from: "lg",
    className: "whitespace-nowrap",
    cell: (token, t) =>
      token.lastUsedAt ? (
        <RelativeTime value={token.lastUsedAt} />
      ) : (
        <span className="text-muted-foreground">{t("tokens.neverUsed")}</span>
      ),
  },
  {
    id: "lastIp",
    from: "xl",
    className: "font-mono text-xs tabular-nums",
    cell: (token, t) =>
      token.lastUsedIp ? (
        token.lastUsedIp
      ) : (
        <span className="text-muted-foreground">{t("tokens.missing")}</span>
      ),
  },
  {
    // Pinned to the right edge at every width, so Revoke is reachable without scrolling sideways.
    // The background is opaque, on a hovered row too (the row's own tint, mixed in), so the
    // cells that scroll under it do not show through, and a line on its left edge shows it is
    // pinned. The button is there for every token that is not revoked, whatever the API token
    // switch says and whoever the owner is: an admin can stop a token that is already refused.
    id: "actions",
    className: `sticky right-0 ${PINNED} bg-background text-right group-hover/row:bg-[color-mix(in_oklch,var(--muted)_50%,var(--background))]`,
    cell: (token, t, row) =>
      token.status === "revoked" ? null : (
        <div className="flex justify-end">
          <Button
            ref={(button) => row.buttonRef(token.id, button)}
            type="button"
            variant="outline"
            size="sm"
            className="max-md:h-11"
            aria-label={t("adminTokens.revoke.label", {
              name: token.name,
              owner: token.owner.name,
            })}
            onClick={() => row.onRevoke(token)}
          >
            {t("adminTokens.revoke.button")}
          </Button>
        </div>
      ),
  },
];

const SHOWN_FROM = {
  md: "hidden md:table-cell",
  lg: "hidden lg:table-cell",
  xl: "hidden xl:table-cell",
} as const;

function shownFrom(column: Column): string | undefined {
  return column.from ? SHOWN_FROM[column.from] : undefined;
}

// The selects cannot hold an empty value, so the default of each stands for "no filter in the URL".
const STATUS_DEFAULT = "default";
const OWNER_ALL = "all";

function isStatus(value: string): value is AdminTokenStatus {
  return (ADMIN_TOKEN_STATUSES as readonly string[]).includes(value);
}

function isKind(value: string): value is AdminTokenKind {
  return (ADMIN_TOKEN_KINDS as readonly string[]).includes(value);
}

interface ToolbarProps {
  search: AdminTokensSearch;
  text: string;
  onText: (text: string) => void;
  onChange: (patch: AdminTokensSearch) => void;
  onClear: () => void;
  searchRef: Ref<HTMLInputElement>;
}

// Toolbar is the search field, the Status and Owner selects and, while something differs from the
// default, Clear filters. It stays on screen whatever the list is doing, so the field keeps its
// text and its focus while the rows change.
function Toolbar({ search, text, onText, onChange, onClear, searchRef }: ToolbarProps) {
  const t = useT();
  const id = useId();
  const differs = !!search.status || !!search.kind || !!search.q || text.trim() !== "";
  return (
    <div className="flex flex-col gap-2 md:flex-row md:flex-wrap md:items-end">
      <div className="flex flex-col gap-1 md:w-80">
        <Label htmlFor={`${id}-search`} className="text-xs text-muted-foreground">
          {t("adminTokens.searchLabel")}
        </Label>
        <Input
          ref={searchRef}
          id={`${id}-search`}
          type="search"
          value={text}
          maxLength={ADMIN_TOKEN_MAX_QUERY}
          placeholder={t("adminTokens.searchPlaceholder")}
          autoComplete="off"
          className="h-11 md:h-8"
          onChange={(e) => onText(e.target.value)}
        />
      </div>
      <div className="flex flex-col gap-1">
        <Label id={`${id}-status-label`} className="text-xs text-muted-foreground">
          {t("adminTokens.filters.status.label")}
        </Label>
        <Select
          value={search.status ?? STATUS_DEFAULT}
          onValueChange={(v) =>
            onChange({ status: v !== STATUS_DEFAULT && isStatus(v) ? v : undefined })
          }
        >
          <SelectTrigger
            id={`${id}-status`}
            aria-labelledby={`${id}-status-label ${id}-status`}
            className="w-44 max-md:h-11 max-md:w-full"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent position="popper">
            {[STATUS_DEFAULT, ...ADMIN_TOKEN_STATUSES].map((v) => (
              <SelectItem key={v} value={v}>
                {t(`adminTokens.filters.status.${v}`)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      <div className="flex flex-col gap-1">
        <Label id={`${id}-owner-label`} className="text-xs text-muted-foreground">
          {t("adminTokens.filters.owner.label")}
        </Label>
        <Select
          value={search.kind ?? OWNER_ALL}
          onValueChange={(v) => onChange({ kind: isKind(v) ? v : undefined })}
        >
          <SelectTrigger
            id={`${id}-owner`}
            aria-labelledby={`${id}-owner-label ${id}-owner`}
            className="w-44 max-md:h-11 max-md:w-full"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent position="popper">
            {[OWNER_ALL, ...ADMIN_TOKEN_KINDS].map((v) => (
              <SelectItem key={v} value={v}>
                {t(`adminTokens.filters.owner.${v}`)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      {differs ? (
        <Button type="button" variant="outline" className="max-md:h-11" onClick={onClear}>
          {t("adminTokens.filters.clear")}
        </Button>
      ) : null}
    </div>
  );
}

// AdminTokensTable is Settings > Access > API tokens: every token on the server with its owner,
// newest first, as the server sends them, narrowed on the server by status, owner kind and a search.
// The filters are the URL's search params, so a filtered view is a link and survives a refresh. It
// renders names as text only and offers no way to create, edit or rotate somebody else's token.
export function AdminTokensTable() {
  const t = useT();
  const search = route.useSearch();
  const navigate = route.useNavigate();
  const query = useInfiniteQuery(adminTokensQuery(search));
  const pages = query.data?.pages ?? [];
  const tokens = pages.flatMap((page) => page.items ?? []);
  const more = query.hasNextPage;
  // The rows on screen belong to the filters before this one, until the new first page is there.
  const stale = query.isPlaceholderData;

  // The search text is the field's own; the URL follows it after a pause in typing, and the field
  // follows the URL when something else changes it (the bell's link, back and forward).
  // The latest values sit in a ref, so the push effect runs for a new text and for nothing else: a
  // Clear that empties the URL must not be undone by the text it has not yet stopped waiting for.
  // `sent` holds the values the field has put in the URL that the URL has not shown yet. A URL
  // value found in it is the field's own echo and leaves the text alone, even when the person has
  // typed on since; any other new value came from outside and replaces the text, and the
  // values still waiting are dropped with it.
  const urlText = search.q ?? "";
  const [text, setText] = useState(urlText);
  const settledText = useDebounced(text.trim(), searchTiming.debounceMs);
  const latest = useRef({ q: urlText, navigate });
  latest.current = { q: urlText, navigate };
  const sent = useRef<string[]>([]);
  const seenUrlText = useRef(urlText);
  useEffect(() => {
    if (urlText === seenUrlText.current) return;
    seenUrlText.current = urlText;
    const echo = sent.current.indexOf(urlText);
    if (echo >= 0) {
      sent.current = sent.current.slice(echo + 1);
      return;
    }
    sent.current = [];
    setText(urlText);
  }, [urlText]);
  useEffect(() => {
    // Compared with what the URL holds, or will hold once the field's navigations have landed.
    if (settledText === (sent.current.at(-1) ?? latest.current.q)) return;
    sent.current.push(settledText);
    void latest.current.navigate({
      search: (prev) => ({ ...prev, q: settledText || undefined }),
      replace: true,
    });
  }, [settledText]);

  function change(patch: AdminTokensSearch) {
    void navigate({ search: (prev) => ({ ...prev, ...patch }), replace: true });
  }
  function clear() {
    setText("");
    if ((sent.current.at(-1) ?? latest.current.q) !== "") sent.current.push("");
    void navigate({ search: {}, replace: true });
  }

  // The wrapper goes back to its top when the first rows of a new filter replace the old ones.
  const rowActions: RowActions = { onRevoke: openRevoke, buttonRef: setRevokeButton };
  const wrapper = useRef<HTMLDivElement>(null);
  const wasStale = useRef(false);
  useEffect(() => {
    if (wasStale.current && !stale && wrapper.current) wrapper.current.scrollTop = 0;
    wasStale.current = stale;
  }, [stale]);

  // Revoke: the token whose confirmation is open, and where focus goes when it closes. A revoke
  // that went through asks for focus on the Revoke button that now sits where its row was; the
  // request waits until the dialog has gone and the list has been read again, so no button of a row
  // that is leaving gets it. Keep token or Esc return to the button that opened the dialog.
  const [revoking, setRevoking] = useState<AdminToken | null>(null);
  const revokeButtons = useRef(new Map<string, HTMLButtonElement>());
  const searchField = useRef<HTMLInputElement>(null);
  const openedFor = useRef<string | null>(null);
  const focusRequest = useRef<{ index: number; dialogGone: boolean } | null>(null);
  const settled = !query.isFetching;
  const settledNow = useRef(settled);
  settledNow.current = settled;
  const latestTokens = useRef(tokens);
  latestTokens.current = tokens;

  function setRevokeButton(id: string, button: HTMLButtonElement | null) {
    if (button) revokeButtons.current.set(id, button);
    else revokeButtons.current.delete(id);
  }

  // The row that now sits where the revoked one was, else the last row with a button, else the
  // search field. A revoked row stays under Revoked and All statuses but has no button, so it is
  // skipped by the same rule.
  function applyFocusRequest() {
    const request = focusRequest.current;
    if (!request?.dialogGone || !settledNow.current) return;
    focusRequest.current = null;
    const ids = latestTokens.current.filter((x) => x.status !== "revoked").map((x) => x.id);
    const id = ids[request.index] ?? ids.at(-1);
    const button = id ? revokeButtons.current.get(id) : undefined;
    (button ?? searchField.current)?.focus();
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: data is the trigger: the rows may have changed
  useEffect(() => {
    applyFocusRequest();
  }, [settled, query.data]);

  function openRevoke(token: AdminToken) {
    openedFor.current = token.id;
    setRevoking(token);
  }

  function revokeDone() {
    // The rows as they are now, not as they were when the request started: the list may have moved.
    const live = latestTokens.current.filter((x) => x.status !== "revoked");
    focusRequest.current = {
      index: Math.max(
        0,
        live.findIndex((x) => x.id === openedFor.current),
      ),
      dialogGone: false,
    };
    setRevoking(null);
  }

  function revokeCloseAutoFocus(event: Event) {
    event.preventDefault();
    const request = focusRequest.current;
    if (request) {
      request.dialogGone = true;
      applyFocusRequest();
      return;
    }
    const own = openedFor.current ? revokeButtons.current.get(openedFor.current) : undefined;
    (own ?? searchField.current)?.focus();
  }

  const loaded = query.data !== undefined;
  const failed = query.isError && !loaded;
  const filtered = !!search.status || !!search.kind || !!search.q;
  const answered = loaded && !stale && tokens.length === 0;
  const noMatch = answered && filtered;
  const empty = answered && !filtered;
  // Whether API tokens are on, as the last page read says. The list works either way.
  const off = pages.at(-1)?.apiTokensEnabled === false;

  return (
    <div className="flex flex-col gap-4">
      {off ? (
        <Alert variant="warning">
          <TriangleAlert aria-hidden="true" />
          <AlertTitle>{t("tokens.off.title")}</AlertTitle>
          <AlertDescription>
            <p>{t("adminTokens.off.body")}</p>
            <Link
              to="/settings/general"
              hash="api-tokens"
              className="rounded-sm text-accent-ink underline-offset-2 hover:underline max-md:inline-flex max-md:min-h-11 max-md:items-center"
            >
              {t("adminTokens.off.link")}
            </Link>
          </AlertDescription>
        </Alert>
      ) : null}

      <Toolbar
        search={search}
        text={text}
        onText={setText}
        onChange={change}
        onClear={clear}
        searchRef={searchField}
      />

      {loaded && tokens.length > 0 ? (
        <p role="status" className="text-sm text-muted-foreground tabular-nums">
          {t(more ? "adminTokens.captionMore" : "adminTokens.caption", { count: tokens.length })}
        </p>
      ) : null}

      {failed ? (
        <Alert variant="destructive">
          <AlertTitle>{t("adminTokens.loadFailed")}</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("adminTokens.loadFailedBody")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="max-md:h-11"
              disabled={query.isFetching}
              onClick={() => void query.refetch()}
            >
              {query.isFetching ? <Spinner aria-hidden="true" /> : null}
              {t("adminTokens.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {empty ? (
        <Empty className="border">
          <EmptyHeader>
            <EmptyMedia variant="icon">
              <Braces aria-hidden="true" />
            </EmptyMedia>
            <EmptyTitle>{t("adminTokens.empty.title")}</EmptyTitle>
            <EmptyDescription>{t("adminTokens.empty.body")}</EmptyDescription>
          </EmptyHeader>
        </Empty>
      ) : null}

      {noMatch ? (
        <Empty className="border">
          <EmptyHeader>
            <EmptyTitle role="heading" aria-level={2} className="text-base">
              {t("adminTokens.noMatch.title")}
            </EmptyTitle>
            <EmptyDescription>{t("adminTokens.noMatch.body")}</EmptyDescription>
          </EmptyHeader>
          <EmptyContent>
            <Button type="button" variant="outline" className="max-md:h-11" onClick={clear}>
              {t("adminTokens.filters.clear")}
            </Button>
          </EmptyContent>
        </Empty>
      ) : null}

      {!failed && !noMatch && !empty ? (
        <div
          ref={wrapper}
          className="relative max-h-[calc(100dvh-18rem)] overflow-x-auto overflow-y-auto rounded-xl ring-1 ring-foreground/10"
        >
          {loaded ? null : (
            <span role="status" className="sr-only">
              {t("adminTokens.loading")}
            </span>
          )}
          <table
            data-slot="table"
            aria-busy={stale || !loaded || undefined}
            aria-label={t("adminTokens.tableLabel")}
            className={cn("w-full caption-bottom text-sm", stale && "opacity-60")}
          >
            <TableHeader>
              <TableRow className={cn(ROW, "hover:bg-transparent")}>
                {COLUMNS.map((c) => (
                  <TableHead
                    key={c.id}
                    className={cn(
                      "sticky top-0 z-10 h-12 bg-muted px-3 text-xs font-semibold whitespace-nowrap text-muted-foreground",
                      shownFrom(c),
                      // Pinned to the right edge under 768px, above the cells that scroll under it.
                      c.id === "actions" && `right-0 z-20 text-right ${PINNED}`,
                    )}
                  >
                    {t(`adminTokens.columns.${c.id}`)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {!loaded
                ? Array.from({ length: SKELETON_ROWS }, (_, i) => (
                    // Placeholder rows have no identity of their own.
                    // biome-ignore lint/suspicious/noArrayIndexKey: static skeleton rows
                    <TableRow key={i} className={ROW}>
                      {COLUMNS.map((c) => (
                        <TableCell key={c.id} className={cn(CELL, shownFrom(c))}>
                          <Skeleton className="h-4 w-24" aria-hidden="true" />
                        </TableCell>
                      ))}
                    </TableRow>
                  ))
                : tokens.map((token) => (
                    <TableRow
                      key={token.id}
                      className={cn(
                        ROW,
                        "group/row",
                        token.status !== "active" && "text-muted-foreground",
                      )}
                    >
                      {COLUMNS.map((c) => (
                        <TableCell
                          key={c.id}
                          className={cn(
                            c.tall?.(token) ? TALL_CELL : CELL,
                            shownFrom(c),
                            c.className,
                          )}
                        >
                          {c.cell(token, t, rowActions)}
                        </TableCell>
                      ))}
                    </TableRow>
                  ))}
            </TableBody>
          </table>
        </div>
      ) : null}

      {query.isFetchNextPageError ? (
        <Alert variant="destructive">
          <AlertTitle>{t("adminTokens.loadMoreFailed")}</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            <span>{t("adminTokens.loadMoreFailedBody")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="max-md:h-11"
              onClick={() => void query.fetchNextPage()}
            >
              {t("adminTokens.retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {more && !query.isFetchNextPageError ? (
        <div className="flex justify-center">
          <Button
            type="button"
            variant="outline"
            disabled={query.isFetchingNextPage || stale}
            onClick={() => void query.fetchNextPage()}
            className="max-md:h-11"
          >
            {query.isFetchingNextPage ? <Spinner aria-hidden="true" /> : null}
            {t("audit.loadMore")}
          </Button>
        </div>
      ) : null}

      <AdminRevokeTokenDialog
        token={revoking}
        onClose={() => setRevoking(null)}
        onDone={revokeDone}
        onCloseAutoFocus={revokeCloseAutoFocus}
      />
    </div>
  );
}
