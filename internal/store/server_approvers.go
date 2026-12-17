package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// ApproverKind names one of the two, deliberately non-hierarchical approver
// roles a server (or a server group) can carry.
//
// They do not imply one another: a query approver gains no say over grant
// requests, and an access approver gains no say over a held statement. An
// organization wanting overlap lists the same user group in both.
type ApproverKind string

const (
	// ApproverKindAccess names the group allowed to approve or deny grant
	// *requests* targeting a server. A grant request is an asynchronous policy
	// decision; its audience is ops.
	ApproverKindAccess ApproverKind = "access"
	// ApproverKindQuery names the group allowed to release approval *holds* on
	// statements running against a server. A hold blocks a live wire-protocol
	// connection, so its audience is whoever can answer fastest — typically
	// lead ops.
	ApproverKindQuery ApproverKind = "query"
)

// ApproverUserGroupUIDs returns the server's own list for one approver kind.
// Empty means "this server names nobody" — the caller falls back to the
// server's groups, and then to admins.
func (db *Server) ApproverUserGroupUIDs(kind ApproverKind) []uuid.UUID {
	if db == nil {
		return nil
	}

	if kind == ApproverKindAccess {
		return db.AccessApproverUserGroupUIDs
	}

	return db.QueryApproverUserGroupUIDs
}

// ApproverUserGroupUIDs returns the group's list for one approver kind — the
// fallback for every member server that names none of its own.
func (g *ServerGroup) ApproverUserGroupUIDs(kind ApproverKind) []uuid.UUID {
	if g == nil {
		return nil
	}

	if kind == ApproverKindAccess {
		return g.AccessApproverUserGroupUIDs
	}

	return g.QueryApproverUserGroupUIDs
}

// ResolveServerApproverGroups is **the** approver resolution: the single
// function every decision path (grant requests, query holds, both Slack
// transports) asks who may decide for a given database. Implementing the chain
// twice would guarantee the two drift, and a drift here is an authorization
// bug.
//
// For ApproverKindQuery it is a fallback chain, most specific first:
//
//  1. the server's own list, when non-empty;
//  2. otherwise the **union** of the lists on every server group the server
//     currently belongs to — the same union rule a definition's multiple
//     approver groups already follow;
//  3. otherwise nothing, which every caller reads as "admins only".
//
// For ApproverKindAccess the two levels are both required when both name
// approvers (see ServerApproverLevels), so the flat answer is their union:
// everybody who may act on the server's grant requests. Which level an
// approval satisfies is decided in the approval transaction.
//
// Every read is live. Editing a list — or moving a server between groups —
// changes who may decide immediately, including for grant requests already
// filed and statements already parked. That is the deliberate second exception
// to dbbat's "a live grant's behavior never changes under it" rule (the first
// being server-group membership itself): approver lists are operational data,
// and a departed lead's replacement has to be effective now.
func (s *Store) ResolveServerApproverGroups(
	ctx context.Context, serverUID uuid.UUID, kind ApproverKind,
) ([]uuid.UUID, error) {
	resolved, err := s.ResolveServerApproverGroupsByServers(ctx, []uuid.UUID{serverUID}, kind)
	if err != nil {
		return nil, err
	}

	groups, found := resolved[serverUID]
	if !found {
		return nil, ErrServerNotFound
	}

	return groups, nil
}

// ServerApprovers is a resolved approver answer for a set of servers, keyed by
// server uid: exactly what ResolveServerApproverGroups would have returned for
// each of them, computed in one shot.
//
// A server present in the store has an entry, possibly an empty one ("nobody
// but admins"). A server that does not exist — deleted since the row naming it
// was written — is **absent**, and every read of an absent key yields nil,
// which is the same fail-closed answer the per-server path gives by erroring.
type ServerApprovers map[uuid.UUID][]uuid.UUID

// MayApprove is MayApproveForServer's decision half applied to an
// already-resolved answer. Same rule, same fail-closed direction: no user
// groups, an unknown server, or a server naming nobody all mean false.
func (a ServerApprovers) MayApprove(serverUID uuid.UUID, userGroupUIDs []uuid.UUID) bool {
	if len(userGroupUIDs) == 0 {
		return false
	}

	return intersectsUUIDs(a[serverUID], userGroupUIDs)
}

// serverApproverGroupRow is the join projection the batched resolver reads: one
// row per (server, server group) membership, carrying the *group's* two
// approver lists. It exists only so the group step costs one query for any
// number of servers.
type serverApproverGroupRow struct {
	bun.BaseModel `bun:"table:server_group_members,alias:sgm"`

	ServerUID                   uuid.UUID   `bun:"server_uid,type:uuid"`
	AccessApproverUserGroupUIDs []uuid.UUID `bun:"access_approver_user_group_uids,array"`
	QueryApproverUserGroupUIDs  []uuid.UUID `bun:"query_approver_user_group_uids,array"`
}

// approverUserGroupUIDs picks the list for one kind through ServerGroup's own
// accessor, so which column answers which kind is decided in exactly one place.
func (r *serverApproverGroupRow) approverUserGroupUIDs(kind ApproverKind) []uuid.UUID {
	group := ServerGroup{
		AccessApproverUserGroupUIDs: r.AccessApproverUserGroupUIDs,
		QueryApproverUserGroupUIDs:  r.QueryApproverUserGroupUIDs,
	}

	return group.ApproverUserGroupUIDs(kind)
}

// ServerApproverLevels is one server's approver lists for one kind, kept
// apart level by level: the server's own list, and the union of the lists of
// every server group it currently belongs to.
//
// The two kinds read it differently. A query hold falls back (Fallback: the
// server's list, else the groups' union). A grant request needs one approval
// from every *required* level — a level being required when it names at least
// one approver group (Required) — and the people who may act on it are the
// approvers of any required level (Union).
type ServerApproverLevels struct {
	Server      []uuid.UUID
	ServerGroup []uuid.UUID
}

// Groups returns the approver groups of one level.
func (l ServerApproverLevels) Groups(level ApprovalLevel) []uuid.UUID {
	if level == ApprovalLevelServer {
		return l.Server
	}

	return l.ServerGroup
}

// Required lists the levels naming at least one approver group, in display
// order. Empty means nobody but admins decides.
func (l ServerApproverLevels) Required() []ApprovalLevel {
	required := make([]ApprovalLevel, 0, len(ApprovalLevels))

	for _, level := range ApprovalLevels {
		if len(l.Groups(level)) > 0 {
			required = append(required, level)
		}
	}

	return required
}

// Union is every approver group of either level, de-duplicated, server level
// first.
func (l ServerApproverLevels) Union() []uuid.UUID {
	out := make([]uuid.UUID, 0, len(l.Server)+len(l.ServerGroup))
	seen := make(map[uuid.UUID]struct{}, cap(out))

	for _, list := range [][]uuid.UUID{l.Server, l.ServerGroup} {
		for _, uid := range list {
			if _, dup := seen[uid]; dup {
				continue
			}

			seen[uid] = struct{}{}
			out = append(out, uid)
		}
	}

	return out
}

// Fallback is the query-hold chain: the server's own list when non-empty,
// otherwise the groups' union.
func (l ServerApproverLevels) Fallback() []uuid.UUID {
	if len(l.Server) > 0 {
		return copyUUIDs(l.Server)
	}

	return copyUUIDs(l.ServerGroup)
}

// LevelsFor lists the required levels a user holding userGroupUIDs is an
// approver of. Admin-ness is the caller's business.
func (l ServerApproverLevels) LevelsFor(userGroupUIDs []uuid.UUID) []ApprovalLevel {
	out := make([]ApprovalLevel, 0, len(ApprovalLevels))

	if len(userGroupUIDs) == 0 {
		return out
	}

	for _, level := range l.Required() {
		if intersectsUUIDs(l.Groups(level), userGroupUIDs) {
			out = append(out, level)
		}
	}

	return out
}

// ServerApproverLevelsByServer is a levelled answer for a set of servers,
// keyed by server uid. A server that does not exist is absent, and an absent
// key reads as the zero value: nobody but admins.
type ServerApproverLevelsByServer map[uuid.UUID]ServerApproverLevels

// ResolveServerApproverLevelsByServers resolves, for every server, its own
// approver list and its groups' union, kept apart. It is the one lookup behind
// every approver decision: ResolveServerApproverGroupsByServers flattens its
// answer, and the grant-request approval transaction reads it level by level.
func (s *Store) ResolveServerApproverLevelsByServers(
	ctx context.Context, serverUIDs []uuid.UUID, kind ApproverKind,
) (ServerApproverLevelsByServer, error) {
	return resolveServerApproverLevels(ctx, s.db, serverUIDs, kind)
}

// ResolveServerApproverLevels is the one-server form. A server that does not
// exist is ErrServerNotFound.
func (s *Store) ResolveServerApproverLevels(
	ctx context.Context, serverUID uuid.UUID, kind ApproverKind,
) (ServerApproverLevels, error) {
	resolved, err := resolveServerApproverLevels(ctx, s.db, []uuid.UUID{serverUID}, kind)
	if err != nil {
		return ServerApproverLevels{}, err
	}

	levels, found := resolved[serverUID]
	if !found {
		return ServerApproverLevels{}, ErrServerNotFound
	}

	return levels, nil
}

// resolveServerApproverLevels is the implementation, against any bun.IDB so
// the approval transaction resolves the levels it decides on inside itself.
//
// Cost is two queries whatever the number of servers: one for the server rows
// and their own lists, one joining server_group_members to server_groups for
// the group level. Both reads happen now: the answer reflects the approver
// lists and the group membership as they stand at this instant.
func resolveServerApproverLevels(
	ctx context.Context, db bun.IDB, serverUIDs []uuid.UUID, kind ApproverKind,
) (ServerApproverLevelsByServer, error) {
	resolved := make(ServerApproverLevelsByServer, len(serverUIDs))

	if len(serverUIDs) == 0 {
		return resolved, nil
	}

	var servers []Server

	err := db.NewSelect().
		Model(&servers).
		Column("uid", "access_approver_user_group_uids", "query_approver_user_group_uids").
		Where("uid IN (?)", bun.List(serverUIDs)).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve server approver groups (servers): %w", err)
	}

	if len(servers) == 0 {
		return resolved, nil
	}

	found := make([]uuid.UUID, 0, len(servers))

	for i := range servers {
		resolved[servers[i].UID] = ServerApproverLevels{
			Server:      copyUUIDs(servers[i].ApproverUserGroupUIDs(kind)),
			ServerGroup: make([]uuid.UUID, 0),
		}

		found = append(found, servers[i].UID)
	}

	// The group level: the union of the lists on every group the server
	// belongs to, ordered by group name so the union always reads the same way.
	var rows []serverApproverGroupRow

	err = db.NewSelect().
		Model(&rows).
		ColumnExpr("sgm.server_uid").
		ColumnExpr("sg.access_approver_user_group_uids").
		ColumnExpr("sg.query_approver_user_group_uids").
		Join("JOIN server_groups AS sg ON sg.uid = sgm.group_uid").
		Where("sgm.server_uid IN (?)", bun.List(found)).
		Order("sg.name ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve server approver groups (groups): %w", err)
	}

	seen := make(map[uuid.UUID]map[uuid.UUID]struct{}, len(found))
	for _, uid := range found {
		seen[uid] = make(map[uuid.UUID]struct{})
	}

	for i := range rows {
		serverUID := rows[i].ServerUID

		dedup, wanted := seen[serverUID]
		if !wanted {
			continue
		}

		levels := resolved[serverUID]

		for _, uid := range rows[i].approverUserGroupUIDs(kind) {
			if _, dup := dedup[uid]; dup {
				continue
			}

			dedup[uid] = struct{}{}
			levels.ServerGroup = append(levels.ServerGroup, uid)
		}

		resolved[serverUID] = levels
	}

	return resolved, nil
}

// ResolveServerApproverGroupsByServers is the batched form of
// ResolveServerApproverGroups: the flat "who may act on this server" answer,
// built on the levelled resolution so there is still one implementation of
// the lookup.
//
//   - ApproverKindQuery keeps the fallback chain: the server's list, else the
//     union of its groups' lists, else nobody (admins).
//   - ApproverKindAccess is the union of both levels: when both name approvers,
//     a grant request needs one approval from each, so the approvers of either
//     may act on it (list it, be notified, approve their own level, deny).
func (s *Store) ResolveServerApproverGroupsByServers(
	ctx context.Context, serverUIDs []uuid.UUID, kind ApproverKind,
) (ServerApprovers, error) {
	levels, err := resolveServerApproverLevels(ctx, s.db, serverUIDs, kind)
	if err != nil {
		return nil, err
	}

	return levels.Flatten(kind), nil
}

// Flatten turns a levelled answer into the flat "who may act on this server"
// one: the union of both levels for ApproverKindAccess, the fallback chain for
// ApproverKindQuery.
func (b ServerApproverLevelsByServer) Flatten(kind ApproverKind) ServerApprovers {
	resolved := make(ServerApprovers, len(b))

	for uid, l := range b {
		if kind == ApproverKindAccess {
			resolved[uid] = l.Union()

			continue
		}

		resolved[uid] = l.Fallback()
	}

	return resolved
}

// MayApproveForServer reports whether a user holding userGroupUIDs is named,
// directly or through the server's groups, as an approver of this kind for
// this server. Admin-ness is the caller's business — any admin may decide
// anything — and so is the self-approval refusal, which no membership can
// override.
//
// A server that cannot be loaded (deleted since) resolves to false: the
// fail-closed direction.
//
// This is the one-server convenience. A caller judging many rows at once
// resolves with ResolveServerApproverGroupsByServers and asks the resulting
// ServerApprovers.MayApprove instead — the same intersection over the same
// chain, minus the per-row round trips.
func (s *Store) MayApproveForServer(
	ctx context.Context, serverUID uuid.UUID, kind ApproverKind, userGroupUIDs []uuid.UUID,
) (bool, error) {
	if len(userGroupUIDs) == 0 {
		return false, nil
	}

	approvers, err := s.ResolveServerApproverGroups(ctx, serverUID, kind)
	if err != nil {
		return false, err
	}

	return intersectsUUIDs(approvers, userGroupUIDs), nil
}

// HasServerApproverGroups reports whether any server or server group names one
// of the given user groups as an approver, of either kind. It is the
// server-level half of the "is this user an approver *somewhere*" question the
// approvals/pending subscribe gate asks, next to HasApproverGroups' grant-level
// half.
//
// Deliberately coarse — like its sibling, it gates subscribing, not receiving;
// each event is still filtered individually.
func (s *Store) HasServerApproverGroups(ctx context.Context, groupUIDs []uuid.UUID) (bool, error) {
	if len(groupUIDs) == 0 {
		return false, nil
	}

	arr := pgdialect.Array(groupUIDs)

	onServers, err := s.db.NewSelect().
		Model((*Server)(nil)).
		Where("access_approver_user_group_uids && ?", arr).
		WhereOr("query_approver_user_group_uids && ?", arr).
		Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check server approver groups: %w", err)
	}

	if onServers {
		return true, nil
	}

	onGroups, err := s.db.NewSelect().
		Model((*ServerGroup)(nil)).
		Where("access_approver_user_group_uids && ?", arr).
		WhereOr("query_approver_user_group_uids && ?", arr).
		Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check server group approver groups: %w", err)
	}

	return onGroups, nil
}

// intersectsUUIDs reports whether the two sets share at least one uid. Both
// are approver-group lists, which are short by construction, so the quadratic
// scan is cheaper than building a map.
func intersectsUUIDs(a, b []uuid.UUID) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}

	return false
}
