package mongodb

import (
	"bufio"
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fclairamb/dbbat/internal/store"
)

// A saslStart after authentication is answered by dbbat and never reaches the
// upstream: forwarded, it would let a user guess upstream passwords through
// dbbat's connection, with no throttle.
func TestPostAuthSaslStartAnsweredLocally(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{"saslStart", "saslContinue"} {
		body := mustRaw(t, bson.D{
			{Key: cmd, Value: 1},
			{Key: "mechanism", Value: "PLAIN"},
			{Key: "payload", Value: bson.Binary{Data: []byte("\x00root\x00guess")}},
			{Key: "$db", Value: "admin"},
		})

		conn := postAuthSession(opMsgMessage(t, body).raw)
		s := newPumpSession(conn)
		s.database = &store.Server{Name: "app", DatabaseName: "app"}
		s.grant = &store.Grant{Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}}}

		upstream := &scriptedConn{in: bytes.NewReader(nil)}
		s.upstream = &UpstreamConn{conn: upstream, reader: bufio.NewReader(upstream)}

		require.ErrorIs(t, s.pumpClientToUpstream(), io.EOF, cmd)
		assert.Empty(t, upstream.out.Bytes(), "%s reached the upstream", cmd)

		reply, err := readMessage(bufio.NewReader(bytes.NewReader(conn.out.Bytes())))
		require.NoError(t, err, cmd)
		assert.Equal(t, int32(42), reply.responseTo)

		parsed, err := parseOpMsg(reply.body)
		require.NoError(t, err)

		doc, ok := parsed.commandBody()
		require.True(t, ok)
		code, ok := doc.Lookup("code").Int32OK()
		require.True(t, ok)
		assert.Equal(t, int32(codeUnauthorized), code)
		assert.Contains(t, doc.Lookup("errmsg").StringValue(), "re-authentication")
	}
}

// The recorded text of a credential command never carries its payload: a
// PLAIN saslStart holds the attempted password in clear.
func TestBuildSQLText_RedactsCredentialCommands(t *testing.T) {
	t.Parallel()

	body := mustRaw(t, bson.D{
		{Key: "saslStart", Value: 1},
		{Key: "mechanism", Value: "PLAIN"},
		{Key: "payload", Value: bson.Binary{Data: []byte("\x00root\x00hunter2")}},
	})

	assert.Equal(t, "saslStart (redacted)", buildSQLText("saslStart", body))
}
