package oracle

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// On Oracle the per-statement time limit has no server-side half: the watchdog
// tripping on statementClock is the whole enforcement. These tests pin that an
// allowed statement on the unnameable-frame path arms that clock like every
// named path does.

func newClockTestSession(t *testing.T) *session {
	t.Helper()

	s := newTestSession(&store.Grant{
		Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}},
	})
	s.statementLimit = time.Second

	client, _ := recordingPipe(t)
	s.clientConn = client

	return s
}

func TestUnnameableAllowedStatementArmsTheStatementClock(t *testing.T) {
	t.Parallel()

	s := newClockTestSession(t)

	before := time.Now()

	require.False(t, s.gateUnnameableFrame(extractTTCPayload(unnameableFrameCarrying(t, "SELECT id FROM emp"))),
		"the read is allowed and must travel")

	require.True(t, s.statementClock.Running(), "an allowed unnameable statement must be timed")
	assert.False(t, s.statementClock.Since().Before(before))
	require.NotNil(t, s.tracker.pendingQuery)
	assert.Equal(t, s.tracker.pendingQuery.startTime.UnixNano(), s.statementClock.Since().UnixNano())
}

func TestUnnameableStatementRearmsTheClockAfterFlushingThePreviousOne(t *testing.T) {
	t.Parallel()

	s := newClockTestSession(t)

	require.NoError(t, s.handleOALL8(buildOALL8("SELECT 1 FROM DUAL", nil, 1)))
	require.True(t, s.statementClock.Running())

	first := s.statementClock.Since()

	// Make sure the new statement's start is distinguishable from the first.
	time.Sleep(2 * time.Millisecond)

	require.False(t, s.gateUnnameableFrame(extractTTCPayload(unnameableFrameCarrying(t, "SELECT id FROM emp"))))

	require.True(t, s.statementClock.Running(),
		"the flush of the previous statement must not leave the clock stopped")
	assert.True(t, s.statementClock.Since().After(first),
		"the clock must be re-armed at the new statement's start")
	assert.Equal(t, "SELECT id FROM emp", s.tracker.pendingQuery.cursor.sql)
}

func TestUnnameableRefusedStatementLeavesTheClockStopped(t *testing.T) {
	t.Parallel()

	s := newClockTestSession(t)

	assert.True(t, s.gateUnnameableFrame(extractTTCPayload(unnameableFrameCarrying(t, "INSERT INTO secrets VALUES (1)"))),
		"a write under read_only ends the session")
	assert.False(t, s.statementClock.Running(), "a refused statement is never timed")
}

func TestNamedPathsArmTheStatementClock(t *testing.T) {
	t.Parallel()

	for name, run := range map[string]func(s *session) error{
		"oall8":     func(s *session) error { return s.handleOALL8(buildOALL8("SELECT 1 FROM DUAL", nil, 1)) },
		"jdbc":      func(s *session) error { return s.handleJDBCExec(buildJDBCExec("SELECT 1 FROM DUAL")) },
		"piggyback": func(s *session) error { return s.handlePiggybackExec(piggybackExecSelect1()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newClockTestSession(t)

			require.NoError(t, run(s))
			assert.True(t, s.statementClock.Running())
		})
	}
}
