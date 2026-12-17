package api

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/events"
	"github.com/fclairamb/dbbat/internal/notify"
	"github.com/fclairamb/dbbat/internal/store"
)

// approverGroupRef names one approver user group of a level.
type approverGroupRef struct {
	UID  uuid.UUID `json:"uid"`
	Name string    `json:"name"`
}

// approvalLevelResponse is one level of a grant request's approval: which
// user groups approve it and, once recorded, who did and when.
type approvalLevelResponse struct {
	Level                 store.ApprovalLevel `json:"level"`
	ApproverUserGroupUIDs []uuid.UUID         `json:"approver_user_group_uids"`
	ApproverUserGroups    []approverGroupRef  `json:"approver_user_groups"`
	ApprovedBy            *uuid.UUID          `json:"approved_by,omitempty"`
	ApprovedByUsername    string              `json:"approved_by_username,omitempty"`
	ApproverRole          string              `json:"approver_role,omitempty"`
	ApprovedAt            *time.Time          `json:"approved_at,omitempty"`
}

// grantRequestResponse is a request plus what the *current* viewer needs to
// act on it: the hat they would wear ("admin", "server_approver",
// "server_group_approver", or empty for somebody who may see it but not
// resolve it), the levels the request needs, and the levels the viewer can
// still approve.
type grantRequestResponse struct {
	store.GrantRequest

	ApproverRole   string                  `json:"approver_role"`
	ApprovalLevels []approvalLevelResponse `json:"approval_levels"`
	ApproverLevels []store.ApprovalLevel   `json:"approver_levels"`
}

// requestDecoration is the page-wide lookup the decoration reads: the levels
// of every server on the page, the viewer's groups, and the names it shows.
type requestDecoration struct {
	levels     store.ServerApproverLevelsByServer
	userGroups []uuid.UUID
	groupNames map[uuid.UUID]string
	usernames  map[uuid.UUID]string
}

// prepareDecoration resolves everything decorateGrantRequests needs in a fixed
// number of queries (plus one user read per distinct approver shown). It
// reuses the listing's prefetch when that already holds the levels.
func (s *Server) prepareDecoration(
	ctx context.Context, user *store.User, requests []store.GrantRequest, approvers *listingApprovers,
) *requestDecoration {
	d := &requestDecoration{groupNames: map[uuid.UUID]string{}, usernames: map[uuid.UUID]string{}}

	if approvers != nil && approvers.levels != nil {
		d.levels = approvers.levels
		d.userGroups = approvers.userGroups
	} else {
		databases := make([]*uuid.UUID, 0, len(requests))
		for i := range requests {
			databases = append(databases, &requests[i].DatabaseID)
		}

		levels, err := s.store.ResolveServerApproverLevelsByServers(ctx, distinctUIDs(databases), store.ApproverKindAccess)
		if err != nil {
			s.logger.WarnContext(ctx, "resolve approval levels failed", slog.Any("error", err))
		}

		d.levels = levels

		if user != nil && !user.IsAdmin() {
			d.userGroups, _ = s.store.ListUserGroupUIDs(ctx, user.UID)
		}
	}

	if groups, err := s.store.ListUserGroups(ctx); err == nil {
		for i := range groups {
			d.groupNames[groups[i].UID] = groups[i].Name
		}
	}

	for i := range requests {
		for _, a := range requests[i].Approvals {
			if _, done := d.usernames[a.ApprovedBy]; done {
				continue
			}

			d.usernames[a.ApprovedBy] = ""

			if u, err := s.store.GetUserByUID(ctx, a.ApprovedBy); err == nil {
				d.usernames[a.ApprovedBy] = u.Username
			}
		}
	}

	return d
}

// approvalLevelsFor lists a request's levels: the required ones (live) while
// it is pending, and the recorded ones once it is decided — a decided
// request's history does not move with later approver-list edits.
func (d *requestDecoration) approvalLevelsFor(req *store.GrantRequest) []approvalLevelResponse {
	levels := d.levels[req.DatabaseID]

	recorded := make(map[store.ApprovalLevel]store.GrantRequestApproval, len(req.Approvals))
	for _, a := range req.Approvals {
		recorded[a.Level] = a
	}

	shown := levels.Required()
	if req.Status != store.GrantRequestPending {
		shown = shown[:0]

		for _, level := range store.ApprovalLevels {
			if _, ok := recorded[level]; ok {
				shown = append(shown, level)
			}
		}
	}

	out := make([]approvalLevelResponse, 0, len(shown))

	for _, level := range shown {
		groups := levels.Groups(level)
		entry := approvalLevelResponse{
			Level:                 level,
			ApproverUserGroupUIDs: groups,
			ApproverUserGroups:    make([]approverGroupRef, 0, len(groups)),
		}

		for _, g := range groups {
			entry.ApproverUserGroups = append(entry.ApproverUserGroups, approverGroupRef{UID: g, Name: d.groupNames[g]})
		}

		if a, ok := recorded[level]; ok {
			approvedBy, approvedAt := a.ApprovedBy, a.ApprovedAt
			entry.ApprovedBy = &approvedBy
			entry.ApprovedByUsername = d.usernames[a.ApprovedBy]
			entry.ApproverRole = a.ApproverRole
			entry.ApprovedAt = &approvedAt
		}

		out = append(out, entry)
	}

	return out
}

// approverLevelsFor lists the outstanding levels the viewer's approval would
// record: every outstanding one for an admin, the outstanding ones they belong
// to for anybody else (never on their own request).
func (d *requestDecoration) approverLevelsFor(user *store.User, req *store.GrantRequest) []store.ApprovalLevel {
	out := make([]store.ApprovalLevel, 0, len(store.ApprovalLevels))

	if user == nil || req.Status != store.GrantRequestPending {
		return out
	}

	levels := d.levels[req.DatabaseID]
	outstanding := store.OutstandingLevels(levels.Required(), req.Approvals)

	if user.IsAdmin() {
		return append(out, outstanding...)
	}

	if req.UserID == user.UID {
		return out
	}

	return append(out, store.OutstandingLevels(levels.LevelsFor(d.userGroups), req.Approvals)...)
}

// decorateGrantRequests turns requests into responses for one viewer. The hat
// is per request because the answer is per *server*: an ops lead may decide
// the staging rows in a list and none of the production ones.
//
// approvers is the page-wide resolution when the caller has one; passing it
// changes only how many round trips the decoration costs, never an answer.
func (s *Server) decorateGrantRequests(
	ctx context.Context, user *store.User, requests []store.GrantRequest, approvers *listingApprovers,
) []grantRequestResponse {
	d := s.prepareDecoration(ctx, user, requests, approvers)

	if approvers == nil && user != nil && !user.IsAdmin() {
		approvers = &listingApprovers{
			userGroups: d.userGroups,
			byServer:   d.levels.Flatten(store.ApproverKindAccess),
			levels:     d.levels,
		}
	}

	out := make([]grantRequestResponse, 0, len(requests))

	for i := range requests {
		out = append(out, grantRequestResponse{
			GrantRequest:   requests[i],
			ApproverRole:   s.approverHatForRequestWith(ctx, user, &requests[i], approvers),
			ApprovalLevels: d.approvalLevelsFor(&requests[i]),
			ApproverLevels: d.approverLevelsFor(user, &requests[i]),
		})
	}

	return out
}

// decorateGrantRequest is decorateGrantRequests for one request.
func (s *Server) decorateGrantRequest(ctx context.Context, user *store.User, req *store.GrantRequest) grantRequestResponse {
	return s.decorateGrantRequests(ctx, user, []store.GrantRequest{*req}, nil)[0]
}

// grantRequestApprover is the store's view of a decider: uid, live user
// groups and admin flag.
func (s *Server) grantRequestApprover(ctx context.Context, user *store.User) (store.GrantRequestApprover, error) {
	approver := store.GrantRequestApprover{UserUID: user.UID, IsAdmin: user.IsAdmin()}

	if approver.IsAdmin {
		return approver, nil
	}

	groups, err := s.store.ListUserGroupUIDs(ctx, user.UID)
	if err != nil {
		return approver, err
	}

	approver.UserGroupUIDs = groups

	return approver, nil
}

// publishGrantRequestUpdate tells every pending-work surface (the grant
// requests list, the badges) that a request changed, so they refetch. The
// payload carries no detail: each listener re-reads through REST, which is
// authoritative and filtered.
func (s *Server) publishGrantRequestUpdate(req *store.GrantRequest) {
	if s.broker == nil || req == nil {
		return
	}

	s.broker.Publish(events.TopicApprovalsPending, events.EventGrantRequestUpdated, map[string]any{
		"grant_request_uid": req.UID.String(),
		"status":            string(req.Status),
	})
}

// recordLevelApprovalAudits writes one grant_request.level_approved entry per
// level a call recorded.
func (s *Server) recordLevelApprovalAudits(
	ctx context.Context, req *store.GrantRequest, decider *store.User, recorded []store.GrantRequestApproval, source decisionSource,
) {
	for _, a := range recorded {
		details := decisionDetails(map[string]any{
			"grant_request_uid": req.UID,
			"level":             a.Level,
			"role":              a.ApproverRole,
		}, source)

		_ = s.store.LogAuditEvent(ctx, &store.AuditEvent{
			EventType:   "grant_request.level_approved",
			UserID:      &req.UserID,
			PerformedBy: &decider.UID,
			Details:     details,
		})
	}
}

// decisionSourceApproverListChange marks a completion caused by an approver
// list or membership edit rather than by an approve call.
const decisionSourceApproverListChange decisionSource = "approver_list_change"

// announceEditCompletions audits, notifies and publishes the pending requests
// an approver-list or membership edit completed. editor is the admin who made
// the edit; the request's decided_by stays the last recorded approver.
func (s *Server) announceEditCompletions(
	ctx context.Context, completed []store.CompletedGrantRequest, editor *store.User, cause string,
) {
	for _, c := range completed {
		req := c.Request

		details := map[string]any{
			"grant_request_uid":  req.UID,
			"resulting_grant_id": c.Grant.UID,
			"cause":              cause,
		}

		if editor != nil {
			details["edited_by"] = editor.UID
		}

		_ = s.store.LogAuditEvent(ctx, &store.AuditEvent{
			EventType:   "grant_request.approved",
			UserID:      &req.UserID,
			PerformedBy: req.DecidedBy,
			Details:     decisionDetails(details, decisionSourceApproverListChange),
		})

		var decider *store.User
		if req.DecidedBy != nil {
			decider, _ = s.store.GetUserByUID(ctx, *req.DecidedBy)
		}

		ev := s.loadEventContext(ctx, req, decider)
		ev.Action = notify.GrantActionApproved
		s.notifyAsync(ev) //nolint:contextcheck // notifyAsync detaches by design

		s.publishGrantRequestUpdate(req)
	}
}

// pendingCompletionResponse is one pending request an edit would complete,
// named for the confirmation the edit pages show before saving.
type pendingCompletionResponse struct {
	UID               uuid.UUID `json:"uid"`
	UserID            uuid.UUID `json:"user_id"`
	Username          string    `json:"username"`
	DatabaseID        uuid.UUID `json:"database_id"`
	ServerName        string    `json:"server_name"`
	GrantDefinitionID uuid.UUID `json:"grant_definition_id"`
	DefinitionName    string    `json:"definition_name"`
}

// describeCompletions names the requests a preview returned.
func (s *Server) describeCompletions(ctx context.Context, requests []store.GrantRequest) []pendingCompletionResponse {
	out := make([]pendingCompletionResponse, 0, len(requests))

	for i := range requests {
		r := &requests[i]
		entry := pendingCompletionResponse{
			UID: r.UID, UserID: r.UserID, DatabaseID: r.DatabaseID, GrantDefinitionID: r.GrantDefinitionID,
		}

		if u, err := s.store.GetUserByUID(ctx, r.UserID); err == nil {
			entry.Username = u.Username
		}

		if srv, err := s.store.GetServerByUID(ctx, r.DatabaseID); err == nil {
			entry.ServerName = srv.Name
		}

		if r.Definition != nil {
			entry.DefinitionName = r.Definition.Name
		}

		out = append(out, entry)
	}

	return out
}

// parseUIDListQuery reads a comma-separated uid list from a query parameter.
// present is false when the parameter is absent; an empty value is an empty
// list. ok is false on a malformed uid.
func parseUIDListQuery(c *gin.Context, name string) ([]uuid.UUID, bool, bool) {
	raw, present := c.GetQuery(name)
	if !present {
		return nil, false, true
	}

	out := make([]uuid.UUID, 0)

	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		uid, err := uuid.Parse(part)
		if err != nil {
			return nil, true, false
		}

		out = append(out, uid)
	}

	return out, true, true
}
