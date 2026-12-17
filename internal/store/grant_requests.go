package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ErrGrantRequestNotFound is returned when a request UID misses.
var ErrGrantRequestNotFound = errors.New("grant request not found")

// ErrInvalidTransition is returned when a state transition is rejected
// because the request is not in `pending`.
var ErrInvalidTransition = errors.New("grant request not pending")

// ErrDefinitionInactive is returned by ApproveGrantRequest if the
// referenced definition has been deactivated between request and approval.
var ErrDefinitionInactive = errors.New("grant definition is no longer active")

// CreateGrantRequest inserts a new pending request.
func (s *Store) CreateGrantRequest(ctx context.Context, req *GrantRequest) (*GrantRequest, error) {
	result := &GrantRequest{
		UserID:            req.UserID,
		GrantDefinitionID: req.GrantDefinitionID,
		DatabaseID:        req.DatabaseID,
		Justification:     req.Justification,
		Status:            GrantRequestPending,
		RequestedAt:       time.Now(),
	}

	_, err := s.db.NewInsert().
		Model(result).
		Returning("*").
		Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("create grant request: %w", err)
	}

	if err := s.attachRequestDetails(ctx, []*GrantRequest{result}); err != nil {
		return nil, err
	}

	return result, nil
}

// attachRequestDetails attaches everything a request read carries beyond its
// row: the live definition and the recorded level approvals, each batched.
func (s *Store) attachRequestDetails(ctx context.Context, requests []*GrantRequest) error {
	if err := s.attachRequestDefinitions(ctx, requests); err != nil {
		return err
	}

	return s.attachRequestApprovals(ctx, requests)
}

// attachRequestDefinitions hangs the **live** version of each request's
// definition lineage off the request, in two batched queries regardless of how
// many requests are involved.
//
// It resolves through the lineage rather than by uid: grant_definition_id
// pins the version the request was filed under, an edit archives that version
// and inserts a successor, and a request has to be read against the policy
// that would actually be issued if it were approved today. Looking the uid up
// directly would return an archived row — or, for a caller reading from the
// definitions listing (which only returns live rows), nothing at all.
func (s *Store) attachRequestDefinitions(ctx context.Context, requests []*GrantRequest) error {
	if len(requests) == 0 {
		return nil
	}

	seen := make(map[uuid.UUID]struct{}, len(requests))
	uids := make([]uuid.UUID, 0, len(requests))

	for _, r := range requests {
		if r.GrantDefinitionID == uuid.Nil {
			continue
		}

		if _, dup := seen[r.GrantDefinitionID]; dup {
			continue
		}

		seen[r.GrantDefinitionID] = struct{}{}
		uids = append(uids, r.GrantDefinitionID)
	}

	if len(uids) == 0 {
		return nil
	}

	// Referenced version -> its lineage. A definition row is never deleted
	// while a request references it (DeleteGrantDefinition refuses), so every
	// uid resolves; a miss just leaves that request's definition nil, which
	// every caller already tolerates.
	var refs []struct {
		UID        uuid.UUID `bun:"uid"`
		LineageUID uuid.UUID `bun:"lineage_uid"`
	}

	if err := s.db.NewSelect().
		Model((*GrantDefinition)(nil)).
		Column("uid", "lineage_uid").
		Where("uid IN (?)", bun.List(uids)).
		Scan(ctx, &refs); err != nil {
		return fmt.Errorf("load grant definition lineages: %w", err)
	}

	lineageOf := make(map[uuid.UUID]uuid.UUID, len(refs))
	lineages := make([]uuid.UUID, 0, len(refs))
	seenLineage := make(map[uuid.UUID]struct{}, len(refs))

	for _, ref := range refs {
		lineageOf[ref.UID] = ref.LineageUID

		if _, dup := seenLineage[ref.LineageUID]; dup {
			continue
		}

		seenLineage[ref.LineageUID] = struct{}{}
		lineages = append(lineages, ref.LineageUID)
	}

	if len(lineages) == 0 {
		return nil
	}

	var defs []GrantDefinition
	if err := s.db.NewSelect().
		Model(&defs).
		Where("archived_at IS NULL").
		Where("lineage_uid IN (?)", bun.List(lineages)).
		Scan(ctx); err != nil {
		return fmt.Errorf("load live grant definitions: %w", err)
	}

	byLineage := make(map[uuid.UUID]*GrantDefinition, len(defs))
	for i := range defs {
		byLineage[defs[i].LineageUID] = &defs[i]
	}

	for _, r := range requests {
		r.Definition = byLineage[lineageOf[r.GrantDefinitionID]]
	}

	return nil
}

// GetGrantRequest fetches a request by UID.
func (s *Store) GetGrantRequest(ctx context.Context, uid uuid.UUID) (*GrantRequest, error) {
	req := new(GrantRequest)

	err := s.db.NewSelect().
		Model(req).
		Where("uid = ?", uid).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGrantRequestNotFound
		}

		return nil, fmt.Errorf("get grant request: %w", err)
	}

	if err := s.attachRequestDetails(ctx, []*GrantRequest{req}); err != nil {
		return nil, err
	}

	return req, nil
}

// ListGrantRequests returns requests matching the filter, newest first.
func (s *Store) ListGrantRequests(ctx context.Context, filter GrantRequestFilter) ([]GrantRequest, error) {
	var requests []GrantRequest

	q := s.db.NewSelect().Model(&requests)

	if filter.UserID != nil {
		q = q.Where("user_id = ?", *filter.UserID)
	}

	if filter.DatabaseID != nil {
		q = q.Where("database_id = ?", *filter.DatabaseID)
	}

	if filter.Status != nil {
		q = q.Where("status = ?", *filter.Status)
	}

	q = q.Order("requested_at DESC")

	if filter.Limit > 0 {
		q = q.Limit(int64(filter.Limit))
	}

	if filter.Offset > 0 {
		q = q.Offset(int64(filter.Offset))
	}

	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("list grant requests: %w", err)
	}

	refs := make([]*GrantRequest, len(requests))
	for i := range requests {
		refs[i] = &requests[i]
	}

	if err := s.attachRequestDetails(ctx, refs); err != nil {
		return nil, err
	}

	return requests, nil
}

// HasPendingRequest checks whether a user already has an open request for
// the same database+definition. Used by the API to short-circuit duplicates
// before they get persisted.
func (s *Store) HasPendingRequest(ctx context.Context, userID, definitionID, databaseID uuid.UUID) (bool, error) {
	count, err := s.db.NewSelect().
		Model((*GrantRequest)(nil)).
		Where("user_id = ?", userID).
		Where("grant_definition_id = ?", definitionID).
		Where("database_id = ?", databaseID).
		Where("status = ?", GrantRequestPending).
		Count(ctx)
	if err != nil {
		return false, fmt.Errorf("check pending request: %w", err)
	}

	return count > 0, nil
}

// ApproveGrantRequest approves a request as an **admin**: it records every
// outstanding required level with role `admin` and materializes the grant in
// the same transaction, so an admin approval always completes. The caller is
// captured in decided_by + grant.granted_by.
//
// Returns:
//   - the resulting grant, the updated request, nil on success
//   - ErrGrantRequestNotFound if the request doesn't exist
//   - ErrInvalidTransition if the request isn't pending
//   - ErrDefinitionInactive if the linked definition was deactivated
//
// Delegated approvers go through ApproveGrantRequestAs, which may record a
// partial approval instead.
func (s *Store) ApproveGrantRequest(ctx context.Context, uid, decidedBy uuid.UUID) (*Grant, *GrantRequest, error) {
	outcome, err := s.ApproveGrantRequestAs(ctx, uid, GrantRequestApprover{UserUID: decidedBy, IsAdmin: true})
	if err != nil {
		return nil, nil, err
	}

	return outcome.Grant, outcome.Request, nil
}

// AutoApproveGrantRequest is like ApproveGrantRequest but for definitions
// flagged AutoApprove: there is no human decider, so decided_by is left
// NULL (nobody decided — the definition's policy did). The resulting
// grant still needs a non-nil granted_by column, so it's attributed to
// the requester themselves (a self-service grant, not an admin-approved
// one — the audit trail's `via: auto_approve` marker is what distinguishes
// it). It skips the approval levels entirely.
func (s *Store) AutoApproveGrantRequest(ctx context.Context, uid, requesterID uuid.UUID) (*Grant, *GrantRequest, error) {
	var (
		grant   *Grant
		request *GrantRequest
	)

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		req, err := lockPendingGrantRequest(ctx, tx, uid)
		if err != nil {
			return err
		}

		def, err := lockLiveRequestDefinition(ctx, tx, req)
		if err != nil {
			return err
		}

		if !def.IsActive {
			return ErrDefinitionInactive
		}

		grant, err = materializeGrantRequest(ctx, tx, req, def, nil, requesterID)
		if err != nil {
			return err
		}

		request = req

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	return grant, request, nil
}

// lockPendingGrantRequest reads a request FOR UPDATE and refuses anything
// that is not pending. The row lock is what serializes concurrent approvers.
func lockPendingGrantRequest(ctx context.Context, tx bun.IDB, uid uuid.UUID) (*GrantRequest, error) {
	req := new(GrantRequest)
	if err := tx.NewSelect().Model(req).Where("uid = ?", uid).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGrantRequestNotFound
		}

		return nil, fmt.Errorf("select request: %w", err)
	}

	if req.Status != GrantRequestPending {
		return nil, ErrInvalidTransition
	}

	return req, nil
}

// lockLiveRequestDefinition reads the *live* version of the request's
// definition lineage FOR UPDATE.
//
// Materialize from the live version, not from whatever version the request
// happened to be filed against. A definition edited while a request sat
// pending was edited precisely so that what gets issued from here on changes;
// approving would otherwise hand out the superseded shape — the exact
// "operator tightened the policy and it didn't take" surprise this model
// exists to remove. The grant then pins the version it was really issued
// from, so nothing changes under it afterwards.
func lockLiveRequestDefinition(ctx context.Context, tx bun.IDB, req *GrantRequest) (*GrantDefinition, error) {
	def := new(GrantDefinition)
	if err := tx.NewSelect().Model(def).
		Where("archived_at IS NULL").
		Where("lineage_uid = (SELECT lineage_uid FROM grant_definitions WHERE uid = ?)", req.GrantDefinitionID).
		For("UPDATE").
		Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGrantDefinitionNotFound
		}

		return nil, fmt.Errorf("select definition: %w", err)
	}

	return def, nil
}

// materializeGrantRequest issues the grant a pending request asks for and
// flips the request to approved, inside the caller's transaction. decidedBy
// is nil for an automatic approval (no human made the call); grantedBy is
// always a real UID since access_grants.granted_by is NOT NULL.
func materializeGrantRequest(
	ctx context.Context,
	tx bun.IDB,
	req *GrantRequest,
	def *GrantDefinition,
	decidedBy *uuid.UUID,
	grantedBy uuid.UUID,
) (*Grant, error) {
	// The window is stamped from the *store's* clock, never this process's.
	// GetActiveGrant admits a session with `starts_at <= NOW()`, evaluated
	// by PostgreSQL, so a window opened from time.Now() on a process
	// running ahead of its store leaves the grant approved but refused by
	// every proxy until the skew elapses. Inside the transaction NOW() is
	// the transaction's start, which is at or before every later
	// statement's — so the window is already open the moment anybody can
	// see the row.
	issuedAt, err := dbNow(ctx, tx)
	if err != nil {
		return nil, err
	}

	newGrant := BuildGrantFromDefinition(def, req.UserID, req.DatabaseID, grantedBy, issuedAt)

	// Bind the grant to whichever of the definition's server groups holds
	// the target database, inside the same transaction that issues it, so
	// the binding is decided against the fleet the approval saw.
	serverGroupUID, err := resolveServerGroupBinding(ctx, tx, def, req.DatabaseID)
	if err != nil {
		return nil, err
	}

	newGrant.ServerGroupUID = serverGroupUID

	if _, err := tx.NewInsert().Model(newGrant).Returning("*").Exec(ctx); err != nil {
		return nil, fmt.Errorf("create grant: %w", err)
	}

	req.Status = GrantRequestApproved
	// Same clock as the window, so the decision cannot read as having
	// happened after the access it granted began.
	req.DecidedAt = &issuedAt
	req.DecidedBy = decidedBy
	req.ResultingGrantID = &newGrant.UID
	// The live definition is already in hand here — it is the one the
	// grant was just materialized from — so the response carries it
	// without a second round trip.
	req.Definition = def

	if _, err := tx.NewUpdate().Model(req).
		Column("status", "decided_at", "decided_by", "resulting_grant_id").
		Where("uid = ?", req.UID).
		Exec(ctx); err != nil {
		return nil, fmt.Errorf("update request: %w", err)
	}

	return newGrant, nil
}

// DenyGrantRequest atomically transitions pending → denied with an
// optional reason.
func (s *Store) DenyGrantRequest(ctx context.Context, uid, decidedBy uuid.UUID, reason string) (*GrantRequest, error) {
	return s.transition(ctx, uid, GrantRequestDenied, &decidedBy, reason)
}

// CancelGrantRequest atomically transitions pending → cancelled. Used by
// the requester themselves; the caller layer enforces who can cancel
// whose request.
//
//nolint:misspell // "cancelled" matches the DB CHECK constraint
func (s *Store) CancelGrantRequest(ctx context.Context, uid, byUser uuid.UUID) (*GrantRequest, error) {
	return s.transition(ctx, uid, GrantRequestCancelled, &byUser, "")
}

// GetGrantRequestByResultingGrant returns the request a grant was
// materialized from, or ErrGrantRequestNotFound for a grant an admin assigned
// directly (or one predating resulting_grant_id). Only the request row is
// loaded: callers want its Slack coordinates, not its definition.
func (s *Store) GetGrantRequestByResultingGrant(ctx context.Context, grantUID uuid.UUID) (*GrantRequest, error) {
	req := new(GrantRequest)

	err := s.db.NewSelect().
		Model(req).
		Where("resulting_grant_id = ?", grantUID).
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGrantRequestNotFound
		}

		return nil, fmt.Errorf("get grant request by resulting grant: %w", err)
	}

	return req, nil
}

// SetGrantRequestSlackMessage records the channel/ts of the Slack post
// that announced this request, so the notifier can chat.update on
// status changes (Spec 04). NULL on either column means "no Slack post
// for this request" (notifier disabled, or first post failed).
func (s *Store) SetGrantRequestSlackMessage(ctx context.Context, uid uuid.UUID, channel, ts string) error {
	_, err := s.db.NewUpdate().
		Model((*GrantRequest)(nil)).
		Set("slack_channel = ?", channel).
		Set("slack_message_ts = ?", ts).
		Where("uid = ?", uid).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("set slack message: %w", err)
	}

	return nil
}

// SetGrantRequestSlackThread records that a request was posted as a reply in
// rootUID's thread: its slack_channel / slack_message_ts are the ROOT's
// coordinates (so bytes and revocation replies land in the thread) and
// slack_thread_root_uid says they are not a message of its own.
func (s *Store) SetGrantRequestSlackThread(ctx context.Context, uid, rootUID uuid.UUID, channel, ts string) error {
	_, err := s.db.NewUpdate().
		Model((*GrantRequest)(nil)).
		Set("slack_channel = ?", channel).
		Set("slack_message_ts = ?", ts).
		Set("slack_thread_root_uid = ?", rootUID).
		Where("uid = ?", uid).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("set slack thread: %w", err)
	}

	return nil
}

// FindRenewalRoot returns the most recent Slack thread root a new
// auto-approved request of (userID, databaseID, definition lineage) can reply
// under, or nil when it should post top-level.
//
// A root is an approved request with a Slack message of its own
// (slack_thread_root_uid IS NULL) that was filed at or after since, and whose
// resulting grant is still active or ended (expired or revoked) at or after
// since. Only the single most recent such request is considered: when its
// grant's controls differ from controls (read_only / block_ddl / block_copy)
// the chain is broken and nil is returned, so a renewal under a widened
// definition is never hidden in a thread.
func (s *Store) FindRenewalRoot(
	ctx context.Context, userID, databaseID, lineageUID uuid.UUID, controls []string, since time.Time,
) (*GrantRequest, error) {
	root := new(GrantRequest)

	err := s.db.NewSelect().
		Model(root).
		Join("JOIN grant_definitions AS gd ON gd.uid = gr.grant_definition_id").
		Join("JOIN access_grants AS ag ON ag.uid = gr.resulting_grant_id").
		Where("gr.user_id = ?", userID).
		Where("gr.database_id = ?", databaseID).
		Where("gd.lineage_uid = ?", lineageUID).
		Where("gr.status = ?", GrantRequestApproved).
		Where("gr.slack_message_ts IS NOT NULL").
		Where("gr.slack_channel IS NOT NULL").
		Where("gr.slack_thread_root_uid IS NULL").
		Where("gr.requested_at >= ?", since).
		Where("LEAST(ag.expires_at, COALESCE(ag.revoked_at, ag.expires_at)) >= ?", since).
		OrderExpr("gr.requested_at DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil //nolint:nilnil // no root is the documented "post top-level" answer
		}

		return nil, fmt.Errorf("find renewal root: %w", err)
	}

	grant, err := s.GetGrantByUID(ctx, *root.ResultingGrantID)
	if err != nil {
		return nil, fmt.Errorf("find renewal root: load grant: %w", err)
	}

	if !sameRenewalControls(grant.Controls(), controls) {
		return nil, nil //nolint:nilnil // chain broken: the controls changed
	}

	return root, nil
}

// sameRenewalControls compares the controls that decide what a session may do
// as sets.
func sameRenewalControls(a, b []string) bool {
	set := func(list []string) map[string]bool {
		m := make(map[string]bool, len(list))
		for _, c := range list {
			m[c] = true
		}

		return m
	}

	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}

	for c := range sa {
		if !sb[c] {
			return false
		}
	}

	return true
}

// transition is the shared impl for deny/cancel — both flip pending →
// terminal-state and capture a decider + reason.
func (s *Store) transition(
	ctx context.Context,
	uid uuid.UUID,
	target GrantRequestStatus,
	decidedBy *uuid.UUID,
	reason string,
) (*GrantRequest, error) {
	var updated *GrantRequest

	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		req := new(GrantRequest)
		if err := tx.NewSelect().Model(req).Where("uid = ?", uid).For("UPDATE").Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGrantRequestNotFound
			}

			return fmt.Errorf("select request: %w", err)
		}

		if req.Status != GrantRequestPending {
			return ErrInvalidTransition
		}

		now := time.Now()
		req.Status = target
		req.DecidedAt = &now
		req.DecidedBy = decidedBy

		if reason != "" {
			req.DecisionReason = &reason
		}

		if _, err := tx.NewUpdate().Model(req).
			Column("status", "decided_at", "decided_by", "decision_reason").
			Where("uid = ?", uid).
			Exec(ctx); err != nil {
			return fmt.Errorf("update request: %w", err)
		}

		updated = req

		return nil
	})
	if err != nil {
		return nil, err
	}

	if err := s.attachRequestDetails(ctx, []*GrantRequest{updated}); err != nil {
		return nil, err
	}

	return updated, nil
}
