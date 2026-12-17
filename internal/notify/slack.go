// Package notify implements notification channels for grant request
// lifecycle events. Today this is Slack-only. Notifications are posted
// outbound to a configured channel and, when an inbound transport is
// configured, carry interactive Approve / Deny buttons whose clicks flow
// back into the decision pipeline. Two inbound transports are supported: a
// signing-secret-verified HTTPS endpoint (see internal/api/slack_interactions.go)
// and an outbound Socket Mode connection for deployments that can't accept
// inbound Slack traffic (see internal/api/slack_socketmode.go). With neither
// configured the feature degrades to link-through-UI: messages have no
// buttons and the admin decides in the dbbat UI.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/store"
)

// GrantAction names the lifecycle event a notification refers to.
type GrantAction string

// Lifecycle actions a notification can describe. The cancel value matches
// the DB CHECK constraint spelling.
const (
	GrantActionCreated   GrantAction = "created"
	GrantActionApproved  GrantAction = "approved"
	GrantActionDenied    GrantAction = "denied"
	GrantActionCancelled GrantAction = "cancelled" //nolint:misspell // matches DB lifecycle value
	// GrantActionLevelApproved is a partial approval: one level approved,
	// another still outstanding. The request is still pending.
	GrantActionLevelApproved GrantAction = "level_approved"
)

// ApprovalLevelLine is one approval level of a request, rendered as one line
// of the Slack message.
type ApprovalLevelLine struct {
	// Level is "server" or "server_group".
	Level string
	// ApproverGroupNames are the user groups that approve this level.
	ApproverGroupNames []string
	// ApproverSlackIDs are the linked Slack IDs of their members, mentioned
	// while the level is waiting.
	ApproverSlackIDs []string
	// ApprovedBy names who approved the level; empty while it is waiting.
	ApprovedBy string
}

// Slack interaction action IDs carried by the Approve / Deny / Withdraw
// buttons. The inbound interaction handler matches on these; kept here so the
// button rendering and the handler can't drift.
const (
	ActionApprove = "grant_request_approve"
	ActionDeny    = "grant_request_deny"
	// ActionCancel is the requester's own Withdraw button. A channel message
	// is the same for every viewer, so it is shown to everyone; the handler
	// lets only the requester through.
	ActionCancel = "grant_request_cancel"
)

// ErrChannelMissing is returned by NewSlackNotifier when a bot token is
// set but no channel is configured.
var ErrChannelMissing = errors.New("DBB_SLACK_NOTIFY_BOT_TOKEN set without DBB_SLACK_NOTIFY_CHANNEL")

// ErrPublicURLMissing is returned by NewSlackNotifier when a bot token is
// set but no public URL is configured.
var ErrPublicURLMissing = errors.New("DBB_SLACK_NOTIFY_BOT_TOKEN set without DBB_PUBLIC_URL")

// ErrSigningSecretWithoutBotToken is returned by NewSlackNotifier when a
// signing secret is set but no bot token is: interactivity lives on
// notification messages, so it is meaningless without notifications.
var ErrSigningSecretWithoutBotToken = errors.New("DBB_SLACK_SIGNING_SECRET set without DBB_SLACK_NOTIFY_BOT_TOKEN")

// ErrAppTokenWithoutBotToken is returned by NewSlackNotifier when an
// app-level token (Socket Mode) is set but no bot token is: Socket Mode
// receives interactions that ride on notification messages and posts
// decisions with the bot token, so it is meaningless without notifications.
var ErrAppTokenWithoutBotToken = errors.New("DBB_SLACK_NOTIFY_APP_TOKEN set without DBB_SLACK_NOTIFY_BOT_TOKEN")

// GrantRequestEvent carries the data the notifier needs to render a
// message. Fields besides Request are looked up by the API handler before
// firing — denormalizing here keeps the notifier free of store lookups
// (so a slow DB doesn't block Slack and vice-versa).
type GrantRequestEvent struct {
	Action     GrantAction
	Request    *store.GrantRequest
	Definition *store.GrantDefinition
	Server     *store.Server
	Requester  *store.User
	// Decider is set when Action is approved/denied/canceled.
	Decider *store.User

	// RequesterSlackID is the requester's linked Slack user ID, or "" if
	// the requester has no linked Slack identity. Used to @-mention them.
	RequesterSlackID string
	// ApproverSlackIDs are the Slack user IDs of everyone who may decide this
	// request and has a linked Slack identity — every admin, plus the access
	// approvers resolved off the target server and its server groups. Used to
	// @-mention them on the pending message.
	//
	// It was admins only until servers grew their own approver lists; the fan-out
	// has to follow the authorization, or the people who can act never learn
	// there is anything to act on.
	ApproverSlackIDs []string
	// DeciderSlackID is the decider's linked Slack user ID (set on decision
	// events), used to @-mention them in the thread reply.
	DeciderSlackID string
	// Levels are the approval levels the request needs, one line each. Empty
	// when no level names approvers (admins decide).
	Levels []ApprovalLevelLine
	// Interactive requests Approve / Deny buttons on the pending message.
	// Only honored for GrantActionCreated; every other render (decision,
	// cancel) rebuilds blocks without buttons so stale buttons disappear.
	Interactive bool
}

// SlackPersister is the slice of the store API the notifier uses to
// remember which Slack message corresponds to a request, so it can
// chat.update on follow-ups.
type SlackPersister interface {
	SetGrantRequestSlackMessage(ctx context.Context, uid uuid.UUID, channel, ts string) error
	// SetGrantRequestSlackThread records that uid was posted as a reply under
	// rootUID, with the root's coordinates.
	SetGrantRequestSlackThread(ctx context.Context, uid, rootUID uuid.UUID, channel, ts string) error
	// FindRenewalRoot returns the thread root an auto-approved request can
	// reply under, or nil for "post top-level".
	FindRenewalRoot(
		ctx context.Context, userID, databaseID, lineageUID uuid.UUID, controls []string, since time.Time,
	) (*store.GrantRequest, error)
}

// SlackNotifier posts Block Kit messages to a configured channel for grant
// request lifecycle events. A nil notifier is a graceful no-op (returned
// from NewSlackNotifier when the bot token is unset).
type SlackNotifier struct {
	client        *slack.Client
	channel       string
	channels      map[string]string
	publicURL     string
	signingSecret string
	interactive   bool
	store         SlackPersister
	log           *slog.Logger

	// renewalWindow is how far back an auto-approved request looks for a
	// thread root; 0 disables threading. See config.SlackNotifyConfig.
	renewalWindow time.Duration
	// channelIDs maps a configured channel (often a "#name") to the channel ID
	// Slack returned for it, so a root's stored ID can be compared with the
	// channel a definition routes to now.
	channelIDs sync.Map

	// terminationSQL gates whether NotifyTermination copies statement text
	// into Slack — see config.SlackNotifyConfig.SQL.
	terminationSQL bool
	// terminationWindow is how long NotifyTermination keeps a thread open
	// for repeats — see terminationThreadWindow. A field rather than the
	// constant directly so a test can shrink it instead of waiting out a real
	// 10 minutes.
	terminationWindow time.Duration
	// terminationNow is the clock of the termination threads (nil = time.Now);
	// tests set it to step past the window without sleeping.
	terminationNow func() time.Time

	terminationMu      sync.Mutex
	terminationThreads map[terminationThreadKey]*terminationThread
}

// NewSlackNotifier returns a configured notifier or nil when the feature is
// disabled. A startup error fires only when notification is enabled but
// dependent fields are missing — silent disable is intentional for
// deployments that just don't want it.
//
//nolint:nilnil // nil notifier is the documented "disabled" sentinel
func NewSlackNotifier(cfg config.SlackNotifyConfig, publicURL string, persister SlackPersister, log *slog.Logger) (*SlackNotifier, error) {
	if !cfg.Enabled() {
		// A signing secret or app-level token without a bot token is a
		// misconfiguration: interactivity rides on notification messages, so
		// it can't work without the notifier. Fail fast rather than silently
		// disabling.
		if cfg.SigningSecret != "" {
			return nil, ErrSigningSecretWithoutBotToken
		}

		if cfg.AppToken != "" {
			return nil, ErrAppTokenWithoutBotToken
		}

		log.InfoContext(context.Background(), "slack notifications: disabled (DBB_SLACK_NOTIFY_BOT_TOKEN unset)")

		return nil, nil
	}

	if cfg.Channel == "" {
		return nil, ErrChannelMissing
	}

	if publicURL == "" {
		return nil, ErrPublicURLMissing
	}

	channels, err := cfg.ParseChannels()
	if err != nil {
		return nil, fmt.Errorf("parse slack notify channels: %w", err)
	}

	renewalWindow, err := cfg.ResolveRenewalWindow()
	if err != nil {
		return nil, fmt.Errorf("slack notify renewal window: %w", err)
	}

	return &SlackNotifier{
		renewalWindow: renewalWindow,
		client:        slack.New(cfg.BotToken),
		channel:       cfg.Channel,
		channels:      channels,
		publicURL:     strings.TrimRight(publicURL, "/"),
		signingSecret: cfg.SigningSecret,
		interactive:   cfg.Interactive(),
		store:         persister,
		log:           log,

		terminationSQL:     cfg.SQL,
		terminationWindow:  terminationThreadWindow,
		terminationThreads: make(map[terminationThreadKey]*terminationThread),
	}, nil
}

// channelFor picks the channel a grant definition's notifications go to.
// post is false when the definition opted out with the reserved "none" key.
// A nil definition or one without a notify_channel uses the default channel,
// and so does a key the operator has since removed from the config (with a
// WARN), because dropping the notification would be worse than misrouting it.
func (n *SlackNotifier) channelFor(ctx context.Context, def *store.GrantDefinition) (string, bool) {
	if def == nil || def.NotifyChannel == nil {
		return n.channel, true
	}

	key := *def.NotifyChannel
	if key == config.SlackNotifyChannelNone {
		return "", false
	}

	if ch, ok := n.channels[key]; ok {
		return ch, true
	}

	n.log.WarnContext(ctx, "slack notify channel not configured, using the default channel",
		slog.String("definition", def.Slug), slog.String("notify_channel", key))

	return n.channel, true
}

// holdChannelFor is channelFor for approval holds: a hold parks a statement
// until a human decides, so "none" falls back to the default channel rather
// than leaving a statement nobody is told about.
func (n *SlackNotifier) holdChannelFor(ctx context.Context, def *store.GrantDefinition) string {
	if channel, post := n.channelFor(ctx, def); post {
		return channel
	}

	return n.channel
}

// Interactive reports whether Approve / Deny buttons are rendered and the
// inbound interaction endpoint should be served. A nil notifier is never
// interactive.
func (n *SlackNotifier) Interactive() bool {
	if n == nil {
		return false
	}

	return n.interactive
}

// SigningSecret returns the Slack app signing secret used to verify inbound
// interaction callbacks. Empty on a nil notifier or when interactivity is
// disabled.
func (n *SlackNotifier) SigningSecret() string {
	if n == nil {
		return ""
	}

	return n.signingSecret
}

// NotifyGrantRequest posts a fresh message on creation and chat.update's
// the existing message on subsequent lifecycle events. All errors are
// logged and swallowed — notifications are best-effort and must never
// fail the API request that triggered them.
func (n *SlackNotifier) NotifyGrantRequest(ctx context.Context, ev GrantRequestEvent) {
	if n == nil {
		return
	}

	if ev.Request == nil {
		n.log.WarnContext(ctx, "slack notify called with nil request")

		return
	}

	target, post := n.channelFor(ctx, ev.Definition)

	blocks := buildBlocks(ev, n.publicURL)

	switch ev.Action { //nolint:exhaustive // non-Created actions all share the update branch in the default case
	case GrantActionCreated:
		if !post {
			return
		}

		channel, ts, err := n.client.PostMessageContext(
			ctx,
			target,
			slack.MsgOptionBlocks(blocks...),
			slack.MsgOptionAsUser(true),
		)
		if err != nil {
			n.log.WarnContext(ctx, "slack post failed", slog.Any("error", err))

			return
		}

		n.channelIDs.Store(target, channel)
		n.persistMessage(ctx, ev.Request.UID, channel, ts)

	default:
		// "none" silences the whole lifecycle, updates included.
		if !post {
			return
		}

		channel := derefString(ev.Request.SlackChannel)
		ts := derefString(ev.Request.SlackMessageTS)

		if channel == "" || ts == "" {
			// No prior post: an auto-approved request (it never fires Created),
			// the notifier was disabled when the request was created, or the
			// post failed. An auto-approved renewal replies in its chain's
			// thread; anything else gets a fresh message, whose coordinates
			// are kept so the request is a usable thread root and its later
			// replies (bytes, revocation) have somewhere to land.
			if n.replyInRenewalThread(ctx, ev, target) {
				return
			}

			newChannel, newTS, err := n.client.PostMessageContext(ctx, target, slack.MsgOptionBlocks(blocks...))
			if err != nil {
				n.log.WarnContext(ctx, "slack post (fallback) failed", slog.Any("error", err))

				return
			}

			n.channelIDs.Store(target, newChannel)
			n.persistMessage(ctx, ev.Request.UID, newChannel, newTS)

			return
		}

		if ev.Request.SlackThreadRootUID != nil {
			// The stored coordinates are the root's message, not this
			// request's: updating it would overwrite the root.
			return
		}

		if _, _, _, err := n.client.UpdateMessageContext(ctx, channel, ts, slack.MsgOptionBlocks(blocks...)); err != nil {
			n.log.WarnContext(ctx, "slack update failed", slog.Any("error", err))
		}

		// A partial approval edits the message silently; the thread reply
		// is what pings the approvers still needed.
		if ev.Action == GrantActionLevelApproved {
			n.PostThreadReply(ctx, channel, ts, LevelApprovedReplyText(ev))
		}
	}
}

// LevelApprovedReplyText is the thread reply after a partial approval: who
// approved which level, and a mention of only the approvers still needed.
func LevelApprovedReplyText(ev GrantRequestEvent) string {
	who := "an approver"

	switch {
	case ev.DeciderSlackID != "":
		who = "<@" + EscapeSlackText(ev.DeciderSlackID) + ">"
	case ev.Decider != nil:
		who = EscapeSlackText(userLabel(ev.Decider))
	}

	approved := make([]string, 0, len(ev.Levels))
	waiting := make([]string, 0, len(ev.Levels))

	for _, line := range ev.Levels {
		if line.ApprovedBy != "" {
			approved = append(approved, "*"+levelLabel(line.Level)+"*")

			continue
		}

		mentions := make([]string, 0, len(line.ApproverSlackIDs))
		for _, id := range line.ApproverSlackIDs {
			mentions = append(mentions, slackMention(id, ""))
		}

		entry := levelLabel(line.Level) + " (" + EscapeSlackText(strings.Join(line.ApproverGroupNames, ", ")) + ")"
		if len(mentions) > 0 {
			entry += " " + strings.Join(mentions, ", ")
		}

		waiting = append(waiting, entry)
	}

	text := fmt.Sprintf("☑️ %s approved this request", who)
	if len(approved) > 0 {
		text += " for the " + strings.Join(approved, " and ") + " level"
	}

	text += "."

	if len(waiting) > 0 {
		text += " Still needed: " + strings.Join(waiting, "; ") + "."
	}

	return text
}

// levelLabel is the human name of an approval level.
func levelLabel(level string) string {
	if level == string(store.ApprovalLevelServerGroup) {
		return "server group"
	}

	return "server"
}

// levelsText renders the *Approvals* block: one line per level, approved or
// waiting. Waiting levels mention their approvers only while the request is
// pending.
func levelsText(ev GrantRequestEvent) string {
	if len(ev.Levels) == 0 {
		return ""
	}

	pending := ev.Action == GrantActionCreated || ev.Action == GrantActionLevelApproved
	lines := make([]string, 0, len(ev.Levels)+1)
	lines = append(lines, "*Approvals* (one from each level):")

	for _, line := range ev.Levels {
		groups := EscapeSlackText(strings.Join(line.ApproverGroupNames, ", "))
		entry := fmt.Sprintf("• %s (%s): ", strings.ToUpper(levelLabel(line.Level)[:1])+levelLabel(line.Level)[1:], groups)

		switch {
		case line.ApprovedBy != "":
			entry += "✅ approved by " + EscapeSlackText(line.ApprovedBy)
		case pending:
			entry += "⏳ waiting"

			mentions := make([]string, 0, len(line.ApproverSlackIDs))
			for _, id := range line.ApproverSlackIDs {
				mentions = append(mentions, slackMention(id, ""))
			}

			if len(mentions) > 0 {
				entry += " — " + strings.Join(mentions, ", ")
			}
		default:
			entry += "—"
		}

		lines = append(lines, entry)
	}

	return strings.Join(lines, "\n")
}

func (n *SlackNotifier) persistMessage(ctx context.Context, uid uuid.UUID, channel, ts string) {
	if n.store == nil {
		return
	}

	if err := n.store.SetGrantRequestSlackMessage(ctx, uid, channel, ts); err != nil {
		n.log.WarnContext(ctx, "persist slack message failed", slog.Any("error", err))
	}
}

// sameChannel reports whether a stored channel (the ID Slack returned) is the
// channel target names. A "#name" target is resolved through the IDs seen in
// this process; one never seen is treated as different, which only costs a
// top-level post.
func (n *SlackNotifier) sameChannel(stored, target string) bool {
	if stored == target {
		return true
	}

	id, ok := n.channelIDs.Load(target)

	return ok && id == stored
}

// replyInRenewalThread posts an auto-approved renewal as a one-line reply in
// the thread of the first request of its chain and records the root on the
// renewal. It reports whether the event was handled; false means "post
// top-level" (threading off, no root, other channel, lookup failure).
func (n *SlackNotifier) replyInRenewalThread(ctx context.Context, ev GrantRequestEvent, target string) bool {
	if !isAutoApproved(ev) || n.renewalWindow <= 0 || n.store == nil || ev.Definition == nil || ev.Requester == nil {
		return false
	}

	root, err := n.store.FindRenewalRoot(
		ctx, ev.Request.UserID, ev.Request.DatabaseID, ev.Definition.LineageUID,
		ev.Definition.Controls, time.Now().Add(-n.renewalWindow),
	)
	if err != nil {
		n.log.WarnContext(ctx, "slack renewal root lookup failed, posting top-level", slog.Any("error", err))

		return false
	}

	if root == nil || root.UID == ev.Request.UID {
		return false
	}

	channel, ts := derefString(root.SlackChannel), derefString(root.SlackMessageTS)
	if channel == "" || ts == "" || !n.sameChannel(channel, target) {
		return false
	}

	if _, _, err := n.client.PostMessageContext(
		ctx, channel,
		slack.MsgOptionText(renewalText(ev, n.publicURL), false),
		slack.MsgOptionTS(ts),
	); err != nil {
		n.log.WarnContext(ctx, "slack renewal reply failed, posting top-level", slog.Any("error", err))

		return false
	}

	if err := n.store.SetGrantRequestSlackThread(ctx, ev.Request.UID, root.UID, channel, ts); err != nil {
		n.log.WarnContext(ctx, "persist slack thread failed", slog.Any("error", err))
	}

	return true
}

// renewalText is the one-line thread reply for an auto-approved renewal.
// It names the requester without mentioning them: a renewal is purely
// informational, and an automated client renewing on every stack would
// otherwise ping its owner on each reply.
func renewalText(ev GrantRequestEvent, publicURL string) string {
	text := fmt.Sprintf("⚡ renewed by %s for %s",
		EscapeSlackText(userLabel(ev.Requester)),
		formatDuration(ev.Definition.DurationSeconds))

	if j := strings.TrimSpace(ev.Request.Justification); j != "" {
		text += fmt.Sprintf(" — %q", EscapeSlackText(j))
	}

	return text + fmt.Sprintf(" · <%s/app/grant-requests|request>", publicURL)
}

// PostThreadReply posts a plain-text reply in the thread of an existing
// message (channel + ts). It notifies watchers of a decision — unlike a
// chat.update, which edits silently. Best-effort: errors are logged and
// swallowed, and a nil notifier or missing coordinates is a no-op.
func (n *SlackNotifier) PostThreadReply(ctx context.Context, channel, ts, text string) {
	if n == nil {
		return
	}

	if channel == "" || ts == "" {
		return
	}

	if _, _, err := n.client.PostMessageContext(
		ctx,
		channel,
		slack.MsgOptionText(text, false),
		slack.MsgOptionTS(ts),
	); err != nil {
		n.log.WarnContext(ctx, "slack thread reply failed", slog.Any("error", err))
	}
}

// buildBlocks renders a Block Kit message for the event. The same shape
// is used for create and update — only the status badge, mention line,
// decider line and (for pending + interactive) the action buttons change.
// The actions block is emitted only for GrantActionCreated + Interactive:
// every other render (decision, cancel) rebuilds without it, which is how
// stale buttons disappear once a request is decided.
func buildBlocks(ev GrantRequestEvent, publicURL string) []slack.Block {
	header := slack.NewHeaderBlock(slack.NewTextBlockObject(
		"plain_text",
		fmt.Sprintf("%s Grant request — %s", statusEmoji(ev), userLabel(ev.Requester)),
		false,
		false,
	))

	blocks := []slack.Block{header}

	if mention := mentionLine(ev); mention != "" {
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject("mrkdwn", mention, false, false), nil, nil,
		))
	}

	blocks = append(blocks, slack.NewSectionBlock(
		slack.NewTextBlockObject("mrkdwn", mainSectionText(ev), false, false), nil, nil,
	))

	if levels := levelsText(ev); levels != "" {
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject("mrkdwn", levels, false, false), nil, nil,
		))
	}

	// A partially approved request is still pending: its buttons stay.
	if (ev.Action == GrantActionCreated || ev.Action == GrantActionLevelApproved) && ev.Interactive {
		blocks = append(blocks, actionsBlock(ev.Request.UID.String()))
	}

	link := fmt.Sprintf("%s/app/grant-requests", publicURL)
	blocks = append(blocks, slack.NewContextBlock("",
		slack.NewTextBlockObject("mrkdwn", fmt.Sprintf("<%s|Review in dbbat →>", link), false, false),
	))

	return blocks
}

// mainSectionText renders the *Server* / *Definition* / … detail section.
func mainSectionText(ev GrantRequestEvent) string {
	dbName := "—"
	if ev.Server != nil {
		dbName = EscapeSlackText(ev.Server.Name)
	}

	defName := "—"

	durationText := ""

	if ev.Definition != nil {
		defName = EscapeSlackText(ev.Definition.Name)
		durationText = formatDuration(ev.Definition.DurationSeconds)
	}

	mainText := fmt.Sprintf(
		"*Server*: %s\n*Definition*: %s\n*Duration*: %s\n*Status*: %s",
		dbName, defName, durationText, statusLabel(ev),
	)

	if ev.Action != GrantActionCreated && ev.Action != GrantActionLevelApproved && ev.Decider != nil {
		mainText += fmt.Sprintf("\n*%s by*: %s",
			strings.Title(string(ev.Action)), //nolint:staticcheck // titlecase short verb is fine here
			EscapeSlackText(userLabel(ev.Decider)),
		)
	}

	if ev.Request.Justification != "" {
		mainText += "\n*Justification*: " + EscapeSlackText(ev.Request.Justification)
	}

	if ev.Request.DecisionReason != nil && *ev.Request.DecisionReason != "" {
		mainText += "\n*Reason*: " + EscapeSlackText(*ev.Request.DecisionReason)
	}

	return mainText
}

// mentionLine builds the "@requester requested access … @admin1, @admin2 —
// please approve or deny." sentence for the pending message. Linked users
// render as <@SLACK_ID>; unlinked users fall back to their plain username.
// The second sentence is dropped when no admins have a linked Slack
// identity (nobody to ping). Returns "" for non-created events.
func mentionLine(ev GrantRequestEvent) string {
	if ev.Action != GrantActionCreated {
		return ""
	}

	requester := slackMention(ev.RequesterSlackID, userLabel(ev.Requester))

	dbName := "—"
	if ev.Server != nil {
		dbName = EscapeSlackText(ev.Server.Name)
	}

	defName := "access"
	if ev.Definition != nil {
		defName = EscapeSlackText(ev.Definition.Name)
	}

	line := fmt.Sprintf("%s requested access on *%s* with *%s*.", requester, dbName, defName)

	// With approval levels, each level line mentions its own approvers.
	if len(ev.Levels) > 0 {
		return line + " It needs one approval from each level below."
	}

	if len(ev.ApproverSlackIDs) > 0 {
		mentions := make([]string, 0, len(ev.ApproverSlackIDs))
		for _, id := range ev.ApproverSlackIDs {
			mentions = append(mentions, slackMention(id, ""))
		}

		line += fmt.Sprintf(" %s — please approve or deny.", strings.Join(mentions, ", "))
	}

	return line
}

// actionsBlock renders the Approve / Deny / Withdraw buttons. All carry the
// request UID as value and a native confirm dialog to guard against
// fat-finger decisions.
func actionsBlock(requestUID string) *slack.ActionBlock {
	approve := slack.NewButtonBlockElement(
		ActionApprove, requestUID,
		slack.NewTextBlockObject("plain_text", "✅ Approve", true, false),
	).WithStyle(slack.StylePrimary).WithConfirm(slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject("plain_text", "Approve grant request?", false, false),
		slack.NewTextBlockObject("plain_text", "This grants the requested access immediately.", false, false),
		slack.NewTextBlockObject("plain_text", "Approve", false, false),
		slack.NewTextBlockObject("plain_text", "Cancel", false, false),
	))

	deny := slack.NewButtonBlockElement(
		ActionDeny, requestUID,
		slack.NewTextBlockObject("plain_text", "❌ Deny", true, false),
	).WithStyle(slack.StyleDanger).WithConfirm(slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject("plain_text", "Deny grant request?", false, false),
		slack.NewTextBlockObject("plain_text", "This rejects the request. It cannot be undone.", false, false),
		slack.NewTextBlockObject("plain_text", "Deny", false, false),
		slack.NewTextBlockObject("plain_text", "Cancel", false, false),
	))

	withdraw := slack.NewButtonBlockElement(
		ActionCancel, requestUID,
		slack.NewTextBlockObject("plain_text", "🚫 Withdraw (requester only)", true, false),
	).WithConfirm(slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject("plain_text", "Withdraw this request?", false, false),
		slack.NewTextBlockObject("plain_text", "Only the person who made this request can withdraw it. This cancels it and cannot be undone.", false, false),
		slack.NewTextBlockObject("plain_text", "Withdraw", false, false),
		slack.NewTextBlockObject("plain_text", "Keep", false, false),
	))

	return slack.NewActionBlock("grant_request_actions", approve, deny, withdraw)
}

// slackMention renders a Slack @-mention for a linked user (<@ID>) or falls
// back to the plain username for users without a linked Slack identity.
// A blank fallback yields "" so callers can skip empty entries. Both the ID
// and the fallback are escaped: the result is meant for mrkdwn text.
func slackMention(slackID, fallback string) string {
	if slackID != "" {
		return "<@" + EscapeSlackText(slackID) + ">"
	}

	return EscapeSlackText(fallback)
}

// slackEscaper replaces the three characters Slack treats as control
// sequences in mrkdwn text (mentions, links, entities).
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// EscapeSlackText escapes the Slack mrkdwn metacharacters (&, <, >) of a
// user-supplied string, so it renders as literal text instead of a live
// mention (<!channel>, <@U…>) or a masked link (<https://…|click here>).
// Apply it to every user-supplied value interpolated into mrkdwn text,
// code spans and blocks included (Slack decodes entities there too). Never
// apply it to plain_text objects: they would show the entities verbatim.
func EscapeSlackText(s string) string {
	return slackEscaper.Replace(s)
}

func userLabel(u *store.User) string {
	if u == nil {
		return "(unknown)"
	}

	return u.Username
}

// isAutoApproved reports whether an approved event has no human decider —
// i.e. the definition's AutoApprove policy decided it, not an admin.
func isAutoApproved(ev GrantRequestEvent) bool {
	return ev.Action == GrantActionApproved && ev.Decider == nil
}

func statusEmoji(ev GrantRequestEvent) string {
	switch {
	case isAutoApproved(ev):
		return "⚡"
	case ev.Action == GrantActionCreated, ev.Action == GrantActionLevelApproved:
		return "🔐"
	case ev.Action == GrantActionApproved:
		return "✅"
	case ev.Action == GrantActionDenied:
		return "❌"
	case ev.Action == GrantActionCancelled:
		return "🚫"
	default:
		return "❔"
	}
}

func statusLabel(ev GrantRequestEvent) string {
	if isAutoApproved(ev) {
		return "auto-approved"
	}

	switch ev.Action {
	case GrantActionCreated:
		return "pending"
	case GrantActionLevelApproved:
		return "pending (partially approved)"
	case GrantActionApproved:
		return "approved"
	case GrantActionDenied:
		return "denied"
	case GrantActionCancelled:
		return "cancelled" //nolint:misspell // matches DB lifecycle
	default:
		return string(ev.Action)
	}
}

func formatDuration(seconds int64) string {
	switch {
	case seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}
