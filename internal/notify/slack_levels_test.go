package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/fclairamb/dbbat/internal/store"
)

func twoLevelLines(serverApproved bool) []ApprovalLevelLine {
	server := ApprovalLevelLine{Level: "server", ApproverGroupNames: []string{"app-team"}, ApproverSlackIDs: []string{"U0APP"}}
	if serverApproved {
		server.ApprovedBy = "bob"
		server.ApproverSlackIDs = nil
	}

	return []ApprovalLevelLine{
		server,
		{Level: "server_group", ApproverGroupNames: []string{"ops"}, ApproverSlackIDs: []string{"U0OPS"}},
	}
}

func TestNotifier_CreatedWithLevelsListsOneLinePerLevel(t *testing.T) {
	t.Parallel()

	fake := newFakeSlack(t)
	n := &SlackNotifier{client: fake.client(), channel: "#dbbat", publicURL: "https://example.com", interactive: true, log: nopLogger()}

	ev := sampleEvent(GrantActionCreated)
	ev.Request.SlackChannel = nil
	ev.Request.SlackMessageTS = nil
	ev.Interactive = true
	ev.Levels = twoLevelLines(false)
	ev.ApproverSlackIDs = []string{"U0ADM1"}

	n.NotifyGrantRequest(context.Background(), ev)

	blocks := fake.postCalls[0].Get("blocks")
	for _, want := range []string{"one approval from each level", "Server (app-team)", "Server group (ops)", "@U0APP", "@U0OPS", ActionApprove} {
		if !strings.Contains(blocks, want) {
			t.Errorf("blocks missing %q: %s", want, blocks)
		}
	}

	// Per-level mentions replace the flat admin mention.
	if strings.Contains(blocks, "U0ADM1") {
		t.Errorf("blocks mention the admins next to level lines: %s", blocks)
	}
}

func TestNotifier_LevelApprovedUpdatesAndRepliesInThread(t *testing.T) {
	t.Parallel()

	fake := newFakeSlack(t)
	n := &SlackNotifier{client: fake.client(), channel: "#dbbat", publicURL: "https://example.com", interactive: true, log: nopLogger()}

	ev := sampleEvent(GrantActionLevelApproved)
	ev.Interactive = true
	ev.Levels = twoLevelLines(true)
	ev.Decider = &store.User{Username: "bob"}
	ev.DeciderSlackID = "U0BOB"

	n.NotifyGrantRequest(context.Background(), ev)

	if got := fake.updateCount(); got != 1 {
		t.Fatalf("update calls = %d, want 1", got)
	}

	blocks := fake.updateCalls[0].Get("blocks")
	for _, want := range []string{"approved by bob", "partially approved", ActionApprove, ActionDeny} {
		if !strings.Contains(blocks, want) {
			t.Errorf("updated blocks missing %q: %s", want, blocks)
		}
	}

	if got := fake.postCount(); got != 1 {
		t.Fatalf("thread replies = %d, want 1", got)
	}

	reply := fake.postCalls[0]
	if reply.Get("thread_ts") != "1.2" {
		t.Errorf("reply thread_ts = %q, want 1.2", reply.Get("thread_ts"))
	}

	text := reply.Get("text")
	if !strings.Contains(text, "U0OPS") || strings.Contains(text, "U0APP") || !strings.Contains(text, "U0BOB") {
		t.Errorf("reply should mention the decider and only the approvers still needed: %s", text)
	}

	// A renewal-thread root is never updated, and gets no level reply either.
	root := sampleEvent(GrantActionLevelApproved)
	uid := root.Request.UID
	root.Request.SlackThreadRootUID = &uid
	n.NotifyGrantRequest(context.Background(), root)

	if fake.updateCount() != 1 || fake.postCount() != 1 {
		t.Error("a renewal-thread root was updated or replied to")
	}
}

func TestLevelApprovedReplyText(t *testing.T) {
	t.Parallel()

	ev := sampleEvent(GrantActionLevelApproved)
	ev.Levels = twoLevelLines(true)

	got := LevelApprovedReplyText(ev)
	if !strings.Contains(got, "an approver approved this request for the *server* level") ||
		!strings.Contains(got, "Still needed: server group (ops) <@U0OPS>") {
		t.Errorf("reply = %q", got)
	}

	ev.Decider = &store.User{Username: "carol"}
	ev.Levels = []ApprovalLevelLine{{Level: "server_group", ApproverGroupNames: []string{"ops"}}}

	if got := LevelApprovedReplyText(ev); !strings.Contains(got, "carol approved this request.") ||
		!strings.Contains(got, "Still needed: server group (ops).") {
		t.Errorf("reply = %q", got)
	}
}

func TestLevelsTextAfterDecision(t *testing.T) {
	t.Parallel()

	ev := sampleEvent(GrantActionDenied)
	ev.Levels = twoLevelLines(true)

	got := levelsText(ev)
	if !strings.Contains(got, "✅ approved by bob") || strings.Contains(got, "U0OPS") || !strings.Contains(got, "(ops): —") {
		t.Errorf("levels after a decision = %q", got)
	}

	ev.Levels = nil
	if levelsText(ev) != "" {
		t.Error("no levels should render nothing")
	}

	if statusLabel(sampleEvent(GrantActionLevelApproved)) != "pending (partially approved)" ||
		statusEmoji(sampleEvent(GrantActionLevelApproved)) != "🔐" {
		t.Error("level_approved should render as pending")
	}
}
