/**
 * Relative time windows for the observability filters: `30m`, `1h`, `1d`,
 * `2w`. Kept relative in the URL (not resolved to a timestamp) so a shared or
 * bookmarked "last hour" link still means the last hour when it is opened.
 */

const UNIT_MS: Record<string, number> = {
  m: 60_000,
  h: 3_600_000,
  d: 86_400_000,
  w: 604_800_000,
};

const RELATIVE_RE = /^(\d+)\s*([mhdw])$/i;

/** Normalizes a relative window (`" 1H "` → `"1h"`), or null if not one. */
export function normalizeRelativeDuration(raw: string): string | null {
  const match = RELATIVE_RE.exec(raw.trim());
  if (!match) {
    return null;
  }

  const amount = Number(match[1]);
  if (!Number.isSafeInteger(amount) || amount <= 0) {
    return null;
  }

  return `${amount}${match[2].toLowerCase()}`;
}

/** The window's length in milliseconds, or null if it is not a valid one. */
export function relativeDurationMs(raw: string): number | null {
  const normalized = normalizeRelativeDuration(raw);
  if (!normalized) {
    return null;
  }

  const ms = Number(normalized.slice(0, -1)) * UNIT_MS[normalized.slice(-1)];

  return Number.isFinite(ms) ? ms : null;
}

/** RFC 3339 instant `raw` before `now`, or undefined if `raw` is invalid. */
export function relativeStartTime(raw: string, now = Date.now()): string | undefined {
  const ms = relativeDurationMs(raw);
  if (ms === null) {
    return undefined;
  }

  const date = new Date(now - ms);

  return Number.isNaN(date.getTime()) ? undefined : date.toISOString();
}
