package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// ErrSelfApproval is returned when a non-admin tries to approve their own
// grant request, at any level. No approver membership overrides it.
var ErrSelfApproval = errors.New("a non-admin cannot approve their own grant request")

// ErrNotGrantRequestApprover is returned when the caller is neither an admin
// nor an approver of any required level of the request.
var ErrNotGrantRequestApprover = errors.New("not an approver of this grant request")

// ErrApprovalLevelAlreadyRecorded is returned when every required level the
// caller belongs to is already approved while another level is still
// outstanding: the request waits on somebody else.
var ErrApprovalLevelAlreadyRecorded = errors.New("your approval levels are already approved; another level is outstanding")

// GrantRequestApprover is who is approving: their uid, the user groups they
// belong to (read by the caller, live), and whether they are an admin.
type GrantRequestApprover struct {
	UserUID       uuid.UUID
	UserGroupUIDs []uuid.UUID
	IsAdmin       bool
}

// GrantRequestApprovalOutcome is the result of one approve call.
type GrantRequestApprovalOutcome struct {
	// Request is the request after the call, its Approvals included.
	Request *GrantRequest
	// Grant is the issued grant when the call completed the request, nil
	// while it is still pending.
	Grant *Grant
	// Completed reports whether the request is now approved.
	Completed bool
	// Recorded are the level approvals this call inserted (none for an admin
	// approving a request no level is required on).
	Recorded []GrantRequestApproval
}

// approverRoleFor is the role recorded for one level: `admin` for an admin,
// otherwise the hat of that level.
func approverRoleFor(level ApprovalLevel, isAdmin bool) string {
	switch {
	case isAdmin:
		return ApproverRoleAdmin
	case level == ApprovalLevelServer:
		return ApproverRoleServerApprover
	default:
		return ApproverRoleServerGroupApprover
	}
}

// OutstandingLevels lists the required levels with no recorded approval.
// Recorded approvals for a level that is no longer required are ignored: they
// never count towards completing the request.
func OutstandingLevels(required []ApprovalLevel, approvals []GrantRequestApproval) []ApprovalLevel {
	recorded := make(map[ApprovalLevel]struct{}, len(approvals))
	for i := range approvals {
		recorded[approvals[i].Level] = struct{}{}
	}

	out := make([]ApprovalLevel, 0, len(required))

	for _, level := range required {
		if _, done := recorded[level]; !done {
			out = append(out, level)
		}
	}

	return out
}

// ApproveGrantRequestAs records the caller's approval of a pending request
// and issues the grant once no required level is outstanding.
//
// Everything is decided inside one transaction holding the request row lock,
// which is what serializes two approvers clicking at once:
//
//  1. the request must be pending, and a non-admin may not approve their own
//     (ErrSelfApproval);
//  2. the live definition must still be active (ErrDefinitionInactive);
//  3. the required levels are resolved **live** off the target server and its
//     groups — a level being required when it names at least one approver
//     group;
//  4. the caller records every outstanding level they belong to (an admin:
//     every outstanding level, with role `admin`);
//  5. when nothing required is outstanding, the grant is materialized exactly
//     like an approval always was, decided_by = the caller.
//
// No required level at all means admins only: a non-admin gets
// ErrNotGrantRequestApprover. A non-admin whose levels are all recorded while
// another is outstanding gets ErrApprovalLevelAlreadyRecorded.
func (s *Store) ApproveGrantRequestAs(
	ctx context.Context, uid uuid.UUID, approver GrantRequestApprover,
) (*GrantRequestApprovalOutcome, error) {
	var outcome *GrantRequestApprovalOutcome

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error

		outcome, err = approveGrantRequestInTx(ctx, tx, uid, approver)

		return err
	})
	if err != nil {
		return nil, err
	}

	return outcome, nil
}

func approveGrantRequestInTx(
	ctx context.Context, tx bun.IDB, uid uuid.UUID, approver GrantRequestApprover,
) (*GrantRequestApprovalOutcome, error) {
	req, err := lockPendingGrantRequest(ctx, tx, uid)
	if err != nil {
		return nil, err
	}

	if !approver.IsAdmin && req.UserID == approver.UserUID {
		return nil, ErrSelfApproval
	}

	def, err := lockLiveRequestDefinition(ctx, tx, req)
	if err != nil {
		return nil, err
	}

	if !def.IsActive {
		return nil, ErrDefinitionInactive
	}

	byServer, err := resolveServerApproverLevels(ctx, tx, []uuid.UUID{req.DatabaseID}, ApproverKindAccess)
	if err != nil {
		return nil, err
	}

	// An absent server (deleted since) reads as the zero value: no level is
	// required, admins only — the fail-closed answer.
	levels := byServer[req.DatabaseID]

	approvals, err := loadGrantRequestApprovals(ctx, tx, []uuid.UUID{req.UID})
	if err != nil {
		return nil, err
	}

	req.Approvals = approvals[req.UID]

	required := levels.Required()
	outstanding := OutstandingLevels(required, req.Approvals)

	mine, err := levelsToRecord(levels, required, outstanding, approver)
	if err != nil {
		return nil, err
	}

	recorded := make([]GrantRequestApproval, 0, len(mine))

	for _, level := range mine {
		row := GrantRequestApproval{
			GrantRequestUID: req.UID,
			Level:           level,
			ApprovedBy:      approver.UserUID,
			ApproverRole:    approverRoleFor(level, approver.IsAdmin),
		}

		if _, err := tx.NewInsert().Model(&row).Returning("*").Exec(ctx); err != nil {
			return nil, fmt.Errorf("record level approval: %w", err)
		}

		recorded = append(recorded, row)
	}

	req.Approvals = append(req.Approvals, recorded...)
	outcome := &GrantRequestApprovalOutcome{Request: req, Recorded: recorded}

	if len(outstanding) > len(mine) {
		// Another level is still outstanding: the request stays pending.
		req.Definition = def

		return outcome, nil
	}

	decidedBy := approver.UserUID

	grant, err := materializeGrantRequest(ctx, tx, req, def, &decidedBy, approver.UserUID)
	if err != nil {
		return nil, err
	}

	outcome.Grant = grant
	outcome.Completed = true

	return outcome, nil
}

// levelsToRecord decides which outstanding levels the caller's approval
// covers, or why it covers none.
func levelsToRecord(
	levels ServerApproverLevels, required, outstanding []ApprovalLevel, approver GrantRequestApprover,
) ([]ApprovalLevel, error) {
	if approver.IsAdmin {
		return outstanding, nil
	}

	if len(required) == 0 {
		// Nobody but admins decides this request.
		return nil, ErrNotGrantRequestApprover
	}

	belongs := levels.LevelsFor(approver.UserGroupUIDs)
	if len(belongs) == 0 {
		return nil, ErrNotGrantRequestApprover
	}

	if len(outstanding) == 0 {
		// Every required level is already recorded (an edit could not complete
		// the request at the time, e.g. its definition was inactive). Any
		// approver of a required level may finish it.
		return outstanding, nil
	}

	mine := make([]ApprovalLevel, 0, len(outstanding))

	for _, level := range outstanding {
		if intersectsUUIDs(levels.Groups(level), approver.UserGroupUIDs) {
			mine = append(mine, level)
		}
	}

	if len(mine) == 0 {
		return nil, ErrApprovalLevelAlreadyRecorded
	}

	return mine, nil
}

// loadGrantRequestApprovals reads the recorded approvals of a set of requests
// in one query, keyed by request uid, oldest first.
func loadGrantRequestApprovals(
	ctx context.Context, db bun.IDB, requestUIDs []uuid.UUID,
) (map[uuid.UUID][]GrantRequestApproval, error) {
	out := make(map[uuid.UUID][]GrantRequestApproval, len(requestUIDs))

	if len(requestUIDs) == 0 {
		return out, nil
	}

	var rows []GrantRequestApproval

	if err := db.NewSelect().
		Model(&rows).
		Where("grant_request_uid IN (?)", bun.List(requestUIDs)).
		OrderExpr("approved_at ASC, level ASC").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("load grant request approvals: %w", err)
	}

	for i := range rows {
		out[rows[i].GrantRequestUID] = append(out[rows[i].GrantRequestUID], rows[i])
	}

	return out, nil
}

// attachRequestApprovals hangs each request's recorded approvals off it, in
// one query for the whole set — the same discipline as the definitions.
func (s *Store) attachRequestApprovals(ctx context.Context, requests []*GrantRequest) error {
	if len(requests) == 0 {
		return nil
	}

	uids := make([]uuid.UUID, 0, len(requests))
	for _, r := range requests {
		uids = append(uids, r.UID)
	}

	approvals, err := loadGrantRequestApprovals(ctx, s.db, uids)
	if err != nil {
		return err
	}

	for _, r := range requests {
		r.Approvals = approvals[r.UID]
	}

	return nil
}

// CompletedGrantRequest is a pending request an approver-list or membership
// edit completed: every level still required had already approved it.
type CompletedGrantRequest struct {
	Request *GrantRequest
	Grant   *Grant
}

// completeFullyApprovedRequests finds the pending requests on serverUIDs that
// are complete under the approver lists and membership as they stand inside
// tx — at least one level required, every required level recorded, definition
// still active and still in scope — and, when issue is true, issues their
// grants (decided_by = the last recorded approver of a required level).
//
// With issue false nothing is written and the returned entries carry no
// grant: that is the preview an edit page shows before saving.
//
// A request no level is required on any more falls back to admins and is never
// completed here: a recorded approval for a level that no longer exists does
// not count.
func completeFullyApprovedRequests(
	ctx context.Context, tx bun.IDB, serverUIDs []uuid.UUID, issue bool,
) ([]CompletedGrantRequest, error) {
	completed := make([]CompletedGrantRequest, 0)

	if len(serverUIDs) == 0 {
		return completed, nil
	}

	var pending []GrantRequest

	q := tx.NewSelect().
		Model(&pending).
		Where("database_id IN (?)", bun.List(serverUIDs)).
		Where("status = ?", GrantRequestPending).
		Order("requested_at ASC")

	if issue {
		q = q.For("UPDATE")
	}

	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list pending requests to complete: %w", err)
	}

	if len(pending) == 0 {
		return completed, nil
	}

	databases := make([]uuid.UUID, 0, len(pending))
	requestUIDs := make([]uuid.UUID, 0, len(pending))

	for i := range pending {
		databases = append(databases, pending[i].DatabaseID)
		requestUIDs = append(requestUIDs, pending[i].UID)
	}

	byServer, err := resolveServerApproverLevels(ctx, tx, databases, ApproverKindAccess)
	if err != nil {
		return nil, err
	}

	approvals, err := loadGrantRequestApprovals(ctx, tx, requestUIDs)
	if err != nil {
		return nil, err
	}

	for i := range pending {
		req := &pending[i]
		req.Approvals = approvals[req.UID]

		lastApprover, ready := readyToComplete(byServer[req.DatabaseID], req.Approvals)
		if !ready {
			continue
		}

		entry, ok, err := completeOne(ctx, tx, req, lastApprover, issue)
		if err != nil {
			return nil, err
		}

		if ok {
			completed = append(completed, entry)
		}
	}

	return completed, nil
}

// readyToComplete reports whether every required level is recorded (and at
// least one is required), and who recorded the most recent of them.
func readyToComplete(levels ServerApproverLevels, approvals []GrantRequestApproval) (uuid.UUID, bool) {
	required := levels.Required()
	if len(required) == 0 || len(OutstandingLevels(required, approvals)) > 0 {
		return uuid.Nil, false
	}

	counted := make([]GrantRequestApproval, 0, len(required))

	for i := range approvals {
		for _, level := range required {
			if approvals[i].Level == level {
				counted = append(counted, approvals[i])
			}
		}
	}

	sort.SliceStable(counted, func(a, b int) bool {
		return counted[a].ApprovedAt.Before(counted[b].ApprovedAt)
	})

	return counted[len(counted)-1].ApprovedBy, true
}

// completeOne checks a ready request's definition and scope, then issues its
// grant when asked to. ok=false means the request stays pending.
func completeOne(
	ctx context.Context, tx bun.IDB, req *GrantRequest, lastApprover uuid.UUID, issue bool,
) (CompletedGrantRequest, bool, error) {
	var (
		def *GrantDefinition
		err error
	)

	if issue {
		def, err = lockLiveRequestDefinition(ctx, tx, req)
	} else {
		def, err = liveRequestDefinition(ctx, tx, req)
	}

	if err != nil {
		if errors.Is(err, ErrGrantDefinitionNotFound) {
			return CompletedGrantRequest{}, false, nil
		}

		return CompletedGrantRequest{}, false, err
	}

	if !def.IsActive {
		return CompletedGrantRequest{}, false, nil
	}

	inScope, err := requestInScope(ctx, tx, req, def)
	if err != nil {
		return CompletedGrantRequest{}, false, err
	}

	if !inScope {
		return CompletedGrantRequest{}, false, nil
	}

	req.Definition = def

	if !issue {
		return CompletedGrantRequest{Request: req}, true, nil
	}

	decidedBy := lastApprover

	grant, err := materializeGrantRequest(ctx, tx, req, def, &decidedBy, lastApprover)
	if err != nil {
		return CompletedGrantRequest{}, false, err
	}

	return CompletedGrantRequest{Request: req, Grant: grant}, true, nil
}

// liveRequestDefinition is lockLiveRequestDefinition without the lock, for
// the read-only preview.
func liveRequestDefinition(ctx context.Context, db bun.IDB, req *GrantRequest) (*GrantDefinition, error) {
	def := new(GrantDefinition)
	if err := db.NewSelect().Model(def).
		Where("archived_at IS NULL").
		Where("lineage_uid = (SELECT lineage_uid FROM grant_definitions WHERE uid = ?)", req.GrantDefinitionID).
		Scan(ctx); err != nil {
		if isNoRows(err) {
			return nil, ErrGrantDefinitionNotFound
		}

		return nil, fmt.Errorf("select definition: %w", err)
	}

	return def, nil
}

// requestInScope re-checks a request against its definition's current user
// group and server group scope — what the API checks before an approve call,
// asked here because an edit (a server leaving a group) can move a request out
// of scope in the very transaction that would complete it.
func requestInScope(ctx context.Context, db bun.IDB, req *GrantRequest, def *GrantDefinition) (bool, error) {
	var userGroups []uuid.UUID

	if err := db.NewSelect().
		Model((*UserGroupMember)(nil)).
		Column("group_uid").
		Where("user_uid = ?", req.UserID).
		Scan(ctx, &userGroups); err != nil {
		return false, fmt.Errorf("list requester user groups: %w", err)
	}

	serverGroups, err := serverGroupUIDsForServer(ctx, db, req.DatabaseID)
	if err != nil {
		return false, err
	}

	return def.AppliesTo(userGroups, serverGroups), nil
}

// errPreviewRollback unwinds a preview transaction once it has its answer.
var errPreviewRollback = errors.New("preview rollback")

// previewCompletions applies a hypothetical edit inside a transaction, asks
// which pending requests it would complete, and rolls everything back. The
// edit is the real write, so the preview cannot disagree with what saving
// would do.
func (s *Store) previewCompletions(
	ctx context.Context, apply func(ctx context.Context, tx bun.Tx) ([]uuid.UUID, error),
) ([]GrantRequest, error) {
	var out []GrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		servers, err := apply(ctx, tx)
		if err != nil {
			return err
		}

		completed, err := completeFullyApprovedRequests(ctx, tx, servers, false)
		if err != nil {
			return err
		}

		out = make([]GrantRequest, 0, len(completed))
		for _, c := range completed {
			out = append(out, *c.Request)
		}

		return errPreviewRollback
	})
	if err != nil && !errors.Is(err, errPreviewRollback) {
		return nil, err
	}

	return out, nil
}

// PreviewServerAccessApproversEdit reports the pending requests that setting
// the server's access approver list to accessApprovers would complete.
func (s *Store) PreviewServerAccessApproversEdit(
	ctx context.Context, serverUID uuid.UUID, accessApprovers []uuid.UUID,
) ([]GrantRequest, error) {
	return s.previewCompletions(ctx, func(ctx context.Context, tx bun.Tx) ([]uuid.UUID, error) {
		if _, err := tx.NewUpdate().
			Model((*Server)(nil)).
			Set("access_approver_user_group_uids = ?", uuidArray(accessApprovers)).
			Where("uid = ?", serverUID).
			Exec(ctx); err != nil {
			return nil, fmt.Errorf("preview server approver edit: %w", err)
		}

		return []uuid.UUID{serverUID}, nil
	})
}

// ServerGroupEditPreview is a hypothetical server-group edit: a new access
// approver list, a new membership, or the group's deletion. Nil fields are
// left as they are.
type ServerGroupEditPreview struct {
	AccessApprovers *[]uuid.UUID
	MemberUIDs      *[]uuid.UUID
	Delete          bool
}

// PreviewServerGroupEdit reports the pending requests a server-group edit
// would complete.
func (s *Store) PreviewServerGroupEdit(
	ctx context.Context, groupUID uuid.UUID, edit ServerGroupEditPreview,
) ([]GrantRequest, error) {
	return s.previewCompletions(ctx, func(ctx context.Context, tx bun.Tx) ([]uuid.UUID, error) {
		affected, err := groupMemberUIDs(ctx, tx, groupUID)
		if err != nil {
			return nil, err
		}

		if edit.Delete {
			if err := deleteServerGroupTx(ctx, tx, groupUID); err != nil {
				return nil, err
			}

			return affected, nil
		}

		if edit.AccessApprovers != nil {
			if _, err := tx.NewUpdate().
				Model((*ServerGroup)(nil)).
				Set("access_approver_user_group_uids = ?", uuidArray(*edit.AccessApprovers)).
				Where("uid = ?", groupUID).
				Exec(ctx); err != nil {
				return nil, fmt.Errorf("preview server group approver edit: %w", err)
			}
		}

		if edit.MemberUIDs != nil {
			if err := setServerGroupMembersTx(ctx, tx, groupUID, *edit.MemberUIDs); err != nil {
				return nil, err
			}

			affected = append(affected, *edit.MemberUIDs...)
		}

		return affected, nil
	})
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// uuidArray binds a uid list as a PostgreSQL array, never NULL.
func uuidArray(uids []uuid.UUID) any {
	if uids == nil {
		uids = []uuid.UUID{}
	}

	return pgdialect.Array(uids)
}
