package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/fclairamb/dbbat/internal/notify"
	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// slackInteractionMaxBody caps the inbound interaction body. Slack payloads
// are small (a few KB); anything larger is rejected before any parsing to
// avoid unbounded reads from a forged request.
const slackInteractionMaxBody = 1 << 20 // 1 MB

// slackInteractionTimeout bounds the background decision processing. Slack
// requires the HTTP ack within 3s, so the work happens in a goroutine with
// its own context (mirrors notifyAsync).
const slackInteractionTimeout = 10 * time.Second

// What a panic in a detached decision goroutine is logged under. Both outlive
// the ack that spawned them (Slack's 3s deadline is why they are detached at
// all), so no recover upstream of them exists and an unguarded panic would take
// the process down with every live proxy session on it.
const (
	goroutineNameSlackGrantDecision = "slack grant request decision"
	goroutineNameSlackQueryDecision = "slack query approval decision"
)

// Ephemeral message copy shown only to the clicking user.
const (
	msgNotLinked = "Your Slack account isn't linked to a dbbat user. Sign in to dbbat with Slack first: %s"
	// msgNotApprover covers both halves of the gate — not an approver, and
	// being the requester — deliberately without saying which: a Slack
	// ephemeral is a poor place to enumerate who guards what.
	msgNotApprover     = "You can't decide this grant request. Only dbbat admins and this server's access approvers can — and never their own request."
	msgNoLongerPending = "This request is no longer pending."
	msgRequestNotFound = "That grant request no longer exists."
	msgDefinitionGone  = "The grant definition is no longer active, so this request can't be approved."
	msgOutOfScope      = "The grant definition's scope no longer covers this user or database, " +
		"so this request can't be approved. Create a direct grant instead."
	msgDecideFailed = "Something went wrong deciding this request. Try again from the dbbat UI."
	// msgLevelAlreadyApproved answers an Approve click from somebody whose
	// approval levels are all recorded while another level is outstanding.
	msgLevelAlreadyApproved = "Your level has already approved this request. It is waiting for the other level's approvers."
	// msgNotRequester answers a Withdraw click from anyone but the requester.
	msgNotRequester = "Only the person who made this request can withdraw it."
)

// slackDecider is the slice of decision behavior the interaction handler
// needs. It's an interface so the HTTP handler can be unit-tested with a
// stub — *Server is the production implementation.
type slackDecider interface {
	// userBySlackID maps a Slack user ID to a dbbat user, or returns
	// store.ErrUserNotFound / store.ErrIdentityNotFound if unlinked.
	userBySlackID(ctx context.Context, slackID string) (*store.User, error)
	// mayDecideRequest runs the same authorization the REST approve/deny
	// handlers run — admin, or an access approver resolved off the target
	// server and its groups, never the requester themselves. Arriving over
	// Slack is not an authorization, and this is the one gate: both Slack
	// transports (inbound HTTP and Socket Mode) funnel through here.
	mayDecideRequest(ctx context.Context, user *store.User, requestUID uuid.UUID) bool
	// approve / deny run the shared decide flow (store + audit + notify)
	// with decisionSourceSlack, returning the raw store error unmapped.
	approve(ctx context.Context, uid uuid.UUID, decider *store.User) (*decideOutcome, error)
	deny(ctx context.Context, uid uuid.UUID, decider *store.User) (*decideOutcome, error)
	// mayCancelRequest is the Withdraw gate — the requester only — the
	// same mayCancelGrantRequest the REST cancel handler runs.
	mayCancelRequest(ctx context.Context, user *store.User, requestUID uuid.UUID) bool
	// cancel runs the shared cancel flow with decisionSourceSlack.
	cancel(ctx context.Context, uid uuid.UUID, by *store.User) (*decideOutcome, error)
	// rerenderRequest re-posts the current message state for a request so
	// stale buttons vanish after a losing/late click. Best-effort.
	rerenderRequest(ctx context.Context, uid uuid.UUID)
	// postThreadReply posts the decision notification in the message thread.
	postThreadReply(ctx context.Context, ev notify.GrantRequestEvent, action notify.GrantAction)
}

// logSlackInteractivityTransport notes at startup which inbound transport
// carries Slack Approve/Deny clicks. When interactivity is enabled through
// the signing secret alone (no Socket Mode app token), the buttons are
// advertised on notification messages but clicks only work if Slack's
// servers — not just users' browsers — can reach the inbound endpoint. On
// gated/intranet deployments that failure mode is silent: Slack shows
// "Operation timed out" after 3s and dbbat never sees the request. This
// line makes the reachability requirement, and the Socket Mode
// alternative, visible in the startup logs. Socket Mode logs its own
// "slack socket mode enabled" line in startSocketMode.
func (s *Server) logSlackInteractivityTransport() {
	if !s.slackHTTPOnlyInteractivity() {
		return
	}

	s.logger.InfoContext(context.Background(),
		"slack interactivity: inbound HTTP transport only — POST /api/v1/slack/interactions must be reachable"+
			" from Slack's servers (not just users' browsers), or Approve/Deny clicks will time out after 3s;"+
			" on gated/intranet deployments set DBB_SLACK_NOTIFY_APP_TOKEN to receive clicks over Socket Mode instead",
		slog.String("endpoint", s.publicURLForMessage(context.Background())+"/api/v1/slack/interactions"),
	)
}

// slackHTTPOnlyInteractivity reports whether Approve/Deny interactivity is
// enabled with the signing-secret HTTP endpoint as its only inbound
// transport (no Socket Mode).
func (s *Server) slackHTTPOnlyInteractivity() bool {
	if s.config == nil {
		return false
	}

	cfg := s.config.SlackNotify

	return cfg.Interactive() && !cfg.SocketMode()
}

// handleSlackInteraction handles POST /api/v1/slack/interactions — inbound
// Approve/Deny button clicks from Slack. Registered OUTSIDE the
// authenticated group: the Slack request signature is the authentication.
//
// The handler verifies the signature, parses the callback, acks 200
// immediately (Slack's 3s deadline), and processes the decision in a
// goroutine. All user feedback flows through chat.update, the thread reply,
// or an ephemeral response_url post — never this HTTP response body.
func (s *Server) handleSlackInteraction(c *gin.Context) {
	s.serveSlackInteraction(c, s.notifier.SigningSecret(), s)
}

// serveSlackInteraction is the testable core, parameterized on the signing
// secret and the decider so it can run without a live store or Slack.
func (s *Server) serveSlackInteraction(c *gin.Context, signingSecret string, decider slackDecider) {
	body, ok := s.readVerifiedSlackBody(c, signingSecret)
	if !ok {
		return
	}

	callback, err := parseSlackInteraction(body)
	if err != nil {
		// Signature was valid but the payload is unparseable. 200 so Slack
		// doesn't surface an error to the user; nothing to process.
		s.logger.WarnContext(c.Request.Context(), "slack interaction: unparseable payload", slog.Any("error", err))
		c.Status(http.StatusOK)

		return
	}

	// Query-approval buttons ride the same endpoint as grant-request ones,
	// distinguished by action id.
	if s.dispatchSlackQueryDecision(callback) {
		c.Status(http.StatusOK)

		return
	}

	action, requestUID, ok := slackDecisionFromCallback(callback)
	if !ok {
		// Not one of our block_actions (or a non-UUID value) — ignore
		// quietly with a 200.
		c.Status(http.StatusOK)

		return
	}

	// Ack immediately, then process out of band. Slack's 3s deadline is
	// unforgiving and store + Slack round-trips can exceed it.
	c.Status(http.StatusOK)

	responseURL := callback.ResponseURL
	slackUserID := callback.User.ID

	go safe.RunGuarded(context.Background(), s.logger, goroutineNameSlackGrantDecision, func() {
		ctx, cancel := context.WithTimeout(context.Background(), slackInteractionTimeout)
		defer cancel()

		s.processSlackDecision(ctx, decider, slackUserID, responseURL, action, requestUID)
	})
}

// readVerifiedSlackBody reads the request body (capped) and verifies the
// Slack signature. On any failure it writes a 401 with no detail and
// returns ok=false. The signing secret being empty is treated as a
// verification failure (defense in depth — the route shouldn't be
// registered at all in that case).
func (s *Server) readVerifiedSlackBody(c *gin.Context, signingSecret string) ([]byte, bool) {
	if signingSecret == "" {
		c.Status(http.StatusUnauthorized)

		return nil, false
	}

	verifier, err := slack.NewSecretsVerifier(c.Request.Header, signingSecret)
	if err != nil {
		// Missing headers or a stale timestamp (>5 min) — reject.
		c.Status(http.StatusUnauthorized)

		return nil, false
	}

	limited := io.LimitReader(c.Request.Body, slackInteractionMaxBody+1)

	body, err := io.ReadAll(limited)
	if err != nil || int64(len(body)) > slackInteractionMaxBody {
		c.Status(http.StatusUnauthorized)

		return nil, false
	}

	if _, err := verifier.Write(body); err != nil {
		c.Status(http.StatusUnauthorized)

		return nil, false
	}

	if err := verifier.Ensure(); err != nil {
		c.Status(http.StatusUnauthorized)

		return nil, false
	}

	return body, true
}

// parseSlackInteraction decodes the form-encoded `payload` field into a
// slack.InteractionCallback.
func parseSlackInteraction(body []byte) (slack.InteractionCallback, error) {
	req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	if err != nil {
		return slack.InteractionCallback{}, fmt.Errorf("build parse request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return slack.InteractionCallbackParse(req)
}

// slackDecisionFromCallback extracts the (action, request UID) from a
// block_actions callback carrying one of our approve/deny/withdraw action IDs. It returns
// ok=false for any other interaction type, action ID, or a non-UUID value —
// the caller then no-ops with a 200.
func slackDecisionFromCallback(cb slack.InteractionCallback) (notify.GrantAction, uuid.UUID, bool) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return "", uuid.Nil, false
	}

	for _, ba := range cb.ActionCallback.BlockActions {
		if ba == nil {
			continue
		}

		var action notify.GrantAction

		switch ba.ActionID {
		case notify.ActionApprove:
			action = notify.GrantActionApproved
		case notify.ActionDeny:
			action = notify.GrantActionDenied
		case notify.ActionCancel:
			action = notify.GrantActionCancelled
		default:
			continue
		}

		uid, err := uuid.Parse(ba.Value)
		if err != nil {
			// Trust only IDs from the payload, and only well-formed ones.
			return "", uuid.Nil, false
		}

		return action, uid, true
	}

	return "", uuid.Nil, false
}

// processSlackDecision runs the authorization + decision for a verified
// button click. All outcomes surface to the user via ephemeral messages,
// chat.update, or a thread reply.
func (s *Server) processSlackDecision(
	ctx context.Context,
	decider slackDecider,
	slackUserID, responseURL string,
	action notify.GrantAction,
	requestUID uuid.UUID,
) {
	user, err := decider.userBySlackID(ctx, slackUserID)
	if err != nil {
		if errors.Is(err, store.ErrUserNotFound) || errors.Is(err, store.ErrIdentityNotFound) {
			s.postEphemeral(ctx, responseURL, fmt.Sprintf(msgNotLinked, s.publicURLForMessage(ctx)))

			return
		}

		s.logger.WarnContext(ctx, "slack interaction: user lookup failed", slog.Any("error", err))
		s.postEphemeral(ctx, responseURL, msgDecideFailed)

		return
	}

	// Withdraw has its own gate: the requester is exactly who approve/deny
	// refuses, and exactly who may cancel.
	if action == notify.GrantActionCancelled {
		if !decider.mayCancelRequest(ctx, user, requestUID) {
			s.postEphemeral(ctx, responseURL, msgNotRequester)

			return
		}
	} else if !decider.mayDecideRequest(ctx, user, requestUID) {
		s.postEphemeral(ctx, responseURL, msgNotApprover)

		return
	}

	var outcome *decideOutcome

	switch action { //nolint:exhaustive // only approve/deny/cancel reach here (filtered in slackDecisionFromCallback)
	case notify.GrantActionApproved:
		outcome, err = decider.approve(ctx, requestUID, user)
	case notify.GrantActionDenied:
		outcome, err = decider.deny(ctx, requestUID, user)
	case notify.GrantActionCancelled:
		outcome, err = decider.cancel(ctx, requestUID, user)
	default:
		return
	}

	if err != nil {
		s.handleSlackDecisionError(ctx, decider, responseURL, requestUID, err)

		return
	}

	// A partial approval's thread reply (mentioning the approvers still
	// needed) is posted by the notifier itself, on both transports and for
	// web approvals alike.
	if outcome.Action == notify.GrantActionLevelApproved {
		return
	}

	// Success: chat.update already fired via the shared helper's notify;
	// add the thread reply so watchers get a real notification.
	decider.postThreadReply(ctx, outcome.Event, outcome.Action)
}

// handleSlackDecisionError maps a decision store error to the appropriate
// ephemeral message, re-rendering the message for the already-decided case
// so stale buttons disappear.
func (s *Server) handleSlackDecisionError(
	ctx context.Context,
	decider slackDecider,
	responseURL string,
	requestUID uuid.UUID,
	err error,
) {
	switch {
	case errors.Is(err, store.ErrInvalidTransition):
		// Already decided/canceled/expired (includes the losing side of a
		// two-admin race). Re-render to current state and tell the clicker.
		decider.rerenderRequest(ctx, requestUID)
		s.postEphemeral(ctx, responseURL, msgNoLongerPending)
	case errors.Is(err, store.ErrGrantRequestNotFound):
		s.postEphemeral(ctx, responseURL, msgRequestNotFound)
	case errors.Is(err, store.ErrDefinitionInactive):
		s.postEphemeral(ctx, responseURL, msgDefinitionGone)
	case errors.Is(err, ErrRequestOutOfScope):
		s.postEphemeral(ctx, responseURL, msgOutOfScope)
	case errors.Is(err, store.ErrApprovalLevelAlreadyRecorded):
		s.postEphemeral(ctx, responseURL, msgLevelAlreadyApproved)
	case errors.Is(err, store.ErrSelfApproval), errors.Is(err, store.ErrNotGrantRequestApprover):
		s.postEphemeral(ctx, responseURL, msgNotApprover)
	default:
		s.logger.WarnContext(ctx, "slack interaction: decide failed", slog.Any("error", err))
		s.postEphemeral(ctx, responseURL, msgDecideFailed)
	}
}

// postEphemeral posts an ephemeral (only-visible-to-the-clicker) message via
// the interaction's response_url. Best-effort: errors are logged, never
// bubbled. replace_original stays false so the channel message is untouched.
func (s *Server) postEphemeral(ctx context.Context, responseURL, text string) {
	if responseURL == "" {
		return
	}

	if err := slack.PostWebhookContext(ctx, responseURL, &slack.WebhookMessage{
		Text:            text,
		ResponseType:    "ephemeral",
		ReplaceOriginal: false,
	}); err != nil {
		s.logger.WarnContext(ctx, "slack ephemeral post failed", slog.Any("error", err))
	}
}

// publicURLForMessage returns the effective Web UI / public URL for
// user-facing copy: the live public.web_ui_url global parameter when set
// (so an admin-edited value takes effect without a restart), falling back
// to the configured DBB_PUBLIC_URL env var, then a generic hint.
func (s *Server) publicURLForMessage(ctx context.Context) string {
	if s.store != nil {
		if url := s.store.ResolveWebUIURL(ctx, s.config); url != "" {
			return url
		}
	}

	if s.config != nil && s.config.PublicURL != "" {
		return s.config.PublicURL
	}

	return "your dbbat instance"
}

// --- slackDecider implementation on *Server ---

func (s *Server) userBySlackID(ctx context.Context, slackID string) (*store.User, error) {
	return s.store.GetUserByIdentity(ctx, store.IdentityTypeSlack, slackID)
}

// mayDecideRequest re-reads the request and runs mayDecideGrantRequest — the
// same function the REST handlers use, so the Slack buttons cannot end up more
// permissive than the API.
//
// A request that no longer exists lets an admin through, so the decision that
// follows reports "no longer exists" instead of the misleading "you can't
// decide this". A non-admin is refused: there is nothing left to resolve them
// against.
func (s *Server) mayDecideRequest(ctx context.Context, user *store.User, requestUID uuid.UUID) bool {
	req, err := s.store.GetGrantRequest(ctx, requestUID)
	if err != nil {
		return user != nil && user.IsAdmin()
	}

	return s.mayDecideGrantRequest(ctx, user, req)
}

func (s *Server) approve(ctx context.Context, uid uuid.UUID, decider *store.User) (*decideOutcome, error) {
	return s.approveGrantRequest(ctx, uid, decider, decisionSourceSlack)
}

func (s *Server) deny(ctx context.Context, uid uuid.UUID, decider *store.User) (*decideOutcome, error) {
	// v1 denies with an empty reason; the UI remains the place for nuance.
	return s.denyGrantRequest(ctx, uid, decider, "", decisionSourceSlack)
}

// mayCancelRequest re-reads the request and runs mayCancelGrantRequest — the
// same gate as the REST cancel handler. A request that no longer exists lets
// the click through, so cancel reports "no longer exists" instead of telling
// the requester they aren't the requester; there is nothing left to cancel.
// Any other read error refuses: letting it through could cancel on a retry
// that the owner check never saw.
func (s *Server) mayCancelRequest(ctx context.Context, user *store.User, requestUID uuid.UUID) bool {
	req, err := s.store.GetGrantRequest(ctx, requestUID)
	if errors.Is(err, store.ErrGrantRequestNotFound) {
		return true
	}

	if err != nil {
		s.logger.WarnContext(ctx, "slack interaction: withdraw gate lookup failed",
			slog.String("grant_request_uid", requestUID.String()), slog.Any("error", err))

		return false
	}

	return mayCancelGrantRequest(user, req)
}

func (s *Server) cancel(ctx context.Context, uid uuid.UUID, by *store.User) (*decideOutcome, error) {
	return s.cancelGrantRequest(ctx, uid, by, decisionSourceSlack)
}

// rerenderRequest fetches the request's current state and re-fires the
// notifier so the message rebuilds without buttons. Used when a click
// arrives for an already-decided request.
func (s *Server) rerenderRequest(ctx context.Context, uid uuid.UUID) {
	req, err := s.store.GetGrantRequest(ctx, uid)
	if err != nil {
		return
	}

	ev := s.loadEventContext(ctx, req, s.deciderUserForRequest(ctx, req))
	ev.Action = actionForStatus(req.Status)
	// notifyAsync intentionally detaches from ctx (own background timeout),
	// so the request context is deliberately not threaded through.
	s.notifyAsync(ev) //nolint:contextcheck // notifyAsync detaches by design
}

// deciderUserForRequest loads the user who decided a request (if any), so a
// re-render can still show the "Approved/Denied by" line.
func (s *Server) deciderUserForRequest(ctx context.Context, req *store.GrantRequest) *store.User {
	if req.DecidedBy == nil {
		return nil
	}

	u, err := s.store.GetUserByUID(ctx, *req.DecidedBy)
	if err != nil {
		return nil
	}

	return u
}

// postThreadReply builds and posts the decision thread reply for a
// successful decision, mentioning the decider when their Slack ID is known.
func (s *Server) postThreadReply(ctx context.Context, ev notify.GrantRequestEvent, action notify.GrantAction) {
	if ev.Request == nil {
		return
	}

	channel := derefStr(ev.Request.SlackChannel)
	ts := derefStr(ev.Request.SlackMessageTS)

	s.notifier.PostThreadReply(ctx, channel, ts, threadReplyText(action, ev.DeciderSlackID, ev.Decider))
}

// threadReplyText renders the thread-reply sentence for a decision.
func threadReplyText(action notify.GrantAction, deciderSlackID string, decider *store.User) string {
	who := "an admin"

	switch {
	case deciderSlackID != "":
		who = "<@" + notify.EscapeSlackText(deciderSlackID) + ">"
	case decider != nil:
		who = notify.EscapeSlackText(decider.Username)
	}

	switch action { //nolint:exhaustive // GrantActionCreated has no reply text (handled by default)
	case notify.GrantActionApproved:
		return fmt.Sprintf("✅ This request has been *approved* by %s.", who)
	case notify.GrantActionDenied:
		return fmt.Sprintf("❌ This request has been *denied* by %s.", who)
	case notify.GrantActionCancelled:
		if deciderSlackID == "" && decider == nil {
			who = "the requester"
		}

		return fmt.Sprintf("🚫 This request has been *withdrawn* by %s.", who)
	default:
		return ""
	}
}

// actionForStatus maps a request's terminal status to the notify action
// used to re-render its message.
func actionForStatus(status store.GrantRequestStatus) notify.GrantAction {
	switch status { //nolint:exhaustive // pending/expired handled by default
	case store.GrantRequestApproved:
		return notify.GrantActionApproved
	case store.GrantRequestDenied:
		return notify.GrantActionDenied
	case store.GrantRequestCancelled:
		return notify.GrantActionCancelled
	default:
		// pending/expired — render without buttons (Interactive only adds
		// buttons on the created action, and this isn't it).
		return notify.GrantActionCreated
	}
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// slackQueryDecisionFromCallback extracts a (status, query uid) pair from a
// block_actions callback carrying one of the query-approval action IDs. The
// action ids are distinct from the grant-request ones precisely so the two
// flows can share one inbound endpoint without ambiguity.
func slackQueryDecisionFromCallback(cb slack.InteractionCallback) (string, uuid.UUID, bool) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return "", uuid.Nil, false
	}

	for _, ba := range cb.ActionCallback.BlockActions {
		if ba == nil {
			continue
		}

		var status string

		switch ba.ActionID {
		case notify.ActionApproveQuery:
			status = store.ApprovalApproved
		case notify.ActionDenyQuery:
			status = store.ApprovalDenied
		default:
			continue
		}

		uid, err := uuid.Parse(ba.Value)
		if err != nil {
			return "", uuid.Nil, false
		}

		return status, uid, true
	}

	return "", uuid.Nil, false
}

// processSlackQueryDecision resolves a held query from a verified Slack button
// click. It repeats every authorization check the REST path makes — arriving
// over Slack is not an authorization.
func (s *Server) processSlackQueryDecision(ctx context.Context, slackUserID, responseURL, status string, queryUID uuid.UUID) {
	user, err := s.userBySlackID(ctx, slackUserID)
	if err != nil {
		s.postEphemeral(ctx, responseURL, fmt.Sprintf(msgNotLinked, s.publicURLForMessage(ctx)))

		return
	}

	err = s.ResolveQueryApprovalAs(ctx, user, queryUID, status, "resolved from Slack")

	switch {
	case err == nil:
		s.postEphemeral(ctx, responseURL, "Query "+status+".")
	case errors.Is(err, store.ErrQueryNotPending):
		// The commonest race by far: the client gave up while the message sat
		// in Slack. Say so plainly — "abandoned" must not read as a failure.
		s.postEphemeral(ctx, responseURL, "That query is no longer waiting — it was already resolved or the client gave up.")
	case errors.Is(err, ErrSelfApproval):
		s.postEphemeral(ctx, responseURL, "You cannot resolve your own query.")
	case errors.Is(err, ErrNotAnApprover):
		s.postEphemeral(ctx, responseURL, "You are not an approver for this query.")
	default:
		s.logger.WarnContext(ctx, "slack query decision failed", slog.Any("error", err))
		s.postEphemeral(ctx, responseURL, msgDecideFailed)
	}
}

// dispatchSlackQueryDecision routes a callback to the query-approval flow,
// reporting whether it handled it. Shared by the HTTP and Socket Mode paths.
func (s *Server) dispatchSlackQueryDecision(callback slack.InteractionCallback) bool {
	status, queryUID, ok := slackQueryDecisionFromCallback(callback)
	if !ok {
		return false
	}

	slackUserID := callback.User.ID
	responseURL := callback.ResponseURL

	go safe.RunGuarded(context.Background(), s.logger, goroutineNameSlackQueryDecision, func() {
		ctx, cancel := context.WithTimeout(context.Background(), slackInteractionTimeout)
		defer cancel()

		s.processSlackQueryDecision(ctx, slackUserID, responseURL, status, queryUID)
	})

	return true
}
