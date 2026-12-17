import type { GrantRequest } from "@/api";

/**
 * The hats a viewer can wear over a pending decision, as the API reports them
 * in `approver_role` on a grant request or a held query.
 *
 * An `approver_role` the map has no entry for — the empty string — means "you
 * may see this but not decide it": most often your own request or your own
 * held statement, neither of which anyone may resolve for themselves.
 *
 * Labels live here rather than next to either screen because both render the
 * same vocabulary, and the whole point of showing a hat is that it means the
 * same thing wherever it appears.
 */
export const APPROVER_HAT: Record<string, { label: string; hint: string }> = {
  admin: {
    label: "admin",
    hint: "You are an admin, so you can decide anything — except your own requests and your own held statements.",
  },
  definition_approver: {
    label: "definition approver",
    hint: "You are in one of the approver groups named on the grant definition this session's grant came from. That list wins over the server's own approvers.",
  },
  server_approver: {
    label: "server approver",
    hint: "You are in one of the approver groups named on the target server itself (for a held query, also those of its server groups when the server names none).",
  },
  server_group_approver: {
    label: "server group approver",
    hint: "You are in one of the access approver groups named on a server group holding the target server. When the server names its own approvers too, a request needs one approval from each level.",
  },
};

/** Human name of a grant request approval level. */
export const APPROVAL_LEVEL_LABEL: Record<string, string> = {
  server: "Server",
  server_group: "Server group",
};

type ApprovalLevel = NonNullable<GrantRequest["approval_levels"]>[number];

/** The names of a level's approver groups, comma-separated. */
export function levelGroupNames(level: ApprovalLevel): string {
  return (level.approver_user_groups ?? []).map((g) => g.name).join(", ");
}

/**
 * The levels a request is still waiting on, by their approver groups — what
 * the grant-requests page shows an approver whose own level is recorded.
 */
export function waitingFor(request: GrantRequest): string {
  return (request.approval_levels ?? [])
    .filter((l) => !l.approved_by)
    .map((l) => levelGroupNames(l) || APPROVAL_LEVEL_LABEL[l.level])
    .join(" and ");
}
