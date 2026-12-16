package mysql

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/safe"
	"github.com/fclairamb/dbbat/internal/store"
)

// streamRowBuffer is how many decoded rows may sit between the goroutine
// reading the upstream and the one writing the client. It is the whole of what
// the proxy holds of a result set at once, so it stays small: a handful of rows
// keeps both sockets busy, and a row is at most one max_allowed_packet.
const streamRowBuffer = 8

// goroutineNameResultStream is the label the upstream reader of a streamed
// result reports itself under when it panics. A log label, not an identifier.
const goroutineNameResultStream = "mysql result stream"

var (
	// errClientStoppedReading — the client side of a streamed result stopped
	// taking rows (write error, closed connection) while the upstream was
	// still sending them.
	errClientStoppedReading = errors.New("client stopped reading the result")
	// errResultStreamPanicked — the goroutine reading the upstream result
	// panicked; the panic itself is logged by safe.RunGuarded.
	errResultStreamPanicked = errors.New("internal error while relaying the result")
)

// upstreamExec sends one statement upstream and reads its response with
// go-mysql's streaming reader: perRes is called once the column definitions
// are known, perRow once per row, and result receives the OK packet's fields
// (or the terminating EOF's) when there is no result set.
//
// binary selects the row protocol: COM_STMT_EXECUTE rows are binary, COM_QUERY
// rows are text.
type upstreamExec struct {
	binary bool
	run    func(result *gomysql.Result, perRow gomysqlclient.SelectPerRowCallback,
		perRes gomysqlclient.SelectPerResultCallback) error
}

// textExec runs a COM_QUERY upstream.
func textExec(conn *gomysqlclient.Conn, query string) upstreamExec {
	return upstreamExec{run: func(result *gomysql.Result, perRow gomysqlclient.SelectPerRowCallback,
		perRes gomysqlclient.SelectPerResultCallback,
	) error {
		return conn.ExecuteSelectStreaming(query, result, perRow, perRes)
	}}
}

// preparedUpstream is the upstream statement HandleStmtPrepare stashes: a
// *client.Stmt.
type preparedUpstream interface {
	ExecuteSelectStreaming(result *gomysql.Result, perRow gomysqlclient.SelectPerRowCallback,
		perRes gomysqlclient.SelectPerResultCallback, args ...any) error
	Close() error
}

// stmtExec runs a COM_STMT_EXECUTE upstream.
func stmtExec(stmt preparedUpstream, args []any) upstreamExec {
	return upstreamExec{binary: true, run: func(result *gomysql.Result, perRow gomysqlclient.SelectPerRowCallback,
		perRes gomysqlclient.SelectPerResultCallback,
	) error {
		return stmt.ExecuteSelectStreaming(result, perRow, perRes, args...)
	}}
}

// streamHead is what the handler goroutine waits for: either the streaming
// result to hand to go-mysql's server, or the whole response of a statement
// that has no result set (an OK packet, or an error).
type streamHead struct {
	result *gomysql.Result
	err    error
}

// resultStream relays one statement's response from the upstream to the
// client as it arrives, so the proxy never holds a whole result set.
//
// The upstream is read on a goroutine of its own. Once the column definitions
// are in, the handler returns a go-mysql StreamResult to the server side,
// which writes the header and then each row the reader hands over, flushing as
// it goes. So the client's byte counters move during the read and the limit
// guard can cut a result mid-way, as on the other four protocols.
//
// The statement is recorded by the reader, once the upstream is done and
// before the stream is closed: the server side only moves on to the next
// command after the close, so the session's bookkeeping is never touched by
// two statements at once.
type resultStream struct {
	h           *handler
	sql         string
	params      *store.QueryParameters
	approvalUID uuid.UUID
	start       time.Time
	binary      bool
	// dynamicSQL is the row's queries.dynamic_sql marker, computed when the
	// stream is built — on the command path, where the session's
	// prepared-statement names may be read — because the row is recorded from
	// the reader goroutine, by which time the client may already be preparing
	// its next statement under the same name.
	dynamicSQL *string

	// The sockets a limit violation or a vanished client tears down. Captured
	// by the handler goroutine before the reader starts: session teardown nils
	// s.upstreamConn, which the reader must never race.
	upstreamSock io.Closer
	clientConn   io.Closer
	latch        *clientWriteLatch

	head     chan streamHead
	headSent bool
	sr       *gomysql.StreamResult
	// fields are the upstream's own column definitions, sent to the client
	// and used to decode captured rows.
	fields  []*gomysql.Field
	capture rowCapture
	scratch []gomysql.FieldValue

	result    *gomysql.Result
	execErr   error
	completed bool
}

// relay runs exec upstream and returns what the server side writes to the
// client: a streaming result when the statement returns rows, otherwise the
// OK result or the error, exactly as a buffered Execute would have.
func (h *handler) relay(
	sql string,
	params *store.QueryParameters,
	approvalUID uuid.UUID,
	start time.Time,
	exec upstreamExec,
) (*gomysql.Result, error) {
	return h.newResultStream(sql, params, approvalUID, start, exec.binary).launch(exec)
}

func (h *handler) newResultStream(
	sql string,
	params *store.QueryParameters,
	approvalUID uuid.UUID,
	start time.Time,
	binary bool,
) *resultStream {
	s := h.session

	var clientConn io.Closer
	if s.clientConn != nil {
		clientConn = s.clientConn
	}

	return &resultStream{
		h:            h,
		sql:          sql,
		params:       params,
		approvalUID:  approvalUID,
		start:        start,
		binary:       binary,
		dynamicSQL:   s.dynamicSQLMarker(sql),
		upstreamSock: s.upstreamSocket(),
		clientConn:   clientConn,
		latch:        s.clientLatch,
		head:         make(chan streamHead, 1),
		capture:      h.newRowCapture(),
	}
}

// launch starts the upstream reader and waits for the head of the response.
func (st *resultStream) launch(exec upstreamExec) (*gomysql.Result, error) {
	s := st.h.session

	st.latch.hold()

	go func() {
		defer st.finish()

		safe.RunGuarded(s.ctx, s.logger, goroutineNameResultStream, func() {
			st.run(exec)
		})
	}()

	head := <-st.head

	return head.result, head.err
}

// run reads the whole upstream response, handing rows over as they come.
func (st *resultStream) run(exec upstreamExec) {
	result := &gomysql.Result{}
	st.execErr = exec.run(result, st.onRow, st.onColumns)
	st.result = result
	st.completed = true
}

// onColumns opens the stream the moment the upstream has described its
// columns, and hands it to the handler goroutine.
func (st *resultStream) onColumns(result *gomysql.Result) error {
	st.fields = result.Fields

	// A text row is relayed byte for byte: the reader is told every column is
	// a string, so it hands over the upstream's own text rather than a number
	// decoded from it that would be re-encoded differently (ZEROFILL padding,
	// float formatting). Captured rows are decoded with the real types.
	//
	// Binary rows cannot be read that way, since the column type gives each
	// value's width; go-mysql re-encodes them from the decoded values, which
	// its EncodeBinaryFieldValue is built to round-trip.
	if !st.binary {
		result.Fields = asTextColumns(result.Fields)
	}

	st.sr = gomysql.NewStreamResult(st.fields, streamRowBuffer, st.binary)
	st.sendHead(streamHead{result: st.sr.AsResult()})

	return nil
}

// onRow relays one upstream row. Returning an error stops the read where it
// is, which leaves the upstream connection mid-response: both paths that do
// so tear the session down first.
func (st *resultStream) onRow(row []gomysql.FieldValue) error {
	s := st.h.session

	// Checked on every row, not only by the watchdog: a fast upstream must not
	// get further than the row that crossed the limit.
	if err := s.guard.Check(); err != nil {
		s.onLimitViolation(s.ctx, st.upstreamSock, st.clientConn, err)

		return err
	}

	values := streamRowValues(row)

	if st.capture.wants() {
		st.captureRow(row, values)
	}

	if st.latch.failed() || !sendRow(s, st.sr, values) {
		closeSessionConns(st.upstreamSock, st.clientConn)

		return errClientStoppedReading
	}

	return nil
}

// captureRow hands one row to the capture, decoded with the upstream's
// column types.
func (st *resultStream) captureRow(row []gomysql.FieldValue, values []any) {
	if st.binary {
		st.capture.add(st.fields, row)

		return
	}

	// The reader decoded every column as a string (see onColumns); decode the
	// row again with the real types so the stored JSON is what it always was.
	decoded, err := textRowData(values).ParseText(st.fields, st.scratch)
	if err != nil {
		st.capture.skip(err)

		return
	}

	st.scratch = decoded
	st.capture.add(st.fields, decoded)
}

// finish records the statement, then ends the stream (or answers the handler
// goroutine when there was no stream). It runs even if the reader panicked.
func (st *resultStream) finish() {
	s := st.h.session

	err := st.execErr
	if !st.completed {
		err = errResultStreamPanicked
	}

	s.statementClock.Stop()
	st.record(err)

	// Released last: until the stream is closed, a failed client write must
	// not reach go-mysql's writer (see clientWriteLatch).
	defer st.latch.release()

	if !st.headSent {
		st.sendHead(streamHead{result: st.result, err: err})

		return
	}

	// The upstream's error after rows began — a runtime error, or the read
	// cut by dbbat — ends the response as an ERR packet, which is how MySQL
	// itself reports a statement failing mid-result.
	if err != nil {
		st.sr.SetError(err)
	}

	st.sr.Close()
}

// record writes the statement's queries row, with the same fields a buffered
// relay used to write.
func (st *resultStream) record(err error) {
	h := st.h
	s := h.session

	if err != nil {
		// A session dbbat tore down reports *why* rather than the socket error
		// the teardown produced: "connection reset" on the statement that
		// caused it is the least useful thing the queries page could say.
		errStr := err.Error()
		if t := s.recordedTermination(); t.Set() {
			errStr = t.Message()
		}

		h.recordQueryWithUID(uuid.Nil, st.sql, st.params, st.start, nil, false, nil, &errStr, st.dynamicSQL)

		return
	}

	var rowsAffected *int64

	if st.result != nil && st.result.AffectedRows > 0 {
		ra := int64(st.result.AffectedRows)
		rowsAffected = &ra
	}

	h.recordQueryWithUID(st.approvalUID, st.sql, st.params, st.start,
		st.capture.rows, st.capture.truncated, rowsAffected, nil, st.dynamicSQL)
}

func (st *resultStream) sendHead(head streamHead) {
	st.headSent = true
	st.head <- head
}

// sendRow hands a row to the server side. It reports false once the session
// context ends, or if the server side stopped reading after all: the latch
// keeps client write errors from it, but its writer still closes the stream
// on an encoding error, and a send racing that close panics inside go-mysql's
// StreamResult (send on a closed channel), which is the same answer.
func sendRow(s *Session, sr *gomysql.StreamResult, values []any) bool {
	sent := false

	func() {
		defer func() {
			if r := recover(); r != nil {
				s.logger.DebugContext(s.ctx, "result stream closed under a row", slog.Any("panic", r))
			}
		}()

		sent = sr.WriteRow(s.ctx, values)
	}()

	return sent
}

// streamRowValues copies a decoded row out of the reader's buffers, which the
// next row overwrites, in the shape go-mysql's StreamResult writes: NULL as an
// untyped nil, strings as []byte, numbers as themselves.
func streamRowValues(row []gomysql.FieldValue) []any {
	values := make([]any, len(row))

	for i := range row {
		switch v := row[i].Value().(type) {
		case nil:
		case []byte:
			// Never nil, even when empty: a nil []byte is NULL to the
			// binary encoder's temporal types.
			values[i] = append(make([]byte, 0, len(v)), v...)
		default:
			values[i] = v
		}
	}

	return values
}

// asTextColumns returns copies of fields typed as strings, so the text row
// reader hands every value over undecoded.
func asTextColumns(fields []*gomysql.Field) []*gomysql.Field {
	out := make([]*gomysql.Field, len(fields))

	for i, f := range fields {
		c := gomysql.Field{}
		if f != nil {
			c = *f
		}

		c.Type = gomysql.MYSQL_TYPE_VAR_STRING
		out[i] = &c
	}

	return out
}

// textRowData rebuilds the text-protocol row a streamed row was read from.
func textRowData(values []any) gomysql.RowData {
	var buf bytes.Buffer

	for _, v := range values {
		b, isBytes := v.([]byte)
		if !isBytes {
			buf.WriteByte(0xfb) // NULL

			continue
		}

		buf.Write(gomysql.PutLengthEncodedString(b))
	}

	return buf.Bytes()
}

// clientWriteLatch keeps a failed client write from go-mysql's stream writer
// while a result is relayed.
//
// That writer closes the StreamResult when a write fails, and go-mysql's
// StreamResult cannot be closed by its reader while its writer may be sending:
// the send and the close race (the race detector flags it, and the send can
// panic). So while a stream is open, a write that fails is reported as done
// and the ones after it are dropped; the upstream reader sees the failure
// before its next row, stops, tears the session down and closes the stream
// itself, from the sending side, where closing is safe.
//
// Outside a stream it is a plain pass-through.
type clientWriteLatch struct {
	net.Conn

	relaying atomic.Bool
	broken   atomic.Bool
}

func newClientWriteLatch(conn net.Conn) *clientWriteLatch {
	return &clientWriteLatch{Conn: conn}
}

func (c *clientWriteLatch) Write(p []byte) (int, error) {
	if !c.relaying.Load() {
		return c.Conn.Write(p)
	}

	if c.broken.Load() {
		return len(p), nil
	}

	n, err := c.Conn.Write(p)
	if err != nil {
		c.broken.Store(true)

		return len(p), nil //nolint:nilerr // reported by failed(), see the type comment
	}

	return n, nil
}

func (c *clientWriteLatch) hold() {
	if c != nil {
		c.relaying.Store(true)
	}
}

func (c *clientWriteLatch) release() {
	if c != nil {
		c.relaying.Store(false)
	}
}

// failed reports a client write that failed while a stream was open.
func (c *clientWriteLatch) failed() bool {
	return c != nil && c.broken.Load()
}
