package mongodb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fclairamb/dbbat/internal/approval"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

var errNoApprovalStore = errors.New("approval store down")

// recordingApprovalStore captures every hold the gate tries to persist, then
// refuses it, so the hold ends at once (ErrApprovalUnavailable) instead of
// waiting on a human.
type recordingApprovalStore struct {
	mu      sync.Mutex
	created []*store.Query
}

func (r *recordingApprovalStore) CreatePendingQuery(_ context.Context, q *store.Query, _ string) (*store.Query, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.created = append(r.created, q)

	return nil, errNoApprovalStore
}

func (*recordingApprovalStore) ResolveQueryApproval(context.Context, uuid.UUID, string, *uuid.UUID, string) error {
	return nil
}

func (*recordingApprovalStore) NotifyEvent(context.Context, string, store.EventNotification) error {
	return nil
}

func (r *recordingApprovalStore) holds() []*store.Query {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]*store.Query(nil), r.created...)
}

// gatedSession is a post-auth session whose grant carries patterns, with an
// upstream that swallows whatever is forwarded.
func gatedSession(t *testing.T, patterns []string) (*Session, *recordingApprovalStore, *scriptedConn) {
	t.Helper()

	st := &recordingApprovalStore{}
	grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: patterns}}

	proxySide, upstreamSide := net.Pipe()
	t.Cleanup(func() {
		_ = proxySide.Close()
		_ = upstreamSide.Close()
	})

	go func() { _, _ = io.Copy(io.Discard, upstreamSide) }()

	client := &scriptedConn{in: bytes.NewReader(nil)}
	s := &Session{
		clientConn: client,
		reader:     bufio.NewReader(client),
		logger:     slog.New(slog.DiscardHandler),
		ctx:        context.Background(),
		pending:    make(map[int32]*pendingQuery),
		grant:      grant,
		database:   &store.Server{DatabaseName: "app"},
		upstream:   &UpstreamConn{conn: proxySide},
	}
	s.approvalGate = shared.NewApprovalGate(shared.ApprovalDeps{
		Enabled:  true,
		Store:    st,
		Registry: approval.NewRegistry(),
	}, shared.ApprovalDialectMongoDB, grant, uuid.New(), nil, "app")

	return s, st, client
}

// sequence is one kind-1 section of an OP_MSG.
type sequence struct {
	identifier string
	docs       []bson.D
}

// opMsgFrame builds a full OP_MSG message: a kind-0 body, then each kind-1
// document sequence.
func opMsgFrame(t *testing.T, requestID int32, body bson.D, seqs ...sequence) *message {
	t.Helper()

	payload := buildOpMsgBody(t, mongoRaw(t, body))

	for _, seq := range seqs {
		inner := make([]byte, 0, len(seq.identifier)+1)

		inner = append(inner, seq.identifier...)
		inner = append(inner, 0)

		for _, d := range seq.docs {
			inner = append(inner, mongoRaw(t, d)...)
		}

		payload = append(payload, 1)
		payload = binary.LittleEndian.AppendUint32(payload, uint32(4+len(inner)))
		payload = append(payload, inner...)
	}

	raw := make([]byte, 16, 16+len(payload))
	binary.LittleEndian.PutUint32(raw[0:4], uint32(16+len(payload)))
	binary.LittleEndian.PutUint32(raw[4:8], uint32(requestID))
	binary.LittleEndian.PutUint32(raw[12:16], uint32(opCodeMsg))

	return &message{
		length:    int32(16 + len(payload)),
		requestID: requestID,
		opCode:    opCodeMsg,
		body:      payload,
		raw:       append(raw, payload...),
	}
}

// assertRefusedByHold checks the client got an Unauthorized error reply.
func assertRefusedByHold(t *testing.T, client *scriptedConn, requestID int32) {
	t.Helper()

	reply, err := readMessage(bufio.NewReader(bytes.NewReader(client.out.Bytes())))
	require.NoError(t, err)
	assert.Equal(t, requestID, reply.responseTo)

	parsed, err := parseOpMsg(reply.body)
	require.NoError(t, err)

	doc, ok := parsed.commandBody()
	require.True(t, ok)

	code, ok := doc.Lookup("code").Int32OK()
	require.True(t, ok)
	assert.Equal(t, int32(codeUnauthorized), code)
}

func assertStorableText(t *testing.T, text string) {
	t.Helper()

	assert.True(t, utf8.ValidString(text), "recorded text must be valid UTF-8")
	assert.LessOrEqual(t, len(text), maxSQLTextLen)
}

// A pattern on a collection name must hold a command that names it after more
// than 8 KB of padding. The gate used to match the 8 KB rendering kept for the
// queries row, which ends before the collection name.
func TestApprovalHoldMatchesPastEightKB(t *testing.T) {
	t.Parallel()

	s, st, client := gatedSession(t, []string{`"payroll"`})

	// Multi-byte padding so the stored cut has to land on a rune boundary.
	pad := strings.Repeat("é", maxSQLTextLen)
	m := opMsgFrame(t, 11, bson.D{
		{Key: "find", Value: "orders"},
		{Key: "comment", Value: pad},
		{Key: "filter", Value: bson.D{{Key: "dept", Value: "payroll"}}},
		{Key: "$db", Value: "app"},
	})

	require.NoError(t, s.handleClientOpMsg(m))

	holds := st.holds()
	require.Len(t, holds, 1, "the command must be held")
	assertStorableText(t, holds[0].SQLText)
	assert.NotContains(t, holds[0].SQLText, "payroll", "the hold records the truncated text")
	assert.True(t, holds[0].SQLTextTruncated, "the hold row must say its text is cut")
	assertRefusedByHold(t, client, 11)
	assert.Empty(t, s.pending, "a held-and-refused command is never forwarded")
}

// An insert whose matching value is only in the kind-1 documents sequence is
// held: the sequences are part of the matched text.
func TestApprovalHoldMatchesDocumentSequence(t *testing.T) {
	t.Parallel()

	s, st, client := gatedSession(t, []string{`secret_vault`})

	m := opMsgFrame(t, 12, bson.D{
		{Key: "insert", Value: "orders"},
		{Key: "$db", Value: "app"},
	}, sequence{identifier: "documents", docs: []bson.D{
		{{Key: "name", Value: "plain"}},
		{{Key: "name", Value: "secret_vault"}},
	}})

	require.NoError(t, s.handleClientOpMsg(m))

	holds := st.holds()
	require.Len(t, holds, 1, "the command must be held")
	assert.Equal(t,
		`insert {"insert":"orders","$db":"app","documents":[{"name":"plain"},{"name":"secret_vault"}]}`,
		holds[0].SQLText)
	assertRefusedByHold(t, client, 12)
}

// Positive control: a short matching command is held.
func TestApprovalHoldShortMatch(t *testing.T) {
	t.Parallel()

	s, st, client := gatedSession(t, []string{`"payroll"`})

	m := opMsgFrame(t, 13, bson.D{{Key: "find", Value: "payroll"}, {Key: "$db", Value: "app"}})

	require.NoError(t, s.handleClientOpMsg(m))
	require.Len(t, st.holds(), 1)
	assert.Equal(t, `find {"find":"payroll","$db":"app"}`, st.holds()[0].SQLText)
	assert.False(t, st.holds()[0].SQLTextTruncated, "a short statement is not flagged")
	assertRefusedByHold(t, client, 13)
}

// Negative control: a long command that matches nothing is forwarded, and its
// queries row text stays within 8 KB of valid UTF-8.
func TestApprovalHoldLongNonMatchForwarded(t *testing.T) {
	t.Parallel()

	s, st, client := gatedSession(t, []string{`"payroll"`})

	m := opMsgFrame(t, 14, bson.D{
		{Key: "find", Value: "orders"},
		{Key: "comment", Value: strings.Repeat("é", maxSQLTextLen)},
		{Key: "$db", Value: "app"},
	})

	require.NoError(t, s.handleClientOpMsg(m))
	assert.Empty(t, st.holds(), "nothing matched, nothing held")
	assert.Empty(t, client.out.Bytes(), "no error reply")

	pq := s.takePending(14)
	require.NotNil(t, pq, "the command was forwarded and registered")
	assertStorableText(t, pq.sqlText)
	assert.True(t, strings.HasPrefix(pq.sqlText, `find {"find":"orders"`))
}

// A credential command is never matched on its payload: post-auth it is
// refused before the gate, and recorded by name only.
func TestApprovalHoldCredentialCommandRedacted(t *testing.T) {
	t.Parallel()

	s, st, client := gatedSession(t, []string{`hunter2`})

	m := opMsgFrame(t, 15, bson.D{
		{Key: "saslStart", Value: int32(1)},
		{Key: "mechanism", Value: "PLAIN"},
		{Key: "payload", Value: "hunter2"},
		{Key: "$db", Value: "app"},
	}, sequence{identifier: "documents", docs: []bson.D{{{Key: "p", Value: "hunter2"}}}})

	require.NoError(t, s.handleClientOpMsg(m))
	assert.Empty(t, st.holds(), "the payload is never matched")
	assert.NotEmpty(t, client.out.Bytes(), "the command is refused")

	parsed, err := parseOpMsg(m.body)
	require.NoError(t, err)

	body, _ := parsed.commandBody()
	assert.Equal(t, "saslStart (redacted)", renderCommand("saslStart", body, parsed.documentSequences()))
	assert.Equal(t, "saslStart (redacted)", buildSQLText("saslStart", body, parsed.documentSequences()...))
}

// Without an active gate the full rendering is never built.
func TestCommandTextsInactiveGate(t *testing.T) {
	t.Parallel()

	s := &Session{}
	body := mongoRaw(t, bson.D{{Key: "find", Value: strings.Repeat("x", 2*maxSQLTextLen)}})

	stored, match, cut := s.commandTexts("find", body, nil)
	assert.True(t, cut)
	assert.Len(t, stored, maxSQLTextLen)
	assert.Empty(t, match)
}

func TestRenderCommandSequences(t *testing.T) {
	t.Parallel()

	// An empty body has no member for the sequence to follow.
	empty := mongoRaw(t, bson.D{})
	seq := opMsgSection{kind: 1, identifier: "updates", documents: []bson.Raw{mongoRaw(t, bson.D{{Key: "q", Value: int32(1)}})}}
	assert.Equal(t, `update {"updates":[{"q":1}]}`, renderCommand("update", empty, []opMsgSection{seq}))

	// An unrenderable document becomes null; the rest stays matchable.
	bad := bson.Raw{8, 0, 0, 0, 0x7e, 'a', 0, 0}
	deletes := opMsgSection{kind: 1, identifier: "deletes", documents: []bson.Raw{bad, mongoRaw(t, bson.D{{Key: "q", Value: "x"}})}}
	body := mongoRaw(t, bson.D{{Key: "delete", Value: "c"}})
	assert.Equal(t, `delete {"delete":"c","deletes":[null,{"q":"x"}]}`, renderCommand("delete", body, []opMsgSection{deletes}))

	// An unrenderable body falls back to the command name.
	assert.Equal(t, "find", renderCommand("find", bad, nil))
}
