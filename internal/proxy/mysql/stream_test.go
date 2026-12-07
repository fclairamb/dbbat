package mysql

import (
	"bytes"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	gomysqlserver "github.com/go-mysql-org/go-mysql/server"
	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/config"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// bufferedExec adapts a closure returning a whole result to upstreamExec, for
// the tests that only care whether, and with what, the upstream was reached.
func bufferedExec(fn func() (*gomysql.Result, error)) upstreamExec {
	return upstreamExec{run: func(result *gomysql.Result, _ gomysqlclient.SelectPerRowCallback,
		_ gomysqlclient.SelectPerResultCallback,
	) error {
		r, err := fn()
		if err != nil {
			return err
		}

		if r != nil {
			*result = *r
		}

		return nil
	}}
}

var (
	errTestStopReading = errors.New("stop reading")
	errTestBadRow      = errors.New("bad row")
)

const (
	streamUser = "streamer"
	streamPass = "streampw"
)

// fakeUpstream is a go-mysql server standing in for the upstream database.
type fakeUpstream struct {
	stubCommandHandler

	query   func(q string) (*gomysql.Result, error)
	execute func(args []any) (*gomysql.Result, error)
	columns int
}

func (f *fakeUpstream) HandleQuery(q string) (*gomysql.Result, error) { return f.query(q) }

func (f *fakeUpstream) HandleStmtPrepare(_ string) (int, int, any, error) {
	return 0, f.columns, nil, nil
}

func (f *fakeUpstream) HandleStmtExecute(_ any, _ string, args []any) (*gomysql.Result, error) {
	return f.execute(args)
}

// serveOne accepts one connection on a fresh listener, completes the server
// handshake with h and serves commands until the connection ends, which closes
// the returned channel. wrap, when set, sees the accepted socket first.
func serveOne(t *testing.T, h gomysqlserver.Handler, wrap func(net.Conn) net.Conn) (string, <-chan struct{}) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	done := make(chan struct{})

	go func() {
		defer close(done)

		conn, err := ln.Accept()
		if err != nil {
			return
		}

		defer func() { _ = conn.Close() }()

		if wrap != nil {
			conn = wrap(conn)
		}

		auth := gomysqlserver.NewInMemoryAuthenticationHandler(gomysql.AUTH_NATIVE_PASSWORD)
		if err := auth.AddUser(streamUser, streamPass, gomysql.AUTH_NATIVE_PASSWORD); err != nil {
			return
		}

		sc, err := gomysqlserver.NewDefaultServer().NewCustomizedConn(conn, auth, h)
		if err != nil {
			return
		}

		for {
			if err := sc.HandleCommand(); err != nil || sc.Closed() {
				return
			}
		}
	}()

	return ln.Addr().String(), done
}

func dial(t *testing.T, addr string) *gomysqlclient.Conn {
	t.Helper()

	c, err := gomysqlclient.Connect(addr, streamUser, streamPass, "")
	if err != nil {
		t.Fatalf("connect %s: %v", addr, err)
	}

	t.Cleanup(func() { _ = c.Close() })

	return c
}

// streamHarness is a client talking to dbbat's handler, which talks to a fake
// upstream: the whole relay, on real sockets.
type streamHarness struct {
	session      *Session
	client       *gomysqlclient.Conn
	upstreamDone <-chan struct{}
}

func newStreamHarness(t *testing.T, up *fakeUpstream) *streamHarness {
	t.Helper()

	return newStreamHarnessCounting(t, up, nil, nil)
}

// newStreamHarnessCounting is newStreamHarness counting the bytes the
// upstream writes into upstreamSent, when set.
func newStreamHarnessCounting(t *testing.T, up *fakeUpstream, grant *store.Grant,
	upstreamSent *atomic.Int64,
) *streamHarness {
	t.Helper()

	var wrapUp func(net.Conn) net.Conn
	if upstreamSent != nil {
		wrapUp = func(c net.Conn) net.Conn { return shared.NewCountingConn(c, nil, upstreamSent) }
	}

	upAddr, upDone := serveOne(t, up, wrapUp)

	upConn, err := gomysqlclient.Connect(upAddr, streamUser, streamPass, "")
	if err != nil {
		t.Fatalf("connect upstream: %v", err)
	}

	s := switchSession()
	s.upstreamConn = upConn

	if grant != nil {
		s.grant = grant
	}

	from, to := &atomic.Int64{}, &atomic.Int64{}
	s.bytesFromClient, s.bytesToClient = from, to
	s.guard = shared.NewLimitGuard(s.grant, from, to)

	hnd := &handler{session: s}

	addr, sessionDone := serveOne(t, hnd, func(c net.Conn) net.Conn {
		latch := newClientWriteLatch(shared.NewCountingConn(c, from, to))
		s.clientConn, s.clientLatch = latch, latch

		return latch
	})

	// Closed once the session is over, as Session.Run does: the upstream
	// reader is done by then. Registered before the client's cleanup, so it
	// runs after it.
	t.Cleanup(func() {
		select {
		case <-sessionDone:
		case <-time.After(10 * time.Second):
			t.Error("the session never ended")
		}

		_ = upConn.Close()
	})

	return &streamHarness{session: s, client: dial(t, addr), upstreamDone: upDone}
}

func textField(name string, typ uint8, flag uint16) *gomysql.Field {
	return &gomysql.Field{Name: []byte(name), Type: typ, Flag: flag, Charset: 33}
}

// streamRows answers with a text or binary StreamResult fed by produce.
func streamRows(fields []*gomysql.Field, binary bool, produce func(sr *gomysql.StreamResult)) *gomysql.Result {
	sr := gomysql.NewStreamResult(fields, 0, binary)

	go func() {
		defer sr.Close()

		produce(sr)
	}()

	return sr.AsResult()
}

func lenEnc(v string) []byte { return gomysql.PutLengthEncodedString([]byte(v)) }

// A text row reaches the client as the upstream wrote it: ZEROFILL padding and
// the upstream's float formatting survive, which a decode/re-encode would lose.
func TestStream_TextRowsRelayedVerbatim(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{
		textField("id", gomysql.MYSQL_TYPE_LONG, gomysql.ZEROFILL_FLAG|gomysql.UNSIGNED_FLAG),
		textField("d", gomysql.MYSQL_TYPE_DOUBLE, 0),
		textField("s", gomysql.MYSQL_TYPE_VAR_STRING, 0),
		textField("n", gomysql.MYSQL_TYPE_VAR_STRING, 0),
		textField("e", gomysql.MYSQL_TYPE_VAR_STRING, 0),
	}

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return streamRows(fields, false, func(sr *gomysql.StreamResult) {
			sr.WriteRow(t.Context(), []any{[]byte("00042"), []byte("1e30"), []byte("abc"), nil, []byte("")})
		}), nil
	}}

	h := newStreamHarness(t, up)

	r, err := h.client.Execute("SELECT id, d, s, n, e FROM t")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if len(r.RowDatas) != 1 {
		t.Fatalf("rows = %d, want 1", len(r.RowDatas))
	}

	want := make([]byte, 0, 32)
	want = append(want, lenEnc("00042")...)
	want = append(want, lenEnc("1e30")...)
	want = append(want, lenEnc("abc")...)
	want = append(want, 0xfb)
	want = append(want, lenEnc("")...)

	if !bytes.Equal(r.RowDatas[0], want) {
		t.Errorf("row = %q, want %q", r.RowDatas[0], want)
	}

	if r.Fields[0].Type != gomysql.MYSQL_TYPE_LONG || r.Fields[0].Flag&gomysql.ZEROFILL_FLAG == 0 {
		t.Errorf("column definition changed on the way: type %d flag %#x", r.Fields[0].Type, r.Fields[0].Flag)
	}
}

// The first row reaches the client while the upstream has not sent the last
// one yet: the upstream holds its second row until the client saw the first,
// which a proxy buffering the whole result would never let happen.
func TestStream_FirstRowBeforeUpstreamFinishes(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	fields := []*gomysql.Field{textField("v", gomysql.MYSQL_TYPE_VAR_STRING, 0)}

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return streamRows(fields, false, func(sr *gomysql.StreamResult) {
			sr.WriteRow(t.Context(), []any{[]byte("first")})

			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}

			sr.WriteRow(t.Context(), []any{[]byte("last")})
		}), nil
	}}

	h := newStreamHarness(t, up)

	firstSeen := make(chan time.Time, 1)
	done := make(chan error, 1)

	var got []string

	go func() {
		var result gomysql.Result

		done <- h.client.ExecuteSelectStreaming("SELECT v FROM t", &result, func(row []gomysql.FieldValue) error {
			got = append(got, string(row[0].AsString()))
			if len(got) == 1 {
				firstSeen <- time.Now()
			}

			return nil
		}, nil)
	}()

	select {
	case <-firstSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("the first row never reached the client before the upstream finished")
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatalf("stream: %v", err)
	}

	if len(got) != 2 || got[1] != "last" {
		t.Errorf("rows = %v, want [first last]", got)
	}
}

// COM_STMT_EXECUTE streams too, and binary values survive the relay.
func TestStream_BinaryRowsRoundTrip(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{
		textField("i", gomysql.MYSQL_TYPE_LONGLONG, 0),
		textField("ts", gomysql.MYSQL_TYPE_DATETIME, 0),
		textField("s", gomysql.MYSQL_TYPE_VAR_STRING, 0),
		textField("f", gomysql.MYSQL_TYPE_FLOAT, 0),
		textField("n", gomysql.MYSQL_TYPE_VAR_STRING, 0),
	}

	up := &fakeUpstream{columns: len(fields), execute: func([]any) (*gomysql.Result, error) {
		return streamRows(fields, true, func(sr *gomysql.StreamResult) {
			sr.WriteRow(t.Context(), []any{int64(7), "2026-12-07 10:11:12", []byte("bin"), float32(1.5), nil})
		}), nil
	}}

	h := newStreamHarness(t, up)

	stmt, err := h.client.Prepare("SELECT i, ts, s, f, n FROM t")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	r, err := stmt.Execute()
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if len(r.Values) != 1 {
		t.Fatalf("rows = %d, want 1", len(r.Values))
	}

	row := r.Values[0]
	if row[0].AsInt64() != 7 || string(row[1].AsString()) != "2026-12-07 10:11:12" ||
		string(row[2].AsString()) != "bin" || row[3].AsFloat64() != 1.5 || row[4].Value() != nil {
		t.Errorf("row = [%v %s %s %v %v]", row[0].Value(), row[1].AsString(), row[2].AsString(),
			row[3].Value(), row[4].Value())
	}
}

// A statement without a result set is answered with the upstream's OK.
func TestStream_NoResultSet(t *testing.T) {
	t.Parallel()

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return &gomysql.Result{AffectedRows: 3, InsertId: 9}, nil
	}}

	h := newStreamHarness(t, up)

	r, err := h.client.Execute("UPDATE t SET v = 1")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if r.AffectedRows != 3 || r.InsertId != 9 {
		t.Errorf("OK = affected %d insert id %d, want 3 and 9", r.AffectedRows, r.InsertId)
	}
}

// An upstream error before any row is the client's error, code included.
func TestStream_UpstreamErrorBeforeRows(t *testing.T) {
	t.Parallel()

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return nil, gomysql.NewError(gomysql.ER_NO_SUCH_TABLE, "Table 'testdb.nope' doesn't exist")
	}}

	h := newStreamHarness(t, up)

	_, err := h.client.Execute("SELECT * FROM nope")

	var myErr *gomysql.MyError
	if !errors.As(err, &myErr) || myErr.Code != gomysql.ER_NO_SUCH_TABLE {
		t.Fatalf("Execute error = %v, want ER_NO_SUCH_TABLE", err)
	}
}

// An upstream error after rows began ends the client's result with that
// error, and the session stays usable: the upstream connection is in sync.
func TestStream_UpstreamErrorMidStream(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{textField("v", gomysql.MYSQL_TYPE_VAR_STRING, 0)}
	calls := 0

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		calls++
		if calls > 1 {
			return streamRows(fields, false, func(sr *gomysql.StreamResult) {
				sr.WriteRow(t.Context(), []any{[]byte("again")})
			}), nil
		}

		return streamRows(fields, false, func(sr *gomysql.StreamResult) {
			sr.WriteRow(t.Context(), []any{[]byte("one")})
			sr.SetError(gomysql.NewError(gomysql.ER_QUERY_INTERRUPTED, "Query execution was interrupted"))
		}), nil
	}}

	h := newStreamHarness(t, up)

	var (
		result gomysql.Result
		rows   int
	)

	err := h.client.ExecuteSelectStreaming("SELECT v FROM t", &result, func([]gomysql.FieldValue) error {
		rows++

		return nil
	}, nil)

	var myErr *gomysql.MyError
	if !errors.As(err, &myErr) || myErr.Code != gomysql.ER_QUERY_INTERRUPTED {
		t.Fatalf("stream error = %v, want ER_QUERY_INTERRUPTED", err)
	}

	if rows != 1 {
		t.Errorf("rows before the error = %d, want 1", rows)
	}

	r, err := h.client.Execute("SELECT v FROM t")
	if err != nil || len(r.Values) != 1 || string(r.Values[0][0].AsString()) != "again" {
		t.Fatalf("next statement = %v, %v; want one row 'again'", r, err)
	}
}

// bufferedRows answers with a whole text result of n copies of payload,
// written by go-mysql's server from memory.
func bufferedRows(n int, payload []byte) *gomysql.Result {
	rs := gomysql.NewResultset(1)
	rs.Fields[0] = textField("v", gomysql.MYSQL_TYPE_VAR_STRING, 0)

	row := gomysql.RowData(lenEnc(string(payload)))
	for range n {
		rs.RowDatas = append(rs.RowDatas, row)
	}

	return gomysql.NewResult(rs)
}

// A byte quota crossed mid-result stops the read at the row that crossed it,
// ends the session with quota_exceeded, and leaves most of the result unread.
func TestStream_ByteQuotaCutsTheResult(t *testing.T) {
	t.Parallel()

	const (
		rowSize   = 16 * 1024
		totalRows = 2048 // 32 MiB, well past what socket buffers absorb
	)

	maxBytes := int64(64 * 1024)
	grant := &store.Grant{
		UID:        uuid.New(),
		ExpiresAt:  time.Now().Add(time.Hour),
		Definition: &store.GrantDefinition{MaxBytesTransferred: &maxBytes},
	}

	payload := bytes.Repeat([]byte("x"), rowSize)

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return bufferedRows(totalRows, payload), nil
	}}

	var upstreamSent atomic.Int64

	h := newStreamHarnessCounting(t, up, grant, &upstreamSent)

	var (
		result gomysql.Result
		rows   int
	)

	err := h.client.ExecuteSelectStreaming("SELECT v FROM t", &result, func([]gomysql.FieldValue) error {
		rows++

		return nil
	}, nil)
	if err == nil {
		t.Fatal("the result went through whole despite the byte quota")
	}

	// The quota is four rows; the rows already handed to the writer (the
	// stream's buffer) may still go out after the one that crossed it.
	if rows > 4+streamRowBuffer+4 {
		t.Errorf("client got %d rows (%d bytes) on a %d-byte quota", rows, rows*rowSize, maxBytes)
	}

	if got := h.session.recordedTermination().Reason; got != store.TerminationQuotaExceeded {
		t.Errorf("termination = %q, want %q", got, store.TerminationQuotaExceeded)
	}

	select {
	case <-h.upstreamDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the upstream connection was left open mid-response")
	}

	if sent := upstreamSent.Load(); sent >= totalRows*rowSize/2 {
		t.Errorf("the upstream sent %d of %d bytes; the read was not stopped", sent, totalRows*rowSize)
	}
}

// A client that stops reading mid-result gets the upstream read stopped too,
// rather than dbbat draining the rest of the result into nowhere.
func TestStream_ClientGoneStopsTheUpstreamRead(t *testing.T) {
	t.Parallel()

	up := &fakeUpstream{query: func(string) (*gomysql.Result, error) {
		return bufferedRows(8192, bytes.Repeat([]byte("y"), 4096)), nil
	}}

	h := newStreamHarness(t, up)

	var result gomysql.Result

	_ = h.client.ExecuteSelectStreaming("SELECT v FROM t", &result, func([]gomysql.FieldValue) error {
		return errTestStopReading
	}, nil)

	_ = h.client.Conn.Conn.Close()

	select {
	case <-h.upstreamDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the upstream kept being read after the client left")
	}
}

// relay answers the handler even when the upstream reader panics, before or
// after the column definitions.
func TestStream_ReaderPanic(t *testing.T) {
	t.Parallel()

	hnd := &handler{session: switchSession()}

	_, err := hnd.relay("SELECT 1", nil, uuid.Nil, time.Now(), upstreamExec{run: func(*gomysql.Result,
		gomysqlclient.SelectPerRowCallback, gomysqlclient.SelectPerResultCallback,
	) error {
		panic("boom")
	}})
	if !errors.Is(err, errResultStreamPanicked) {
		t.Fatalf("panic before columns = %v, want errResultStreamPanicked", err)
	}

	r, err := hnd.relay("SELECT 1", nil, uuid.Nil, time.Now(), upstreamExec{run: func(result *gomysql.Result,
		_ gomysqlclient.SelectPerRowCallback, perRes gomysqlclient.SelectPerResultCallback,
	) error {
		result.Resultset = gomysql.NewResultset(1)
		result.Fields[0] = textField("v", gomysql.MYSQL_TYPE_VAR_STRING, 0)

		if err := perRes(result); err != nil {
			return err
		}

		panic("boom")
	}})
	if err != nil || !r.IsStreaming() {
		t.Fatalf("panic after columns: result %v, err %v; want a stream", r, err)
	}

	for range r.StreamResult.RowsChan() {
	}

	if !errors.Is(r.StreamResult.Err(), errResultStreamPanicked) {
		t.Errorf("stream error = %v, want errResultStreamPanicked", r.StreamResult.Err())
	}
}

// sendRow on a stream the writer already closed reports false, including when
// go-mysql's StreamResult panics on the send (its select may pick the closed
// row channel).
func TestSendRow_ClosedStream(t *testing.T) {
	t.Parallel()

	s := switchSession()
	sr := gomysql.NewStreamResult(nil, 1, false)
	sr.Close()

	for range 200 {
		if sendRow(s, sr, []any{[]byte("x")}) {
			t.Fatal("sendRow on a closed stream reported success")
		}
	}
}

// relayText runs rows through a resultStream reading text rows the way the
// go-mysql client does, and returns the stream once it is done.
func relayText(t *testing.T, hnd *handler, fields []*gomysql.Field, raw ...gomysql.RowData) *resultStream {
	t.Helper()

	st := hnd.newResultStream("SELECT", nil, uuid.Nil, time.Now(), false)

	r, err := st.launch(upstreamExec{run: func(result *gomysql.Result,
		perRow gomysqlclient.SelectPerRowCallback, perRes gomysqlclient.SelectPerResultCallback,
	) error {
		result.Resultset = gomysql.NewResultset(len(fields))
		copy(result.Fields, fields)

		if err := perRes(result); err != nil {
			return err
		}

		for _, rd := range raw {
			row, err := rd.ParseText(result.Fields, nil)
			if err != nil {
				return err
			}

			if err := perRow(row); err != nil {
				return err
			}
		}

		return nil
	}})
	if err != nil {
		t.Fatalf("relay: %v", err)
	}

	for range r.StreamResult.RowsChan() {
	}

	if err := r.StreamResult.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	return st
}

func captureHandler(q config.QueryStorageConfig) *handler {
	s := switchSession()
	s.server = &Server{queryStorage: q}

	return &handler{session: s}
}

func textRow(values ...any) gomysql.RowData {
	return textRowData(values)
}

// Captured text rows are decoded with the upstream's column types, as when
// the result was buffered: numbers stay JSON numbers.
func TestStream_TextCaptureUsesRealTypes(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{
		textField("id", gomysql.MYSQL_TYPE_LONG, gomysql.ZEROFILL_FLAG|gomysql.UNSIGNED_FLAG),
		textField("s", gomysql.MYSQL_TYPE_VAR_STRING, 0),
	}

	hnd := captureHandler(config.QueryStorageConfig{StoreResults: true})
	st := relayText(t, hnd, fields,
		textRow([]byte("00042"), []byte("a")),
		textRow([]byte("not a number"), nil),
		textRow([]byte("7"), nil),
	)

	if len(st.capture.rows) != 2 {
		t.Fatalf("captured %d rows, want 2 (the undecodable one skipped)", len(st.capture.rows))
	}

	if got := string(st.capture.rows[0].RowData); got != `[42,"a"]` {
		t.Errorf("row 1 = %s, want [42,\"a\"]", got)
	}

	if got := st.capture.rows[1]; got.RowNumber != 3 || string(got.RowData) != `[7,null]` {
		t.Errorf("row 3 = #%d %s, want #3 [7,null]", got.RowNumber, got.RowData)
	}
}

// Capture stops at the storage limits while the relay goes on.
func TestStream_CaptureLimits(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{textField("s", gomysql.MYSQL_TYPE_VAR_STRING, 0)}
	rows := []gomysql.RowData{textRow([]byte("aaaa")), textRow([]byte("bbbb")), textRow([]byte("cccc"))}

	byRows := relayText(t, captureHandler(config.QueryStorageConfig{StoreResults: true, MaxResultRows: 2}),
		fields, rows...)
	if len(byRows.capture.rows) != 2 || !byRows.capture.truncated {
		t.Errorf("row cap: %d rows, truncated %v; want 2, true", len(byRows.capture.rows), byRows.capture.truncated)
	}

	bySize := relayText(t, captureHandler(config.QueryStorageConfig{StoreResults: true, MaxResultBytes: 20}),
		fields, rows...)
	if len(bySize.capture.rows) != 2 || !bySize.capture.truncated {
		t.Errorf("byte cap: %d rows, truncated %v; want 2, true", len(bySize.capture.rows), bySize.capture.truncated)
	}

	off := relayText(t, captureHandler(config.QueryStorageConfig{}), fields, rows...)
	if len(off.capture.rows) != 0 || off.capture.truncated {
		t.Errorf("storage off: %d rows captured", len(off.capture.rows))
	}

	// A row that cannot be decoded past the row cap still marks the capture
	// truncated.
	c := captureHandler(config.QueryStorageConfig{StoreResults: true, MaxResultRows: 1}).newRowCapture()
	c.add(fields, []gomysql.FieldValue{{}})
	c.skip(errTestBadRow)

	if !c.truncated {
		t.Error("a skipped row past the row cap did not mark the capture truncated")
	}

	c.add(fields, []gomysql.FieldValue{{}})

	if len(c.rows) != 1 {
		t.Errorf("a truncated capture kept capturing: %d rows", len(c.rows))
	}
}

// A row JSON cannot represent (a NaN double) is skipped, keeping its number.
func TestRowCapture_UnencodableRowSkipped(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{textField("d", gomysql.MYSQL_TYPE_DOUBLE, 0)}

	nan := append(gomysql.RowData{0x00, 0x00}, gomysql.Uint64ToBytes(0x7ff8000000000001)...)

	row, err := nan.ParseBinary(fields, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	c := captureHandler(config.QueryStorageConfig{StoreResults: true}).newRowCapture()
	c.add(fields, row)
	c.add(fields, []gomysql.FieldValue{{}})

	if len(c.rows) != 1 || c.rows[0].RowNumber != 2 {
		t.Errorf("captured %v, want only row #2", c.rows)
	}
}

// Binary rows are captured as decoded, without the text re-decode.
func TestStream_BinaryCapture(t *testing.T) {
	t.Parallel()

	fields := []*gomysql.Field{textField("i", gomysql.MYSQL_TYPE_LONGLONG, 0)}
	hnd := captureHandler(config.QueryStorageConfig{StoreResults: true})
	st := hnd.newResultStream("SELECT", nil, uuid.Nil, time.Now(), true)
	st.fields = fields

	row, err := gomysql.RowData{0x00, 0x00, 5, 0, 0, 0, 0, 0, 0, 0}.ParseBinary(fields, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	st.captureRow(row, streamRowValues(row))

	if len(st.capture.rows) != 1 || string(st.capture.rows[0].RowData) != "[5]" {
		t.Errorf("captured %v, want one row [5]", st.capture.rows)
	}
}

func TestAsTextColumns(t *testing.T) {
	t.Parallel()

	orig := textField("id", gomysql.MYSQL_TYPE_LONG, gomysql.ZEROFILL_FLAG)
	out := asTextColumns([]*gomysql.Field{orig, nil})

	if out[0].Type != gomysql.MYSQL_TYPE_VAR_STRING || string(out[0].Name) != "id" ||
		out[1].Type != gomysql.MYSQL_TYPE_VAR_STRING {
		t.Errorf("asTextColumns = %+v, %+v", out[0], out[1])
	}

	if orig.Type != gomysql.MYSQL_TYPE_LONG {
		t.Error("asTextColumns modified the upstream's own column definition")
	}
}
