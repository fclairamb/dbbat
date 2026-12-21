export const SQL_TRUNCATED_MESSAGE =
  "Statement truncated to 8 KB: the full text was matched but is not shown.";

interface SQLTruncatedNoticeProps {
  truncated?: boolean | null;
  testId: string;
}

// Tells whoever decides on a held statement that the text above is only its
// first 8 KB: the approval patterns saw the rest, the screen does not. Renders
// nothing for a statement that was shown whole.
export function SQLTruncatedNotice({
  truncated,
  testId,
}: SQLTruncatedNoticeProps) {
  if (!truncated) return null;

  return (
    <span
      data-testid={testId}
      className="mt-1 block text-xs text-amber-700 dark:text-amber-400"
    >
      {SQL_TRUNCATED_MESSAGE}
    </span>
  );
}
