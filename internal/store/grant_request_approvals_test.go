package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// twoLevelFixture is a server whose own access approvers are the app team and
// whose one server group's access approvers are ops, with a pending request
// filed by an unrelated requester.
type twoLevelFixture struct {
	admin     *User
	requester *User
	app       *User // server level
	app2      *User // server level too
	ops       *User // server-group level
	both      *User // listed at both levels
	appGroup  *UserGroup
	opsGroup  *UserGroup
	server    *Server
	group     *ServerGroup
	def       *GrantDefinition
	request   *GrantRequest
}

func newTwoLevelFixture(t *testing.T, ctx context.Context, s *Store, suffix string) *twoLevelFixture {
	t.Helper()

	admin, requester, server, def := setupRequestFixtures(t, ctx, s, "tl_"+suffix)

	f := &twoLevelFixture{admin: admin, requester: requester, server: server, def: def}

	f.appGroup = newTestUserGroup(t, ctx, s, "tl_app_"+suffix)
	f.opsGroup = newTestUserGroup(t, ctx, s, "tl_ops_"+suffix)

	newMember := func(name string, groups ...*UserGroup) *User {
		u, err := s.CreateUser(ctx, name+"_"+suffix, "hash", []string{RoleConnector})
		if err != nil {
			t.Fatalf("CreateUser(%s): %v", name, err)
		}

		for _, g := range groups {
			if err := s.AddUserToUserGroup(ctx, g.UID, u.UID); err != nil {
				t.Fatalf("AddUserToUserGroup: %v", err)
			}
		}

		return u
	}

	f.app = newMember("tl_app", f.appGroup)
	f.app2 = newMember("tl_app2", f.appGroup)
	f.ops = newMember("tl_ops", f.opsGroup)
	f.both = newMember("tl_both", f.appGroup, f.opsGroup)

	own := []uuid.UUID{f.appGroup.UID}
	if err := s.UpdateServer(ctx, server.UID, ServerUpdate{AccessApproverUserGroupUIDs: &own}, testEncryptionKey()); err != nil {
		t.Fatalf("UpdateServer: %v", err)
	}

	group, err := s.CreateServerGroup(ctx, &ServerGroup{
		Name:                        "tl group " + suffix,
		AccessApproverUserGroupUIDs: []uuid.UUID{f.opsGroup.UID},
	})
	if err != nil {
		t.Fatalf("CreateServerGroup: %v", err)
	}

	f.group = group

	if err := s.AddServerToGroup(ctx, group.UID, server.UID); err != nil {
		t.Fatalf("AddServerToGroup: %v", err)
	}

	req, err := s.CreateGrantRequest(ctx, &GrantRequest{
		UserID:            requester.UID,
		GrantDefinitionID: def.UID,
		DatabaseID:        server.UID,
	})
	if err != nil {
		t.Fatalf("CreateGrantRequest: %v", err)
	}

	f.request = req

	return f
}

func (f *twoLevelFixture) as(t *testing.T, ctx context.Context, s *Store, u *User) GrantRequestApprover {
	t.Helper()

	groups, err := s.ListUserGroupUIDs(ctx, u.UID)
	if err != nil {
		t.Fatalf("ListUserGroupUIDs: %v", err)
	}

	return GrantRequestApprover{UserUID: u.UID, UserGroupUIDs: groups, IsAdmin: u.IsAdmin()}
}

func (f *twoLevelFixture) approve(
	t *testing.T, ctx context.Context, s *Store, u *User,
) (*GrantRequestApprovalOutcome, error) {
	t.Helper()

	return s.ApproveGrantRequestAs(ctx, f.request.UID, f.as(t, ctx, s, u))
}

func mustStatus(t *testing.T, ctx context.Context, s *Store, uid uuid.UUID, want GrantRequestStatus) *GrantRequest {
	t.Helper()

	got, err := s.GetGrantRequest(ctx, uid)
	if err != nil {
		t.Fatalf("GetGrantRequest: %v", err)
	}

	if got.Status != want {
		t.Fatalf("status = %q, want %q", got.Status, want)
	}

	return got
}

func TestResolveServerApproverLevels(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	neither := newTestTargetServer(t, ctx, s, "lvl_neither")
	serverOnly := newTestTargetServer(t, ctx, s, "lvl_server_only")
	groupOnly := newTestTargetServer(t, ctx, s, "lvl_group_only")
	both := newTestTargetServer(t, ctx, s, "lvl_both")

	app := newTestUserGroup(t, ctx, s, "lvl_app")
	ops := newTestUserGroup(t, ctx, s, "lvl_ops")
	dba := newTestUserGroup(t, ctx, s, "lvl_dba")

	for _, srv := range []*Server{serverOnly, both} {
		list := []uuid.UUID{app.UID}
		if err := s.UpdateServer(ctx, srv.UID, ServerUpdate{AccessApproverUserGroupUIDs: &list}, testEncryptionKey()); err != nil {
			t.Fatal(err)
		}
	}

	opsGroup, err := s.CreateServerGroup(ctx, &ServerGroup{Name: "lvl ops", AccessApproverUserGroupUIDs: []uuid.UUID{ops.UID}})
	if err != nil {
		t.Fatal(err)
	}

	dbaGroup, err := s.CreateServerGroup(ctx, &ServerGroup{Name: "lvl dba", AccessApproverUserGroupUIDs: []uuid.UUID{dba.UID, ops.UID}})
	if err != nil {
		t.Fatal(err)
	}

	silent, err := s.CreateServerGroup(ctx, &ServerGroup{Name: "lvl silent"})
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range [][2]uuid.UUID{
		{opsGroup.UID, groupOnly.UID},
		{dbaGroup.UID, groupOnly.UID},
		{opsGroup.UID, both.UID},
		{silent.UID, both.UID},
		{silent.UID, neither.UID},
		{silent.UID, serverOnly.UID},
	} {
		if err := s.AddServerToGroup(ctx, m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}

	resolved, err := s.ResolveServerApproverLevelsByServers(ctx,
		[]uuid.UUID{neither.UID, serverOnly.UID, groupOnly.UID, both.UID}, ApproverKindAccess)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		server   uuid.UUID
		required []ApprovalLevel
		union    []uuid.UUID
	}{
		{"neither", neither.UID, nil, nil},
		{"server only", serverOnly.UID, []ApprovalLevel{ApprovalLevelServer}, []uuid.UUID{app.UID}},
		{"group only, union of two groups", groupOnly.UID, []ApprovalLevel{ApprovalLevelServerGroup}, []uuid.UUID{ops.UID, dba.UID}},
		{"both, one silent group", both.UID, []ApprovalLevel{ApprovalLevelServer, ApprovalLevelServerGroup}, []uuid.UUID{app.UID, ops.UID}},
	}

	for _, tc := range cases {
		levels := resolved[tc.server]

		got := levels.Required()
		if len(got) != len(tc.required) {
			t.Errorf("%s: required = %v, want %v", tc.name, got, tc.required)

			continue
		}

		for i := range got {
			if got[i] != tc.required[i] {
				t.Errorf("%s: required = %v, want %v", tc.name, got, tc.required)
			}
		}

		assertSameUUIDSet(t, tc.name+" union", levels.Union(), tc.union)
	}

	// The one-server form, and its fail-closed miss.
	one, err := s.ResolveServerApproverLevels(ctx, both.UID, ApproverKindAccess)
	if err != nil {
		t.Fatal(err)
	}

	assertSameUUIDSet(t, "one server, server level", one.Server, []uuid.UUID{app.UID})
	assertSameUUIDSet(t, "one server, fallback", one.Fallback(), []uuid.UUID{app.UID})
	assertSameUUIDSet(t, "group only fallback", resolved[groupOnly.UID].Fallback(), []uuid.UUID{ops.UID, dba.UID})

	if levels := one.LevelsFor([]uuid.UUID{ops.UID}); len(levels) != 1 || levels[0] != ApprovalLevelServerGroup {
		t.Errorf("LevelsFor(ops) = %v, want [server_group]", levels)
	}

	if levels := one.LevelsFor(nil); len(levels) != 0 {
		t.Errorf("LevelsFor(nil) = %v, want none", levels)
	}

	if _, err := s.ResolveServerApproverLevels(ctx, uuid.New(), ApproverKindAccess); !errors.Is(err, ErrServerNotFound) {
		t.Errorf("missing server err = %v, want ErrServerNotFound", err)
	}

	empty, err := s.ResolveServerApproverLevelsByServers(ctx, nil, ApproverKindAccess)
	if err != nil || len(empty) != 0 {
		t.Errorf("empty input = %v, %v", empty, err)
	}

	// The query kind keeps the fallback chain: the server's list wins.
	queryList := []uuid.UUID{dba.UID}
	if err := s.UpdateServer(ctx, both.UID, ServerUpdate{QueryApproverUserGroupUIDs: &queryList}, testEncryptionKey()); err != nil {
		t.Fatal(err)
	}

	assertResolves(t, ctx, s, both.UID, ApproverKindQuery, []uuid.UUID{dba.UID})
}

func TestTwoLevelApproval_PartialThenComplete(t *testing.T) {
	t.Parallel()

	for _, order := range []string{"server_first", "group_first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()

			s := setupTestStore(t)
			ctx := context.Background()
			f := newTwoLevelFixture(t, ctx, s, order)

			first, second := f.app, f.ops
			firstLevel, firstRole := ApprovalLevelServer, ApproverRoleServerApprover

			if order == "group_first" {
				first, second = f.ops, f.app
				firstLevel, firstRole = ApprovalLevelServerGroup, ApproverRoleServerGroupApprover
			}

			out, err := f.approve(t, ctx, s, first)
			if err != nil {
				t.Fatalf("first approve: %v", err)
			}

			if out.Completed || out.Grant != nil || out.Request.Status != GrantRequestPending {
				t.Fatalf("first approve completed the request: %+v", out)
			}

			if len(out.Recorded) != 1 || out.Recorded[0].Level != firstLevel || out.Recorded[0].ApproverRole != firstRole {
				t.Fatalf("recorded = %+v, want one %s/%s", out.Recorded, firstLevel, firstRole)
			}

			pending := mustStatus(t, ctx, s, f.request.UID, GrantRequestPending)
			if len(pending.Approvals) != 1 {
				t.Fatalf("approvals attached = %d, want 1", len(pending.Approvals))
			}

			out, err = f.approve(t, ctx, s, second)
			if err != nil {
				t.Fatalf("second approve: %v", err)
			}

			if !out.Completed || out.Grant == nil || out.Request.Status != GrantRequestApproved {
				t.Fatalf("second approve did not complete: %+v", out)
			}

			if out.Request.DecidedBy == nil || *out.Request.DecidedBy != second.UID {
				t.Errorf("decided_by = %v, want %s", out.Request.DecidedBy, second.UID)
			}

			done := mustStatus(t, ctx, s, f.request.UID, GrantRequestApproved)
			if len(done.Approvals) != 2 {
				t.Errorf("approvals = %d, want 2", len(done.Approvals))
			}
		})
	}
}

func TestTwoLevelApproval_OneUserBothLevels(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "both")

	out, err := f.approve(t, ctx, s, f.both)
	if err != nil {
		t.Fatal(err)
	}

	if !out.Completed || len(out.Recorded) != 2 {
		t.Fatalf("one user in both levels: completed=%v recorded=%d, want true/2", out.Completed, len(out.Recorded))
	}
}

func TestTwoLevelApproval_Admin(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "admin")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	grant, req, err := s.ApproveGrantRequest(ctx, f.request.UID, f.admin.UID)
	if err != nil {
		t.Fatal(err)
	}

	if grant == nil || req.Status != GrantRequestApproved {
		t.Fatal("admin approval did not complete the request")
	}

	roles := map[ApprovalLevel]string{}
	for _, a := range req.Approvals {
		roles[a.Level] = a.ApproverRole
	}

	if roles[ApprovalLevelServer] != ApproverRoleServerApprover || roles[ApprovalLevelServerGroup] != ApproverRoleAdmin {
		t.Errorf("roles = %v, want server=server_approver, server_group=admin", roles)
	}

	// An admin may approve their own request.
	own, err := s.CreateGrantRequest(ctx, &GrantRequest{UserID: f.admin.UID, GrantDefinitionID: f.def.UID, DatabaseID: f.server.UID})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.ApproveGrantRequest(ctx, own.UID, f.admin.UID); err != nil {
		t.Errorf("admin self-approval: %v", err)
	}
}

func TestTwoLevelApproval_SelfApprovalRefusedAtEachLevel(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "self")

	for _, approver := range []*User{f.app, f.ops, f.both} {
		own, err := s.CreateGrantRequest(ctx, &GrantRequest{UserID: approver.UID, GrantDefinitionID: f.def.UID, DatabaseID: f.server.UID})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := s.ApproveGrantRequestAs(ctx, own.UID, f.as(t, ctx, s, approver)); !errors.Is(err, ErrSelfApproval) {
			t.Errorf("%s self-approval err = %v, want ErrSelfApproval", approver.Username, err)
		}
	}
}

func TestTwoLevelApproval_DoubleClickAndNonApprover(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "double")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	if _, err := f.approve(t, ctx, s, f.app); !errors.Is(err, ErrApprovalLevelAlreadyRecorded) {
		t.Errorf("double click err = %v, want ErrApprovalLevelAlreadyRecorded", err)
	}

	if _, err := f.approve(t, ctx, s, f.app2); !errors.Is(err, ErrApprovalLevelAlreadyRecorded) {
		t.Errorf("second approver of the same level err = %v, want ErrApprovalLevelAlreadyRecorded", err)
	}

	outsider, err := s.CreateUser(ctx, "tl_outsider", "hash", []string{RoleConnector})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.approve(t, ctx, s, outsider); !errors.Is(err, ErrNotGrantRequestApprover) {
		t.Errorf("outsider err = %v, want ErrNotGrantRequestApprover", err)
	}

	if _, err := s.ApproveGrantRequestAs(ctx, uuid.New(), f.as(t, ctx, s, f.ops)); !errors.Is(err, ErrGrantRequestNotFound) {
		t.Errorf("missing request err = %v, want ErrGrantRequestNotFound", err)
	}
}

func TestTwoLevelApproval_ConcurrentApproversOfOneLevel(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "race")

	approvers := []GrantRequestApprover{f.as(t, ctx, s, f.app), f.as(t, ctx, s, f.app2)}
	errs := make([]error, len(approvers))

	var wg sync.WaitGroup

	for i := range approvers {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			_, errs[i] = s.ApproveGrantRequestAs(ctx, f.request.UID, approvers[i])
		}(i)
	}

	wg.Wait()

	ok, already := 0, 0

	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrApprovalLevelAlreadyRecorded):
			already++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}

	if ok != 1 || already != 1 {
		t.Errorf("ok=%d already=%d, want 1/1", ok, already)
	}

	got := mustStatus(t, ctx, s, f.request.UID, GrantRequestPending)
	if len(got.Approvals) != 1 {
		t.Errorf("approvals = %d, want 1", len(got.Approvals))
	}
}

func TestTwoLevelApproval_DenyAndCancelAfterPartial(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "deny")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	denied, err := s.DenyGrantRequest(ctx, f.request.UID, f.ops.UID, "no")
	if err != nil {
		t.Fatal(err)
	}

	if denied.Status != GrantRequestDenied || len(denied.Approvals) != 1 {
		t.Errorf("deny after partial: status=%s approvals=%d, want denied/1", denied.Status, len(denied.Approvals))
	}

	second, err := s.CreateGrantRequest(ctx, &GrantRequest{UserID: f.requester.UID, GrantDefinitionID: f.def.UID, DatabaseID: f.server.UID})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.ApproveGrantRequestAs(ctx, second.UID, f.as(t, ctx, s, f.ops)); err != nil {
		t.Fatal(err)
	}

	canceled, err := s.CancelGrantRequest(ctx, second.UID, f.requester.UID)
	if err != nil {
		t.Fatal(err)
	}

	if canceled.Status != GrantRequestCancelled || len(canceled.Approvals) != 1 {
		t.Errorf("cancel after partial: status=%s approvals=%d", canceled.Status, len(canceled.Approvals))
	}

	list, err := s.ListGrantRequests(ctx, GrantRequestFilter{UserID: &f.requester.UID})
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range list {
		if len(r.Approvals) != 1 {
			t.Errorf("listing: request %s approvals = %d, want 1", r.UID, len(r.Approvals))
		}
	}
}

func TestTwoLevelApproval_DefinitionChangesBetweenApprovals(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "defedit")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	edited := *f.def
	edited.DurationSeconds = 7200

	next, err := s.UpdateGrantDefinition(ctx, &edited)
	if err != nil {
		t.Fatal(err)
	}

	out, err := f.approve(t, ctx, s, f.ops)
	if err != nil {
		t.Fatal(err)
	}

	if out.Grant == nil || out.Grant.GrantDefinitionID != next.UID {
		t.Errorf("grant issued from %v, want the live version %s", out.Grant, next.UID)
	}

	// Deactivated between the two approvals: the second one is refused.
	g := newTwoLevelFixture(t, ctx, s, "defoff")

	if _, err := g.approve(t, ctx, s, g.app); err != nil {
		t.Fatal(err)
	}

	if err := s.DeactivateGrantDefinition(ctx, g.def.UID); err != nil {
		t.Fatal(err)
	}

	if _, err := g.approve(t, ctx, s, g.ops); !errors.Is(err, ErrDefinitionInactive) {
		t.Errorf("err = %v, want ErrDefinitionInactive", err)
	}
}

func TestTwoLevelApproval_LevelAddedWhilePending(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "added")

	// Start with the group level only.
	empty := []uuid.UUID{}
	if err := s.UpdateServer(ctx, f.server.UID, ServerUpdate{AccessApproverUserGroupUIDs: &empty}, testEncryptionKey()); err != nil {
		t.Fatal(err)
	}

	// The server level appears while the request is pending: it is required.
	own := []uuid.UUID{f.appGroup.UID}
	if err := s.UpdateServer(ctx, f.server.UID, ServerUpdate{AccessApproverUserGroupUIDs: &own}, testEncryptionKey()); err != nil {
		t.Fatal(err)
	}

	out, err := f.approve(t, ctx, s, f.ops)
	if err != nil {
		t.Fatal(err)
	}

	if out.Completed {
		t.Fatal("the group approval completed a request the server level now also requires")
	}

	if out, err = f.approve(t, ctx, s, f.app); err != nil || !out.Completed {
		t.Fatalf("server approval: completed=%v err=%v", out != nil && out.Completed, err)
	}
}

func TestTwoLevelApproval_LevelRemovedCompletes(t *testing.T) {
	t.Parallel()

	type edit func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest

	cases := []struct {
		name  string
		first func(f *twoLevelFixture) *User
		run   edit
	}{
		{
			name:  "server list emptied",
			first: func(f *twoLevelFixture) *User { return f.ops },
			run: func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest {
				t.Helper()

				empty := []uuid.UUID{}
				done, err := s.UpdateServerCompleting(ctx, f.server.UID, ServerUpdate{AccessApproverUserGroupUIDs: &empty}, testEncryptionKey())
				if err != nil {
					t.Fatal(err)
				}

				return done
			},
		},
		{
			name:  "group list emptied",
			first: func(f *twoLevelFixture) *User { return f.app },
			run: func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest {
				t.Helper()

				f.group.AccessApproverUserGroupUIDs = nil
				done, err := s.UpdateServerGroupCompleting(ctx, f.group)
				if err != nil {
					t.Fatal(err)
				}

				return done
			},
		},
		{
			name:  "server leaves the group",
			first: func(f *twoLevelFixture) *User { return f.app },
			run: func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest {
				t.Helper()

				done, err := s.RemoveServerFromGroupCompleting(ctx, f.group.UID, f.server.UID)
				if err != nil {
					t.Fatal(err)
				}

				return done
			},
		},
		{
			name:  "membership replaced",
			first: func(f *twoLevelFixture) *User { return f.app },
			run: func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest {
				t.Helper()

				done, err := s.SetServerGroupMembersCompleting(ctx, f.group.UID, []uuid.UUID{})
				if err != nil {
					t.Fatal(err)
				}

				return done
			},
		},
		{
			name:  "group deleted",
			first: func(f *twoLevelFixture) *User { return f.app },
			run: func(t *testing.T, ctx context.Context, s *Store, f *twoLevelFixture) []CompletedGrantRequest {
				t.Helper()

				done, err := s.DeleteServerGroupCompleting(ctx, f.group.UID)
				if err != nil {
					t.Fatal(err)
				}

				return done
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := setupTestStore(t)
			ctx := context.Background()
			f := newTwoLevelFixture(t, ctx, s, "removed"+string(rune('a'+i)))
			first := tc.first(f)

			if _, err := f.approve(t, ctx, s, first); err != nil {
				t.Fatal(err)
			}

			done := tc.run(t, ctx, s, f)
			if len(done) != 1 || done[0].Grant == nil || done[0].Request.UID != f.request.UID {
				t.Fatalf("completed = %+v, want the pending request with a grant", done)
			}

			got := mustStatus(t, ctx, s, f.request.UID, GrantRequestApproved)
			if got.DecidedBy == nil || *got.DecidedBy != first.UID {
				t.Errorf("decided_by = %v, want the last recorded approver %s", got.DecidedBy, first.UID)
			}

			if got.ResultingGrantID == nil || *got.ResultingGrantID != done[0].Grant.UID {
				t.Error("resulting grant not linked")
			}
		})
	}
}

func TestTwoLevelApproval_BothRemovedFallsBackToAdmins(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "fallback")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	// Emptying the server level first leaves the group level outstanding.
	empty := []uuid.UUID{}

	done, err := s.UpdateServerCompleting(ctx, f.server.UID, ServerUpdate{AccessApproverUserGroupUIDs: &empty}, testEncryptionKey())
	if err != nil || len(done) != 0 {
		t.Fatalf("server emptied: completed=%v err=%v, want none", done, err)
	}

	f.group.AccessApproverUserGroupUIDs = nil

	done, err = s.UpdateServerGroupCompleting(ctx, f.group)
	if err != nil || len(done) != 0 {
		t.Fatalf("group emptied: completed=%v err=%v, want none (falls back to admins)", done, err)
	}

	mustStatus(t, ctx, s, f.request.UID, GrantRequestPending)

	if _, err := f.approve(t, ctx, s, f.ops); !errors.Is(err, ErrNotGrantRequestApprover) {
		t.Errorf("former approver err = %v, want ErrNotGrantRequestApprover", err)
	}

	out, err := s.ApproveGrantRequestAs(ctx, f.request.UID, f.as(t, ctx, s, f.admin))
	if err != nil || !out.Completed || len(out.Recorded) != 0 {
		t.Fatalf("admin approval: %+v, %v", out, err)
	}
}

func TestTwoLevelApproval_EditSkipsInactiveAndOutOfScope(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "skip")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	if err := s.DeactivateGrantDefinition(ctx, f.def.UID); err != nil {
		t.Fatal(err)
	}

	f.group.AccessApproverUserGroupUIDs = nil

	done, err := s.UpdateServerGroupCompleting(ctx, f.group)
	if err != nil || len(done) != 0 {
		t.Fatalf("inactive definition: completed=%v err=%v, want none", done, err)
	}

	// Every required level is now recorded; once the definition is back, the
	// next approval by an approver of a required level finishes it.
	if err := s.ReactivateGrantDefinition(ctx, f.def.UID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.approve(t, ctx, s, f.ops); !errors.Is(err, ErrNotGrantRequestApprover) {
		t.Errorf("ops (no longer required) err = %v, want ErrNotGrantRequestApprover", err)
	}

	out, err := f.approve(t, ctx, s, f.app2)
	if err != nil || !out.Completed || len(out.Recorded) != 0 {
		t.Fatalf("finishing approval: %+v, %v", out, err)
	}

	// Out of scope: a definition scoped to the group no longer covers the
	// server once it leaves, so the removal does not complete the request.
	g := newTwoLevelFixture(t, ctx, s, "scope")
	scoped := *g.def
	scoped.ServerGroupUIDs = []uuid.UUID{g.group.UID}

	if _, err := s.UpdateGrantDefinition(ctx, &scoped); err != nil {
		t.Fatal(err)
	}

	if _, err := g.approve(t, ctx, s, g.app); err != nil {
		t.Fatal(err)
	}

	done, err = s.RemoveServerFromGroupCompleting(ctx, g.group.UID, g.server.UID)
	if err != nil || len(done) != 0 {
		t.Fatalf("out of scope: completed=%v err=%v, want none", done, err)
	}

	mustStatus(t, ctx, s, g.request.UID, GrantRequestPending)
}

func TestPreviewApproverEdits(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "preview")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatal(err)
	}

	emptyList := []uuid.UUID{}

	check := func(name string, got []GrantRequest, err error, want int) {
		t.Helper()

		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if len(got) != want {
			t.Errorf("%s: would complete %d, want %d", name, len(got), want)
		}
	}

	got, err := s.PreviewServerGroupEdit(ctx, f.group.UID, ServerGroupEditPreview{AccessApprovers: &emptyList})
	check("group list emptied", got, err, 1)

	got, err = s.PreviewServerGroupEdit(ctx, f.group.UID, ServerGroupEditPreview{Delete: true})
	check("group deleted", got, err, 1)

	got, err = s.PreviewServerGroupEdit(ctx, f.group.UID, ServerGroupEditPreview{MemberUIDs: &emptyList})
	check("server leaves", got, err, 1)

	keep := []uuid.UUID{f.server.UID}
	got, err = s.PreviewServerGroupEdit(ctx, f.group.UID, ServerGroupEditPreview{MemberUIDs: &keep})
	check("membership unchanged", got, err, 0)

	// The server level is the one already approved: emptying it completes
	// nothing, the group level is still outstanding.
	got, err = s.PreviewServerAccessApproversEdit(ctx, f.server.UID, emptyList)
	check("server list emptied", got, err, 0)

	// Nothing was written by any preview.
	mustStatus(t, ctx, s, f.request.UID, GrantRequestPending)

	members, err := s.ListServerGroupMemberUIDs(ctx, f.group.UID)
	if err != nil || len(members) != 1 {
		t.Errorf("preview changed membership: %v, %v", members, err)
	}

	if _, err := s.PreviewServerGroupEdit(ctx, uuid.New(), ServerGroupEditPreview{Delete: true}); !errors.Is(err, ErrServerGroupNotFound) {
		t.Errorf("missing group err = %v, want ErrServerGroupNotFound", err)
	}
}

func TestCompletingEditsReportErrors(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()

	a, err := s.CreateServerGroup(ctx, &ServerGroup{Name: "completing dup a"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.CreateServerGroup(ctx, &ServerGroup{Name: "completing dup b"}); err != nil {
		t.Fatal(err)
	}

	a.Name = "completing dup b"
	if _, err := s.UpdateServerGroupCompleting(ctx, a); !errors.Is(err, ErrServerGroupDuplicate) {
		t.Errorf("duplicate name err = %v, want ErrServerGroupDuplicate", err)
	}

	if _, err := s.UpdateServerGroupCompleting(ctx, &ServerGroup{UID: uuid.New(), Name: "ghost"}); !errors.Is(err, ErrServerGroupNotFound) {
		t.Errorf("missing group err = %v, want ErrServerGroupNotFound", err)
	}

	if _, err := s.DeleteServerGroupCompleting(ctx, uuid.New()); !errors.Is(err, ErrServerGroupNotFound) {
		t.Errorf("delete missing group err = %v, want ErrServerGroupNotFound", err)
	}

	// A membership edit naming a server that does not exist fails its insert.
	if _, err := s.AddServerToGroupCompleting(ctx, a.UID, uuid.New()); err == nil {
		t.Error("adding a missing server succeeded")
	}

	if _, err := s.SetServerGroupMembersCompleting(ctx, a.UID, []uuid.UUID{uuid.New()}); err == nil {
		t.Error("setting a missing member succeeded")
	}

	if _, err := s.PreviewServerGroupEdit(ctx, a.UID, ServerGroupEditPreview{MemberUIDs: &[]uuid.UUID{uuid.New()}}); err == nil {
		t.Error("previewing a missing member succeeded")
	}

	// A canceled context surfaces as an error on every entry point.
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := s.ApproveGrantRequestAs(canceled, uuid.New(), GrantRequestApprover{IsAdmin: true}); err == nil {
		t.Error("approve with a canceled context succeeded")
	}

	if _, err := s.ResolveServerApproverLevelsByServers(canceled, []uuid.UUID{uuid.New()}, ApproverKindAccess); err == nil {
		t.Error("resolve with a canceled context succeeded")
	}

	if _, err := s.ResolveServerApproverGroupsByServers(canceled, []uuid.UUID{uuid.New()}, ApproverKindAccess); err == nil {
		t.Error("flat resolve with a canceled context succeeded")
	}

	if _, err := s.ResolveServerApproverLevels(canceled, uuid.New(), ApproverKindAccess); err == nil {
		t.Error("one-server resolve with a canceled context succeeded")
	}

	if _, err := s.PreviewServerAccessApproversEdit(canceled, uuid.New(), nil); err == nil {
		t.Error("preview with a canceled context succeeded")
	}

	if _, err := s.ListGrantRequests(canceled, GrantRequestFilter{}); err == nil {
		t.Error("list with a canceled context succeeded")
	}
}

// An approval stands when its approver later leaves the group that made them
// eligible, and an edit after the grant is issued leaves that grant alone.
func TestTwoLevelApproval_ApprovalOutlivesMembershipAndIssuedGrantOutlivesEdits(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "outlive")

	if _, err := f.approve(t, ctx, s, f.app); err != nil {
		t.Fatalf("server-level approve: %v", err)
	}

	if err := s.RemoveUserFromUserGroup(ctx, f.appGroup.UID, f.app.UID); err != nil {
		t.Fatalf("RemoveUserFromUserGroup: %v", err)
	}

	out, err := f.approve(t, ctx, s, f.ops)
	if err != nil {
		t.Fatalf("group-level approve: %v", err)
	}

	if !out.Completed || out.Grant == nil || len(out.Request.Approvals) != 2 {
		t.Fatalf("the departed approver's approval did not count: %+v", out)
	}

	none := []uuid.UUID{}

	completed, err := s.UpdateServerCompleting(ctx, f.server.UID,
		ServerUpdate{AccessApproverUserGroupUIDs: &none}, testEncryptionKey())
	if err != nil {
		t.Fatalf("UpdateServerCompleting: %v", err)
	}

	if len(completed) != 0 {
		t.Errorf("an edit after issuance completed %d requests", len(completed))
	}

	if err := s.DeleteServerGroup(ctx, f.group.UID); err != nil {
		t.Fatalf("DeleteServerGroup: %v", err)
	}

	grant, err := s.GetGrantByUID(ctx, out.Grant.UID)
	if err != nil {
		t.Fatalf("GetGrantByUID: %v", err)
	}

	if grant.RevokedAt != nil || !grant.ExpiresAt.Equal(out.Grant.ExpiresAt) {
		t.Errorf("issued grant changed under an approver edit: %+v", grant)
	}

	mustStatus(t, ctx, s, f.request.UID, GrantRequestApproved)
}

// auto_approve definitions skip both levels: the request is issued with no
// level approval recorded.
func TestTwoLevelApproval_AutoApproveSkipsLevels(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	f := newTwoLevelFixture(t, ctx, s, "auto")

	grant, req, err := s.AutoApproveGrantRequest(ctx, f.request.UID, f.requester.UID)
	if err != nil {
		t.Fatalf("AutoApproveGrantRequest: %v", err)
	}

	if grant == nil || req.Status != GrantRequestApproved || req.DecidedBy != nil {
		t.Fatalf("auto-approve did not issue the grant: grant=%v req=%+v", grant, req)
	}

	done := mustStatus(t, ctx, s, f.request.UID, GrantRequestApproved)
	if len(done.Approvals) != 0 {
		t.Errorf("auto-approve recorded %d level approvals, want 0", len(done.Approvals))
	}
}
