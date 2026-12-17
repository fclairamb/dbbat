package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrServerGroupNotFound is returned when a server group lookup misses.
var ErrServerGroupNotFound = errors.New("server group not found")

// ErrServerGroupDuplicate is returned when a server group name collides (case
// insensitively) with an existing group.
var ErrServerGroupDuplicate = errors.New("server group with this name already exists")

// CreateServerGroup inserts a new server group. Names are unique
// case-insensitively.
func (s *Store) CreateServerGroup(ctx context.Context, group *ServerGroup) (*ServerGroup, error) {
	result := &ServerGroup{
		Name:        group.Name,
		Description: group.Description,
		// Empty is the default and means "this group names no approvers", not
		// "nobody may approve": member servers with their own lists still use
		// them, and admins always decide.
		AccessApproverUserGroupUIDs: copyUUIDs(group.AccessApproverUserGroupUIDs),
		QueryApproverUserGroupUIDs:  copyUUIDs(group.QueryApproverUserGroupUIDs),
		CreatedBy:                   group.CreatedBy,
		CreatedAt:                   time.Now(),
	}

	if result.AccessApproverUserGroupUIDs == nil {
		result.AccessApproverUserGroupUIDs = []uuid.UUID{}
	}

	if result.QueryApproverUserGroupUIDs == nil {
		result.QueryApproverUserGroupUIDs = []uuid.UUID{}
	}

	if _, err := s.db.NewInsert().Model(result).Returning("*").Exec(ctx); err != nil {
		if isUniqueViolation(err, "server_groups_name_uniq") {
			return nil, ErrServerGroupDuplicate
		}

		return nil, fmt.Errorf("create server group: %w", err)
	}

	return result, nil
}

// GetServerGroup fetches a server group by UID.
func (s *Store) GetServerGroup(ctx context.Context, uid uuid.UUID) (*ServerGroup, error) {
	group := new(ServerGroup)

	if err := s.db.NewSelect().Model(group).Where("uid = ?", uid).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrServerGroupNotFound
		}

		return nil, fmt.Errorf("get server group: %w", err)
	}

	return group, nil
}

// ListServerGroups returns every server group, name-ordered.
func (s *Store) ListServerGroups(ctx context.Context) ([]ServerGroup, error) {
	var groups []ServerGroup

	if err := s.db.NewSelect().Model(&groups).Order("name ASC").Scan(ctx); err != nil {
		return nil, fmt.Errorf("list server groups: %w", err)
	}

	if groups == nil {
		groups = []ServerGroup{}
	}

	return groups, nil
}

// UpdateServerGroup mutates the editable fields of a server group.
//
// The approver lists are written unconditionally, like name and description:
// the caller passes the group it read and mutated, so an unchanged list writes
// itself back. They take effect immediately for every decision — see
// ResolveServerApproverGroups.
func (s *Store) UpdateServerGroup(ctx context.Context, group *ServerGroup) error {
	_, err := s.UpdateServerGroupCompleting(ctx, group)

	return err
}

// UpdateServerGroupCompleting is UpdateServerGroup returning the pending grant
// requests the edit completed: an access approver list emptied while a member
// server's request waited only on this group's level leaves that request fully
// approved, and the same transaction issues its grant.
func (s *Store) UpdateServerGroupCompleting(ctx context.Context, group *ServerGroup) ([]CompletedGrantRequest, error) {
	if group.AccessApproverUserGroupUIDs == nil {
		group.AccessApproverUserGroupUIDs = []uuid.UUID{}
	}

	if group.QueryApproverUserGroupUIDs == nil {
		group.QueryApproverUserGroupUIDs = []uuid.UUID{}
	}

	var completed []CompletedGrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewUpdate().
			Model(group).
			Column("name", "description", "access_approver_user_group_uids", "query_approver_user_group_uids").
			Where("uid = ?", group.UID).
			Exec(ctx)
		if err != nil {
			if isUniqueViolation(err, "server_groups_name_uniq") {
				return ErrServerGroupDuplicate
			}

			return fmt.Errorf("update server group: %w", err)
		}

		if rows, _ := res.RowsAffected(); rows == 0 {
			return ErrServerGroupNotFound
		}

		members, err := groupMemberUIDs(ctx, tx, group.UID)
		if err != nil {
			return err
		}

		completed, err = completeFullyApprovedRequests(ctx, tx, members, true)

		return err
	})
	if err != nil {
		return nil, err
	}

	return completed, nil
}

// DeleteServerGroup hard-deletes a server group. Memberships cascade away, and
// so does the `server_group_uid` of any grant bound to it (ON DELETE SET NULL),
// which narrows those grants back to their anchor database — never widens them.
// Grant definition scopes do NOT cascade: a definition scoped to the deleted
// group keeps the dangling uid and therefore matches no database (fail closed)
// until an admin edits it.
func (s *Store) DeleteServerGroup(ctx context.Context, uid uuid.UUID) error {
	_, err := s.DeleteServerGroupCompleting(ctx, uid)

	return err
}

// DeleteServerGroupCompleting is DeleteServerGroup returning the pending grant
// requests the deletion completed (a former member's request that waited only
// on this group's level).
func (s *Store) DeleteServerGroupCompleting(ctx context.Context, uid uuid.UUID) ([]CompletedGrantRequest, error) {
	var completed []CompletedGrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		members, err := groupMemberUIDs(ctx, tx, uid)
		if err != nil {
			return err
		}

		if err := deleteServerGroupTx(ctx, tx, uid); err != nil {
			return err
		}

		completed, err = completeFullyApprovedRequests(ctx, tx, members, true)

		return err
	})
	if err != nil {
		return nil, err
	}

	return completed, nil
}

func deleteServerGroupTx(ctx context.Context, tx bun.IDB, uid uuid.UUID) error {
	res, err := tx.NewDelete().
		Model((*ServerGroup)(nil)).
		Where("uid = ?", uid).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete server group: %w", err)
	}

	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrServerGroupNotFound
	}

	return nil
}

// AddServerToGroup adds a membership. Idempotent: re-adding is a no-op.
func (s *Store) AddServerToGroup(ctx context.Context, groupUID, serverUID uuid.UUID) error {
	_, err := s.AddServerToGroupCompleting(ctx, groupUID, serverUID)

	return err
}

// AddServerToGroupCompleting is AddServerToGroup returning the pending grant
// requests the edit completed. Joining a group can only add a required level,
// so this is normally empty; it runs the same check as every other edit so no
// path can forget it.
func (s *Store) AddServerToGroupCompleting(ctx context.Context, groupUID, serverUID uuid.UUID) ([]CompletedGrantRequest, error) {
	return s.editMembershipCompleting(ctx, serverUID, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().
			Model(&ServerGroupMember{GroupUID: groupUID, ServerUID: serverUID}).
			On("CONFLICT (group_uid, server_uid) DO NOTHING").
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("add server to group: %w", err)
		}

		return nil
	})
}

// RemoveServerFromGroup drops a membership. Removing a non-membership is a
// no-op rather than an error.
func (s *Store) RemoveServerFromGroup(ctx context.Context, groupUID, serverUID uuid.UUID) error {
	_, err := s.RemoveServerFromGroupCompleting(ctx, groupUID, serverUID)

	return err
}

// RemoveServerFromGroupCompleting is RemoveServerFromGroup returning the
// pending grant requests the edit completed: a request on that server that
// waited only on the group level it just lost.
func (s *Store) RemoveServerFromGroupCompleting(
	ctx context.Context, groupUID, serverUID uuid.UUID,
) ([]CompletedGrantRequest, error) {
	return s.editMembershipCompleting(ctx, serverUID, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewDelete().
			Model((*ServerGroupMember)(nil)).
			Where("group_uid = ?", groupUID).
			Where("server_uid = ?", serverUID).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("remove server from group: %w", err)
		}

		return nil
	})
}

// editMembershipCompleting runs one membership write and the completion check
// for the server it touched, in one transaction.
func (s *Store) editMembershipCompleting(
	ctx context.Context, serverUID uuid.UUID, write func(ctx context.Context, tx bun.Tx) error,
) ([]CompletedGrantRequest, error) {
	var completed []CompletedGrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := write(ctx, tx); err != nil {
			return err
		}

		var err error

		completed, err = completeFullyApprovedRequests(ctx, tx, []uuid.UUID{serverUID}, true)

		return err
	})
	if err != nil {
		return nil, err
	}

	return completed, nil
}

// groupMemberUIDs lists a group's member servers against any bun handle.
func groupMemberUIDs(ctx context.Context, db bun.IDB, groupUID uuid.UUID) ([]uuid.UUID, error) {
	var uids []uuid.UUID

	err := db.NewSelect().
		Model((*ServerGroupMember)(nil)).
		Column("server_uid").
		Where("group_uid = ?", groupUID).
		Scan(ctx, &uids)
	if err != nil {
		return nil, fmt.Errorf("list server group members: %w", err)
	}

	if uids == nil {
		uids = []uuid.UUID{}
	}

	return uids, nil
}

// ListServerGroupMemberUIDs returns the server UIDs belonging to a group.
func (s *Store) ListServerGroupMemberUIDs(ctx context.Context, groupUID uuid.UUID) ([]uuid.UUID, error) {
	return groupMemberUIDs(ctx, s.db, groupUID)
}

// ListServerGroupMemberUIDsByGroups is the batched form of
// ListServerGroupMemberUIDs: it resolves the current membership of every
// group in groupUIDs with exactly one query, however many groups are asked
// about. This is what lets a grant-definition listing resolve every
// definition's scoped_database_uids without firing one membership query per
// definition (see GrantDefinition.ScopedDatabaseUIDs).
//
// A group with no members (or one not present in groupUIDs at all) is simply
// absent from the result map; callers read it with a plain map index, which
// yields a nil slice either way.
func (s *Store) ListServerGroupMemberUIDsByGroups(ctx context.Context, groupUIDs []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	result := make(map[uuid.UUID][]uuid.UUID, len(groupUIDs))

	if len(groupUIDs) == 0 {
		return result, nil
	}

	var members []ServerGroupMember

	err := s.db.NewSelect().
		Model(&members).
		Where("group_uid IN (?)", bun.List(groupUIDs)).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("list server group members by groups: %w", err)
	}

	for _, m := range members {
		result[m.GroupUID] = append(result[m.GroupUID], m.ServerUID)
	}

	return result, nil
}

// ListServerGroupMembers returns the server rows belonging to a group.
func (s *Store) ListServerGroupMembers(ctx context.Context, groupUID uuid.UUID) ([]Server, error) {
	var servers []Server

	err := s.db.NewSelect().
		Model(&servers).
		Join("JOIN server_group_members AS m ON m.server_uid = d.uid").
		Where("m.group_uid = ?", groupUID).
		Order("d.name ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("list server group member servers: %w", err)
	}

	if servers == nil {
		servers = []Server{}
	}

	return servers, nil
}

// ListServerGroupUIDsForServer returns the UIDs of the server groups a given
// server currently belongs to.
//
// This is the auth path's membership lookup: every protocol resolves its grant
// through GetActiveGrant, and every scoping decision about a definition asks
// this question about the target database. Membership is read live and never
// snapshotted — see ServerGroup's doc comment for the consequence.
func (s *Store) ListServerGroupUIDsForServer(ctx context.Context, serverUID uuid.UUID) ([]uuid.UUID, error) {
	return serverGroupUIDsForServer(ctx, s.db, serverUID)
}

// serverGroupUIDsForServer is ListServerGroupUIDsForServer against an
// arbitrary bun handle, so the grant-materialization path can ask the same
// question inside the transaction that is issuing the grant.
func serverGroupUIDsForServer(ctx context.Context, db bun.IDB, serverUID uuid.UUID) ([]uuid.UUID, error) {
	var uids []uuid.UUID

	err := db.NewSelect().
		Model((*ServerGroupMember)(nil)).
		Column("group_uid").
		Where("server_uid = ?", serverUID).
		Scan(ctx, &uids)
	if err != nil {
		return nil, fmt.Errorf("list server group uids for server: %w", err)
	}

	if uids == nil {
		uids = []uuid.UUID{}
	}

	return uids, nil
}

// resolveServerGroupBinding decides which server group a grant materialized
// from def against databaseID binds to — the single answer every grant
// creation path uses, so no path can forget to bind one.
//
// nil means "anchor database only": either the definition is unscoped (it
// applies to every database, which is not the same as covering a named set) or
// the database is not currently in any of its groups. The latter should not
// happen — scope is enforced before issuance — but returning nil is the
// narrow, fail-closed answer either way.
//
// absent one: the grant column is nullable and NULL is its normal state.
//
//nolint:nilnil // nil here is a meaningful value ("no group binds"), not an
func resolveServerGroupBinding(
	ctx context.Context, db bun.IDB, def *GrantDefinition, databaseID uuid.UUID,
) (*uuid.UUID, error) {
	if def == nil || len(def.ServerGroupUIDs) == 0 {
		return nil, nil
	}

	groups, err := serverGroupUIDsForServer(ctx, db, databaseID)
	if err != nil {
		return nil, err
	}

	return def.MatchingServerGroup(groups), nil
}

// ListServerGroupsForServer returns the full group rows a server belongs to,
// for the server detail response and the admin UI.
func (s *Store) ListServerGroupsForServer(ctx context.Context, serverUID uuid.UUID) ([]ServerGroup, error) {
	var groups []ServerGroup

	err := s.db.NewSelect().
		Model(&groups).
		Join("JOIN server_group_members AS m ON m.group_uid = sg.uid").
		Where("m.server_uid = ?", serverUID).
		Order("sg.name ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("list server groups for server: %w", err)
	}

	if groups == nil {
		groups = []ServerGroup{}
	}

	return groups, nil
}

// SetServerGroupMembers replaces a group's membership with exactly the given
// set of servers, in one transaction so the group is never transiently empty
// (an empty group is a real access-control state, not a transient one).
func (s *Store) SetServerGroupMembers(ctx context.Context, groupUID uuid.UUID, serverUIDs []uuid.UUID) error {
	_, err := s.SetServerGroupMembersCompleting(ctx, groupUID, serverUIDs)

	return err
}

// SetServerGroupMembersCompleting is SetServerGroupMembers returning the
// pending grant requests the edit completed, on the servers that left or
// joined the group.
func (s *Store) SetServerGroupMembersCompleting(
	ctx context.Context, groupUID uuid.UUID, serverUIDs []uuid.UUID,
) ([]CompletedGrantRequest, error) {
	var completed []CompletedGrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		before, err := groupMemberUIDs(ctx, tx, groupUID)
		if err != nil {
			return err
		}

		if err := setServerGroupMembersTx(ctx, tx, groupUID, serverUIDs); err != nil {
			return err
		}

		completed, err = completeFullyApprovedRequests(ctx, tx, append(before, serverUIDs...), true)

		return err
	})
	if err != nil {
		return nil, err
	}

	return completed, nil
}

func setServerGroupMembersTx(ctx context.Context, tx bun.IDB, groupUID uuid.UUID, serverUIDs []uuid.UUID) error {
	if _, err := tx.NewDelete().
		Model((*ServerGroupMember)(nil)).
		Where("group_uid = ?", groupUID).
		Exec(ctx); err != nil {
		return fmt.Errorf("set server group members (clear): %w", err)
	}

	for _, serverUID := range serverUIDs {
		if _, err := tx.NewInsert().
			Model(&ServerGroupMember{GroupUID: groupUID, ServerUID: serverUID}).
			On("CONFLICT (group_uid, server_uid) DO NOTHING").
			Exec(ctx); err != nil {
			return fmt.Errorf("set server group members (insert): %w", err)
		}
	}

	return nil
}

// CountActiveGrantsForServerGroup reports how many currently-authorizing
// grants are bound to this server group. It is what tells an operator, before
// they add or remove a server, how much live access the edit moves — the
// blast radius of live membership, surfaced rather than implied.
// The liveness predicate is the auth path's own (applyGrantLiveness), not a
// second spelling of it: a blast-radius number that disagreed with what the
// proxy admits would be worse than no number at all.
func (s *Store) CountActiveGrantsForServerGroup(ctx context.Context, groupUID uuid.UUID) (int64, error) {
	count, err := applyGrantLiveness(s.db.NewSelect().
		Model((*AccessGrant)(nil)).
		Where("ag.server_group_uid = ?", groupUID)).
		Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("count active grants for server group: %w", err)
	}

	return count, nil
}

// ServerGroupBlastRadius is what a membership edit on a server group moves:
// the live grants bound to that group, and the distinct people holding them.
//
// Both numbers describe the same set — Grants counts grant rows, Users names
// the humans — because one user can hold several grants on the group and an
// operator deciding whether an edit was safe needs the headcount, not the row
// count.
type ServerGroupBlastRadius struct {
	// Grants is how many live grants are bound to the group, and therefore
	// how many widened the instant a server joined it.
	Grants int64
	// Users holds the distinct usernames behind those grants, sorted. A grant
	// whose user row is gone still counts in Grants but contributes no name.
	Users []string
}

// GetServerGroupBlastRadius reports the live grants bound to a server group
// together with the distinct users holding them.
//
// This is what makes the REST API say out loud what the admin UI warns about
// before the edit: membership is live and never snapshotted, so adding a
// server extends every one of these grants — sessions already running
// included — with no separate approval. A caller that only learns the count by
// reconstructing it (list the group, list the grants, filter to the live ones
// bound to it) is a caller that will sometimes skip the step.
//
// The join to users is a LEFT join on purpose: the grant count must not depend
// on whether the holder's row still exists, or an edit's blast radius would
// silently shrink when someone leaves.
func (s *Store) GetServerGroupBlastRadius(ctx context.Context, groupUID uuid.UUID) (*ServerGroupBlastRadius, error) {
	var rows []struct {
		Username sql.NullString `bun:"username"`
		Count    int64          `bun:"count"`
	}

	err := applyGrantLiveness(s.db.NewSelect().
		TableExpr("access_grants AS ag").
		Join("LEFT JOIN users AS u ON u.uid = ag.user_id").
		ColumnExpr("u.username AS username").
		ColumnExpr("count(*) AS count").
		Where("ag.server_group_uid = ?", groupUID)).
		GroupExpr("u.username").
		OrderExpr("u.username").
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("blast radius for server group: %w", err)
	}

	radius := &ServerGroupBlastRadius{Users: make([]string, 0, len(rows))}

	for _, row := range rows {
		radius.Grants += row.Count

		if row.Username.Valid && row.Username.String != "" {
			radius.Users = append(radius.Users, row.Username.String)
		}
	}

	return radius, nil
}
