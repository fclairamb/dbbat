import { useEffect, useRef, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { MultiSelect } from "@/components/shared/MultiSelect";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { X } from "lucide-react";
import { normalizeRelativeDuration } from "@/lib/relative-time";

/**
 * The bar only ever needs a uid and a display label from each option list, so
 * it asks for exactly that rather than for the full API types. `useDatabases`
 * in particular returns a union — a non-admin sees a narrower server payload —
 * and demanding the wide member here would make the bar unusable for them.
 */
type NamedOption = { uid: string; name: string };
type UserOption = { uid: string; username: string };

/**
 * The filter state both observability listings carry in their URL search
 * params. Every field maps 1:1 to a query parameter the API applies
 * **server-side** — nothing here narrows an already-fetched page.
 */
export type ObservabilityFilters = {
  user_id?: string;
  database_id?: string;
  server_group_uid?: string;
  grant_definition_uid?: string;
  /**
   * The exact grant *instance*. Deliberately has no dropdown — a busy instance
   * has many time-boxed instances per user — and is reached by deep-link from
   * a connection row. It still round-trips through the URL, and the bar shows
   * a clearable chip for it.
   */
  grant_uid?: string;
  /** Comma-separated `approved` / `auto` / `direct`. */
  grant_provenance?: string;
  /** `/queries` only: the per-statement approval-hold outcome. */
  approval_status?: string;
  /**
   * `/queries` only: `opaque` narrows to statements carrying dynamic SQL dbbat
   * could not read — the dry run of `block_opaque_dynamic_sql`. Rows written
   * before the marker existed carry none, so they never match.
   */
  dynamic_sql?: string;
  /**
   * `/connections` only: still-open sessions. `true` or absent — `false` and
   * "no filter" are the same request, so the off state drops the parameter
   * rather than spelling it out.
   */
  active?: true;
  /**
   * `/connections` only: the last 12 hex characters of a connection uid —
   * the "c=" tag dbbat stamps on the upstream application/program name
   * (`pg_stat_activity.application_name` and its four sibling columns). A
   * DBA pastes it straight from there to jump to this connection.
   */
  uid_suffix?: string;
  /**
   * `/queries` only: the `executed_at` window, both ends inclusive. RFC 3339
   * in UTC (what the API parses); the bar shows them in the browser's local
   * time.
   */
  start_time?: string;
  end_time?: string;
  /**
   * `/queries` only: a relative lower bound (`30m`, `1h`, `1d`, `1w`). Kept
   * relative in the URL so a shared "last hour" link stays the last hour; the
   * API hook resolves it to `start_time` on every fetch. Exclusive with
   * `start_time`: setting one clears the other.
   */
  since?: string;
  /**
   * `/queries` only: a case-insensitive substring of the statement's SQL
   * text, matched literally by the API (`%` and `_` are not wildcards).
   */
  q?: string;
};

/** The API refuses a longer `q` with 400. */
const MAX_QUERY_TEXT_LENGTH = 500;

/** How long typing must pause before the search text reaches the URL. */
const TEXT_SEARCH_DEBOUNCE_MS = 300;

/** Radix Select has no empty value, so "no filter" needs a sentinel. */
const ANY = "__any__";

/**
 * A bare 12-hex-character uid suffix, or the "c=" tag pasted verbatim out of
 * a pg_stat_activity row (or its MySQL/Oracle/MSSQL/Mongo equivalent) —
 * `dbbat/0.28.1 @florent c=3f9a1c7b2e4d for psql` and `3f9a1c7b2e4d` both
 * extract to `3f9a1c7b2e4d`. Whitespace around either form is ignored.
 * Returns null when the input matches neither shape, so the caller can
 * refuse it the same way the API does rather than sending a query the store
 * will reject.
 */
export function extractUidSuffix(raw: string): string | null {
  const trimmed = raw.trim();

  const tagMatch = /c=([0-9a-f]{12})\b/i.exec(trimmed);
  if (tagMatch) {
    return tagMatch[1].toLowerCase();
  }

  if (/^[0-9a-f]{12}$/i.test(trimmed)) {
    return trimmed.toLowerCase();
  }

  return null;
}

function UidSuffixSearch({
  value,
  onSubmit,
}: {
  value?: string;
  onSubmit: (uidSuffix: string | undefined) => void;
}) {
  // Local draft, committed on submit — a filter this specific should not
  // fire a request per keystroke, unlike the selects beside it. The URL
  // stays the source of truth for the *committed* value: the parent remounts
  // this component (via `key`) whenever it changes from outside, so a
  // browser back/forward or a shared link resets the draft without an
  // effect syncing prop to state.
  const [draft, setDraft] = useState(value ?? "");
  const [invalid, setInvalid] = useState(false);

  const submit = () => {
    if (draft.trim() === "") {
      setInvalid(false);
      onSubmit(undefined);

      return;
    }

    const suffix = extractUidSuffix(draft);
    if (!suffix) {
      setInvalid(true);

      return;
    }

    setInvalid(false);
    onSubmit(suffix);
  };

  return (
    <div className="space-y-1">
      <Label htmlFor="filter-uid-suffix" className="text-xs text-muted-foreground">
        Find by connection uid
      </Label>
      <form
        className="flex items-center gap-1"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        <Input
          id="filter-uid-suffix"
          data-testid="filter-uid-suffix"
          placeholder="c=3f9a1c7b2e4d or 3f9a1c7b2e4d"
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          className="h-9 w-56 font-mono text-sm"
          aria-invalid={invalid}
        />
        <Button type="submit" variant="secondary" size="sm" data-testid="filter-uid-suffix-submit">
          Find
        </Button>
      </form>
      {invalid && (
        <p className="text-xs text-destructive" data-testid="filter-uid-suffix-error">
          Enter a 12-character uid suffix, or paste the &quot;c=&quot; tag.
        </p>
      )}
    </div>
  );
}

/**
 * RFC 3339 (the URL and the API) to the `YYYY-MM-DDTHH:mm` a
 * `datetime-local` input takes, in the browser's local time zone. An
 * unparsable URL value shows as empty rather than throwing.
 */
function toLocalInputValue(iso?: string): string {
  if (!iso) {
    return "";
  }

  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return "";
  }

  const pad = (n: number) => String(n).padStart(2, "0");

  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

/**
 * The reverse of toLocalInputValue. `end` widens the minute to its last
 * millisecond: the input has minute precision and the API bound is
 * inclusive, so "to 12:00" must keep a statement run at 12:00:30.
 */
function fromLocalInputValue(value: string, end = false): string | undefined {
  if (!value) {
    return undefined;
  }

  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return undefined;
  }

  if (end) {
    date.setSeconds(59, 999);
  }

  return date.toISOString();
}

function TimeRangeInput({
  id,
  label,
  value,
  end = false,
  onValueChange,
}: {
  id: string;
  label: string;
  value?: string;
  end?: boolean;
  onValueChange: (next: string | undefined) => void;
}) {
  return (
    <div className="space-y-1">
      <Label htmlFor={id} className="text-xs text-muted-foreground">
        {label}
      </Label>
      <Input
        id={id}
        data-testid={id}
        type="datetime-local"
        className="h-9 w-[200px]"
        value={toLocalInputValue(value)}
        onChange={(e) => onValueChange(fromLocalInputValue(e.target.value, end))}
      />
    </div>
  );
}

function TextSearchInput({
  value,
  onSubmit,
}: {
  value?: string;
  onSubmit: (q: string | undefined) => void;
}) {
  // Local draft, committed after a pause in typing rather than per keystroke.
  // Unlike the other drafts of this bar it is not remounted via `key` when the
  // committed value changes: committing *is* such a change here, and a remount
  // would drop the focus mid-typing. An outside change (back/forward, a shared
  // link, "Clear filters") is picked up during render instead.
  const [draft, setDraft] = useState(value ?? "");
  const [committed, setCommitted] = useState(value);
  if (committed !== value) {
    setCommitted(value);
    if (draft.trim() !== (value ?? "")) {
      setDraft(value ?? "");
    }
  }

  // The parent hands a new callback on every render (an auto-refresh is
  // one): a ref keeps it from restarting the debounce timer.
  const onSubmitRef = useRef(onSubmit);
  useEffect(() => {
    onSubmitRef.current = onSubmit;
  }, [onSubmit]);

  useEffect(() => {
    const next = draft.trim();
    if (next === (value ?? "")) {
      return;
    }

    const timer = setTimeout(
      () => onSubmitRef.current(next === "" ? undefined : next),
      TEXT_SEARCH_DEBOUNCE_MS,
    );

    return () => clearTimeout(timer);
  }, [draft, value]);

  return (
    <div className="space-y-1">
      <Label htmlFor="queries-search-input" className="text-xs text-muted-foreground">
        Statement contains
      </Label>
      <Input
        id="queries-search-input"
        data-testid="queries-search-input"
        type="search"
        placeholder="e.g. FROM users"
        value={draft}
        maxLength={MAX_QUERY_TEXT_LENGTH}
        onChange={(e) => setDraft(e.target.value)}
        className="h-9 w-64 font-mono text-sm"
      />
    </div>
  );
}

const RELATIVE_PRESETS = ["1h", "1d", "1w"];

function RelativeRangeInput({
  value,
  onSubmit,
}: {
  value?: string;
  onSubmit: (since: string | undefined) => void;
}) {
  // Local draft, committed on submit — same reasoning as UidSuffixSearch:
  // "1" on its way to "1d" must not fire a request. Remounted via `key`
  // when the committed value changes from outside.
  const [draft, setDraft] = useState(value ?? "");
  const [invalid, setInvalid] = useState(false);

  const submit = () => {
    if (draft.trim() === "") {
      setInvalid(false);
      onSubmit(undefined);

      return;
    }

    const since = normalizeRelativeDuration(draft);
    if (!since) {
      setInvalid(true);

      return;
    }

    setInvalid(false);
    onSubmit(since);
  };

  return (
    <div className="space-y-1">
      <Label htmlFor="filter-since" className="text-xs text-muted-foreground">
        Last
      </Label>
      <form
        className="flex items-center gap-1"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
      >
        <Input
          id="filter-since"
          data-testid="filter-since"
          placeholder="1h, 1d, 1w"
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          // Blurring an untouched field must not navigate: any filter
          // change drops the pagination cursor.
          onBlur={() => {
            if (draft.trim() !== (value ?? "")) {
              submit();
            }
          }}
          className="h-9 w-24 font-mono text-sm"
          aria-invalid={invalid}
        />
        {RELATIVE_PRESETS.map((preset) => (
          <Button
            key={preset}
            type="button"
            size="sm"
            variant={value === preset ? "default" : "outline"}
            data-testid={`filter-since-${preset}`}
            onClick={() => onSubmit(value === preset ? undefined : preset)}
          >
            {preset}
          </Button>
        ))}
      </form>
      {invalid && (
        <p className="text-xs text-destructive" data-testid="filter-since-error">
          Use a number and m, h, d or w — e.g. 30m, 1h, 1d, 1w.
        </p>
      )}
    </div>
  );
}

const PROVENANCE_OPTIONS = [
  { value: "approved", label: "Approved by a human" },
  { value: "auto", label: "Auto-approved" },
  { value: "direct", label: "Directly issued" },
];

const APPROVAL_STATUS_OPTIONS = [
  { value: "pending", label: "Pending" },
  { value: "approved", label: "Approved" },
  { value: "denied", label: "Denied" },
  { value: "abandoned", label: "Abandoned" },
];

// The API accepts `opaque` only; the label says what it selects, in words.
const DYNAMIC_SQL_OPTIONS = [{ value: "opaque", label: "Unreadable by dbbat" }];

function FilterSelect({
  id,
  label,
  value,
  onValueChange,
  placeholder,
  options,
  testId,
}: {
  id: string;
  label: string;
  value?: string;
  onValueChange: (next: string | undefined) => void;
  placeholder: string;
  options: { value: string; label: string }[];
  testId: string;
}) {
  return (
    <div className="space-y-1">
      <Label htmlFor={id} className="text-xs text-muted-foreground">
        {label}
      </Label>
      <Select
        value={value ?? ANY}
        onValueChange={(next) => onValueChange(next === ANY ? undefined : next)}
      >
        <SelectTrigger id={id} className="w-[180px]" data-testid={testId}>
          <SelectValue placeholder={placeholder} />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value={ANY}>{placeholder}</SelectItem>
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {option.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

/**
 * The filter bar shared by `/app/connections` and `/app/queries`.
 *
 * It is a pure controlled component: it never fetches and never holds state.
 * The route owns the values (they live in the URL search params so a filtered
 * view is shareable and the back button works) and is responsible for clearing
 * the pagination cursor on every change — a cursor taken from one result set is
 * meaningless against another and would silently hide the head of the list.
 *
 * Grant provenance and approval status are kept visually apart on purpose:
 * provenance says which *access* the session ran under, approval status says
 * which individual *statements* a second human released. Conflating them is
 * the single most likely misreading of this screen.
 */
export function ObservabilityFilterBar({
  filters,
  onChange,
  users,
  databases,
  serverGroups,
  grantDefinitions,
  showApprovalStatus = false,
  showDynamicSQL = false,
  showActive = false,
  showUidSuffix = false,
  showTimeRange = false,
  showTextSearch = false,
}: {
  filters: ObservabilityFilters;
  /** Applies a partial change. The route merges it and resets the cursor. */
  onChange: (patch: ObservabilityFilters) => void;
  users?: UserOption[];
  databases?: NamedOption[];
  serverGroups?: NamedOption[];
  grantDefinitions?: NamedOption[];
  showApprovalStatus?: boolean;
  /** `/queries` only: a per-statement marker, like the approval hold. */
  showDynamicSQL?: boolean;
  /** `/connections` only: a statement has no open/closed state. */
  showActive?: boolean;
  /** `/connections` only: a statement has no uid of its own to search by. */
  showUidSuffix?: boolean;
  /** `/queries` only: the connections listing has no time filter in the API. */
  showTimeRange?: boolean;
  /** `/queries` only: search the statements' SQL text. */
  showTextSearch?: boolean;
}) {
  const provenance = filters.grant_provenance
    ? filters.grant_provenance.split(",").filter(Boolean)
    : [];

  const hasAny =
    Boolean(filters.active) ||
    Boolean(filters.user_id) ||
    Boolean(filters.database_id) ||
    Boolean(filters.server_group_uid) ||
    Boolean(filters.grant_definition_uid) ||
    Boolean(filters.grant_uid) ||
    provenance.length > 0 ||
    Boolean(filters.approval_status) ||
    Boolean(filters.dynamic_sql) ||
    Boolean(filters.uid_suffix) ||
    Boolean(filters.start_time) ||
    Boolean(filters.end_time) ||
    Boolean(filters.since) ||
    Boolean(filters.q);

  const clearAll = () =>
    onChange({
      active: undefined,
      user_id: undefined,
      database_id: undefined,
      server_group_uid: undefined,
      grant_definition_uid: undefined,
      grant_uid: undefined,
      grant_provenance: undefined,
      approval_status: undefined,
      dynamic_sql: undefined,
      uid_suffix: undefined,
      start_time: undefined,
      end_time: undefined,
      since: undefined,
      q: undefined,
    });

  return (
    <div
      className="rounded-lg border bg-card p-4 space-y-3"
      data-testid="observability-filters"
    >
      <div className="flex flex-wrap items-end gap-4">
        {showTextSearch && (
          <TextSearchInput value={filters.q} onSubmit={(q) => onChange({ q })} />
        )}

        <FilterSelect
          id="filter-user"
          label="User"
          testId="filter-user"
          placeholder="Any user"
          value={filters.user_id}
          onValueChange={(user_id) => onChange({ user_id })}
          options={(users ?? []).map((u) => ({
            value: u.uid,
            label: u.username,
          }))}
        />

        {/* Labelled "Server": the API parameter is `database_id` for
            historical reasons, but the thing being picked is a server. */}
        <FilterSelect
          id="filter-server"
          label="Server"
          testId="filter-server"
          placeholder="Any server"
          value={filters.database_id}
          onValueChange={(database_id) => onChange({ database_id })}
          options={(databases ?? []).map((d) => ({
            value: d.uid,
            label: d.name,
          }))}
        />

        <FilterSelect
          id="filter-server-group"
          label="Server group"
          testId="filter-server-group"
          placeholder="Any group"
          value={filters.server_group_uid}
          onValueChange={(server_group_uid) => onChange({ server_group_uid })}
          options={(serverGroups ?? []).map((g) => ({
            value: g.uid,
            label: g.name,
          }))}
        />

        {/* The *policy*, not the instance: the server matches it across the
            definition's whole lineage, so picking today's version still finds
            sessions that ran under an earlier one. */}
        <FilterSelect
          id="filter-grant-definition"
          label="Grant policy"
          testId="filter-grant-definition"
          placeholder="Any policy"
          value={filters.grant_definition_uid}
          onValueChange={(grant_definition_uid) =>
            onChange({ grant_definition_uid })
          }
          options={(grantDefinitions ?? []).map((d) => ({
            value: d.uid,
            label: d.name,
          }))}
        />

        {showApprovalStatus && (
          <FilterSelect
            id="filter-approval-status"
            label="Approval hold"
            testId="filter-approval-status"
            placeholder="Any statement"
            value={filters.approval_status}
            onValueChange={(approval_status) => onChange({ approval_status })}
            options={APPROVAL_STATUS_OPTIONS}
          />
        )}

        {showDynamicSQL && (
          <FilterSelect
            id="filter-dynamic-sql"
            label="Dynamic SQL"
            testId="filter-dynamic-sql"
            placeholder="Any statement"
            value={filters.dynamic_sql}
            onValueChange={(dynamic_sql) => onChange({ dynamic_sql })}
            options={DYNAMIC_SQL_OPTIONS}
          />
        )}

        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">
            Grant provenance
          </Label>
          <MultiSelect
            options={PROVENANCE_OPTIONS}
            selected={provenance}
            onChange={(next) =>
              onChange({
                grant_provenance: next.length > 0 ? next.join(",") : undefined,
              })
            }
            testId="filter-grant-provenance"
          />
        </div>

        {showTimeRange && (
          <>
            <RelativeRangeInput
              key={filters.since ?? ""}
              value={filters.since}
              onSubmit={(since) =>
                onChange(since ? { since, start_time: undefined } : { since })
              }
            />
            <TimeRangeInput
              id="filter-start-time"
              label="From"
              value={filters.start_time}
              onValueChange={(start_time) =>
                onChange(start_time ? { start_time, since: undefined } : { start_time })
              }
            />
            <TimeRangeInput
              id="filter-end-time"
              label="To"
              value={filters.end_time}
              end
              onValueChange={(end_time) => onChange({ end_time })}
            />
          </>
        )}

        {/* Lives here rather than beside the page title because it is a
            server-side filter exactly like the selects next to it — the page
            used to have two filtering mechanisms that looked unrelated and,
            worse, behaved differently. The id is kept as `showActive`: it is
            what the URL-round-trip tests locate. */}
        {showActive && (
          <div className="space-y-1">
            <Label className="text-xs text-muted-foreground">
              Session state
            </Label>
            <div className="flex h-9 items-center gap-2">
              <Switch
                id="showActive"
                data-testid="filter-active"
                checked={Boolean(filters.active)}
                onCheckedChange={(checked) =>
                  onChange({ active: checked ? true : undefined })
                }
              />
              <Label htmlFor="showActive" className="text-sm font-normal">
                Active only
              </Label>
            </div>
          </div>
        )}

        {showUidSuffix && (
          <UidSuffixSearch
            // Remounts (clearing any in-progress draft) whenever the
            // committed value changes from outside — a browser back/forward
            // or a shared link — instead of an effect syncing prop to state.
            key={filters.uid_suffix ?? ""}
            value={filters.uid_suffix}
            onSubmit={(uid_suffix) => onChange({ uid_suffix })}
          />
        )}
      </div>

      {(filters.grant_uid || hasAny) && (
        <div className="flex flex-wrap items-center gap-2">
          {filters.grant_uid && (
            <Badge variant="secondary" className="gap-1">
              Grant {filters.grant_uid.slice(0, 8)}
              <Button
                variant="ghost"
                size="sm"
                className="h-4 w-4 p-0 hover:bg-transparent"
                onClick={() => onChange({ grant_uid: undefined })}
                data-testid="filter-grant-uid-clear"
                aria-label="Clear grant filter"
              >
                <X className="h-3 w-3" />
              </Button>
            </Badge>
          )}
          {filters.uid_suffix && (
            <Badge variant="secondary" className="gap-1">
              uid ends in {filters.uid_suffix}
              <Button
                variant="ghost"
                size="sm"
                className="h-4 w-4 p-0 hover:bg-transparent"
                onClick={() => onChange({ uid_suffix: undefined })}
                data-testid="filter-uid-suffix-clear"
                aria-label="Clear uid suffix filter"
              >
                <X className="h-3 w-3" />
              </Button>
            </Badge>
          )}
          {hasAny && (
            <Button
              variant="ghost"
              size="sm"
              onClick={clearAll}
              data-testid="filter-clear-all"
            >
              Clear filters
            </Button>
          )}
        </div>
      )}
    </div>
  );
}
