package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/events"
	"github.com/fclairamb/dbbat/internal/notify"
	"github.com/fclairamb/dbbat/internal/store"
)

// twoLevelAPIFixture: the fixture's approver is a server-level access
// approver (f.group on the server); groupApprover is a server-group-level one.
type twoLevelAPIFixture struct {
	*serverApproverFixture

	opsGroup      *store.UserGroup
	groupApprover *store.User
	serverGroup   *store.ServerGroup
}

func newTwoLevelAPIFixture(t *testing.T, suffix string) *twoLevelAPIFixture {
	t.Helper()

	f := newServerApproverFixture(t, suffix)

	ops, err := f.dataStore.CreateUserGroup(f.ctx, &store.UserGroup{Name: "group-ops-" + suffix})
	if err != nil {
		t.Fatalf("create user group: %v", err)
	}

	groupApprover := createTestUser(t, f.dataStore, "gapprover-"+suffix, "gapproverpass123", []string{store.RoleConnector})
	if err := f.dataStore.AddUserToUserGroup(f.ctx, ops.UID, groupApprover.UID); err != nil {
		t.Fatalf("add user to group: %v", err)
	}

	f.setServerApprovers(t, store.ApproverKindAccess, f.group.UID)
	sg := f.putTargetInGroupWithApprovers(t, "sg-"+suffix, store.ApproverKindAccess, ops.UID)

	return &twoLevelAPIFixture{serverApproverFixture: f, opsGroup: ops, groupApprover: groupApprover, serverGroup: sg}
}

type decodedLevel struct {
	Level              string     `json:"level"`
	ApprovedBy         *uuid.UUID `json:"approved_by"`
	ApprovedByUsername string     `json:"approved_by_username"`
	ApproverRole       string     `json:"approver_role"`
	ApproverUserGroups []struct {
		Name string `json:"name"`
	} `json:"approver_user_groups"`
}

type decodedRequest struct {
	UID            string         `json:"uid"`
	Status         string         `json:"status"`
	ApproverRole   string         `json:"approver_role"`
	ApprovalLevels []decodedLevel `json:"approval_levels"`
	ApproverLevels []string       `json:"approver_levels"`
}

func decodeApprove(t *testing.T, w *httptest.ResponseRecorder) (decodedRequest, bool) {
	t.Helper()

	var body struct {
		GrantRequest decodedRequest  `json:"grant_request"`
		Grant        json.RawMessage `json:"grant"`
	}

	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode approve: %v (%s)", err, w.Body.String())
	}

	return body.GrantRequest, len(body.Grant) > 0 && string(body.Grant) != "null"
}

func (f *twoLevelAPIFixture) get(t *testing.T, user *store.User, req *store.GrantRequest) decodedRequest {
	t.Helper()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/grant-requests/x", nil)
	c.Params = gin.Params{{Key: "uid", Value: req.UID.String()}}
	c.Set(contextKeyUser, user)

	f.server.handleGetGrantRequest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("get got %d: %s", w.Code, w.Body.String())
	}

	var out decodedRequest
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	return out
}

func (f *twoLevelAPIFixture) auditCount(t *testing.T, eventType string) int {
	t.Helper()

	events, err := f.dataStore.ListAuditEvents(f.ctx, store.AuditFilter{EventType: &eventType, Limit: 100})
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}

	return len(events)
}

func TestTwoLevelApprovalAPI_PartialThenComplete(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_api")
	req := f.newGrantRequest(t, "tl-api-1", f.requester)

	// Before anybody approves, each approver sees the level they can record.
	if got := f.get(t, f.groupApprover, req); got.ApproverRole != ApproverHatServerGroup ||
		len(got.ApproverLevels) != 1 || got.ApproverLevels[0] != "server_group" || len(got.ApprovalLevels) != 2 {
		t.Fatalf("group approver view = %+v", got)
	}

	w := f.decide(t, f.approver, req)
	if w.Code != http.StatusOK {
		t.Fatalf("server-level approve got %d: %s", w.Code, w.Body.String())
	}

	partial, hasGrant := decodeApprove(t, w)
	if partial.Status != "pending" || hasGrant {
		t.Fatalf("partial approval: status=%s grant=%v, want pending and no grant", partial.Status, hasGrant)
	}

	if len(partial.ApprovalLevels) != 2 || partial.ApprovalLevels[0].Level != "server" ||
		partial.ApprovalLevels[0].ApprovedByUsername != f.approver.Username ||
		partial.ApprovalLevels[0].ApproverRole != store.ApproverRoleServerApprover ||
		partial.ApprovalLevels[1].ApprovedBy != nil {
		t.Errorf("approval_levels after the server approval = %+v", partial.ApprovalLevels)
	}

	if partial.ApprovalLevels[1].ApproverUserGroups[0].Name != f.opsGroup.Name {
		t.Errorf("group level names %+v, want %s", partial.ApprovalLevels[1].ApproverUserGroups, f.opsGroup.Name)
	}

	if len(partial.ApproverLevels) != 0 || partial.ApproverRole != ApproverHatServer {
		t.Errorf("approver after their own level: levels=%v role=%s, want none/server_approver",
			partial.ApproverLevels, partial.ApproverRole)
	}

	// The same approver clicking again: their level is recorded, another is outstanding.
	if w := f.decide(t, f.approver, req); w.Code != http.StatusConflict {
		t.Fatalf("double approve got %d, want 409: %s", w.Code, w.Body.String())
	}

	// The non-admin listing still shows the request to the group approver.
	if _, listed := f.listRequestsAs(t, f.groupApprover)[req.UID.String()]; !listed {
		t.Error("the group approver's listing misses the request waiting on their level")
	}

	w = f.decide(t, f.groupApprover, req)
	if w.Code != http.StatusOK {
		t.Fatalf("group-level approve got %d: %s", w.Code, w.Body.String())
	}

	done, hasGrant := decodeApprove(t, w)
	if done.Status != "approved" || !hasGrant {
		t.Fatalf("completing approval: status=%s grant=%v", done.Status, hasGrant)
	}

	if n := f.auditCount(t, "grant_request.level_approved"); n != 2 {
		t.Errorf("level_approved audit entries = %d, want 2", n)
	}

	if n := f.auditCount(t, "grant_request.approved"); n != 1 {
		t.Errorf("approved audit entries = %d, want 1", n)
	}

	// Once decided, the levels shown are the recorded ones.
	if got := f.get(t, f.admin, req); len(got.ApprovalLevels) != 2 || len(got.ApproverLevels) != 0 {
		t.Errorf("decided view = %+v", got)
	}
}

func TestTwoLevelApprovalAPI_SelfApprovalAtGroupLevel(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_self")
	own := f.newGrantRequest(t, "tl-self-1", f.groupApprover)

	w := f.decide(t, f.groupApprover, own)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "your own") {
		t.Fatalf("group approver self-approval got %d (%s), want 403", w.Code, w.Body.String())
	}

	// The requester's own view: no hat, nothing to approve.
	if got := f.get(t, f.groupApprover, own); got.ApproverRole != "" || len(got.ApproverLevels) != 0 {
		t.Errorf("own request view = %+v", got)
	}

	// An admin approves every outstanding level in one call.
	w = f.decide(t, f.admin, own)
	if done, hasGrant := decodeApprove(t, w); w.Code != http.StatusOK || done.Status != "approved" || !hasGrant {
		t.Fatalf("admin approve got %d: %s", w.Code, w.Body.String())
	}
}

// TestTwoLevelApprovalAPI_ApproveErrorMapping drives the store errors the
// handler maps, through the approve path.
func TestTwoLevelApprovalAPI_ApproveErrorMapping(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_errs")
	req := f.newGrantRequest(t, "tl-errs-1", f.requester)

	// The gate refuses an outsider before the store; the store refuses the
	// same caller on its own too.
	approver, err := f.server.grantRequestApprover(f.ctx, f.outsider)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.dataStore.ApproveGrantRequestAs(f.ctx, req.UID, approver); err == nil {
		t.Error("store accepted an outsider's approval")
	}

	if _, err := f.server.approveGrantRequest(f.ctx, req.UID, f.outsider, decisionSourceWeb); err == nil {
		t.Error("approveGrantRequest accepted an outsider")
	}

	if _, err := f.server.approveGrantRequest(f.ctx, req.UID, f.requester, decisionSourceWeb); err == nil {
		t.Error("approveGrantRequest accepted the requester")
	}
}

func TestTwoLevelApprovalAPI_SlackTransports(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_slack")

	for i, u := range []*store.User{f.approver, f.groupApprover} {
		if _, err := f.dataStore.CreateUserIdentity(f.ctx, &store.UserIdentity{
			UserID: u.UID, Provider: store.IdentityTypeSlack, ProviderID: "UTL" + string(rune('A'+i)),
		}); err != nil {
			t.Fatalf("CreateUserIdentity: %v", err)
		}
	}

	req := f.newGrantRequest(t, "tl-slack-1", f.requester)

	waitFor := func(what string, cond func(*store.GrantRequest) bool) {
		t.Helper()

		deadline := time.Now().Add(5 * time.Second)

		for time.Now().Before(deadline) {
			got, err := f.dataStore.GetGrantRequest(f.ctx, req.UID)
			if err == nil && cond(got) {
				return
			}

			time.Sleep(20 * time.Millisecond)
		}

		t.Fatalf("timed out waiting for %s", what)
	}

	// Socket Mode: the server-level approver's click records a partial approval.
	cb := blockActionCallback(notify.ActionApprove, req.UID.String(), "")
	cb.User.ID = "UTLA"

	if !f.server.dispatchSlackCallback(f.server, cb) {
		t.Fatal("dispatch refused the approve callback")
	}

	waitFor("the partial approval", func(r *store.GrantRequest) bool {
		return r.Status == store.GrantRequestPending && len(r.Approvals) == 1
	})

	// A second click from the same approver is the ephemeral refusal: nothing recorded.
	f.server.processSlackDecision(f.ctx, f.server, "UTLA", "", notify.GrantActionApproved, req.UID)

	if got, _ := f.dataStore.GetGrantRequest(f.ctx, req.UID); len(got.Approvals) != 1 || got.Status != store.GrantRequestPending {
		t.Fatalf("second click changed the request: %+v", got)
	}

	// Inbound HTTP: the group approver completes it.
	body := slackInteractionBody(t, notify.ActionApprove, req.UID.String(), "UTLB", "")
	c := newSignedSlackRequest(t, body)
	f.server.serveSlackInteraction(c, testSigningSecret, f.server)

	if c.Writer.Status() != http.StatusOK {
		t.Fatalf("interaction status = %d", c.Writer.Status())
	}

	waitFor("the completing approval", func(r *store.GrantRequest) bool {
		return r.Status == store.GrantRequestApproved && len(r.Approvals) == 2
	})

	// The Slack level lines carry per-level mentions.
	other := f.newGrantRequest(t, "tl-slack-2", f.requester)
	lines := f.server.approvalLevelLines(f.ctx, other, true)

	if len(lines) != 2 || len(lines[0].ApproverSlackIDs) != 1 || lines[0].ApproverSlackIDs[0] != "UTLA" ||
		len(lines[1].ApproverSlackIDs) != 1 || lines[1].ApproverSlackIDs[0] != "UTLB" {
		t.Errorf("level lines = %+v", lines)
	}
}

// editRequest runs a handler with a JSON body and path params as the admin.
func (f *twoLevelAPIFixture) editRequest(
	t *testing.T, handler gin.HandlerFunc, method, target string, body any, params gin.Params,
) map[string]any {
	t.Helper()

	var reader *bytes.Reader

	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}

		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, target, reader)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set(contextKeyUser, f.admin)

	handler(c)

	if w.Code != http.StatusOK {
		t.Fatalf("%s %s got %d: %s", method, target, w.Code, w.Body.String())
	}

	out := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}

	return out
}

func wouldComplete(t *testing.T, body map[string]any) int {
	t.Helper()

	list, ok := body["would_complete_grant_requests"].([]any)
	if !ok {
		t.Fatalf("no would_complete_grant_requests in %v", body)
	}

	return len(list)
}

func TestTwoLevelApprovalAPI_EditsCompleteAndPreview(t *testing.T) {
	t.Parallel()

	type step struct {
		name string
		run  func(t *testing.T, f *twoLevelAPIFixture) map[string]any
	}

	steps := []step{
		{"server list emptied", func(t *testing.T, f *twoLevelAPIFixture) map[string]any {
			t.Helper()

			return f.editRequest(t, f.server.handleUpdateDatabase, http.MethodPut, "/api/v1/servers/x",
				map[string]any{"access_approver_user_group_uids": []string{}},
				gin.Params{{Key: "uid", Value: f.target.UID.String()}})
		}},
		{"group list emptied", func(t *testing.T, f *twoLevelAPIFixture) map[string]any {
			t.Helper()

			return f.editRequest(t, f.server.handleUpdateServerGroup, http.MethodPatch, "/api/v1/server-groups/x",
				map[string]any{"name": f.serverGroup.Name, "access_approver_user_group_uids": []string{}},
				gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}})
		}},
		{"membership replaced", func(t *testing.T, f *twoLevelAPIFixture) map[string]any {
			t.Helper()

			return f.editRequest(t, f.server.handleUpdateServerGroup, http.MethodPatch, "/api/v1/server-groups/x",
				map[string]any{
					"name": f.serverGroup.Name, "member_uids": []string{},
					"access_approver_user_group_uids": []string{f.opsGroup.UID.String()},
				},
				gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}})
		}},
		{"member removed", func(t *testing.T, f *twoLevelAPIFixture) map[string]any {
			t.Helper()

			return f.editRequest(t, f.server.handleRemoveServerGroupMember, http.MethodDelete, "/api/v1/server-groups/x/members/y", nil,
				gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}, {Key: "server_uid", Value: f.target.UID.String()}})
		}},
		{"group deleted", func(t *testing.T, f *twoLevelAPIFixture) map[string]any {
			t.Helper()

			return f.editRequest(t, f.server.handleDeleteServerGroup, http.MethodDelete, "/api/v1/server-groups/x", nil,
				gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}})
		}},
	}

	for i, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			t.Parallel()

			f := newTwoLevelAPIFixture(t, "tl_edit"+string(rune('a'+i)))
			req := f.newGrantRequest(t, "tl-edit-1", f.requester)

			// The server edit completes a request whose group level is
			// approved; every other edit one whose server level is.
			first := f.approver
			if i == 0 {
				first = f.groupApprover
			}

			if w := f.decide(t, first, req); w.Code != http.StatusOK {
				t.Fatalf("first approval got %d", w.Code)
			}

			body := st.run(t, f)
			if n, _ := body["completed_grant_requests"].(float64); n != 1 {
				t.Errorf("completed_grant_requests = %v, want 1 (%v)", body["completed_grant_requests"], body)
			}

			got, err := f.dataStore.GetGrantRequest(f.ctx, req.UID)
			if err != nil || got.Status != store.GrantRequestApproved || got.DecidedBy == nil || *got.DecidedBy != first.UID {
				t.Fatalf("after the edit: %+v, %v", got, err)
			}

			if n := f.auditCount(t, "grant_request.approved"); n != 1 {
				t.Errorf("approved audit entries = %d, want 1", n)
			}
		})
	}

	t.Run("member added completes nothing", func(t *testing.T) {
		t.Parallel()

		f := newTwoLevelAPIFixture(t, "tl_edit_add")
		other := f.newTargetServer(t, "tl_edit_add_other")

		body := f.editRequest(t, f.server.handleAddServerGroupMember, http.MethodPut, "/api/v1/server-groups/x/members/y", nil,
			gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}, {Key: "server_uid", Value: other.UID.String()}})
		if n, _ := body["completed_grant_requests"].(float64); n != 0 {
			t.Errorf("completed_grant_requests = %v, want 0", body["completed_grant_requests"])
		}
	})
}

func TestTwoLevelApprovalAPI_ReferencesPreview(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_refs")
	req := f.newGrantRequest(t, "tl-refs-1", f.requester)

	if w := f.decide(t, f.approver, req); w.Code != http.StatusOK {
		t.Fatalf("approve got %d", w.Code)
	}

	groupParams := gin.Params{{Key: "uid", Value: f.serverGroup.UID.String()}}
	serverParams := gin.Params{{Key: "uid", Value: f.target.UID.String()}}

	cases := []struct {
		name    string
		handler gin.HandlerFunc
		target  string
		params  gin.Params
		want    int
	}{
		{"server, no proposal", f.server.handleGetServerReferences, "/x", serverParams, 0},
		{
			"server list emptied (server level already approved)", f.server.handleGetServerReferences,
			"/x?access_approver_user_group_uids=", serverParams, 0,
		},
		{"group, no proposal", f.server.handleGetServerGroupReferences, "/x", groupParams, 0},
		{
			"group list emptied", f.server.handleGetServerGroupReferences,
			"/x?access_approver_user_group_uids=", groupParams, 1,
		},
		{
			"group list kept", f.server.handleGetServerGroupReferences,
			"/x?access_approver_user_group_uids=" + f.opsGroup.UID.String(), groupParams, 0,
		},
		{"server leaves", f.server.handleGetServerGroupReferences, "/x?member_uids=", groupParams, 1},
		{"group deleted", f.server.handleGetServerGroupReferences, "/x?delete=true", groupParams, 1},
	}

	for _, tc := range cases {
		body := f.editRequest(t, tc.handler, http.MethodGet, tc.target, nil, tc.params)

		if got := wouldComplete(t, body); got != tc.want {
			t.Errorf("%s: would complete %d, want %d", tc.name, got, tc.want)
		}
	}

	body := f.editRequest(t, f.server.handleGetServerGroupReferences, http.MethodGet, "/x?delete=true", nil, groupParams)
	list, ok := body["would_complete_grant_requests"].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("would_complete_grant_requests missing: %v", body)
	}

	entry, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("completion entry is not an object: %v", list[0])
	}

	if entry["username"] != f.requester.Username || entry["server_name"] != f.target.Name {
		t.Errorf("preview entry = %v", entry)
	}

	// Nothing was written.
	if got, _ := f.dataStore.GetGrantRequest(f.ctx, req.UID); got.Status != store.GrantRequestPending {
		t.Errorf("a preview changed the request: %s", got.Status)
	}

	// Malformed proposals are 400s, a missing group a 404.
	for _, tc := range []struct {
		handler gin.HandlerFunc
		target  string
		params  gin.Params
		want    int
	}{
		{f.server.handleGetServerReferences, "/x?access_approver_user_group_uids=nope", serverParams, http.StatusBadRequest},
		{f.server.handleGetServerGroupReferences, "/x?access_approver_user_group_uids=nope", groupParams, http.StatusBadRequest},
		{f.server.handleGetServerGroupReferences, "/x?member_uids=nope", groupParams, http.StatusBadRequest},
		{f.server.handleGetServerGroupReferences, "/x?delete=true", gin.Params{{Key: "uid", Value: uuid.NewString()}}, http.StatusNotFound},
		{f.server.handleGetServerGroupReferences, "/x", gin.Params{{Key: "uid", Value: "bad"}}, http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, tc.target, nil)
		c.Params = tc.params
		c.Set(contextKeyUser, f.admin)

		tc.handler(c)

		if w.Code != tc.want {
			t.Errorf("%s got %d, want %d", tc.target, w.Code, tc.want)
		}
	}
}

func TestTwoLevelApprovalAPI_StreamEvent(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_stream")
	req := f.newGrantRequest(t, "tl-stream-1", f.requester)

	ev := &events.Event{
		Topic: events.TopicApprovalsPending,
		Type:  events.EventGrantRequestUpdated,
		Data:  map[string]any{"grant_request_uid": req.UID.String()},
	}

	for _, tc := range []struct {
		user *store.User
		want bool
	}{
		{f.requester, true},
		{f.approver, true},
		{f.groupApprover, true},
		{f.outsider, false},
		{f.admin, true},
	} {
		a := &streamAuthorizer{server: f.server, user: tc.user, cache: newAuthDecisionCache()}
		if got := a.mayReadApprovalEvent(f.ctx, ev); got != tc.want {
			t.Errorf("%s may read = %v, want %v", tc.user.Username, got, tc.want)
		}
	}

	missing := &events.Event{Topic: events.TopicApprovalsPending, Type: events.EventGrantRequestUpdated, Data: map[string]any{}}
	a := &streamAuthorizer{server: f.server, user: f.approver, cache: newAuthDecisionCache()}

	if a.mayReadApprovalEvent(f.ctx, missing) {
		t.Error("an event with no request uid was readable")
	}

	gone := &events.Event{
		Topic: events.TopicApprovalsPending, Type: events.EventGrantRequestUpdated,
		Data: map[string]any{"grant_request_uid": uuid.NewString()},
	}
	if a.mayReadApprovalEvent(f.ctx, gone) {
		t.Error("an event for a missing request was readable")
	}

	// Publishing with no broker is a no-op, and with one it lands on the topic.
	f.server.publishGrantRequestUpdate(req)

	broker := events.New()
	f.server.broker = broker

	sub := broker.Subscribe(func(string, *events.Event) bool { return true }, 0)
	defer sub.Close()

	if !sub.Subscribe(events.TopicApprovalsPending) {
		t.Fatal("subscribe refused")
	}

	f.server.publishGrantRequestUpdate(req)

	select {
	case got := <-sub.Events():
		if got.Type != events.EventGrantRequestUpdated || got.Data["grant_request_uid"] != req.UID.String() {
			t.Errorf("event = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no grant request event published")
	}
}

func TestWriteApproveError(t *testing.T) {
	t.Parallel()

	srv := testServer()

	for _, tc := range []struct {
		err  error
		want int
	}{
		{store.ErrGrantRequestNotFound, http.StatusNotFound},
		{store.ErrInvalidTransition, http.StatusConflict},
		{store.ErrDefinitionInactive, http.StatusConflict},
		{ErrRequestOutOfScope, http.StatusConflict},
		{store.ErrApprovalLevelAlreadyRecorded, http.StatusConflict},
		{store.ErrSelfApproval, http.StatusForbidden},
		{store.ErrNotGrantRequestApprover, http.StatusForbidden},
		{errTestBoom, http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/x", nil)

		srv.writeApproveError(c, tc.err)

		if w.Code != tc.want {
			t.Errorf("%v -> %d, want %d", tc.err, w.Code, tc.want)
		}
	}
}

var errTestBoom = &testError{"boom"}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

func TestSlackInteraction_LevelErrorsAreEphemeral(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err  error
		want string
	}{
		{store.ErrApprovalLevelAlreadyRecorded, msgLevelAlreadyApproved},
		{store.ErrSelfApproval, msgNotApprover},
		{store.ErrNotGrantRequestApprover, msgNotApprover},
	} {
		rec := newEphemeralRecorder(t)
		dec := newStubDecider()
		dec.user = adminUser()
		dec.approveErr = tc.err

		testServer().processSlackDecision(context.Background(), dec, "U0ADM1", rec.srv.URL, notify.GrantActionApproved, uuid.New())

		if got := rec.lastPost(); got != tc.want {
			t.Errorf("%v: ephemeral = %q, want %q", tc.err, got, tc.want)
		}
	}

	// A partial approval: no decision thread reply (the notifier posts its own).
	dec := newStubDecider()
	dec.user = adminUser()
	dec.approveOutcome = sampleOutcome(notify.GrantActionLevelApproved)

	testServer().processSlackDecision(context.Background(), dec, "U0ADM1", "", notify.GrantActionApproved, uuid.New())

	if dec.threadReplied {
		t.Error("a partial approval posted the decision thread reply")
	}
}

func TestSlackIDsForUserGroups_DedupAndUnlinked(t *testing.T) {
	t.Parallel()

	f := newTwoLevelAPIFixture(t, "tl_ids")

	if _, err := f.dataStore.CreateUserIdentity(f.ctx, &store.UserIdentity{
		UserID: f.approver.UID, Provider: store.IdentityTypeSlack, ProviderID: "UIDS1",
	}); err != nil {
		t.Fatal(err)
	}

	// The outsider has no Slack identity; the approver appears twice.
	if err := f.dataStore.AddUserToUserGroup(f.ctx, f.group.UID, f.outsider.UID); err != nil {
		t.Fatal(err)
	}

	got := f.server.slackIDsForUserGroups(f.ctx, []uuid.UUID{f.group.UID, f.group.UID})
	if len(got) != 1 || got[0] != "UIDS1" {
		t.Errorf("slack ids = %v, want [UIDS1]", got)
	}
}
