import { Badge } from "@/components/ui/badge";

interface DynamicSQLBadgeProps {
  dynamicSql?: string | null;
  testId: string;
}

/**
 * One line, shared by the badge's tooltip and the query page: what the marker
 * means, and what it does not.
 */
export const DYNAMIC_SQL_EXPLANATION =
  "This statement runs SQL built at run time (EXEC(@v), EXECUTE IMMEDIATE v, PREPARE s FROM @v) that dbbat could not read. It is not a verdict: ordinary application code does this. The block_opaque_dynamic_sql control refuses exactly these statements.";

// Flags a statement whose dynamic SQL dbbat could not read. Outline, not a
// warning colour: it is a fact about the statement ("dbbat could not read what
// ran"), never "this is suspicious". Renders nothing for an unmarked row —
// which includes every row written before the marker existed.
export function DynamicSQLBadge({ dynamicSql, testId }: DynamicSQLBadgeProps) {
  if (dynamicSql !== "opaque") return null;

  return (
    <Badge variant="outline" data-testid={testId} title={DYNAMIC_SQL_EXPLANATION}>
      Dynamic SQL
    </Badge>
  );
}
