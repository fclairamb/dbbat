package postgresql

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/store"
)

// The server binds a portal to its statement at Bind: re-Parsing or closing the
// statement afterwards does not change what an Execute of the portal runs
// (measured against PostgreSQL 18). These tests drive the handlers in the order
// a client sends the messages and check that the hold and the recorded text
// follow the bound statement, not what the name means at Execute.

const deleteSQL = "DELETE FROM users WHERE id = $1"

// waitPendingN waits for the n-th approval row and returns it.
func (f *fakeHoldStore) waitPendingN(t *testing.T, n int) *store.Query {
	t.Helper()

	var q *store.Query

	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()

		if len(f.pending) < n {
			return false
		}

		q = f.pending[n-1]

		return true
	}, 3*time.Second, 5*time.Millisecond, "the statement was never held (want %d hold(s))", n)

	return q
}

// executeApproved runs an Execute that must be held, approves the hold, and
// returns the held row.
func executeApproved(t *testing.T, sess *Session, st *fakeHoldStore, reg *approval.Registry, portal string, nth int) *store.Query {
	t.Helper()

	errc := make(chan error, 1)

	go func() { errc <- sess.handleExecute(&pgproto3.Execute{Portal: portal}) }()

	pending := st.waitPendingN(t, nth)
	reg.Resolve(approval.Decision{QueryUID: pending.UID, Status: store.ApprovalApproved, ByName: "bob"})
	require.NoError(t, <-errc)

	return pending
}

func TestExecute_ReParseAfterBindRunsBoundStatement(t *testing.T) {
	t.Parallel()

	sess, _, st, reg := heldSession(t, []string{`(?i)^DELETE\s+FROM`})

	require.NoError(t, sess.handleParse(&pgproto3.Parse{Name: "", Query: deleteSQL}))
	sess.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: ""})
	require.NoError(t, sess.handleParse(&pgproto3.Parse{Name: "", Query: "SELECT 1"}))

	pending := executeApproved(t, sess, st, reg, "p1", 1)
	assert.Equal(t, deleteSQL, pending.SQLText, "the hold must be on the bound statement")

	require.Len(t, sess.extendedState.pendingQueries, 1)
	assert.Equal(t, deleteSQL, sess.extendedState.pendingQueries[0].sql)
	assert.Equal(t, pending.UID, sess.extendedState.pendingQueries[0].approvalUID)
}

func TestExecute_CloseAfterBindRunsBoundStatement(t *testing.T) {
	t.Parallel()

	sess, _, st, reg := heldSession(t, []string{`(?i)^DELETE\s+FROM`})

	require.NoError(t, sess.handleParse(&pgproto3.Parse{Name: "s1", Query: deleteSQL}))
	sess.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "s1"})
	sess.handleClose(&pgproto3.Close{ObjectType: 'S', Name: "s1"})

	pending := executeApproved(t, sess, st, reg, "p1", 1)
	assert.Equal(t, deleteSQL, pending.SQLText)

	require.Len(t, sess.extendedState.pendingQueries, 1)
	assert.Equal(t, deleteSQL, sess.extendedState.pendingQueries[0].sql)
}

// Positive control: the same statement and portal re-bound and re-executed
// hold and record each time.
func TestExecute_RebindSamePortalStillHolds(t *testing.T) {
	t.Parallel()

	sess, _, st, reg := heldSession(t, []string{`(?i)^DELETE\s+FROM`})

	require.NoError(t, sess.handleParse(&pgproto3.Parse{Name: "s1", Query: deleteSQL}))

	for i := 1; i <= 2; i++ {
		sess.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "s1", Parameters: [][]byte{[]byte("42")}})

		pending := executeApproved(t, sess, st, reg, "p1", i)
		assert.Equal(t, deleteSQL, pending.SQLText)
	}

	require.Len(t, sess.extendedState.pendingQueries, 2)

	for _, q := range sess.extendedState.pendingQueries {
		assert.Equal(t, deleteSQL, q.sql)
		require.NotNil(t, q.parameters)
		assert.Equal(t, []string{"42"}, q.parameters.Values)
	}
}

// Positive control: an ordinary Parse/Bind/Execute of a statement the pattern
// does not match records its text and is not held.
func TestExecute_OrdinaryUnmatchedStatement(t *testing.T) {
	t.Parallel()

	sess, _, st, _ := heldSession(t, []string{`(?i)^DELETE\s+FROM`})

	require.NoError(t, sess.handleParse(&pgproto3.Parse{Name: "", Query: "SELECT 1"}))
	sess.handleBind(&pgproto3.Bind{DestinationPortal: "", PreparedStatement: ""})
	require.NoError(t, sess.handleExecute(&pgproto3.Execute{Portal: ""}))

	require.Len(t, sess.extendedState.pendingQueries, 1)
	assert.Equal(t, "SELECT 1", sess.extendedState.pendingQueries[0].sql)

	st.mu.Lock()
	defer st.mu.Unlock()

	assert.Empty(t, st.pending, "an unmatched statement must not be held")
}

// A portal bound from a statement dbbat never saw cannot be checked: under a
// grant with approval patterns it is refused, not forwarded.
func TestExecute_UnknownStatementRefusedUnderApprovalPatterns(t *testing.T) {
	t.Parallel()

	sess, _, st, _ := heldSession(t, []string{`(?i)^DELETE\s+FROM`})

	sess.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "ghost"})
	require.ErrorIs(t, sess.handleExecute(&pgproto3.Execute{Portal: "p1"}), ErrUnknownPreparedStatement)

	assert.Empty(t, sess.extendedState.pendingQueries)

	st.mu.Lock()
	defer st.mu.Unlock()

	assert.Empty(t, st.pending)
}

func TestExecute_UnknownStatementRefusedUnderStatementControls(t *testing.T) {
	t.Parallel()

	for _, control := range []string{store.ControlReadOnly, store.ControlBlockDDL, store.ControlBlockCopy} {
		s := newTestSessionWithControls([]string{control})

		s.handleBind(&pgproto3.Bind{DestinationPortal: "", PreparedStatement: "ghost"})
		require.ErrorIs(t, s.handleExecute(&pgproto3.Execute{Portal: ""}), ErrUnknownPreparedStatement, control)
		assert.Empty(t, s.extendedState.pendingQueries, control)
	}
}

// Under a grant that reads no statement text, the Execute is still forwarded,
// but recorded as an unknown statement rather than as "".
func TestExecute_UnknownStatementForwardedWithoutControls(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	s.handleBind(&pgproto3.Bind{DestinationPortal: "", PreparedStatement: "ghost"})
	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: ""}))

	require.Len(t, s.extendedState.pendingQueries, 1)
	assert.Equal(t, `-- unknown prepared statement "ghost"`, s.extendedState.pendingQueries[0].sql)
}

// The read_only tx-end tracking reads the bound statement too: a COMMIT bound
// before its name was re-Parsed to a SELECT still ends the transaction.
func TestExecute_TxEndTrackingUsesBoundStatement(t *testing.T) {
	t.Parallel()

	s := newTestSession("read")

	require.NoError(t, s.handleParse(&pgproto3.Parse{Name: "", Query: "COMMIT"}))
	s.handleBind(&pgproto3.Bind{DestinationPortal: "pc", PreparedStatement: ""})
	require.NoError(t, s.handleParse(&pgproto3.Parse{Name: "", Query: "SELECT 1"}))
	s.handleBind(&pgproto3.Bind{DestinationPortal: "ps", PreparedStatement: ""})

	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "pc"}))
	require.ErrorIs(t, s.handleExecute(&pgproto3.Execute{Portal: "ps"}), ErrReadOnlyTxEndInBatch)
}

// The statement's column description seeds the Execute only while the name
// still means the statement the portal was bound to.
func TestExecute_StmtColumnsOnlyForBoundStatement(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")
	cols := &columnMeta{names: []string{"id"}, oids: []uint32{23}}

	require.NoError(t, s.handleParse(&pgproto3.Parse{Name: "s1", Query: "SELECT id FROM t"}))
	s.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "s1"})
	s.extendedState.stmtColumns = map[string]*columnMeta{"s1": cols}

	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "p1"}))
	require.Len(t, s.extendedState.pendingQueries, 1)
	assert.Equal(t, []string{"id"}, s.extendedState.pendingQueries[0].columnNames)

	// Redefined since the Bind, then described: that description is the new
	// statement's, not the portal's.
	require.NoError(t, s.handleParse(&pgproto3.Parse{Name: "s1", Query: "SELECT name, age FROM t"}))
	s.extendedState.stmtColumns["s1"] = &columnMeta{names: []string{"name", "age"}, oids: []uint32{25, 23}}

	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "p1"}))
	require.Len(t, s.extendedState.pendingQueries, 2)
	assert.Equal(t, "SELECT id FROM t", s.extendedState.pendingQueries[1].sql)
	assert.Nil(t, s.extendedState.pendingQueries[1].columnNames)
}
