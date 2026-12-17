-- One row per approval level a grant request has collected. A request whose
-- server and server groups both name access approvers needs one approval from
-- each level before the grant is issued; until then it stays `pending` (the
-- grant_requests status CHECK is unchanged). Recorded approvals are facts:
-- approver-list edits never rewrite them.
--
-- approved_by mirrors grant_requests.decided_by (a plain reference to users).
CREATE TABLE grant_request_approvals (
    uid               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    grant_request_uid UUID NOT NULL REFERENCES grant_requests(uid) ON DELETE CASCADE,
    level             TEXT NOT NULL CHECK (level IN ('server', 'server_group')),
    approved_by       UUID NOT NULL REFERENCES users(uid),
    approver_role     TEXT NOT NULL CHECK (approver_role IN
                        ('server_approver', 'server_group_approver', 'admin')),
    approved_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (grant_request_uid, level)
);
