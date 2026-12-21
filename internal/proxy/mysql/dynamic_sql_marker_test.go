package mysql

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

func isMarked(marker *string) bool {
	return marker != nil && *marker == store.DynamicSQLOpaque
}

// TestDynamicSQLMarkerFollowsThePreparedName pins the half of the pair that
// carries no text: `EXECUTE <name>` is marked when the PREPARE it runs was
// opaque on this session, and only then.
func TestDynamicSQLMarkerFollowsThePreparedName(t *testing.T) {
	t.Parallel()

	s := controlledSession() // full write: the opaque PREPARE is forwarded.

	for _, sql := range []string{"PREPARE s FROM @v", "PREPARE r FROM 'SELECT 1'"} {
		_, err := runOne(t, s, sql)
		require.NoError(t, err, sql)
	}

	assert.True(t, isMarked(s.dynamicSQLMarker("PREPARE s FROM @v")), "the opaque PREPARE itself")
	assert.Nil(t, s.dynamicSQLMarker("PREPARE r FROM 'SELECT 1'"), "a literal PREPARE is read")

	assert.True(t, isMarked(s.dynamicSQLMarker("EXECUTE s")), "EXECUTE of an opaque PREPARE")
	assert.True(t, isMarked(s.dynamicSQLMarker("EXECUTE S USING @a")), "names fold case, as MySQL's do")
	assert.Nil(t, s.dynamicSQLMarker("EXECUTE r"), "EXECUTE of a PREPARE dbbat read")
	assert.Nil(t, s.dynamicSQLMarker("EXECUTE never_prepared"),
		"a name never prepared on this session is unknown, not opaque")

	assert.True(t, isMarked(s.dynamicSQLMarker("EXECUTE IMMEDIATE @sql")), "MariaDB's one-statement form")
	assert.Nil(t, s.dynamicSQLMarker("SELECT 1"))

	// Re-preparing the name from a literal replaces what it stands for.
	_, err := runOne(t, s, "PREPARE s FROM 'SELECT 2'")
	require.NoError(t, err)
	assert.Nil(t, s.dynamicSQLMarker("EXECUTE s"))
}

// TestResultStreamCarriesTheMarker: the forwarded statement's row is written
// from the stream's reader goroutine, so the marker is taken when the stream is
// built, on the command path — and an EXECUTE keeps the answer it had then even
// if the name is re-prepared before the row is written.
func TestResultStreamCarriesTheMarker(t *testing.T) {
	t.Parallel()

	s := controlledSession()
	hnd := &handler{session: s}

	_, err := runOne(t, s, "PREPARE s FROM @v")
	require.NoError(t, err)

	execute := hnd.newResultStream("EXECUTE s", nil, uuid.Nil, time.Now(), false)
	assert.True(t, isMarked(execute.dynamicSQL))

	_, err = runOne(t, s, "PREPARE s FROM 'SELECT 1'")
	require.NoError(t, err)
	assert.True(t, isMarked(execute.dynamicSQL), "the marker is the one the EXECUTE ran under")

	plain := hnd.newResultStream("SELECT 1", nil, uuid.Nil, time.Now(), false)
	assert.Nil(t, plain.dynamicSQL)
}

// pendingRecorder is the slice of the store an approval hold writes through.
type pendingRecorder struct {
	mu      sync.Mutex
	pending []*store.Query
}

func (p *pendingRecorder) CreatePendingQuery(_ context.Context, q *store.Query, pattern string) (*store.Query, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := *q
	out.UID = uuid.New()
	status := store.ApprovalPending
	out.ApprovalStatus = &status
	out.ApprovalPattern = &pattern
	p.pending = append(p.pending, &out)

	return &out, nil
}

func (p *pendingRecorder) ResolveQueryApproval(context.Context, uuid.UUID, string, *uuid.UUID, string) error {
	return nil
}

func (p *pendingRecorder) NotifyEvent(context.Context, string, store.EventNotification) error {
	return nil
}

func (p *pendingRecorder) held() []*store.Query {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]*store.Query(nil), p.pending...)
}

// TestHeldStatementCarriesTheMarker: a held statement is sealed at the hold,
// before its outcome exists, so the marker rides the hold — for the opaque
// PREPARE and for the EXECUTE of it alike.
func TestHeldStatementCarriesTheMarker(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{"PREPARE s FROM @v", "EXECUTE s"} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			s := controlledSession()
			if sql == "EXECUTE s" {
				s.checkedPrepares = map[string]bool{"s": false}
			}

			recorder := &pendingRecorder{}
			registry := approval.NewRegistry()
			grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: []string{`(?i)^(PREPARE|EXECUTE)`}}}

			s.approvalGate = shared.NewApprovalGate(shared.ApprovalDeps{
				Enabled:      true,
				Store:        recorder,
				Registry:     registry,
				Logger:       discardLogger(),
				PollInterval: 20 * time.Millisecond,
			}, shared.ApprovalDialectMySQL, grant, uuid.New(), nil, "appdb")
			s.guard = shared.NewLimitGuard(nil, nil, nil)

			done := make(chan error, 1)

			go func() {
				_, err := s.holdIfNeeded(sql, nil)
				done <- err
			}()

			var pending *store.Query

			require.Eventually(t, func() bool {
				held := recorder.held()
				if len(held) != 1 || len(registry.Pending()) != 1 {
					return false
				}

				pending = held[0]

				return true
			}, 10*time.Second, 10*time.Millisecond)

			assert.True(t, isMarked(pending.DynamicSQL), "the pending row must carry the marker")

			registry.Resolve(approval.Decision{QueryUID: pending.UID, Status: store.ApprovalDenied, At: time.Now()})

			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the denied hold never returned")
			}
		})
	}
}

// TestPreparedPayloadIsHeld: the SQL a PREPARE carries runs at EXECUTE, so a
// comment in it must not carry it past its hold (2026-12-21 scan, M1).
func TestPreparedPayloadIsHeld(t *testing.T) {
	t.Parallel()

	s := controlledSession()
	recorder := &pendingRecorder{}
	registry := approval.NewRegistry()
	grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: []string{`(?i)\bDELETE\s+FROM\b`}}}

	s.approvalGate = shared.NewApprovalGate(shared.ApprovalDeps{
		Enabled:      true,
		Store:        recorder,
		Registry:     registry,
		Logger:       discardLogger(),
		PollInterval: 20 * time.Millisecond,
	}, shared.ApprovalDialectMySQL, grant, uuid.New(), nil, "appdb")
	s.guard = shared.NewLimitGuard(nil, nil, nil)

	type result struct {
		reached bool
		err     error
	}

	done := make(chan result, 1)

	go func() {
		reached, err := runOne(t, s, "PREPARE s FROM 'DELETE/**/FROM t'")
		done <- result{reached, err}
	}()

	var pending *store.Query

	require.Eventually(t, func() bool {
		held := recorder.held()
		if len(held) != 1 || len(registry.Pending()) != 1 {
			return false
		}

		pending = held[0]

		return true
	}, 10*time.Second, 10*time.Millisecond)

	registry.Resolve(approval.Decision{QueryUID: pending.UID, Status: store.ApprovalDenied, At: time.Now()})

	select {
	case res := <-done:
		require.ErrorIs(t, res.err, shared.ErrApprovalDenied)
		assert.False(t, res.reached, "a denied statement never reaches the upstream")
	case <-time.After(10 * time.Second):
		t.Fatal("the denied hold never returned")
	}
}
