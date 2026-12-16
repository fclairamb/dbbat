package store

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Chain verification.
//
// A walk goes oldest to newest and stops at the first thing that does not add
// up, because after a break nothing downstream means anything. Six things are
// hard breaks:
//
//   - a row whose own MAC does not match its content (the row was edited);
//   - a row whose prev_mac is not the previous row's MAC (a row was removed
//     from the middle, or two rows were swapped);
//   - a gap in chain_seq (a row was removed);
//   - a connection whose stamped chain head is not what its surviving queries
//     compute (rows were removed from the end);
//   - a connection whose stamp claims statements when *none* survive, in a
//     store where retention cannot account for their absence (the session was
//     emptied outright — see checkEmptiedChain);
//   - a *closed* connection whose statements survive but whose stamp is gone,
//     and any connection whose stamped length outlived its stamped MAC — the
//     cheapest attack on the stamp is not forging it but clearing it (see
//     checkMissingStamp).
//
// One thing is not a break, and is reported separately: a chain whose *prefix*
// is missing. On the queries side that is what DBB_RETENTION_QUERIES_DELETE_AFTER does
// to a long-lived session, so treating it as tampering would cry wolf on every
// deployment that sets a retention. Everything after the truncation is still
// verified; what is lost is only the proof that the removed prefix existed. On
// the audit side retention never runs, so a truncated prefix there *is* a
// break.

// ChainBreak names the first row that failed to verify.
type ChainBreak struct {
	// UID of the offending row, or of the connection when the break is a
	// stamped-head mismatch.
	UID uuid.UUID
	// ChainSeq is its position, or 0 when the break is about the chain as a
	// whole rather than one row.
	ChainSeq int64
	// ConnectionUID is set for query-chain breaks.
	ConnectionUID *uuid.UUID
	// QueryUID is set for result-row-chain breaks. ChainSeq then carries the
	// offending row's row_number.
	QueryUID *uuid.UUID
	// Reason is a human-readable description of what did not add up.
	Reason string
}

func (b ChainBreak) String() string {
	if b.QueryUID != nil {
		return fmt.Sprintf("query %s, row_number %d, row %s: %s",
			b.QueryUID, b.ChainSeq, b.UID, b.Reason)
	}

	if b.ConnectionUID != nil {
		return fmt.Sprintf("connection %s, chain_seq %d, row %s: %s",
			b.ConnectionUID, b.ChainSeq, b.UID, b.Reason)
	}

	return fmt.Sprintf("chain_seq %d, row %s: %s", b.ChainSeq, b.UID, b.Reason)
}

// AuditChainResult is the outcome of verifying the store-wide audit chain.
type AuditChainResult struct {
	// Verified is how many chained rows were checked.
	Verified int64
	// Unchained is how many audit rows predate the anchor. Those rows cannot
	// be verified — nothing sealed them — and are reported so the number is
	// visible rather than implied. An unchained row written *after* chaining
	// began is not counted here: it is a Break (see checkUnchainedAuditRows).
	Unchained int64
	// HeadSeq and HeadMAC are the head the chain ends on. An operator notes
	// the head down outside the database: comparing it against the next run is
	// what detects a chain that was truncated and re-sealed wholesale by
	// someone who did have the key.
	HeadSeq int64
	HeadMAC []byte
	// Break is the first failure, or nil when the chain is intact.
	Break *ChainBreak
}

// OK reports whether the chain verified.
func (r AuditChainResult) OK() bool { return r.Break == nil }

// HeadMACHex renders the head MAC for an operator to record.
func (r AuditChainResult) HeadMACHex() string { return hex.EncodeToString(r.HeadMAC) }

// QueryChainResult is the outcome of verifying one connection's query chain.
type QueryChainResult struct {
	ConnectionUID uuid.UUID
	// Verified is how many statements were checked.
	Verified int64
	// TruncatedPrefix is true when the chain does not start at 1 but something
	// still survives — the expected shape for a connection whose *oldest*
	// statements were reaped by DBB_RETENTION_QUERIES_DELETE_AFTER. It is set
	// only when that window can account for the gap; otherwise the missing
	// prefix is a Break (see checkTruncatedPrefix).
	TruncatedPrefix bool
	// EmptiedByRetention is true when *no* statement of the session survives
	// and the query window accounts for it (see checkEmptiedChain).
	//
	// Deliberately disjoint from TruncatedPrefix rather than the extreme of it:
	// with DBB_RETENTION_CONNECTIONS_DELETE_AFTER longer than DBB_RETENTION_QUERIES_DELETE_AFTER,
	// every closed session between the two windows is in this state by design,
	// so folding it into the truncated count would drown the thing an operator
	// actually watches — a chain that lost only part of itself.
	EmptiedByRetention bool
	// FirstSeq is the oldest surviving statement's chain_seq, or 0 when nothing
	// survives. It is 1 unless retention reaped the chain's prefix, and it is
	// what tells a stamp whose sealed position was *reaped* from one that names
	// a position which never existed. See checkStampedHead.
	FirstSeq int64
	HeadSeq  int64
	HeadMAC  []byte
	Break    *ChainBreak
}

// QueryChainsResult aggregates a sweep over many connections.
type QueryChainsResult struct {
	// Connections is how many connections carried a chain and were walked.
	Connections int64
	// Verified is how many statements were checked across them.
	Verified int64
	// Truncated is how many of those chains were missing a prefix but still had
	// statements left.
	Truncated int64
	// Emptied is how many had no statement left at all, accounted for by the
	// query retention window. Between a short query window and a long
	// connection window this is simply how many closed sessions have aged out
	// of statement history while their ledger row is still kept.
	Emptied int64
	// Break is the first failure found, or nil.
	Break *ChainBreak
}

// OK reports whether every chain walked verified.
func (r QueryChainsResult) OK() bool { return r.Break == nil }

// RowChainResult is the outcome of verifying one capture's result-row chain.
type RowChainResult struct {
	QueryUID uuid.UUID
	// Verified is how many captured rows were checked.
	Verified int64
	// HeadRowNumber and HeadMAC are where the surviving rows end.
	HeadRowNumber int64
	HeadMAC       []byte
	Break         *ChainBreak
}

// RowChainsResult aggregates a sweep over many captures.
type RowChainsResult struct {
	// Captures is how many queries carried a row chain and were walked.
	Captures int64
	// Verified is how many captured rows were checked across them.
	Verified int64
	// Unchained is how many query_rows predate the row chain migration.
	// Nothing sealed them, so they are reported rather than counted as
	// verified — the same treatment pre-anchor audit rows get. A MAC-less
	// row whose capture cannot predate the row chain is not counted: it is a
	// break (see rowOutsideChainExpr).
	Unchained int64
	// Archived is how many captures were not walked because their connection's
	// rows live in the archive bucket: not a break. archived_at alone excuses
	// nothing (it carries no MAC): an authentic connection.archived entry must
	// exist and agree with the row's key, SHA-256, size and row count. No
	// bucket access is needed. ArchiveDeleted is the same for connections whose
	// archive was deleted at its delete window, which also takes an authentic
	// connection.archive_deleted entry naming the sealed key. See
	// archive_seal.go.
	Archived       int64
	ArchiveDeleted int64
	Break          *ChainBreak
}

// OK reports whether every capture walked verified.
func (r RowChainsResult) OK() bool { return r.Break == nil }

// chainPageSize bounds how many rows one verification query pulls. The audit
// log is small; a busy connection's history is not.
const chainPageSize = 1000

// VerifyAuditChain walks the store-wide audit chain oldest to newest.
func (s *Store) VerifyAuditChain(ctx context.Context) (AuditChainResult, error) {
	var result AuditChainResult

	if !s.ChainEnabled() {
		return result, ErrChainKeyUnavailable
	}

	expectedSeq := int64(1)
	prevMAC := s.auditGenesisMAC()

	// When chaining began, as sealed by the first entry. See
	// checkUnchainedAuditRows.
	var chainStart time.Time

	for {
		var rows []AuditLog

		err := s.db.NewSelect().
			Model(&rows).
			Where("chain_seq >= ?", expectedSeq).
			Order("chain_seq ASC").
			Limit(chainPageSize).
			Scan(ctx)
		if err != nil {
			return result, fmt.Errorf("failed to read audit chain rows: %w", err)
		}

		if len(rows) == 0 {
			break
		}

		for i := range rows {
			row := &rows[i]

			if brk := s.verifyAuditRow(row, expectedSeq, prevMAC); brk != nil {
				result.Break = brk

				// Still counted, so the report reads the same either way.
				return result, s.checkUnchainedAuditRows(ctx, &result, chainStart)
			}

			if result.Verified == 0 {
				chainStart = row.CreatedAt
			}

			result.Verified++
			result.HeadSeq = *row.ChainSeq
			result.HeadMAC = row.MAC
			prevMAC = row.MAC
			expectedSeq = *row.ChainSeq + 1
		}
	}

	if err := s.checkUnchainedAuditRows(ctx, &result, chainStart); err != nil {
		return result, err
	}

	return result, nil
}

// checkUnchainedAuditRows sorts the audit rows that carry no chain position
// into the two things they can be.
//
// A row written before the chain migration has a NULL chain_seq by design:
// nothing sealed it, and it is counted as Unchained. A row with a NULL
// chain_seq written *after* chaining began cannot exist — every audit write
// of a keyed store goes through appendAuditChain — so one is an entry inserted
// straight into the table, around the chain, and it is a break. Without this
// the walk, which only reads chained positions, never saw it, while the UI and
// GET /audit showed it as genuine.
//
// "After chaining began" is the created_at of chain_seq 1, which the walk has
// just verified: that timestamp is inside the entry's MAC, so moving it to
// hide a forgery breaks the chain. The anchor's own created_at is only the
// fallback for a chain with no entry yet, since nothing seals it.
//
// What this cannot catch: a forged row backdated before chain_seq 1. It then
// reads as one more pre-anchor row, and the count — which an operator notes
// down along with the head — is the only thing that moves.
func (s *Store) checkUnchainedAuditRows(
	ctx context.Context, result *AuditChainResult, chainStart time.Time,
) error {
	if chainStart.IsZero() {
		var anchor AuditLog

		err := s.db.NewSelect().
			Model(&anchor).
			Column("created_at").
			Where("uid = ?", uuid.MustParse(AuditChainAnchorUID)).
			Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to read the audit chain anchor: %w", err)
		}

		chainStart = anchor.CreatedAt
	}

	preAnchor := s.db.NewSelect().
		Model((*AuditLog)(nil)).
		Where("chain_seq IS NULL")
	if !chainStart.IsZero() {
		preAnchor = preAnchor.Where("created_at < ?", chainStart)
	}

	unchained, err := preAnchor.Count(ctx)
	if err != nil {
		return fmt.Errorf("failed to count unchained audit rows: %w", err)
	}

	result.Unchained = unchained

	if chainStart.IsZero() || result.Break != nil {
		return nil
	}

	var forged []AuditLog

	err = s.db.NewSelect().
		Model(&forged).
		Column("uid", "created_at").
		Where("chain_seq IS NULL").
		Where("created_at >= ?", chainStart).
		Order("created_at ASC", "uid ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return fmt.Errorf("failed to look for unchained audit rows after the anchor: %w", err)
	}

	if len(forged) > 0 {
		result.Break = &ChainBreak{
			UID: forged[0].UID,
			Reason: fmt.Sprintf(
				"entry has no chain position but was written at %s, after chaining began at %s: "+
					"it was inserted outside the chain",
				forged[0].CreatedAt.UTC().Format(time.RFC3339Nano), chainStart.UTC().Format(time.RFC3339Nano)),
		}
	}

	return nil
}

// verifyAuditRow checks one link. expectedSeq is the position the walk is at,
// which is how a deleted row is caught before its MAC even matters.
func (s *Store) verifyAuditRow(row *AuditLog, expectedSeq int64, prevMAC []byte) *ChainBreak {
	if row.ChainSeq == nil {
		return &ChainBreak{UID: row.UID, ChainSeq: expectedSeq, Reason: "row has no chain position"}
	}

	seq := *row.ChainSeq

	// chain_seq 0 is the anchor: a marker, not a link. It is skipped by the
	// query above (which starts at 1) and only reachable if someone renumbered.
	if seq != expectedSeq {
		return &ChainBreak{
			UID:      row.UID,
			ChainSeq: seq,
			Reason: fmt.Sprintf(
				"expected chain_seq %d, found %d: %d entries missing or reordered",
				expectedSeq, seq, seq-expectedSeq),
		}
	}

	if !hmac.Equal(row.PrevMAC, prevMAC) {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq,
			Reason: "prev_mac does not match the previous entry: an entry was removed, reordered or rewritten",
		}
	}

	payload, err := auditChainPayload(
		seq, row.UID, row.EventType, row.UserID, row.PerformedBy,
		row.Details, row.CreatedAt, row.PrevMAC,
	)
	if err != nil {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq,
			Reason: fmt.Sprintf("entry could not be serialized for verification: %v", err),
		}
	}

	if !hmac.Equal(row.MAC, s.chainMAC(payload)) {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq,
			Reason: "mac does not match the entry's content: the entry was modified",
		}
	}

	return nil
}

// VerifyQueryChains walks the query chain of every connection that has one, or
// of one connection when connectionUID is set.
func (s *Store) VerifyQueryChains(
	ctx context.Context, connectionUID *uuid.UUID,
) (QueryChainsResult, error) {
	var result QueryChainsResult

	if !s.ChainEnabled() {
		return result, ErrChainKeyUnavailable
	}

	uids, err := s.chainedConnectionUIDs(ctx, connectionUID)
	if err != nil {
		return result, err
	}

	for _, uid := range uids {
		one, err := s.VerifyQueryChain(ctx, uid)
		if err != nil {
			return result, err
		}

		result.Connections++
		result.Verified += one.Verified

		if one.TruncatedPrefix {
			result.Truncated++
		}

		if one.EmptiedByRetention {
			result.Emptied++
		}

		if one.Break != nil {
			result.Break = one.Break

			return result, nil
		}
	}

	return result, nil
}

// chainedConnectionUIDs lists the connections worth walking, oldest first.
//
// A connection is in scope when it still has chained statements *or* when it
// carries a stamped head — the same union capturedQueryUIDs makes one level
// down, and for the same reason. Enumerating from `queries` alone made a
// *total* wipe invisible while a partial one was caught: a session with no
// surviving statement produced no row, so the stamp claiming N of them was
// never compared against anything. Enumerating from `connections` also covers
// the other half without a UNION, because `queries.connection_id` is
// ON DELETE CASCADE and no statement can outlive its connection row.
//
// A connection with neither is skipped: a session that logged nothing is not
// evidence of anything.
func (s *Store) chainedConnectionUIDs(ctx context.Context, only *uuid.UUID) ([]uuid.UUID, error) {
	if only != nil {
		return []uuid.UUID{*only}, nil
	}

	var uids []uuid.UUID

	err := s.db.NewSelect().
		Model((*Connection)(nil)).
		Column("uid").
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.
				Where("c.query_chain_mac IS NOT NULL").
				WhereOr("EXISTS (SELECT 1 FROM queries q WHERE q.connection_id = c.uid AND q.chain_seq IS NOT NULL)").
				WhereOr("c.uid IN (SELECT (a.details->>'connection_uid')::uuid FROM audit_log a "+
					"WHERE a.event_type = ? AND a.details->>'query_chain_mac' IS NOT NULL)", AuditEventConnectionClosed)
		}).
		Order("c.uid ASC").
		Scan(ctx, &uids)
	if err != nil {
		return nil, fmt.Errorf("failed to list chained connections: %w", err)
	}

	return uids, nil
}

// VerifyQueryChain walks one connection's query chain.
func (s *Store) VerifyQueryChain(
	ctx context.Context, connectionUID uuid.UUID,
) (QueryChainResult, error) {
	result := QueryChainResult{ConnectionUID: connectionUID}

	if !s.ChainEnabled() {
		return result, ErrChainKeyUnavailable
	}

	// Read once, before the walk, for both the prefix rule below and the stamp
	// rules after it. nil when retention removed the whole session.
	conn, err := s.loadChainConnection(ctx, connectionUID)
	if err != nil {
		return result, err
	}

	expectedSeq := int64(1)
	prevMAC := s.queryGenesisMAC(connectionUID)
	first := true

	for {
		var rows []Query

		err := s.db.NewSelect().
			Model(&rows).
			Where("connection_id = ?", connectionUID).
			Where("chain_seq >= ?", expectedSeq).
			Order("chain_seq ASC").
			Limit(chainPageSize).
			Scan(ctx)
		if err != nil {
			return result, fmt.Errorf("failed to read query chain rows: %w", err)
		}

		if len(rows) == 0 {
			break
		}

		for i := range rows {
			row := &rows[i]

			// A chain that does not start at 1 lost its prefix. Retention does
			// exactly that to a long-lived session, so the walk resumes from
			// what survived instead of declaring the whole history forged —
			// but only when a retention window can account for it.
			if first && row.ChainSeq != nil && *row.ChainSeq > 1 {
				if brk := s.checkTruncatedPrefix(ctx, connectionUID, conn, *row.ChainSeq); brk != nil {
					result.Break = brk

					return result, nil
				}

				result.TruncatedPrefix = true
				expectedSeq = *row.ChainSeq
				prevMAC = row.PrevMAC
			}

			first = false

			if brk := s.verifyQueryRow(row, connectionUID, expectedSeq, prevMAC); brk != nil {
				result.Break = brk

				return result, nil
			}

			result.Verified++

			if result.FirstSeq == 0 {
				result.FirstSeq = *row.ChainSeq
			}

			result.HeadSeq = *row.ChainSeq
			result.HeadMAC = row.MAC
			prevMAC = row.MAC
			expectedSeq = *row.ChainSeq + 1
		}
	}

	if err := s.checkStampedHead(ctx, &result, conn); err != nil {
		return result, err
	}

	// Last, so a break the rules above can name keeps their wording: this is
	// the rule that still holds when the stamp and everything it protects were
	// removed together.
	if result.Break == nil {
		if err := s.checkSealedQueryStamp(ctx, &result); err != nil {
			return result, err
		}
	}

	if result.Break == nil {
		if err := s.checkUnchainedStatements(ctx, &result); err != nil {
			return result, err
		}
	}

	return result, nil
}

// checkUnchainedStatements catches a statement inserted into a chained session
// around the chain: a queries row with a NULL chain_seq. The walk above reads
// chained positions only, so without this such a row was neither verified nor
// counted, while the UI listed it among the session's genuine statements.
//
// A keyed store chains every statement it writes (held ones included, from
// CreatePendingQuery), and a session is owned by
// one process from open to close, so a chained session has no legitimate
// unchained statement — not even across the chain migration, which runs at
// startup, after every session of the previous process has ended. A session
// with no chained statement and no stamp predates chaining; it is not judged,
// the same way it is not enumerated by chainedConnectionUIDs.
func (s *Store) checkUnchainedStatements(ctx context.Context, result *QueryChainResult) error {
	var stray []Query

	err := s.db.NewSelect().
		Model(&stray).
		Column("uid").
		Where("connection_id = ?", result.ConnectionUID).
		Where("chain_seq IS NULL").
		// A statement held for approval by a build that predates chaining
		// held statements was written unchained, legitimately. It stays
		// exempt: telling it from a forged row carrying an approval status
		// would need a sealed date for that release, which nothing records.
		Where("approval_status IS NULL").
		Order("executed_at ASC", "uid ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return fmt.Errorf("failed to look for unchained statements: %w", err)
	}

	if len(stray) == 0 {
		return nil
	}

	chained := result.Verified > 0 || result.EmptiedByRetention

	if !chained {
		stamped, err := s.db.NewSelect().
			Model((*Connection)(nil)).
			Where("uid = ?", result.ConnectionUID).
			WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
				return q.Where("query_chain_mac IS NOT NULL").WhereOr("query_chain_len > 0")
			}).
			Exists(ctx)
		if err != nil {
			return fmt.Errorf("failed to read the connection's chain stamp: %w", err)
		}

		chained = stamped
	}

	if !chained {
		return nil
	}

	connectionUID := result.ConnectionUID
	result.Break = &ChainBreak{
		UID: stray[0].UID, ConnectionUID: &connectionUID,
		Reason: "statement has no chain position in a chained session: it was inserted outside the chain",
	}

	return nil
}

func (s *Store) verifyQueryRow(row *Query, connectionUID uuid.UUID, expectedSeq int64, prevMAC []byte) *ChainBreak {
	if row.ChainSeq == nil {
		return &ChainBreak{
			UID: row.UID, ChainSeq: expectedSeq, ConnectionUID: &connectionUID,
			Reason: "statement has no chain position",
		}
	}

	seq := *row.ChainSeq

	if seq != expectedSeq {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq, ConnectionUID: &connectionUID,
			Reason: fmt.Sprintf(
				"expected chain_seq %d, found %d: %d statements missing or reordered",
				expectedSeq, seq, seq-expectedSeq),
		}
	}

	if !hmac.Equal(row.PrevMAC, prevMAC) {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq, ConnectionUID: &connectionUID,
			Reason: "prev_mac does not match the previous statement: a statement was removed, reordered or rewritten",
		}
	}

	payload, err := markedQueryChainPayload(
		seq, row.UID, row.ConnectionID, row.SQLText,
		queryParametersJSON(row.Parameters), row.ExecutedAt, row.DynamicSQL, row.PrevMAC,
	)
	if err != nil {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq, ConnectionUID: &connectionUID,
			Reason: fmt.Sprintf("statement could not be serialized for verification: %v", err),
		}
	}

	if !hmac.Equal(row.MAC, s.chainMAC(payload)) {
		return &ChainBreak{
			UID: row.UID, ChainSeq: seq, ConnectionUID: &connectionUID,
			Reason: "mac does not match the statement's content: the statement was modified",
		}
	}

	return nil
}

// checkStampedHead compares the head a connection recorded against what its
// surviving statements compute, and records a break on the result when they
// disagree. This is the only check that catches a deletion at the *end* of a
// chain — or, when nothing survives at all, of the whole of it
// (checkEmptiedChain).
//
// The stamp comes in two formats and the column says which (see
// queryChainStampMAC). Only the keyed one verifies, and it is checked *with the
// version the row claims* — so a sealed row cannot be relabelled as legacy to
// dodge the keyed rule. A row that says it is legacy is a **break** with its
// own reason, and there is no way to ask for anything softer: an unkeyed stamp
// proves nothing to anyone who can write to this database, so accepting one
// would be a standing downgrade path.
//
// # Exact for a closed session, a prefix for an open one
//
// A closed session's stamp is final: it must name exactly the head the
// survivors end on. An open session's is not. RefreshOpenChainStamps re-seals
// live sessions on the reclaim timer, so at any moment a busy session's stamp
// names an *older, smaller* chain_seq than its current head, and the MAC over
// the statement at that older position. Judging that by the exact rule would
// report a break on every session that ran a statement since the last sweep —
// which is worse than not refreshing at all. So while disconnected_at IS NULL
// the stamp is checked as a prefix: it must seal the statement at the position
// it names, and that position must be one the surviving chain reached.
//
// What that still catches on an open session: a stamp naming a position *newer*
// than anything that survives (retention only ever removes the oldest, so
// nothing legitimate makes the stamp outrun the survivors), and a stamp whose
// sealed statement has been rewritten — correcting it needs the chain key. What
// it does not catch, by construction, is a deletion of statements newer than
// the last sweep. That window is bounded by the sweep interval, and shrinking
// it is exactly what the refresh buys; it is not closed.
func (s *Store) checkStampedHead(ctx context.Context, result *QueryChainResult, row *Connection) error {
	if row == nil {
		// A connection row that is gone is not a break *here*: retention
		// deletes whole connections, queries and all, and the foreign key
		// cascades, so this walk has nothing left to compare against.
		//
		// It is not evidence of nothing, though. `connections` is not
		// chained — see connection_audit.go for why — so a whole-session
		// delete is detectable only through the `connection.opened` /
		// `connection.closed` entries in `audit_log`, which the delete does
		// not touch and retention never reaps. Comparing those against the
		// surviving connection rows is what catches the deletion; this walk
		// is not that comparison and does not pretend to be.
		return nil
	}

	conn := *row

	// No stamp at all. That means one of four things and only two of them are
	// legitimate, so the judgment lives on its own — see checkMissingStamp.
	if conn.QueryChainMAC == nil {
		s.checkMissingStamp(result, conn)

		return nil
	}

	connUID := result.ConnectionUID
	version := conn.QueryChainStampVersion

	if version > queryChainStampKeyed {
		// Written by a build that knows a format this one does not. Saying so
		// is honest; calling it tampering would not be.
		result.Break = stampBreak(result, conn, fmt.Sprintf(
			"the connection's chain head is stamped in format version %d, "+
				"which this build cannot verify: it was written by a newer dbbat", version))

		return nil
	}

	if version == queryChainStampLegacy {
		s.checkLegacyStampedHead(result, conn)

		return nil
	}

	// Nothing survives, yet the stamp claims a session that ran statements.
	// There is no head to compare against, so this is judged on its own terms
	// rather than by the prefix rules below.
	if result.Verified == 0 && conn.QueryChainLen > 0 {
		s.checkEmptiedChain(ctx, result, conn)

		return nil
	}

	sealedMAC := result.HeadMAC

	if conn.QueryChainLen != result.HeadSeq {
		// Checked before the MAC purely for the message: the length is sealed
		// by the stamp either way, since the expected stamp below is computed
		// from what the surviving statements say, never from the column.
		lagging, brk, err := s.stampedPrefixMAC(ctx, result, conn)
		if err != nil {
			return err
		}

		if brk != nil {
			result.Break = brk

			return nil
		}

		if lagging == nil {
			// The sealed position is below everything that survives: retention
			// reaped it. Unverifiable, not evidence of anything — and already
			// visible as result.TruncatedPrefix whenever anything survives.
			return nil
		}

		sealedMAC = lagging
	}

	if hmac.Equal(conn.QueryChainMAC,
		s.queryChainStampMAC(connUID, version, conn.QueryChainLen, sealedMAC)) {
		return nil
	}

	result.Break = stampBreak(result, conn, fmt.Sprintf(
		"the connection's stamped head %s does not seal the statement at chain_seq %d (%s): "+
			"statements were removed from the end of the session, or the stamp was rewritten",
		hex.EncodeToString(conn.QueryChainMAC), conn.QueryChainLen, hex.EncodeToString(sealedMAC)))

	return nil
}

// loadChainConnection reads the connection columns the query-chain walk judges
// by. It returns nil, without error, when the connection row no longer exists.
func (s *Store) loadChainConnection(ctx context.Context, connectionUID uuid.UUID) (*Connection, error) {
	var conn Connection

	err := s.db.NewSelect().
		Model(&conn).
		Column("uid", "database_id", "connected_at", "disconnected_at",
			"query_chain_mac", "query_chain_len", "query_chain_stamp_version").
		Where("uid = ?", connectionUID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil //nolint:nilnil // a reaped session is a legitimate absence
		}

		return nil, fmt.Errorf("failed to read the connection chain head: %w", err)
	}

	return &conn, nil
}

// checkTruncatedPrefix judges a chain whose first surviving statement is at
// firstSeq > 1: its oldest firstSeq-1 statements are gone.
//
// It is the partial form of checkEmptiedChain and follows the same rule:
// retention excuses the gap only when a query window applies to the session's
// server and the session connected before its cutoff (statementsPastWindow).
// Otherwise nothing legitimately deletes statements, and a missing prefix — the
// session's first, often most telling, statements — is a break. Before this
// rule the gap was excused unconditionally, so with retention off (the default)
// deleting the head of any session passed every walk: the survivors still
// chain, and the stamp seals the unchanged tail.
//
// A connection row that no longer exists cannot have surviving statements (the
// foreign key cascades), so conn == nil keeps the historical excuse rather than
// inventing a verdict.
//
// The residual is checkEmptiedChain's: connected_at is unchained, so where a
// retention window exists an attacker can backdate it to buy the excuse. The
// chained `connection.opened` audit entry carries the real value.
func (s *Store) checkTruncatedPrefix(
	ctx context.Context, connectionUID uuid.UUID, conn *Connection, firstSeq int64,
) *ChainBreak {
	if conn == nil {
		return nil
	}

	window := s.DeleteWindowForConnection(ctx, conn.DatabaseID)
	if s.statementsPastWindow(*conn, window) {
		return nil
	}

	connUID := connectionUID

	return &ChainBreak{
		UID:           connUID,
		ChainSeq:      1,
		ConnectionUID: &connUID,
		Reason: fmt.Sprintf(
			"the session's first %d statements are missing and no retention window can have reaped them: %s. "+
				"The session's oldest statements were removed",
			firstSeq-1, retentionExplanation(*conn, window)),
	}
}

// retentionExplanation says why the query window cannot account for missing
// statements of conn.
func retentionExplanation(conn Connection, window time.Duration) string {
	if window <= 0 {
		return "no retention window applies to this session's server, so nothing legitimately deletes statements"
	}

	return fmt.Sprintf(
		"the session connected at %s, inside the %s retention window, so the sweep cannot have reaped them",
		conn.ConnectedAt.UTC().Format(time.RFC3339), window)
}

// checkMissingStamp judges a connection whose query_chain_mac is NULL.
//
// The stamp is the only thing that catches a deletion from the *end* of a
// session's history, and clearing it is cheaper than forging it. One
//
//	UPDATE connections SET query_chain_mac = NULL, query_chain_len = 0 WHERE uid = …
//
// removes the check instead of defeating it, and reading every NULL stamp as
// "never stamped" — which the walk did before this rule — handed that back a
// clean verification: the surviving statements are all self-consistent, and
// nothing remembers how many there used to be.
//
// # The three NULL stamps, and which two are legitimate
//
//  1. A session that logged nothing. Every writer skips a connection with no
//     chained statement rather than sealing a NULL head (CloseConnection's
//     `mac != nil` guard, stampChainHeadBatch's `head.MAC == nil` skip), so the
//     stamp stays NULL for good. Not a break, and there is nothing to compare
//     it against: result.Verified is 0 by construction. Pinned by
//     TestQueryChainRefreshLeavesSilentSessionUnstamped,
//     TestQueryChainSilentSessionIsNotWalked and
//     TestQueryChainClosedSilentSessionIsNotABreak (the scoped walk, which
//     enumerates a connection whatever it carries).
//
//  2. A session that is still open and no sweep has reached yet.
//     RefreshOpenChainStamps runs on the reclaim tick, so a session younger
//     than one tick carries no stamp through nobody's fault. Pinned by
//     TestQueryChainOpenSessionWithoutAStampIsNotABreak.
//
//  3. A *closed* session whose chained statements survive. That is neither of
//     the above: every writer that closes a connection stamps it in the same
//     breath — CloseConnection in one UPDATE, the reconcile in the same
//     transaction as `disconnected_at` (stampOrphanHeads) — so no code path in
//     this build leaves that state behind, and it is a break.
//
// # Why no escape hatch for older stores
//
// There is none, and none is needed: `query_chain_mac` itself, and the
// close-path writer that fills it, arrived in the *same* release as the chain —
// migration 20260810000000, everything after v0.23.2, i.e. 0.24 — so no
// released dbbat ever closed a chained session without stamping it. A
// connection that predates that migration has no stamp *and* no chained
// statement (it backfills neither), so it is case 1, not case 3.
//
// A hatch here would also be worse than one for the unkeyed version-0 stamp. A
// version-0 stamp is at least a distinguishable state; a NULL stamp is
// precisely what the attacker writes, so an opt-in that tolerated it would not
// be a weaker check but the absence of this one.
//
// # Why retention cannot cry wolf
//
// CleanupOldQueryRows only ever deletes rows; no sweep clears a stamp. A closed
// session whose statements it reaped down to nothing therefore keeps its stamp
// and is checkEmptiedChain's business, never this function's — which is why
// case 3 can key off surviving statements without re-deriving the retention
// argument. Pinned by TestQueryChainRetentionNeverClearsTheStamp.
//
// # A stamped length without a stamp
//
// All three writers set the MAC, the length and the version in one statement,
// so `query_chain_len > 0` beside a NULL MAC is not a stamp that was never
// written — it is a row that was edited, and it says so with its own reason.
// That check is not conditioned on the session being closed: a live session
// carries a sweep's stamp with the same three columns, so clearing only its MAC
// is caught too.
//
// The one race this shares with the existing rules is a statement appended
// *after* a close. It is already a break today (the stamp then names a shorter
// chain than the survivors end on, and a closed session's stamp is exact), so
// case 3 is the zero-statement variant of an outcome the length rule reaches
// anyway — no new class of false positive.
func (s *Store) checkMissingStamp(result *QueryChainResult, conn Connection) {
	if conn.QueryChainLen > 0 {
		result.Break = stampBreak(result, conn, fmt.Sprintf(
			"the connection records a chain of %d statements but carries no head stamp: "+
				"every writer seals the MAC, the length and the version together, "+
				"so the stamp was cleared after it was written",
			conn.QueryChainLen))

		return
	}

	// Open, or nothing survives to have been stamped: legitimately unstamped.
	if conn.DisconnectedAt == nil || result.Verified == 0 {
		return
	}

	result.Break = stampBreak(result, conn, fmt.Sprintf(
		"the session closed at %s with %d statements in its history but carries no head stamp: "+
			"closing a session that logged statements always seals its head, so the stamp was removed — "+
			"and with it the only thing that would have shown statements deleted from the end of the session",
		conn.DisconnectedAt.UTC().Format(time.RFC3339), result.Verified))
}

// checkEmptiedChain judges a stamped session that has no surviving statement at
// all — the case the walk used to never even reach, because it enumerated
// connections out of `queries`. Deleting *all* of a session's statements was
// therefore invisible while deleting all but one was caught.
//
// Two things produce it, and they are indistinguishable from `queries` alone:
//
//  1. DBB_RETENTION_QUERIES_DELETE_AFTER reaped every statement of a session whose
//     connection row survived the same sweep. That happens to a long-lived
//     session — pooled or idle — that went quiet well before it closed, or that
//     is still open (the sweep never reaps an open connection row, only its
//     statements). It is housekeeping, and reporting it would cry wolf on every
//     deployment that sets a retention.
//  2. Someone deleted the statements.
//
// What separates them is *time*, and only the configured retention window says
// where the line is: the sweep deletes by `executed_at < now - retention`, and
// every statement of a session ran at or after its `connected_at`. So a session
// that connected at or after the cutoff cannot have had a single statement
// reaped, and an empty one is a break. With retention disabled — the default —
// the cutoff is the beginning of time and nothing is excused.
//
// The rule is deliberately the *sound* one rather than the tight one: a session
// that connected before the cutoff but ran after it is excused too. Reaching
// that precision would need the deleted statements' timestamps, which is what
// the attacker just removed.
//
// It reads the retention from configuration, not from the data (say, the oldest
// statement left in the store), because a young or quiet store has its oldest
// surviving statement a few minutes back, which would excuse nearly every
// session. The cost of that choice is one caveat: raising or disabling
// DBB_RETENTION_QUERIES_DELETE_AFTER moves the cutoff backwards, so sessions the
// *previous* setting legitimately emptied can start reading as breaks. Lowering
// it never can.
//
// Be honest about the other end of it: `connected_at` is a plain column on an
// unchained table, so an attacker who can DELETE FROM queries can equally
// backdate it and buy the excuse. That only helps them where the excuse exists
// at all — with retention off, the default, queryRetention <= 0 and no session
// is excused, so the backdating buys nothing. Where a retention *is* set, the
// session's `connection.opened` audit entry carries the connected_at the session
// actually had, chained; comparing the two is what catches the backdating, and
// nothing in this walk does that for you.
func (s *Store) checkEmptiedChain(ctx context.Context, result *QueryChainResult, conn Connection) {
	window := s.DeleteWindowForConnection(ctx, conn.DatabaseID)

	if s.statementsPastWindow(conn, window) {
		// The whole chain is gone rather than just its oldest statements.
		// Counted on its own, not as a truncated prefix: with a connection
		// window longer than the query window this is the ordinary state of
		// every closed session between the two, and an operator has to be able
		// to read "statements reaped by design" apart from "a chain lost part
		// of itself".
		result.EmptiedByRetention = true

		return
	}

	result.Break = stampBreak(result, conn, fmt.Sprintf(
		"the connection recorded %d statements and none survive: %s. "+
			"The session's statements were removed",
		conn.QueryChainLen, retentionExplanation(conn, window)))
}

// StatementsPastRetention reports whether the configured query-history window
// can account for this session having fewer statements in the store than it
// ran — up to and including none at all.
//
// Every statement of a session ran at or after connected_at, so the sweep can
// only have reaped any of them once the session itself began before the
// cutoff. That makes this the *sound* answer rather than the tight one: a
// session that connected before the cutoff but ran everything after it is
// covered too. Reaching that precision would need the deleted statements'
// timestamps, which is exactly what is gone.
//
// It is read from configuration rather than from the data (say, the oldest
// statement left in the store), because a young or quiet store has its oldest
// surviving statement a few minutes back, which would cover nearly every
// session.
//
// Two callers, one rule. The chain verifier uses it to tell a session retention
// emptied from one somebody emptied (see checkEmptiedChain), and the connection
// detail API uses it to tell the UI whether an empty statement feed means "past
// retention" or "this session ran nothing". Splitting the connection window off
// from the query window is what made the second caller necessary: a closed
// session between the two windows is a ledger row whose statements are gone by
// design, and it must not read as a session that did nothing.
//
// Note it is the **query** window that decides this, never the connection one:
// the connection window only decides whether the ledger row itself still
// exists.
//
// The window is the one resolved for the connection's server (server, server
// group, instance), by the same resolver the sweep uses.
func (s *Store) StatementsPastRetention(ctx context.Context, conn Connection) bool {
	return s.statementsPastWindow(conn, s.DeleteWindowForConnection(ctx, conn.DatabaseID))
}

func (s *Store) statementsPastWindow(conn Connection, window time.Duration) bool {
	if window <= 0 {
		return false
	}

	return conn.ConnectedAt.Before(time.Now().Add(-window))
}

// checkLegacyStampedHead handles a session stamped in the unkeyed format: the
// head MAC stored verbatim, with no key involved.
//
// That is always a break, and the reason says why rather than borrowing the
// trailing-deletion wording: nothing was necessarily removed, the stamp simply
// cannot attest to anything. The value is readable straight out of `queries`,
// so anyone who can delete the tail of a session can also write the matching
// stamp — which is exactly what the keyed stamp exists to stop, and what
// accepting version 0 would keep available as a standing downgrade path.
//
// There is no opt-out. Only a store written by a pre-0.24 development build can
// hold such a row — the chain, the stamp and the version column all ship
// together in 0.24 — so no upgrade path leads here, and an escape hatch would
// buy nothing but a way to downgrade the check.
func (s *Store) checkLegacyStampedHead(result *QueryChainResult, conn Connection) {
	result.Break = stampBreak(result, conn,
		"the connection's chain head is stamped in the unkeyed format "+
			"(query_chain_stamp_version 0): its tail cannot be verified, because that stamp is a "+
			"verbatim copy of the head MAC and anyone who can write to this store can write it")
}

// stampedPrefixMAC resolves what a stamp that does not name the current head
// should be checked against.
//
// It returns either the MAC of the statement the stamp sealed (check it against
// that), nil with no break (the sealed position was reaped by retention —
// unverifiable), or a break.
//
// The MAC is read back raw, which is safe because the walk that precedes this
// verified every surviving statement from FirstSeq to HeadSeq against its own
// content and against its predecessor: a row inside that range whose MAC did not
// add up would have stopped the walk before it got here.
//
// At least one statement survives here by construction: a stamped session with
// none is settled by checkEmptiedChain before this is reached.
func (s *Store) stampedPrefixMAC(
	ctx context.Context, result *QueryChainResult, conn Connection,
) ([]byte, *ChainBreak, error) {
	// A closed session's stamp is final and must name the head exactly. So must
	// an open session's when the stamp claims a position the survivors never
	// reached: retention removes the *oldest* statements, so nothing legitimate
	// leaves a stamp ahead of the head.
	if conn.DisconnectedAt != nil || conn.QueryChainLen > result.HeadSeq {
		return nil, stampBreak(result, conn, fmt.Sprintf(
			"the connection recorded %d statements but the surviving statements end at %d: "+
				"statements were removed from the end of the session",
			conn.QueryChainLen, result.HeadSeq)), nil
	}

	// Below the oldest survivor: DBB_RETENTION_QUERIES_DELETE_AFTER reaped the
	// statement the stamp sealed. Nothing left to check it against.
	if conn.QueryChainLen < result.FirstSeq {
		return nil, nil, nil
	}

	var row struct {
		MAC []byte `bun:"mac"`
	}

	err := s.db.NewSelect().
		Model((*Query)(nil)).
		Column("mac").
		Where("connection_id = ?", result.ConnectionUID).
		Where("chain_seq = ?", conn.QueryChainLen).
		Scan(ctx, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Inside the surviving range yet absent: the walk would have caught
			// the gap, so this is unreachable in practice. Reported rather than
			// silently accepted.
			return nil, stampBreak(result, conn, fmt.Sprintf(
				"the connection's stamp seals the statement at chain_seq %d, "+
					"which is missing from the surviving statements %d..%d",
				conn.QueryChainLen, result.FirstSeq, result.HeadSeq)), nil
		}

		return nil, nil, fmt.Errorf("failed to read the stamped statement: %w", err)
	}

	return row.MAC, nil, nil
}

// stampBreak builds the break a stamped-head mismatch reports. The offending
// "row" is the connection itself: the statements that are left all verified.
func stampBreak(result *QueryChainResult, conn Connection, reason string) *ChainBreak {
	connUID := result.ConnectionUID

	return &ChainBreak{
		UID:           connUID,
		ChainSeq:      conn.QueryChainLen,
		ConnectionUID: &connUID,
		Reason:        reason,
	}
}

// VerifyRowChains walks the result-row chain of every capture that has one, or
// of one connection's captures when connectionUID is set.
//
// The row chains differ from the query chains in one way that matters to a
// walk: retention never deletes an individual captured row. It deletes whole
// queries (and whole connections), and query_rows.query_id cascades — so unlike
// a session's statements, a capture has no legitimate reason to be missing its
// prefix. A first row whose prev_mac is not the capture's genesis MAC is a
// break, not housekeeping.
func (s *Store) VerifyRowChains(ctx context.Context, connectionUID *uuid.UUID) (RowChainsResult, error) {
	var result RowChainsResult

	if !s.ChainEnabled() {
		return result, ErrChainKeyUnavailable
	}

	// Before enumerating: a capture named only by a seal this process has not
	// written yet would otherwise be skipped.
	s.FlushRowSeals(ctx)

	chainStart, err := s.rowChainStart(ctx)
	if err != nil {
		return result, err
	}

	unchained, err := s.countUnchainedRows(ctx, connectionUID, nil, chainStart)
	if err != nil {
		return result, err
	}

	result.Unchained = unchained

	excuses, err := s.judgeArchivedConnections(ctx, connectionUID)
	if err != nil {
		return result, err
	}

	result.Archived, result.ArchiveDeleted = excuses.archived, excuses.archiveDeleted

	if excuses.brk != nil {
		result.Break = excuses.brk

		return result, nil
	}

	uids, err := s.capturedQueryUIDs(ctx, connectionUID, excuses.excused)
	if err != nil {
		return result, err
	}

	for _, uid := range uids {
		one, err := s.verifyRowChain(ctx, uid, chainStart)
		if err != nil {
			return result, err
		}

		result.Captures++
		result.Verified += one.Verified

		if one.Break != nil {
			result.Break = one.Break

			return result, nil
		}
	}

	// A capture made only of forged rows — no stamp, no seal, no chained row —
	// is not enumerated above, so the stray rows are looked for store-wide too.
	brk, err := s.findRowOutsideChain(ctx, connectionUID, nil, chainStart)
	if err != nil {
		return result, err
	}

	result.Break = brk

	return result, nil
}

// rowChainStart is the earliest instant the row chain is known to have been
// live: the created_at of the first chained query.rows_sealed entry. That
// timestamp is inside the entry's MAC, so moving it breaks the audit chain, and
// deleting the entry breaks it too. It is later than the real start (the first
// seal is written after the first capture finished), which only errs towards
// leaving a row Unchained. Zero when no capture was ever sealed.
func (s *Store) rowChainStart(ctx context.Context) (time.Time, error) {
	var first sql.NullTime

	err := s.db.NewSelect().
		Model((*AuditLog)(nil)).
		ColumnExpr("MIN(al.created_at)").
		Where("al.event_type = ?", AuditEventQueryRowsSealed).
		Where("al.chain_seq IS NOT NULL").
		Scan(ctx, &first)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to read when the row chain began: %w", err)
	}

	if !first.Valid {
		return time.Time{}, nil
	}

	return first.Time, nil
}

// rowOutsideChainExpr is the condition under which a captured row with no MAC
// (alias qr, its query joined as q) cannot be a pre-migration row, so it was
// inserted around the chain:
//
//   - its query carries a row stamp, or a query.rows_sealed entry names it:
//     both are only written for a chained capture;
//   - its capture also has chained rows: one dbbat version writes a capture
//     whole, so a capture is never half pre-migration;
//   - its query was executed at or after rowChainStart. executed_at is sealed
//     by the query chain, and the instant by the audit chain.
//
// What this cannot catch: a forged row in a capture that genuinely predates the
// row chain. It reads as one more pre-migration row, and the Unchained count is
// the only thing that moves. A store that ran keyed, then for a while without
// its key, also has its keyless captures reported here: nothing tells them
// apart from forgeries, which is the same call the audit chain makes.
func rowOutsideChainExpr(chainStart time.Time) (string, []any) {
	expr := "q.row_chain_mac IS NOT NULL" +
		" OR EXISTS (SELECT 1 FROM query_rows c WHERE c.query_id = qr.query_id AND c.mac IS NOT NULL)" +
		" OR q.uid IN (SELECT (e->>'query_uid')::uuid FROM audit_log a" +
		" CROSS JOIN LATERAL jsonb_array_elements(a.details->'seals') e WHERE a.event_type = ?)"
	args := []any{AuditEventQueryRowsSealed}

	if !chainStart.IsZero() {
		expr += " OR q.executed_at >= ?"
		args = append(args, chainStart)
	}

	return "(" + expr + ")", args
}

// unchainedRowsQuery selects the MAC-less captured rows, joined to their query.
func (s *Store) unchainedRowsQuery(model any) *bun.SelectQuery {
	return s.db.NewSelect().
		Model(model).
		Join("JOIN queries AS q ON q.uid = qr.query_id").
		Where("qr.mac IS NULL")
}

// countUnchainedRows counts captured rows written before the row chain
// migration: rows with no MAC that rowOutsideChainExpr does not single out.
// A MAC-less row it does single out is not counted here: it is a break, found
// by findRowOutsideChain.
func (s *Store) countUnchainedRows(
	ctx context.Context, connectionUID, queryUID *uuid.UUID, chainStart time.Time,
) (int64, error) {
	outside, args := rowOutsideChainExpr(chainStart)

	q := s.unchainedRowsQuery((*QueryRowModel)(nil)).Where("NOT "+outside, args...)

	if connectionUID != nil {
		q = q.Where("q.connection_id = ?", *connectionUID)
	}

	if queryUID != nil {
		q = q.Where("qr.query_id = ?", *queryUID)
	}

	count, err := q.Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count unchained captured rows: %w", err)
	}

	return count, nil
}

// findRowOutsideChain returns a break for the first captured row with no MAC
// whose capture cannot predate the row chain (see rowOutsideChainExpr), or nil.
// The walk reads chained rows only, so without this such a row was neither
// verified nor flagged, while GetQueryRows served it as part of the capture.
func (s *Store) findRowOutsideChain(
	ctx context.Context, connectionUID, queryUID *uuid.UUID, chainStart time.Time,
) (*ChainBreak, error) {
	outside, args := rowOutsideChainExpr(chainStart)

	var stray []QueryRowModel

	q := s.unchainedRowsQuery(&stray).
		ColumnExpr("qr.uid, qr.query_id, qr.row_number").
		Where(outside, args...).
		Order("qr.query_id ASC", "qr.row_number ASC", "qr.uid ASC").
		Limit(1)

	if connectionUID != nil {
		q = q.Where("q.connection_id = ?", *connectionUID)
	}

	if queryUID != nil {
		q = q.Where("qr.query_id = ?", *queryUID)
	}

	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("failed to look for captured rows outside the row chain: %w", err)
	}

	if len(stray) == 0 {
		return nil, nil //nolint:nilnil // no break is the documented "nothing found" answer
	}

	row := stray[0]

	return &ChainBreak{
		UID: row.UID, ChainSeq: int64(row.RowNumber), QueryUID: &row.QueryID,
		Reason: "captured row outside the chain: it carries no MAC, but its capture is stamped, sealed, " +
			"has chained rows or was executed after the row chain began, so it is not a pre-migration row",
	}, nil
}

// CountUnchainedCapturedRows counts one capture's rows written before the row
// chain migration — the per-query counterpart of what VerifyRowChains reports
// as Unchained. VerifyRowChain walks a single capture but only sees the rows
// that carry a MAC, so a caller scoping to one query needs this to report the
// same "nothing sealed these" number the sweep does.
func (s *Store) CountUnchainedCapturedRows(ctx context.Context, queryUID uuid.UUID) (int64, error) {
	s.FlushRowSeals(ctx)

	chainStart, err := s.rowChainStart(ctx)
	if err != nil {
		return 0, err
	}

	return s.countUnchainedRows(ctx, nil, &queryUID, chainStart)
}

// capturedQueryUIDs lists the captures worth walking, oldest first.
//
// A query is in scope when it still has chained rows *or* when it carries a
// stamped head. The second half is what makes deleting a capture wholesale
// detectable: a query whose rows were all removed has nothing left to enumerate
// from query_rows, but its stamp still claims a head.
//
// The captures of an excused connection (one whose rows went to a sealed
// archive, see judgeArchivedConnections) are left out: they have no rows left
// in query_rows by design. An archived_at without a matching seal excuses
// nothing.
func (s *Store) capturedQueryUIDs(
	ctx context.Context, connectionUID *uuid.UUID, excused map[uuid.UUID]struct{},
) ([]uuid.UUID, error) {
	var found []struct {
		UID          uuid.UUID `bun:"uid"`
		ConnectionID uuid.UUID `bun:"connection_id"`
	}

	q := s.db.NewSelect().
		Model((*Query)(nil)).
		Column("uid", "connection_id").
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.
				Where("q.row_chain_mac IS NOT NULL").
				WhereOr("EXISTS (SELECT 1 FROM query_rows r WHERE r.query_id = q.uid AND r.mac IS NOT NULL)").
				WhereOr("q.uid IN (SELECT (e->>'query_uid')::uuid FROM audit_log a "+
					"CROSS JOIN LATERAL jsonb_array_elements(a.details->'seals') e WHERE a.event_type = ?)",
					AuditEventQueryRowsSealed)
		}).
		Order("q.uid ASC")

	if connectionUID != nil {
		q = q.Where("q.connection_id = ?", *connectionUID)
	}

	if err := q.Scan(ctx, &found); err != nil {
		return nil, fmt.Errorf("failed to list captures: %w", err)
	}

	uids := make([]uuid.UUID, 0, len(found))

	for _, f := range found {
		if _, ok := excused[f.ConnectionID]; ok {
			continue
		}

		uids = append(uids, f.UID)
	}

	return uids, nil
}

// VerifyRowChain walks one capture's result-row chain.
//
// The position is row_number, and it is deliberately not required to be dense:
// a row the batched writer had to drop, or one that failed to encode, leaves a
// gap that is not evidence of anything. Density is not what makes a deletion
// detectable — the prev_mac linkage is. Removing a row from the middle leaves
// its successor pointing at a MAC no surviving row has.
//
// A captured row with no MAC is not walked. It is a break when its capture
// cannot predate the row chain (see rowOutsideChainExpr), and otherwise left to
// CountUnchainedCapturedRows.
func (s *Store) VerifyRowChain(ctx context.Context, queryUID uuid.UUID) (RowChainResult, error) {
	if !s.ChainEnabled() {
		return RowChainResult{QueryUID: queryUID}, ErrChainKeyUnavailable
	}

	// What this process sealed but has not written yet is evidence too.
	s.FlushRowSeals(ctx)

	chainStart, err := s.rowChainStart(ctx)
	if err != nil {
		return RowChainResult{QueryUID: queryUID}, err
	}

	return s.verifyRowChain(ctx, queryUID, chainStart)
}

// verifyRowChain is VerifyRowChain once the pending seals are flushed and the
// row chain's start is known, so a sweep reads that instant once.
func (s *Store) verifyRowChain(ctx context.Context, queryUID uuid.UUID, chainStart time.Time) (RowChainResult, error) {
	result := RowChainResult{QueryUID: queryUID}

	prevMAC := s.rowGenesisMAC(queryUID)

	var (
		started    bool
		lastNumber int
		lastUID    uuid.UUID
	)

	for {
		var rows []QueryRowModel

		q := s.db.NewSelect().
			Model(&rows).
			Where("qr.query_id = ?", queryUID).
			Where("qr.mac IS NOT NULL").
			Order("qr.row_number ASC", "qr.uid ASC").
			Limit(chainPageSize)

		if started {
			q = q.Where("(qr.row_number, qr.uid) > (?, ?)", lastNumber, lastUID)
		}

		if err := q.Scan(ctx); err != nil {
			return result, fmt.Errorf("failed to read captured row chain: %w", err)
		}

		if len(rows) == 0 {
			break
		}

		for i := range rows {
			row := &rows[i]

			if brk := s.verifyCapturedRow(row, queryUID, started, lastNumber, prevMAC); brk != nil {
				result.Break = brk

				return result, nil
			}

			result.Verified++
			result.HeadRowNumber = int64(row.RowNumber)
			result.HeadMAC = row.MAC
			prevMAC = row.MAC
			lastNumber = row.RowNumber
			lastUID = row.UID
			started = true
		}
	}

	// Before the stamp checks: a forged row is the more specific diagnosis,
	// and the stamps only count chained rows, so they would not see it.
	brk, err := s.findRowOutsideChain(ctx, nil, &queryUID, chainStart)
	if err != nil {
		return result, err
	}

	if brk != nil {
		result.Break = brk

		return result, nil
	}

	if err := s.checkStampedRowHead(ctx, &result); err != nil {
		return result, err
	}

	// Last, for the same reason as the query chain's: a stamp cleared together
	// with the rows it covers otherwise reads as a capture that never happened.
	if result.Break == nil {
		if err := s.checkSealedRowStamp(ctx, &result); err != nil {
			return result, err
		}
	}

	return result, nil
}

func (s *Store) verifyCapturedRow(
	row *QueryRowModel, queryUID uuid.UUID, started bool, lastNumber int, prevMAC []byte,
) *ChainBreak {
	position := int64(row.RowNumber)

	if started && row.RowNumber <= lastNumber {
		return &ChainBreak{
			UID: row.UID, ChainSeq: position, QueryUID: &queryUID,
			Reason: fmt.Sprintf(
				"row_number %d does not follow %d: captured rows were renumbered or reordered",
				row.RowNumber, lastNumber),
		}
	}

	if !hmac.Equal(row.PrevMAC, prevMAC) {
		reason := "prev_mac does not match the previous captured row: a row was removed, reordered or rewritten"
		if !started {
			reason = "prev_mac is not this capture's genesis: rows were removed from the start of the capture"
		}

		return &ChainBreak{UID: row.UID, ChainSeq: position, QueryUID: &queryUID, Reason: reason}
	}

	payload, err := rowChainPayload(
		row.QueryID, row.UID, row.RowNumber, row.RowData, row.RowSizeBytes, row.PrevMAC,
	)
	if err != nil {
		return &ChainBreak{
			UID: row.UID, ChainSeq: position, QueryUID: &queryUID,
			Reason: fmt.Sprintf("captured row could not be serialized for verification: %v", err),
		}
	}

	if !hmac.Equal(row.MAC, s.chainMAC(payload)) {
		return &ChainBreak{
			UID: row.UID, ChainSeq: position, QueryUID: &queryUID,
			Reason: "mac does not match the captured row's content: the row was modified",
		}
	}

	return nil
}

// checkStampedRowHead compares the head a finished capture recorded against the
// head its surviving rows compute. This is the only check that catches rows
// deleted from the *end* of a capture — or a capture deleted outright while its
// query survived.
//
// The stamp is a keyed MAC over (query, length, head MAC), not a copy of the
// head MAC, so recomputing it after a deletion needs the chain key. A stamp
// that stored the head verbatim would defend against nothing: the head is
// readable from query_rows, so the attacker deleting the last rows could simply
// copy the new last row's MAC over it. Both halves are therefore checked
// against what the surviving rows compute — the recorded length as well as the
// MAC — so an edit to either one is a break.
func (s *Store) checkStampedRowHead(ctx context.Context, result *RowChainResult) error {
	var query Query

	err := s.db.NewSelect().
		Model(&query).
		Column("uid", "row_chain_mac", "row_chain_len").
		Where("uid = ?", result.QueryUID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The query is gone, so retention took its rows with it. Nothing
			// left to compare against.
			return nil
		}

		return fmt.Errorf("failed to read the capture chain head: %w", err)
	}

	// Never stamped: the capture is still running, it captured nothing, or the
	// process died before the flush barrier. checkSealedRowStamp, which runs
	// next, is what tells those apart from a stamp that was cleared.
	if query.RowChainMAC == nil {
		return nil
	}

	queryUID := result.QueryUID

	if query.RowChainLen != result.Verified {
		result.Break = &ChainBreak{
			UID:      queryUID,
			ChainSeq: query.RowChainLen,
			QueryUID: &queryUID,
			Reason: fmt.Sprintf(
				"the query recorded %d captured rows but %d survive: "+
					"rows were removed from the end of the capture",
				query.RowChainLen, result.Verified),
		}

		return nil
	}

	expected := s.rowChainStampMAC(queryUID, result.Verified, result.HeadMAC)
	if hmac.Equal(query.RowChainMAC, expected) {
		return nil
	}

	result.Break = &ChainBreak{
		UID:      queryUID,
		ChainSeq: query.RowChainLen,
		QueryUID: &queryUID,
		Reason: fmt.Sprintf(
			"the query's stamped head %s does not seal the %d surviving rows ending at %d/%s: "+
				"rows were removed from the end of the capture, or the stamp was rewritten",
			hex.EncodeToString(query.RowChainMAC), result.Verified,
			result.HeadRowNumber, hex.EncodeToString(result.HeadMAC)),
	}

	return nil
}
