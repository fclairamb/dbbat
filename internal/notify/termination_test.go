package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// sampleTerminationEvent is a fully populated statement-timeout event, the
// shape the statement-timeout watchdog produces.
func sampleTerminationEvent() store.TerminationEvent {
	return store.TerminationEvent{
		Connection: &store.Connection{UID: uuid.New()},
		User:       &store.User{UID: uuid.New(), Username: "florent"},
		Database:   &store.Server{Name: "prod-datalake-ro"},
		Grant: &store.AccessGrant{
			Definition: &store.GrantDefinition{Name: "Diagnostic PARIS_HABITAT"},
		},
		Reason:    store.TerminationStatementTimeout,
		QueryHead: "SELECT count(*) FROM data d JOIN properties p ON p.data_id = d.id WHERE d.deleted_at IS NULL",
		Limit:     30 * time.Second,
		Ran:       32100 * time.Millisecond,
	}
}

func newTestTerminationNotifier(f *fakeSlack, includeSQL bool, window time.Duration) *SlackNotifier {
	return &SlackNotifier{
		client:             f.client(),
		channel:            "C123",
		publicURL:          "https://example.com",
		log:                nopLogger(),
		terminationSQL:     includeSQL,
		terminationWindow:  window,
		terminationThreads: make(map[terminationThreadKey]*terminationThread),
	}
}

// renderBlocksToString round-trips a rendered block slice through JSON so
// tests can assert on its content by substring rather than reaching into
// slack-go's block types field by field. HTML-escaping is disabled: Slack's
// own `<url|text>` link syntax uses literal angle brackets, and the default
// encoder would otherwise turn them into </> and break every
// substring assertion involving a mention or a link.
func renderBlocksToString(t *testing.T, blocks []slack.Block) string {
	t.Helper()

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(blocks))

	return buf.String()
}

func TestBuildTerminationBlocks_StatementTimeoutWithSQL(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	blocks := buildTerminationBlocks(ev, "https://example.com", true)

	text := renderBlocksToString(t, blocks)

	require.Contains(t, text, "prod-datalake-ro")
	require.Contains(t, text, "florent")
	require.Contains(t, text, "Diagnostic PARIS_HABITAT")
	require.Contains(t, text, "30s")
	require.Contains(t, text, "32.1s")
	require.Contains(t, text, "SELECT count(*)")
	require.Contains(t, text, ev.Connection.UID.String())
}

func TestBuildTerminationBlocks_SQLOmittedWhenDisabled(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	blocks := buildTerminationBlocks(ev, "https://example.com", false)

	text := renderBlocksToString(t, blocks)

	require.NotContains(t, text, "SELECT count(*)")
}

func TestBuildTerminationBlocks_SQLOmittedWhenEmpty(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.QueryHead = ""
	blocks := buildTerminationBlocks(ev, "https://example.com", true)

	text := renderBlocksToString(t, blocks)

	require.NotContains(t, text, "```")
}

func TestBuildTerminationBlocks_AdminTerminatedWording(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.Reason = store.TerminationAdminTerminated
	ev.TerminatedBy = "alice"
	ev.Detail = "runaway report"
	ev.Limit = 0
	ev.Ran = 0

	text := renderBlocksToString(t, buildTerminationBlocks(ev, "https://example.com", true))

	require.Contains(t, text, "Terminated by alice: runaway report")
	require.NotContains(t, text, "limit", "the admin wording must not borrow the timeout phrasing")
}

func TestBuildTerminationBlocks_AdminTerminatedNoDetail(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.Reason = store.TerminationAdminTerminated
	ev.TerminatedBy = "alice"
	ev.Detail = ""
	ev.Limit = 0
	ev.Ran = 0

	text := renderBlocksToString(t, buildTerminationBlocks(ev, "https://example.com", true))

	require.Contains(t, text, "Terminated by alice")
	require.NotContains(t, text, "Terminated by alice:")
}

func TestBuildTerminationBlocks_QuotaExceededWording(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.Reason = store.TerminationQuotaExceeded
	ev.Limit = 0
	ev.Ran = 0

	text := renderBlocksToString(t, buildTerminationBlocks(ev, "https://example.com", true))

	require.Contains(t, text, "quota")
}

func TestBuildTerminationBlocks_DatabaseSwitchedWording(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.Reason = store.TerminationDatabaseSwitched
	ev.Limit = 0
	ev.Ran = 0

	text := renderBlocksToString(t, buildTerminationBlocks(ev, "https://example.com", true))

	require.Contains(t, text, "switched to a database its grant does not cover")
}

func TestBuildTerminationBlocks_UserMentionUsesLinkedSlackID(t *testing.T) {
	t.Parallel()

	ev := sampleTerminationEvent()
	ev.UserSlackID = "U123456"

	text := renderBlocksToString(t, buildTerminationBlocks(ev, "https://example.com", true))

	require.Contains(t, text, "<@U123456>")
	require.NotContains(t, text, "florent")
}

func TestNotifyTermination_NilNotifierIsNoOp(t *testing.T) {
	t.Parallel()

	// Must not panic.
	(*SlackNotifier)(nil).NotifyTermination(context.Background(), sampleTerminationEvent())
}

// threadTSs returns the thread_ts of every chat.postMessage call so far, in
// order: "" for a top-level post.
func threadTSs(f *fakeSlack) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, 0, len(f.postCalls))
	for _, call := range f.postCalls {
		out = append(out, call.Get("thread_ts"))
	}

	return out
}

// TestNotifyTermination_RepeatsReplyInThread: repeated terminations for the
// same (user, database, reason) inside the window post one top-level message,
// then every repeat in full as a reply in its thread — no "+N more" summary.
func TestNotifyTermination_RepeatsReplyInThread(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, true, time.Minute)

	ev := sampleTerminationEvent()

	for range 4 {
		n.NotifyTermination(context.Background(), ev)
	}

	require.Equal(t, []string{"", "1.2", "1.2", "1.2"}, threadTSs(f))

	f.mu.Lock()
	defer f.mu.Unlock()

	for _, call := range f.postCalls {
		require.Contains(t, call.Get("blocks"), "prod-datalake-ro", "every reply carries the full alert")
		require.NotContains(t, call.Get("text"), "more in the last")
	}
}

// TestNotifyTermination_ConcurrentRepeatsShareOneRoot: repeats racing the
// root post wait for it and reply in its thread rather than each opening a
// top-level message.
func TestNotifyTermination_ConcurrentRepeatsShareOneRoot(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, true, time.Minute)

	ev := sampleTerminationEvent()

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() { n.NotifyTermination(context.Background(), ev) })
	}

	wg.Wait()

	roots := 0

	for _, ts := range threadTSs(f) {
		if ts == "" {
			roots++
		} else {
			require.Equal(t, "1.2", ts)
		}
	}

	require.Equal(t, 1, roots)
	require.Equal(t, 8, f.postCount())
}

// TestNotifyTermination_WindowClosedStartsNewThread: once the window has
// elapsed since the last repeat, the next termination is a new top-level
// message again.
func TestNotifyTermination_WindowClosedStartsNewThread(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, true, time.Minute)

	// A fake clock: with the wall clock and a short window, a slow CI runner
	// closed the window between the first two calls (CI run 48115006589).
	now := time.Now()
	n.terminationNow = func() time.Time { return now }

	ev := sampleTerminationEvent()

	n.NotifyTermination(context.Background(), ev)
	n.NotifyTermination(context.Background(), ev)
	now = now.Add(2 * time.Minute)
	n.NotifyTermination(context.Background(), ev)

	require.Equal(t, []string{"", "1.2", ""}, threadTSs(f))
}

// TestNotifyTermination_RootFailureFallsBackToTopLevel: when the root post
// failed there is no thread to reply in, so a repeat posts top-level rather
// than being lost.
func TestNotifyTermination_RootFailureFallsBackToTopLevel(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, true, time.Minute)

	f.mu.Lock()
	f.postResp = func() string { return `{"ok":false,"error":"channel_not_found"}` }
	f.mu.Unlock()

	ev := sampleTerminationEvent()

	n.NotifyTermination(context.Background(), ev)
	n.NotifyTermination(context.Background(), ev)

	require.Equal(t, []string{"", ""}, threadTSs(f))
}

// TestNotifyTermination_DistinctKeysDoNotShareAThread checks the grouping key
// itself: a different reason (or user, or database) must never reply in
// another key's thread.
func TestNotifyTermination_DistinctKeysDoNotShareAThread(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, true, time.Minute)

	timeout := sampleTerminationEvent()

	quota := sampleTerminationEvent()
	quota.Reason = store.TerminationQuotaExceeded

	n.NotifyTermination(context.Background(), timeout)
	n.NotifyTermination(context.Background(), quota)

	require.Equal(t, []string{"", ""}, threadTSs(f), "distinct reasons must each post top-level")
}

var errBucketUnreachable = errors.New("bucket unreachable")

func TestNotifyArchiveFailure_PostsToTheDefaultChannel(t *testing.T) {
	t.Parallel()

	f := newFakeSlack(t)
	n := newTestTerminationNotifier(f, false, time.Minute)

	n.NotifyArchiveFailure(context.Background(), errBucketUnreachable)

	f.mu.Lock()
	defer f.mu.Unlock()

	require.Len(t, f.postCalls, 1)
	require.Equal(t, "C123", f.postCalls[0].Get("channel"))
	require.Contains(t, f.postCalls[0].Get("text"), "bucket unreachable")
	require.Contains(t, f.postCalls[0].Get("text"), "DBB_ARCHIVE_URL")
}

func TestNotifyArchiveFailure_NilNotifierIsANoOp(t *testing.T) {
	t.Parallel()

	var n *SlackNotifier

	require.NotPanics(t, func() { n.NotifyArchiveFailure(context.Background(), errBucketUnreachable) })
}
