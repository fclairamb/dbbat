package oracle

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// opaqueBlock runs a statement built at run time: SQL dbbat cannot read.
const opaqueBlock = "DECLARE v VARCHAR2(200) := 'DELETE FROM emp'; BEGIN EXECUTE IMMEDIATE v; END;"

func requireOpaqueMarker(t *testing.T, row *store.Query) {
	t.Helper()

	require.NotNil(t, row)
	require.NotNil(t, row.DynamicSQL, "%q must carry the dynamic_sql marker", row.SQLText)
	assert.Equal(t, store.DynamicSQLOpaque, *row.DynamicSQL)
}

// TestForwardedOpaqueDynamicSQLIsMarked: a full-write grant forwards
// `EXECUTE IMMEDIATE v`, and the row written when it completes says dbbat could
// not read what ran. A literal payload, which dbbat did read, is not marked.
func TestForwardedOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sql    string
		marked bool
	}{
		{opaqueBlock, true},
		{"BEGIN DBMS_SQL.PARSE(c, v_stmt, DBMS_SQL.NATIVE); END;", true},
		{"BEGIN EXECUTE IMMEDIATE 'DELETE FROM emp'; END;", false},
		{"BEGIN my_pkg.recalc; END;", false},
		{"SELECT 1 FROM DUAL", false},
	}

	for _, tc := range tests {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
			recorder := newRecordingCompletionStore()
			s.completionStore = recorder

			require.NoError(t, s.handleOALL8(buildOALL8(tc.sql, nil, 7)), "a full-write grant forwards it")

			s.trackerMu.Lock()
			s.completeQuery(nil, nil)
			s.trackerMu.Unlock()

			row := recorder.awaitCreated(t)
			assert.Equal(t, tc.sql, row.SQLText)
			assert.Nil(t, row.Error)

			if tc.marked {
				requireOpaqueMarker(t, row)
			} else {
				assert.Nil(t, row.DynamicSQL)
			}
		})
	}
}

// TestRefusedOpaqueDynamicSQLIsMarked: the marker is a fact about the
// statement, so the row block_opaque_dynamic_sql refuses carries it next to its
// error — on the cursor re-execution path too, which records the cursor's SQL.
func TestRefusedOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	// One grant per session: the session bumps its counters.
	blocking := func() *store.Grant {
		return &store.Grant{Definition: &store.GrantDefinition{
			Controls: []string{store.ControlBlockOpaqueDynamicSQL},
		}}
	}

	t.Run("OALL8", func(t *testing.T) {
		t.Parallel()

		s := newTestSession(blocking())
		recorder := newRecordingCompletionStore()
		s.completionStore = recorder

		require.ErrorIs(t, s.handleOALL8(buildOALL8(opaqueBlock, nil, 7)), shared.ErrDynamicSQLOpaque)

		row := recorder.awaitCreated(t)
		assertBlockedOracleRow(t, row, opaqueBlock, shared.ErrDynamicSQLOpaque.Error())
		requireOpaqueMarker(t, row)
	})

	t.Run("cursor re-execution", func(t *testing.T) {
		t.Parallel()

		s := newTestSession(blocking())
		recorder := newRecordingCompletionStore()
		s.completionStore = recorder
		s.tracker.cursors[9] = &trackedCursor{cursorID: 9, sql: opaqueBlock, parsedAt: time.Now()}

		require.Error(t, s.handleOALL8(buildOALL8Reexec(9)))

		row := recorder.awaitCreated(t)
		assertBlockedOracleRow(t, row, opaqueBlock, shared.ErrDynamicSQLOpaque.Error())
		requireOpaqueMarker(t, row)
	})
}

// TestHeldOpaqueDynamicSQLIsMarked: an approval hold seals the row when it
// parks, before any outcome exists, so the marker rides the hold.
func TestHeldOpaqueDynamicSQLIsMarked(t *testing.T) {
	t.Parallel()

	s, fake, registry := gatedTestSession([]string{`(?i)EXECUTE\s+IMMEDIATE`})

	done := make(chan error, 1)

	go func() { done <- s.handleJDBCExec(buildJDBCExec(opaqueBlock)) }()

	var pending *store.Query

	require.Eventually(t, func() bool {
		held := fake.held()
		if len(held) != 1 {
			return false
		}

		pending = held[0]

		return true
	}, 10*time.Second, 10*time.Millisecond)

	requireOpaqueMarker(t, pending)

	releaseHold(t, registry, pending.UID, store.ApprovalDenied, "not today")

	select {
	case err := <-done:
		require.ErrorIs(t, err, shared.ErrApprovalDenied)
	case <-time.After(10 * time.Second):
		t.Fatal("the denied statement was never refused")
	}
}
