/**
 * Mirror of `shared.ApprovalPatternStartAnchored` (internal/proxy/shared/
 * approval.go): a pattern whose first token, after optional inline flag
 * groups such as `(?i)` and group openers such as `(`, `(?:` or `(?P<name>`,
 * is a start anchor (`^` or `\A`).
 *
 * Such a pattern only sees the first statement of a SQL Server batch, an
 * Oracle PL/SQL block or a PostgreSQL CTE, so a matching statement placed
 * later is not held. The validate-patterns endpoint returns the same check as
 * a `warning`; this copy lets the form flag a saved definition as soon as it
 * opens, before anyone clicks "Test patterns".
 */
const START_ANCHOR =
  /^(?:\(\?[a-zA-Z-]*\)|\((?:\?(?:[a-zA-Z-]*:|P?<[A-Za-z0-9_]*>))?)*(?:\^|\\A)/;

export function isStartAnchoredPattern(pattern: string): boolean {
  return START_ANCHOR.test(pattern.trim());
}

/** Shown when the API result carries no warning text of its own. */
export const START_ANCHORED_WARNING =
  "anchored at the start (^): it only sees the first statement of a SQL Server batch, an Oracle PL/SQL block or a PostgreSQL CTE, so a matching statement placed later is not held. Use word boundaries instead, e.g. (?i)\\bDELETE\\s+FROM\\b";
