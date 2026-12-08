package notify

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/fclairamb/dbbat/internal/store"
)

// terminationThreadWindow is how long a termination keeps its Slack thread
// open for repeats of the same (user, database, reason): any repeat landing
// within this window of the previous one is posted as a reply in the first
// message's thread instead of a new top-level message. The window slides with
// each repeat, so a runaway client reconnecting in a loop and timing out every
// time stays in one thread for as long as it keeps going.
const terminationThreadWindow = 10 * time.Minute

// TerminationSQLHeadLength bounds the statement text copied into a
// termination Slack message — shorter than approval's MaxSlackSQLLength
// because this is a one-line "what was running" pointer, not the full
// statement an approver needs to decide on.
const TerminationSQLHeadLength = 200

// terminationThreadKey groups repeated terminations that would otherwise
// each post their own top-level message: the same user hitting the same limit
// on the same database, over and over.
type terminationThreadKey struct {
	userUID     uuid.UUID
	databaseUID uuid.UUID
	reason      string
}

// terminationThread is the in-memory state for one open thread: the root
// message repeats reply under, and when the last termination landed (the
// window slides from there). Per-replica — like ApprovalEscalator, that is an
// accepted trade for a signal this cheap.
type terminationThread struct {
	// ready is closed once the root post has returned; channel and ts are
	// only read after that. A repeat arriving while chat.postMessage is still
	// on the wire waits on it so it can reply in the thread.
	ready   chan struct{}
	channel string
	ts      string // empty when the root post failed
	lastAt  time.Time
}

// NotifyTermination posts a Slack message for a dbbat-initiated termination.
// The first termination for a given (user, database, reason) posts a
// top-level message; every further one within the window of the previous one
// is posted in full as a reply in that message's thread, so the channel shows
// one alert per runaway and the thread keeps every occurrence.
//
// Best-effort like NotifyGrantRequest: errors are logged and swallowed. The
// caller (Store.notifyTermination) already runs this from its own detached,
// bounded goroutine, so blocking here only ever delays this notification,
// never the session teardown that triggered it.
func (n *SlackNotifier) NotifyTermination(ctx context.Context, ev store.TerminationEvent) {
	if n == nil {
		return
	}

	var def *store.GrantDefinition
	if ev.Grant != nil {
		def = ev.Grant.Definition
	}

	channel, post := n.channelFor(ctx, def)
	if !post {
		return
	}

	key := terminationThreadKey{reason: ev.Reason}
	if ev.User != nil {
		key.userUID = ev.User.UID
	}

	if ev.Database != nil {
		key.databaseUID = ev.Database.UID
	}

	blocks := buildTerminationBlocks(ev, n.publicURL, n.terminationSQL)

	thread, isRoot := n.claimTerminationThread(key)

	if isRoot {
		postedChannel, ts, err := n.client.PostMessageContext(ctx, channel, slack.MsgOptionBlocks(blocks...))
		if err != nil {
			n.log.WarnContext(ctx, "slack termination post failed", slog.Any("error", err))
		}

		n.terminationMu.Lock()
		thread.channel, thread.ts = postedChannel, ts
		n.terminationMu.Unlock()
		close(thread.ready)

		return
	}

	select {
	case <-thread.ready:
	case <-ctx.Done():
		return
	}

	n.terminationMu.Lock()
	threadChannel, threadTS := thread.channel, thread.ts
	n.terminationMu.Unlock()

	opts := []slack.MsgOption{slack.MsgOptionBlocks(blocks...)}
	if threadTS != "" {
		channel = threadChannel
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}

	if _, _, err := n.client.PostMessageContext(ctx, channel, opts...); err != nil {
		n.log.WarnContext(ctx, "slack termination thread reply failed", slog.Any("error", err))
	}
}

// claimTerminationThread returns the open thread for key, sliding its window,
// or opens a new one and reports that the caller must post its root. Threads
// whose window has closed are dropped on the way, so the map only ever holds
// the keys that terminated recently.
func (n *SlackNotifier) claimTerminationThread(key terminationThreadKey) (*terminationThread, bool) {
	window := n.terminationWindow
	if window <= 0 {
		window = terminationThreadWindow
	}

	now := time.Now()
	if n.terminationNow != nil {
		now = n.terminationNow()
	}

	n.terminationMu.Lock()
	defer n.terminationMu.Unlock()

	for k, th := range n.terminationThreads {
		if now.Sub(th.lastAt) > window {
			delete(n.terminationThreads, k)
		}
	}

	if th, exists := n.terminationThreads[key]; exists {
		th.lastAt = now

		return th, false
	}

	th := &terminationThread{ready: make(chan struct{}), lastAt: now}
	n.terminationThreads[key] = th

	return th, true
}

// buildTerminationBlocks renders the Block Kit message for one termination.
// No buttons — there is no decision left to make, only something to know
// happened.
func buildTerminationBlocks(ev store.TerminationEvent, publicURL string, includeSQL bool) []slack.Block {
	header := slack.NewHeaderBlock(slack.NewTextBlockObject(
		"plain_text",
		fmt.Sprintf("🛑 dbbat ended a session on %s", terminationDatabaseLabel(ev)),
		false, false,
	))

	blocks := []slack.Block{
		header,
		slack.NewSectionBlock(slack.NewTextBlockObject("mrkdwn", terminationMainText(ev), false, false), nil, nil),
	}

	if includeSQL && ev.QueryHead != "" {
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject(
				"mrkdwn", "```"+EscapeSlackText(truncateSQL(ev.QueryHead, TerminationSQLHeadLength))+"```", false, false,
			), nil, nil,
		))
	}

	if publicURL != "" && ev.Connection != nil {
		link := fmt.Sprintf("%s/app/connections/%s", publicURL, ev.Connection.UID)
		blocks = append(blocks, slack.NewContextBlock("",
			slack.NewTextBlockObject("mrkdwn", fmt.Sprintf("<%s|Open connection →>", link), false, false),
		))
	}

	return blocks
}

// terminationMainText renders the "*User*: … · *Grant*: …\n*Reason*: …" body.
func terminationMainText(ev store.TerminationEvent) string {
	text := "*User*: " + terminationUserLabel(ev)

	if ev.Grant != nil && ev.Grant.Definition != nil {
		text += fmt.Sprintf(" · *Grant*: %s", EscapeSlackText(ev.Grant.Definition.Name))
	}

	text += "\n*Reason*: " + terminationReasonText(ev)

	return text
}

func terminationUserLabel(ev store.TerminationEvent) string {
	if ev.User == nil {
		return "(unknown)"
	}

	return slackMention(ev.UserSlackID, ev.User.Username)
}

func terminationDatabaseLabel(ev store.TerminationEvent) string {
	if ev.Database == nil {
		return "(unknown)"
	}

	return ev.Database.Name
}

// terminationReasonText is the one line that tells a reader why dbbat acted.
// The admin case reads as a human decision ("Terminated by … : …"); the
// watchdog cases read as a limit crossed.
func terminationReasonText(ev store.TerminationEvent) string {
	switch ev.Reason {
	case store.TerminationAdminTerminated:
		by := EscapeSlackText(ev.TerminatedBy)
		if by == "" {
			by = "an admin"
		}

		if ev.Detail != "" {
			return fmt.Sprintf("Terminated by %s: %s", by, EscapeSlackText(ev.Detail))
		}

		return "Terminated by " + by

	case store.TerminationStatementTimeout:
		switch {
		case ev.Limit > 0 && ev.Ran > 0:
			return fmt.Sprintf("statement exceeded the *%s* limit (ran %s)", ev.Limit, ev.Ran.Round(100*time.Millisecond))
		case ev.Limit > 0:
			return fmt.Sprintf("statement exceeded the *%s* limit", ev.Limit)
		default:
			return "statement exceeded the per-statement time limit"
		}

	case store.TerminationQuotaExceeded:
		return "the grant's transfer quota was exceeded"

	case store.TerminationDatabaseSwitched:
		return "the session switched to a database its grant does not cover"

	default:
		return EscapeSlackText(ev.Reason)
	}
}

// NotifyArchiveFailure posts one Slack message to the default channel saying
// the archive bucket has been failing for a while. The archiver calls it at
// most once per outage (it re-arms after the next successful pass), which is
// the coalescing: an outage is one message, not one per hourly pass.
//
// Best-effort like every other notice: a failed post is logged and swallowed.
func (n *SlackNotifier) NotifyArchiveFailure(ctx context.Context, cause error) {
	if n == nil || n.channel == "" {
		return
	}

	text := fmt.Sprintf(
		":warning: dbbat cannot reach its archive bucket (DBB_ARCHIVE_URL). Closed sessions are not being archived, "+
			"and their statements are kept in PostgreSQL past their delete window until the bucket works again.\nLast error: %s",
		cause,
	)

	if _, _, err := n.client.PostMessageContext(ctx, n.channel, slack.MsgOptionText(text, false)); err != nil {
		n.log.WarnContext(ctx, "slack archive failure post failed", slog.Any("error", err))
	}
}
