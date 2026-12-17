import { CheckCircle2, Clock } from "lucide-react";

import {
  useServerGroups,
  useUserGroups,
  type Database,
  type GrantRequest,
  type PendingGrantRequestCompletion,
} from "@/api";
import { APPROVAL_LEVEL_LABEL, levelGroupNames } from "@/lib/approvers";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";

/**
 * One line per approval level of a grant request: approved by whom and when,
 * or waiting. Empty when no level names approvers (admins decide).
 */
export function ApprovalLevelsCell({ request }: { request: GrantRequest }) {
  const levels = request.approval_levels ?? [];

  if (levels.length === 0) {
    return (
      <span
        className="text-xs text-muted-foreground italic"
        data-testid={`request-approvals-${request.uid}`}
      >
        {request.status === "pending" ? "admin" : "—"}
      </span>
    );
  }

  return (
    <ul className="space-y-1 text-xs" data-testid={`request-approvals-${request.uid}`}>
      {levels.map((level) => (
        <li
          key={level.level}
          className="flex items-start gap-1.5"
          data-testid={`request-approval-level-${request.uid}-${level.level}`}
          data-approved={level.approved_by ? "true" : "false"}
        >
          {level.approved_by ? (
            <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-green-600" />
          ) : (
            <Clock className="h-3.5 w-3.5 shrink-0 text-amber-600" />
          )}
          <span>
            <span className="font-medium">{APPROVAL_LEVEL_LABEL[level.level]}</span>{" "}
            <span className="text-muted-foreground">({levelGroupNames(level)})</span>
            {": "}
            {level.approved_by ? (
              <>
                {level.approved_by_username || "approved"}
                {level.approved_at && (
                  <span className="text-muted-foreground">
                    {" "}
                    · {new Date(level.approved_at).toLocaleString()}
                  </span>
                )}
              </>
            ) : (
              <span className="text-muted-foreground">waiting</span>
            )}
          </span>
        </li>
      ))}
    </ul>
  );
}

/**
 * The approval levels a server's grant requests need, from the server's own
 * access approvers and those of the server groups holding it. Read-only: the
 * server's own list is edited right below, the groups' on their pages.
 */
export function ServerApprovalLevelsBox({
  server,
  accessApprovers,
}: {
  server: Database;
  /** The server's own list as currently edited (unsaved changes included). */
  accessApprovers: string[];
}) {
  const { data: groups = [] } = useServerGroups();
  const { data: userGroups = [] } = useUserGroups();
  const name = (uid: string) => userGroups.find((g) => g.uid === uid)?.name ?? uid.slice(0, 8);

  const holding = groups.filter(
    (g) =>
      (g.member_uids ?? []).includes(server.uid) &&
      (g.access_approver_user_group_uids ?? []).length > 0
  );

  const lines: { level: string; who: string; from: string }[] = [];

  if (accessApprovers.length > 0) {
    lines.push({
      level: "server",
      who: accessApprovers.map(name).join(", "),
      from: "this server",
    });
  }

  if (holding.length > 0) {
    const union = Array.from(
      new Set(holding.flatMap((g) => g.access_approver_user_group_uids ?? []))
    );
    lines.push({
      level: "server_group",
      who: union.map(name).join(", "),
      from: holding.map((g) => g.name).join(", "),
    });
  }

  return (
    <div
      className="rounded-md border bg-muted/40 p-3 text-xs space-y-1"
      data-testid="server-approval-levels"
    >
      {lines.length === 0 ? (
        <p>
          Neither this server nor its server groups name access approvers: an
          admin approves its grant requests.
        </p>
      ) : (
        <>
          <p className="font-medium">
            A grant request for this server needs one approval from each line:
          </p>
          <ul className="space-y-0.5">
            {lines.map((l) => (
              <li key={l.level} data-testid={`server-approval-level-${l.level}`}>
                <span className="font-medium">{APPROVAL_LEVEL_LABEL[l.level]}</span>:{" "}
                {l.who} <span className="text-muted-foreground">(from {l.from})</span>
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}

/**
 * What each member server of a server group needs, with the group's access
 * approver list as currently edited: one row per member.
 */
export function ServerGroupApprovalTable({
  groupUid,
  memberUids,
  accessApprovers,
  servers,
}: {
  groupUid: string;
  memberUids: string[];
  accessApprovers: string[];
  servers: { uid: string; name: string; access_approver_user_group_uids?: string[] }[];
}) {
  const { data: groups = [] } = useServerGroups();
  const { data: userGroups = [] } = useUserGroups();
  const name = (uid: string) => userGroups.find((g) => g.uid === uid)?.name ?? uid.slice(0, 8);

  if (memberUids.length === 0) return null;

  return (
    <div className="space-y-1" data-testid="server-group-approval-table">
      <p className="text-xs font-medium">What each member server's grant requests need</p>
      <div className="overflow-x-auto rounded-md border">
        <table className="w-full text-xs">
          <thead className="bg-muted/40 text-left">
            <tr>
              <th className="p-2">Server</th>
              <th className="p-2">Server level</th>
              <th className="p-2">Server group level</th>
            </tr>
          </thead>
          <tbody>
            {memberUids.map((uid) => {
              const server = servers.find((s) => s.uid === uid);
              const own = server?.access_approver_user_group_uids ?? [];
              const groupLevel = new Set(accessApprovers);
              for (const g of groups) {
                if (g.uid !== groupUid && (g.member_uids ?? []).includes(uid)) {
                  for (const a of g.access_approver_user_group_uids ?? []) groupLevel.add(a);
                }
              }
              const needs =
                own.length === 0 && groupLevel.size === 0 ? "an admin" : null;

              return (
                <tr key={uid} className="border-t" data-testid={`server-group-approval-row-${uid}`}>
                  <td className="p-2">{server?.name ?? uid.slice(0, 8)}</td>
                  <td className="p-2">
                    {own.length > 0 ? own.map(name).join(", ") : <span className="text-muted-foreground">—</span>}
                  </td>
                  <td className="p-2">
                    {needs ? (
                      <span className="text-muted-foreground italic">{needs}</span>
                    ) : groupLevel.size > 0 ? (
                      Array.from(groupLevel).map(name).join(", ")
                    ) : (
                      <span className="text-muted-foreground">—</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}

/**
 * Confirmation before saving an approver-list or membership edit that would
 * complete pending grant requests: the levels they still waited on are gone,
 * so the save issues their grants.
 */
export function CompletionConfirmDialog({
  requests,
  onConfirm,
  onCancel,
}: {
  requests: PendingGrantRequestCompletion[] | null;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  return (
    <AlertDialog open={!!requests && requests.length > 0} onOpenChange={(o) => !o && onCancel()}>
      <AlertDialogContent data-testid="approver-edit-completion-dialog">
        <AlertDialogHeader>
          <AlertDialogTitle>Saving will approve pending requests</AlertDialogTitle>
          <AlertDialogDescription>
            Every approval level these requests still need is already
            approved once this edit is saved, so their grants are issued
            immediately:
          </AlertDialogDescription>
        </AlertDialogHeader>
        <ul className="space-y-1 text-sm" data-testid="approver-edit-completion-list">
          {(requests ?? []).map((r) => (
            <li key={r.uid} data-testid={`approver-edit-completion-${r.uid}`}>
              <span className="font-medium">{r.username}</span> on{" "}
              <span className="font-medium">{r.server_name}</span>
              {r.definition_name && <> with {r.definition_name}</>}
            </li>
          ))}
        </ul>
        <AlertDialogFooter>
          <AlertDialogCancel data-testid="approver-edit-completion-cancel">Cancel</AlertDialogCancel>
          <AlertDialogAction
            data-testid="approver-edit-completion-confirm"
            onClick={(e) => {
              e.preventDefault();
              onConfirm();
            }}
          >
            Save and approve
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
