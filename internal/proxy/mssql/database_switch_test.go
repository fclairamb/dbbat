package mssql

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// The database-switch refusal is grant-independent, so every test here runs
// under switchSession's full-write grant: that is the grant under which the two
// spellings below used to forward a `USE otherdb` dbbat never read.

// describeAndValidate runs one RPC message through the same two steps
// interceptRPC does, and returns what the session would answer it with.
func describeAndValidate(t *testing.T, s *session, payload []byte) (statement, error) {
	t.Helper()

	requests, err := parseRPC(payload)
	require.NoError(t, err)

	st := s.describeRPC(requests)
	if st.refusal != nil {
		return st, st.refusal
	}

	return st, s.validate(st)
}

// TestByNameSPExecuteSQLIsReadForAUse is the regression test for the first
// spelling: sp_executesql named in full rather than by procedure id landed on
// the stored-procedure path, which refuses nothing under full write.
func TestByNameSPExecuteSQLIsReadForAUse(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"sp_executesql",
		"SP_EXECUTESQL",
		"sys.sp_executesql",
		"[sys].[sp_executesql]",
		`"sys"."Sp_ExecuteSql"`,
		"master.sys.sp_executesql",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := describeAndValidate(t, switchSession(t),
				rpcByName(name, nvarcharMaxParam("", "USE otherdb")))
			require.ErrorIs(t, err, ErrDatabaseSwitchBlocked)
		})
	}

	t.Run("statement passed as @stmt", func(t *testing.T) {
		t.Parallel()

		_, err := describeAndValidate(t, switchSession(t),
			rpcByName("sp_executesql", nvarcharMaxParam("@stmt", "SELECT 1; USE otherdb")))
		require.ErrorIs(t, err, ErrDatabaseSwitchBlocked)
	})
}

// TestByNameSPExecuteSQLIsLoggedAsItsStatement is the positive control: once
// resolved, the by-name form runs, and is logged as the statement it carries
// rather than as an EXEC of a procedure.
func TestByNameSPExecuteSQLIsLoggedAsItsStatement(t *testing.T) {
	t.Parallel()

	st, err := describeAndValidate(t, switchSession(t),
		rpcByName("sys.sp_executesql", nvarcharMaxParam("", "SELECT 1")))
	require.NoError(t, err)
	assert.Equal(t, "SELECT 1", st.text)
	assert.Equal(t, []string{"SELECT 1"}, st.enforce)
}

// TestByNameSPExecuteSQLIsEnforcedUnderReadOnly: the resolution is not only a
// database-switch fix — the by-name form now meets every control on its
// statement, not a blanket opaque-procedure refusal.
func TestByNameSPExecuteSQLIsEnforcedUnderReadOnly(t *testing.T) {
	t.Parallel()

	s := switchSession(t)
	s.grant = grantWithControls(store.ControlReadOnly)

	_, err := describeAndValidate(t, s, rpcByName("sp_executesql", nvarcharMaxParam("", "DELETE FROM t")))
	require.ErrorIs(t, err, shared.ErrReadOnlyViolation)

	_, err = describeAndValidate(t, s, rpcByName("sp_executesql", nvarcharMaxParam("", "SELECT 1")))
	require.NoError(t, err)
}

// TestByNameUseOfOwnDatabaseIsAllowed: a driver re-stating its own database
// keeps working through the by-name form too, in any casing.
func TestByNameUseOfOwnDatabaseIsAllowed(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{"USE AppDb", "use appdb", "USE [APPDB]", "USE [prod-entry]"} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			_, err := describeAndValidate(t, switchSession(t), rpcByName("sp_executesql", nvarcharMaxParam("", sql)))
			require.NoError(t, err)
		})
	}
}

// TestOrdinaryProcedureByNameStillRunsUnderFullWrite: the resolution is for the
// well-known system procedures only. Anything else called by name is still an
// opaque procedure, and a full-write grant still runs it.
func TestOrdinaryProcedureByNameStillRunsUnderFullWrite(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"dbo.Recalculer", "dbo.sp_executesql_wrapper", "sp_executesqlx"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st, err := describeAndValidate(t, switchSession(t), rpcByName(name, intNParam("@year", 2026, 0)))
			require.NoError(t, err)
			assert.Empty(t, st.enforce)
			assert.Contains(t, st.text, "EXEC "+name)
		})
	}
}

// TestUnreadableSQLCarryingRPCIsRefusedUnderEveryGrant: an sp_executesql whose
// statement dbbat cannot read is a statement it cannot check for a database
// switch, so a full-write grant refuses it too.
func TestUnreadableSQLCarryingRPCIsRefusedUnderEveryGrant(t *testing.T) {
	t.Parallel()

	payloads := map[string][]byte{
		"by name, no statement":        rpcByName("sp_executesql"),
		"by name, integer statement":   rpcByName("sp_executesql", intNParam("", 1, 0)),
		"by id, integer statement":     rpcByID(spExecuteSQL, intNParam("", 1, 0)),
		"by name, sp_prepexec no stmt": rpcByName("sys.sp_prepexec", intNParam("@handle", 0, 0x01)),
	}

	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := describeAndValidate(t, switchSession(t), payload)
			require.ErrorIs(t, err, ErrUncheckableSQLProcedure)

			restricted := switchSession(t)
			restricted.grant = grantWithControls(store.ControlReadOnly)

			_, err = describeAndValidate(t, restricted, payload)
			require.ErrorIs(t, err, ErrOpaqueProcedureBlocked)
		})
	}
}

// TestByNameExecuteResolvesItsHandle: sp_execute by name is the same procedure
// as its id, so it runs the statement prepared on the session and is enforced
// on it.
func TestByNameExecuteResolvesItsHandle(t *testing.T) {
	t.Parallel()

	s := switchSession(t)
	s.rememberPrepared(7, "USE otherdb")

	_, err := describeAndValidate(t, s, rpcByName("sp_execute", intNParam("@handle", 7, 0)))
	require.ErrorIs(t, err, ErrDatabaseSwitchBlocked)
}

// TestDelimitedSPExecuteSQLIsRefusedUnderFullWrite is the regression test for
// the second spelling: the procedure behind a delimiter, which the dynamic-SQL
// scan reports as opaque, and opaque was refused under read_only/block_ddl only.
func TestDelimitedSPExecuteSQLIsRefusedUnderFullWrite(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"EXEC [sp_executesql] N'USE otherdb'",
		"EXEC [sys].[sp_executesql] N'USE otherdb'",
		`EXEC "sp_executesql" N'USE otherdb'`,
		"EXECUTE [sp_executesql] @stmt = N'USE otherdb'",
		"SELECT 1; EXEC [sp_executesql] N'SELECT 2'",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			err := switchSession(t).validate(statement{text: sql, enforce: []string{sql}})
			require.ErrorIs(t, err, ErrUncheckableSQLProcedure)
		})
	}

	t.Run("read_only keeps its own answer", func(t *testing.T) {
		t.Parallel()

		s := switchSession(t)
		s.grant = grantWithControls(store.ControlReadOnly)

		sql := "EXEC [sp_executesql] N'USE otherdb'"
		require.ErrorIs(t, s.validate(statement{text: sql, enforce: []string{sql}}), shared.ErrDynamicSQLOpaque)
	})
}

// TestPlainSPExecuteSQLBatchStillRuns is the boundary of the refusal above:
// written plainly, the statement is read and checked, and a harmless one runs.
func TestPlainSPExecuteSQLBatchStillRuns(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"EXEC sp_executesql N'SELECT 1'",
		"EXEC sys.sp_executesql N'USE AppDb'",
		"EXEC [dbo].[Recalculer] 2026",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			require.NoError(t, switchSession(t).validate(statement{text: sql, enforce: []string{sql}}))
		})
	}
}

// TestVariableSPExecuteSQLRunsUnderFullWriteAndTheBackstopCatchesTheSwitch pins
// the scope decision: a variable-carried statement (`EXEC sp_executesql @sql`)
// is not read, so it is forwarded under full write; a USE it hides is caught by
// the ENVCHANGE that the upstream then reports.
func TestVariableSPExecuteSQLRunsUnderFullWriteAndTheBackstopCatchesTheSwitch(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"EXEC sp_executesql @sql",
		"EXEC sp_executesql @stmt = @sql",
	} {
		require.NoError(t, switchSession(t).validate(statement{text: sql, enforce: []string{sql}}), sql)
	}

	s, peer := envChangeSession(t)

	reply := databaseEnvChange("otherdb", "AppDb")
	reply = append(reply, buildDoneToken(0, 0)...)
	s.accountServerPacket(context.Background(), packetTypeReply, reply, true)

	assert.Equal(t, store.TerminationDatabaseSwitched, s.recordedTermination().Reason)

	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	_, err := peer.Read(make([]byte, 1))
	require.Error(t, err)
}

// databaseEnvChange encodes a database ENVCHANGE token.
func databaseEnvChange(newDB, oldDB string) []byte {
	body := writeBVarchar(nil, newDB)
	body = writeBVarchar(body, oldDB)

	return buildEnvChangeToken(envChangeDatabase, body)
}

// envChangeSession is switchSession with the two sockets an ENVCHANGE
// termination closes, so the test can tell it happened.
func envChangeSession(t *testing.T) (*session, net.Conn) {
	t.Helper()

	s := switchSession(t)

	clientSide, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })

	s.conn = clientSide
	s.upstream = &UpstreamConn{LoginDatabase: "AppDb_login"}

	return s, peer
}

// TestUpstreamDatabaseChangeEndsTheSession is the backstop: whatever spelling
// moved the upstream session, the ENVCHANGE that reports it ends the session.
func TestUpstreamDatabaseChangeEndsTheSession(t *testing.T) {
	t.Parallel()

	s, peer := envChangeSession(t)

	reply := databaseEnvChange("otherdb", "AppDb")
	reply = append(reply, buildDoneToken(0, 0)...)

	s.accountServerPacket(context.Background(), packetTypeReply, reply, true)

	termination := s.recordedTermination()
	assert.Equal(t, store.TerminationDatabaseSwitched, termination.Reason)
	assert.Equal(t, "switched to otherdb", termination.Detail)

	// The client socket is closed: its peer reads EOF.
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	_, err := peer.Read(make([]byte, 1))
	require.Error(t, err)
}

// TestUpstreamDatabaseChangeAcrossPacketsEndsTheSession: the token straddles a
// packet boundary, which the incremental walk must still catch.
func TestUpstreamDatabaseChangeAcrossPacketsEndsTheSession(t *testing.T) {
	t.Parallel()

	s, _ := envChangeSession(t)

	reply := databaseEnvChange("otherdb", "AppDb")
	reply = append(reply, buildDoneToken(0, 0)...)

	s.accountServerPacket(context.Background(), packetTypeReply, reply[:4], false)
	require.False(t, s.recordedTermination().Set())

	s.accountServerPacket(context.Background(), packetTypeReply, reply[4:], true)
	assert.Equal(t, store.TerminationDatabaseSwitched, s.recordedTermination().Reason)
}

// TestUpstreamDatabaseChangeToOwnDatabaseIsKept: the session's own database,
// under either name and any casing, and the database the login landed on (where
// sp_reset_connection takes a pooled session back) are not switches.
func TestUpstreamDatabaseChangeToOwnDatabaseIsKept(t *testing.T) {
	t.Parallel()

	for _, db := range []string{"AppDb", "appdb", "prod-entry", "appdb_LOGIN"} {
		t.Run(db, func(t *testing.T) {
			t.Parallel()

			s, _ := envChangeSession(t)

			reply := databaseEnvChange(db, "x")
			reply = append(reply, buildEnvChangeToken(0x07, []byte{0x00, 0x00})...) // collation, not a database
			reply = append(reply, buildDoneToken(0, 0)...)

			s.accountServerPacket(context.Background(), packetTypeReply, reply, true)
			assert.False(t, s.recordedTermination().Set())
		})
	}
}

// TestScanLoginResponseRecordsTheLoginDatabase: the database the login landed
// on is what isOwnDatabase accepts besides the server row's names.
func TestScanLoginResponseRecordsTheLoginDatabase(t *testing.T) {
	t.Parallel()

	stream := databaseEnvChange("AdventureWorks", "master")
	stream = append(stream, buildLoginAckToken("Microsoft SQL Server")...)
	stream = append(stream, buildDoneToken(0, 0)...)

	outcome := scanLoginResponse(stream)
	require.True(t, outcome.Acked)
	assert.Equal(t, "AdventureWorks", outcome.Database)
}

// TestSessionEndsOnAnUpstreamDatabaseChange runs the backstop through a whole
// session: a full-write login, a statement the fake upstream answers with a
// database ENVCHANGE, and the connection row closed as database_switched.
func TestSessionEndsOnAnUpstreamDatabaseChange(t *testing.T) {
	t.Parallel()

	fixture := newAuthFixture(t, encryptNotSup, "disable")

	reply := databaseEnvChange("otherdb", fixtureRealDatabase)
	reply = append(reply, buildDoneToken(0, 0)...)

	fixture.fake.mu.Lock()
	fixture.fake.batchResponse = reply
	fixture.fake.mu.Unlock()

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	require.NoError(t, client.pkt.WriteMessage(packetTypeSQLBatch, sqlBatchPayload("EXEC dbo.MovesSomewhere")))

	// The reply carrying the switch is never forwarded: the session ends first.
	_ = client.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _, err := client.pkt.ReadMessage()
	require.Error(t, err)

	require.Eventually(t, func() bool {
		connections, err := fixture.store.ListConnections(context.Background(), store.ConnectionFilter{Limit: 10})
		if err != nil || len(connections) != 1 || connections[0].TerminationReason == nil {
			return false
		}

		return *connections[0].TerminationReason == store.TerminationDatabaseSwitched
	}, 15*time.Second, 50*time.Millisecond)
}
