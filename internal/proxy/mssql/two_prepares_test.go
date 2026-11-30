package mssql

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

const (
	twoPreparesA = "DELETE FROM employés WHERE id = @id"
	twoPreparesB = "SELECT * FROM employés"
)

// intReturnValue encodes a RETURNVALUE token carrying an int output parameter.
func intReturnValue(ordinal uint16, name string, value uint32) []byte {
	token := appendUint16([]byte{tokenReturnValue}, ordinal)
	token = writeBVarchar(token, name)
	token = append(token, 0x01)           // Status: output parameter
	token = appendUint32(token, 0)        // UserType
	token = appendUint16(token, 0)        // Flags
	token = append(token, typeIntN, 4, 4) // TYPE_INFO + value length

	return appendUint32(token, value)
}

// doneProcToken encodes the DONEPROC that ends one request's part of a
// response.
func doneProcToken(status uint16) []byte {
	token := buildDoneToken(status, 0)
	token[0] = tokenDoneProc

	return token
}

// prepareRequest is one sp_prepare of sql, as rpcByID builds it.
func prepareRequest(sql string) []byte {
	return rpcByID(spPrepare,
		intNParam("@handle", 0, 0x01),
		nvarcharMaxParam("", "@id int"),
		nvarcharMaxParam("", sql),
		intNParam("", 1, 0))
}

// joinRPC joins several RPC requests into one message with batch flags.
func joinRPC(requests ...[]byte) []byte {
	payload := append([]byte{}, requests[0]...)

	for _, next := range requests[1:] {
		payload = append(payload, batchFlagTransaction)
		payload = append(payload, next[len(testAllHeaders()):]...)
	}

	return payload
}

// twoHandlesResponse answers a two-request message the way SQL Server does:
// each request's RETURNVALUEs, then the DONEPROC ending its part.
func twoHandlesResponse(first, second uint32) []byte {
	response := intReturnValue(0, "@handle", first)
	response = append(response, doneProcToken(doneMore)...)
	response = append(response, intReturnValue(0, "@handle", second)...)

	return append(response, doneProcToken(0)...)
}

func pairingAccountant(t *testing.T) *resultAccountant {
	t.Helper()

	session := &session{
		server:   &Server{queryStorage: config.QueryStorageConfig{}, logger: testLogger()},
		logger:   testLogger(),
		prepared: make(map[int64]string),
	}

	return session.newResultAccountant()
}

func preparedSQL(t *testing.T, s *session, handle int64) (string, bool) {
	t.Helper()

	requests, err := parseRPC(rpcByID(spExecute, intNParam("@handle", int32(handle), 0)))
	require.NoError(t, err)

	return s.preparedStatement(requests[0])
}

// TestDescribeRPCRecordsEveryPrepare: each preparing request of a message gets
// its own slot, in order, instead of the last one winning.
func TestDescribeRPCRecordsEveryPrepare(t *testing.T) {
	t.Parallel()

	session := sessionWithGrant(t, grantWithControls())

	requests, err := parseRPC(joinRPC(
		prepareRequest(twoPreparesA),
		rpcByID(spExecuteSQL, nvarcharMaxParam("", "SELECT 1")),
		prepareRequest(twoPreparesB)))
	require.NoError(t, err)
	require.Len(t, requests, 3)

	st := session.describeRPC(requests)
	assert.Equal(t, []string{twoPreparesA, "", twoPreparesB}, st.prepares)

	single, err := parseRPC(rpcByID(spExecuteSQL, nvarcharMaxParam("", "SELECT 1")))
	require.NoError(t, err)
	assert.Nil(t, session.describeRPC(single).prepares, "nothing prepared, nothing to pair")
}

// TestAccountantPairsHandlesByPosition is the core of the fix: H1 belongs to
// the first prepare and H2 to the second, not H1 to the last one.
func TestAccountantPairsHandlesByPosition(t *testing.T) {
	t.Parallel()

	acc := pairingAccountant(t)
	feedInOnePacket(acc, twoHandlesResponse(41, 42))
	require.False(t, acc.desynced)

	acc.bindPrepared([]string{twoPreparesA, twoPreparesB})

	sql, ok := preparedSQL(t, acc.session, 41)
	require.True(t, ok)
	assert.Equal(t, twoPreparesA, sql)

	sql, ok = preparedSQL(t, acc.session, 42)
	require.True(t, ok)
	assert.Equal(t, twoPreparesB, sql)
}

// TestAccountantPairsPastExtraOutputs: a request part with several integer
// outputs (sp_cursorprepexec returns the handle, then the cursor and more)
// and a non-preparing request in between do not shift the pairing.
func TestAccountantPairsPastExtraOutputs(t *testing.T) {
	t.Parallel()

	response := intReturnValue(0, "@handle", 41)
	response = append(response, intReturnValue(1, "@cursor", 900)...)
	response = append(response, doneProcToken(doneMore)...)
	response = append(response, intReturnValue(1, "@out", 7)...) // an sp_executesql output
	response = append(response, doneProcToken(doneMore)...)
	response = append(response, intReturnValue(0, "@handle", 42)...)
	response = append(response, doneProcToken(0)...)

	acc := pairingAccountant(t)
	feedInOnePacket(acc, response)
	acc.bindPrepared([]string{twoPreparesA, "", twoPreparesB})

	sql, _ := preparedSQL(t, acc.session, 41)
	assert.Equal(t, twoPreparesA, sql)

	sql, _ = preparedSQL(t, acc.session, 42)
	assert.Equal(t, twoPreparesB, sql)

	_, known := preparedSQL(t, acc.session, 7)
	assert.False(t, known)
}

// TestAccountantMapsNoneWhenThePairingIsNotOneToOne: when the response cannot
// be matched to the requests, no handle is remembered, so a later sp_execute
// fails closed under a restrictive grant instead of running as the wrong text.
func TestAccountantMapsNoneWhenThePairingIsNotOneToOne(t *testing.T) {
	t.Parallel()

	cases := map[string][]byte{
		// One part only for a two-request message.
		"too few request parts": append(intReturnValue(0, "@handle", 41), doneProcToken(0)...),
		// A request part with no handle.
		"a prepare without a handle": append(append(intReturnValue(0, "@handle", 41),
			doneProcToken(doneMore)...), doneProcToken(0)...),
		// More parts than requests, as a nested procedure might produce.
		"too many request parts": append(twoHandlesResponse(41, 43), doneProcToken(0)...),
		// No DONEPROC at all.
		"no request boundaries": append(append(intReturnValue(0, "@handle", 41),
			intReturnValue(0, "@handle", 42)...), buildDoneToken(0, 0)...),
		// The same handle twice.
		"a duplicate handle": twoHandlesResponse(42, 42),
	}

	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			acc := pairingAccountant(t)
			feedInOnePacket(acc, response)
			require.False(t, acc.desynced)

			acc.bindPrepared([]string{twoPreparesA, twoPreparesB})

			assert.Empty(t, acc.session.prepared)
		})
	}
}

// TestAccountantSinglePrepareKeepsTheFirstHandle is the positive control: a
// message with one prepare binds the message's first integer RETURNVALUE, with
// or without a DONEPROC.
func TestAccountantSinglePrepareKeepsTheFirstHandle(t *testing.T) {
	t.Parallel()

	acc := pairingAccountant(t)
	feedInOnePacket(acc, append(intReturnValue(0, "@handle", 41), buildDoneToken(doneCount, 0)...))
	acc.bindPrepared([]string{twoPreparesA})

	sql, ok := preparedSQL(t, acc.session, 41)
	require.True(t, ok)
	assert.Equal(t, twoPreparesA, sql)
}

// TestTwoPreparesInOneMessageEndToEnd drives the proxy: one message prepares A
// (which an approval pattern matches) then B, the upstream hands back H1 then
// H2. Executing H1 must be held and recorded as A; executing H2 runs as B.
func TestTwoPreparesInOneMessageEndToEnd(t *testing.T) {
	t.Parallel()

	registry := approval.NewRegistry()
	registered := make(chan uuid.UUID, 2)

	fixture := newAuthFixtureWith(t, fixtureOptions{
		upstreamEncryption: encryptNotSup,
		sslMode:            "disable",
		approvalPatterns:   []string{`(?i)^DELETE`},
		approvalDepsFor: func(dataStore *store.Store) shared.ApprovalDeps {
			return shared.ApprovalDeps{
				Enabled:        true,
				Store:          dataStore,
				Registry:       registry,
				Logger:         testLogger(),
				PollInterval:   100 * time.Millisecond,
				HoldRegistered: func(uid uuid.UUID) { registered <- uid },
			}
		},
	})

	fixture.fake.mu.Lock()
	fixture.fake.respond = func(index int, _ fakeRequest) []byte {
		if index == 0 {
			return twoHandlesResponse(41, 42)
		}

		return buildDoneToken(doneCount, 1)
	}
	fixture.fake.mu.Unlock()

	client, outcome := fixture.login(t, fixtureUser, fixturePassword, fixtureDBEntry)
	require.True(t, outcome.Acked)

	answered := func() <-chan bool {
		done := make(chan bool, 1)

		go func() {
			_, _, err := client.pkt.ReadMessage()
			done <- err == nil
		}()

		return done
	}

	waitAnswered := func(done <-chan bool, what string) {
		select {
		case ok := <-done:
			require.True(t, ok, "%s was never answered", what)
		case <-time.After(15 * time.Second):
			t.Fatalf("%s never reached the client", what)
		}
	}

	approver := fixture.user.UID

	// The prepare message contains A, so it is held once.
	require.NoError(t, client.pkt.WriteMessage(packetTypeRPC,
		joinRPC(prepareRequest(twoPreparesA), prepareRequest(twoPreparesB))))

	done := answered()
	releaseHold(t, fixture, registry, approver, registered)
	waitAnswered(done, "the prepare")

	// Executing H1 runs A: it must be held again, and recorded as A.
	require.NoError(t, client.pkt.WriteMessage(packetTypeRPC,
		rpcByID(spExecute, intNParam("@handle", 41, 0), intNParam("@id", 2, 0))))

	done = answered()
	held := releaseHold(t, fixture, registry, approver, registered)
	assert.Equal(t, twoPreparesA, held.SQLText, "H1 must resolve to the first prepared statement")
	waitAnswered(done, "sp_execute H1")

	// Executing H2 runs B: no hold, logged as B.
	require.NoError(t, client.conn.SetDeadline(time.Now().Add(15*time.Second)))
	require.NoError(t, client.pkt.WriteMessage(packetTypeRPC,
		rpcByID(spExecute, intNParam("@handle", 42, 0))))

	_, _, err := client.pkt.ReadMessage()
	require.NoError(t, err, "sp_execute H2 was held or refused")

	require.Eventually(t, func() bool {
		queries, err := fixture.store.ListQueries(context.Background(), store.QueryFilter{Limit: 10})
		if err != nil {
			return false
		}

		for _, query := range queries {
			if query.SQLText == twoPreparesB {
				return true
			}
		}

		return false
	}, 15*time.Second, 50*time.Millisecond, "sp_execute H2 must be logged as the second prepared statement")
}
