package notify

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/fclairamb/dbbat/internal/store"
)

// Slack interaction action IDs carried by the approval Approve / Deny buttons.
// Distinct from the grant-request ones so the inbound handler can tell a
// query hold from a grant request by action id alone.
const (
	// ActionApproveQuery releases a held statement.
	ActionApproveQuery = "query_approval_approve"
	// ActionDenyQuery rejects a held statement.
	ActionDenyQuery = "query_approval_deny"
)

// ApprovalHold is what the escalator needs to render a message.
type ApprovalHold struct {
	QueryUID      uuid.UUID
	ConnectionUID uuid.UUID
	// Definition is the grant definition the held statement runs under; it
	// picks the channel. Nil uses the default channel.
	Definition   *store.GrantDefinition
	Username     string
	DatabaseName string
	SQL          string
	// SQLTruncated: SQL is only the start of a longer statement.
	SQLTruncated bool
	Pattern      string
	StartedAt    time.Time
}

// slackPoster is the escalator's entire outbound surface. It takes rendered
// blocks rather than opaque slack.MsgOptions so a test can assert on what
// Slack would actually display — the state machine's whole point is that a
// resolved hold never leaves a live Approve button, and never asserts an
// outcome that did not happen.
type slackPoster interface {
	postBlocks(ctx context.Context, channel string, blocks []slack.Block) (string, string, error)
	updateBlocks(ctx context.Context, channel, ts string, blocks []slack.Block) error
}

// clientPoster adapts *slack.Client to slackPoster.
type clientPoster struct {
	client *slack.Client
}

func (c clientPoster) postBlocks(ctx context.Context, channel string, blocks []slack.Block) (string, string, error) {
	return c.client.PostMessageContext(ctx, channel, slack.MsgOptionBlocks(blocks...))
}

func (c clientPoster) updateBlocks(ctx context.Context, channel, ts string, blocks []slack.Block) error {
	//nolint:dogsled // chat.update returns channel/ts/text we have no use for
	_, _, _, err := c.client.UpdateMessageContext(ctx, channel, ts, slack.MsgOptionBlocks(blocks...))

	return err
}

// ApprovalEscalator posts a Slack message for a hold that is still pending
// after a fixed delay, and updates that message in place the moment the hold
// resolves — by any route.
//
// The trigger is purely time-based. There is no live-subscriber detection and
// no cluster-wide presence bookkeeping: if an admin was watching, they had the
// delay to act, and resolving the hold cancels the pending notification. That
// behaves identically in the case that actually matters (nobody watching) and
// is dramatically simpler.
//
// Exactly one instance posts per hold because the timer is owned by the
// replica running the parked session — the session is pinned to one pod
// anyway, so no election is needed.
type ApprovalEscalator struct {
	poster  slackPoster
	channel string
	// channelFor, when set, picks the channel from a hold's definition. Nil
	// means every hold goes to channel.
	channelFor  func(context.Context, *store.GrantDefinition) string
	publicURL   string
	interactive bool
	delay       time.Duration
	// includeSQL controls whether query text is copied into Slack. Slack is a
	// lower trust boundary than the dbbat UI and this feature pipes production
	// SQL into it, so it is switchable off.
	includeSQL bool
	log        *slog.Logger

	mu      sync.Mutex
	pending map[uuid.UUID]*escalation
}

// escalation is the per-hold timer plus, once fired, the posted message's
// coordinates so it can be edited in place.
type escalation struct {
	timer   *time.Timer
	hold    ApprovalHold
	channel string
	ts      string
	posted  bool

	// inFlight is true while the Slack post is on the wire. A resolution
	// landing in that window has no message to edit yet, so it parks the
	// outcome below and fire applies it the instant the post returns.
	inFlight bool

	// resolved and the three fields under it record that parked outcome.
	// They exist so the follow-up edit states the *real* result: a message
	// that confidently asserts the wrong outcome is the same class of problem
	// as a stale Approve button, and an approved hold rendering "abandoned —
	// the client gave up" is exactly that.
	resolved   bool
	status     string
	resolvedBy string
	reason     string
}

// NewApprovalEscalator returns an escalator, or nil when escalation is
// disabled (no notifier, or a non-positive delay). A nil escalator is a
// no-op on every method.
func NewApprovalEscalator(notifier *SlackNotifier, delay time.Duration, includeSQL bool, log *slog.Logger) *ApprovalEscalator {
	if notifier == nil || delay <= 0 {
		return nil
	}

	e := newApprovalEscalator(
		clientPoster{notifier.client}, notifier.channel, notifier.publicURL, notifier.Interactive(),
		delay, includeSQL, log,
	)
	e.channelFor = notifier.holdChannelFor

	return e
}

// newApprovalEscalator is the injectable constructor behind
// NewApprovalEscalator.
func newApprovalEscalator(
	poster slackPoster,
	channel, publicURL string,
	interactive bool,
	delay time.Duration,
	includeSQL bool,
	log *slog.Logger,
) *ApprovalEscalator {
	return &ApprovalEscalator{
		poster:      poster,
		channel:     channel,
		publicURL:   publicURL,
		interactive: interactive,
		delay:       delay,
		includeSQL:  includeSQL,
		log:         log,
		pending:     make(map[uuid.UUID]*escalation),
	}
}

// Schedule arms the escalation timer for a hold.
func (e *ApprovalEscalator) Schedule(ctx context.Context, hold ApprovalHold) {
	if e == nil {
		return
	}

	esc := &escalation{hold: hold}

	e.mu.Lock()
	if _, exists := e.pending[hold.QueryUID]; exists {
		e.mu.Unlock()

		return
	}

	e.pending[hold.QueryUID] = esc
	e.mu.Unlock()

	// Detach from the request context: the notification is about a hold that
	// outlives whatever HTTP/proxy context created it.
	postCtx := context.WithoutCancel(ctx)

	esc.timer = time.AfterFunc(e.delay, func() { e.fire(postCtx, hold.QueryUID) })
}

// holdChannel is the channel a hold is posted to.
func (e *ApprovalEscalator) holdChannel(ctx context.Context, hold ApprovalHold) string {
	if e.channelFor == nil {
		return e.channel
	}

	return e.channelFor(ctx, hold.Definition)
}

// fire posts the escalation message once the delay elapses without a decision.
func (e *ApprovalEscalator) fire(ctx context.Context, queryUID uuid.UUID) {
	e.mu.Lock()
	esc, ok := e.pending[queryUID]

	if ok {
		esc.inFlight = true
	}
	e.mu.Unlock()

	if !ok {
		return
	}

	blocks := e.buildHoldBlocks(esc.hold, "", "", "")

	channel, ts, err := e.poster.postBlocks(ctx, e.holdChannel(ctx, esc.hold), blocks)
	if err != nil {
		e.mu.Lock()
		esc.inFlight = false

		// A resolution arrived while the post was failing: there is no
		// message to edit, so stop tracking the hold rather than leaving an
		// entry that can never be resolved.
		if esc.resolved {
			delete(e.pending, queryUID)
		}
		e.mu.Unlock()

		if e.log != nil {
			e.log.WarnContext(ctx, "approval escalation post failed", slog.Any("error", err))
		}

		return
	}

	e.mu.Lock()
	esc.channel = channel
	esc.ts = ts
	esc.posted = true
	esc.inFlight = false

	// Resolved while the post was in flight — edit it straight away rather
	// than leaving a live Approve button on a dead hold. The outcome parked by
	// Resolved is used verbatim, so the edit states what actually happened.
	resolved, status, by, reason := esc.resolved, esc.status, esc.resolvedBy, esc.reason
	if resolved {
		delete(e.pending, queryUID)
	}
	e.mu.Unlock()

	if resolved {
		e.updateMessage(ctx, channel, ts, esc.hold, status, by, reason)
	}
}

// Resolved cancels a not-yet-fired escalation, or rewrites the posted message
// in place if it already fired.
//
// Because there is no approval timeout, a posted message would otherwise stay
// actionable indefinitely — and a stale Approve button that silently no-ops is
// worse than no button at all, especially when it can linger for hours.
func (e *ApprovalEscalator) Resolved(ctx context.Context, queryUID uuid.UUID, status, byName, reason string) {
	if e == nil {
		return
	}

	e.mu.Lock()

	esc, ok := e.pending[queryUID]
	if !ok {
		e.mu.Unlock()

		return
	}

	// The post is on the wire: there is no message to edit yet. Park the real
	// outcome and let fire apply it — it holds the channel/ts the moment they
	// exist. Rendering a placeholder here would publish a message asserting an
	// outcome that never happened.
	if esc.inFlight {
		esc.resolved = true
		esc.status = status
		esc.resolvedBy = byName
		esc.reason = reason
		e.mu.Unlock()

		return
	}

	delete(e.pending, queryUID)
	e.mu.Unlock()

	if esc.timer != nil {
		esc.timer.Stop()
	}

	if !esc.posted {
		return
	}

	e.updateMessage(context.WithoutCancel(ctx), esc.channel, esc.ts, esc.hold, status, byName, reason)
}

func (e *ApprovalEscalator) updateMessage(ctx context.Context, channel, ts string, hold ApprovalHold, status, byName, reason string) {
	if channel == "" || ts == "" {
		return
	}

	blocks := e.buildHoldBlocks(hold, status, byName, reason)

	if err := e.poster.updateBlocks(ctx, channel, ts, blocks); err != nil {
		if e.log != nil {
			e.log.WarnContext(ctx, "approval escalation update failed", slog.Any("error", err))
		}
	}
}

// buildHoldBlocks renders the message. Approve/Deny buttons appear only while
// the hold is still pending *and* an inbound interaction transport is
// configured; every resolved render drops them, which is how stale buttons
// disappear.
func (e *ApprovalEscalator) buildHoldBlocks(hold ApprovalHold, status, byName, reason string) []slack.Block {
	header := slack.NewHeaderBlock(slack.NewTextBlockObject(
		"plain_text",
		fmt.Sprintf("%s Query awaiting approval — %s", approvalEmoji(status), hold.Username),
		false, false,
	))

	body := fmt.Sprintf("*User*: %s\n*Database*: %s\n*Matched pattern*: `%s`\n*Held for*: %s\n*Status*: %s",
		EscapeSlackText(hold.Username),
		EscapeSlackText(hold.DatabaseName),
		EscapeSlackText(hold.Pattern),
		formatHeldFor(hold.StartedAt),
		approvalStatusLabel(status),
	)

	if byName != "" {
		body += "\n*Resolved by*: " + EscapeSlackText(byName)
	}

	if reason != "" {
		body += "\n*Reason*: " + EscapeSlackText(reason)
	}

	blocks := []slack.Block{
		header,
		slack.NewSectionBlock(slack.NewTextBlockObject("mrkdwn", body, false, false), nil, nil),
	}

	if e.includeSQL && hold.SQL != "" {
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject("mrkdwn", "```"+EscapeSlackText(truncateSQL(hold.SQL, MaxSlackSQLLength))+"```", false, false), nil, nil,
		))

		if hold.SQLTruncated {
			blocks = append(blocks, slack.NewContextBlock("",
				slack.NewTextBlockObject("mrkdwn", SQLTruncatedNotice, false, false),
			))
		}
	}

	if status == "" && e.interactive {
		blocks = append(blocks, approvalActionsBlock(hold.QueryUID.String()))
	}

	link := fmt.Sprintf("%s/app/connections/%s?watch=1", e.publicURL, hold.ConnectionUID)
	blocks = append(blocks, slack.NewContextBlock("",
		slack.NewTextBlockObject("mrkdwn", fmt.Sprintf("<%s|Watch this connection in dbbat →>", link), false, false),
	))

	return blocks
}

// SQLTruncatedNotice is shown wherever a held statement's text is displayed
// and was cut at 8 KB.
const SQLTruncatedNotice = "Statement truncated to 8 KB: the full text was matched but is not shown."

// MaxSlackSQLLength bounds the query text copied into a Slack message.
const MaxSlackSQLLength = 500

// approvalActionsBlock renders the Approve / Deny buttons, carrying the *query*
// uid — approval is by query uid, and the waiting session re-checks that it is
// its own before acting on the decision.
func approvalActionsBlock(queryUID string) *slack.ActionBlock {
	approve := slack.NewButtonBlockElement(
		ActionApproveQuery, queryUID,
		slack.NewTextBlockObject("plain_text", "✅ Approve", true, false),
	).WithStyle(slack.StylePrimary).WithConfirm(slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject("plain_text", "Approve this query?", false, false),
		slack.NewTextBlockObject("plain_text", "The statement runs immediately against the target database.", false, false),
		slack.NewTextBlockObject("plain_text", "Approve", false, false),
		slack.NewTextBlockObject("plain_text", "Cancel", false, false),
	))

	deny := slack.NewButtonBlockElement(
		ActionDenyQuery, queryUID,
		slack.NewTextBlockObject("plain_text", "❌ Deny", true, false),
	).WithStyle(slack.StyleDanger).WithConfirm(slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject("plain_text", "Deny this query?", false, false),
		slack.NewTextBlockObject("plain_text", "The client gets an error. It cannot be undone.", false, false),
		slack.NewTextBlockObject("plain_text", "Deny", false, false),
		slack.NewTextBlockObject("plain_text", "Cancel", false, false),
	))

	return slack.NewActionBlock("query_approval_actions", approve, deny)
}

func approvalEmoji(status string) string {
	switch status {
	case "":
		return "⏸️"
	case "approved":
		return "✅"
	case "denied":
		return "❌"
	case "abandoned":
		return "🚪"
	default:
		return "❔"
	}
}

// approvalStatusLabel spells out the outcome. "abandoned" is deliberately
// worded so nobody reads it as a rejection: the client gave up, nothing ran,
// and there is nothing left to approve.
func approvalStatusLabel(status string) string {
	switch status {
	case "":
		return "pending — waiting for an approver"
	case "approved":
		return "approved — the statement ran"
	case "denied":
		return "denied — the client got an error"
	case "abandoned":
		return "abandoned — the client gave up before anyone decided (nothing ran)"
	default:
		return status
	}
}

func formatHeldFor(since time.Time) string {
	if since.IsZero() {
		return "—"
	}

	d := time.Since(since).Round(time.Second)

	return d.String()
}

func truncateSQL(sql string, limit int) string {
	if len(sql) <= limit {
		return sql
	}

	return sql[:limit] + " …(truncated)"
}
