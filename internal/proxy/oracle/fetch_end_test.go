package oracle

import (
	"bytes"
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// End of fetch is read off the server's ORA-01403 status object, behind the
// rows, never off the text "ORA-01403" alone (readFetchEnd). The text used to be
// searched for anywhere in a QueryResult or continuation payload, so a grant
// holder ending a value with it — `SELECT 'ORA-01403' FROM dual`, or a stored
// row carrying it — completed their own call while the server was still
// streaming: the statement clock stopped, row capture stopped with
// results_truncated unset, and the mid-stream limit check was skipped.

// replayStatementLimit is the statement limit the corpus replays run under, so
// that a held end shows its bounded suspension of the clock (heldClockStart).
const replayStatementLimit = 30 * time.Second

// noDataText is what the server's end-of-fetch status object closes on.
const noDataText = "ORA-01403: no data found\n"

// fetchEndVerdicts counts what the corpus replay saw at every fetch packet that
// used to end its call on the text.
type fetchEndVerdicts struct {
	proven, held int
	missed       []string
}

// replayFetchEnds replays one recording through a real session and checks, at
// every QueryResult (func=0x10) and continuation (func=0x06) packet that
// arrives with a call pending, that the call ends at that packet exactly when
// the packet carries the ORA-01403 text the old check searched for — completed
// on the spot when the status object is proven, held otherwise — and that a
// held call completes at the client's next message, which is always a call.
func replayFetchEnds(t *testing.T, name string, got *fetchEndVerdicts) {
	t.Helper()

	s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	s.clientConn = drainedPipe(t)
	s.statementLimit = replayStatementLimit

	var held *pendingOracleQuery

	for i, pkt := range loadTestDump(t, name).Packets {
		tns, err := parseTNSFromDumpPacket(pkt.Data)
		if err != nil || tns.Type != TNSPacketTypeData {
			continue
		}

		if pkt.Direction == dump.DirClientToServer {
			s.interceptClientMessage(tns)

			if held != nil {
				// What a real client sends after a held end is always a new
				// call: the only Data message that completes it (opensCall).
				code, _ := parseTTCFunctionCode(tns.Payload)
				assert.Truef(t, opensCall(code), "%s #%d: a held end is followed by a call, not 0x%02x",
					name, i, byte(code))

				s.trackerMu.Lock()
				assert.NotSamef(t, held, s.tracker.pendingQuery,
					"%s #%d: the held call must complete at the client's next message", name, i)
				s.trackerMu.Unlock()

				held = nil
			}

			continue
		}

		ttc := extractTTCPayload(tns.Payload)

		s.trackerMu.Lock()
		before := s.tracker.pendingQuery
		s.trackerMu.Unlock()

		s.interceptUpstreamMessage(tns)

		if len(ttc) == 0 || before == nil || before.cursor == nil ||
			(TTCFunctionCode(ttc[0]) != TTCFuncQueryResult && TTCFunctionCode(ttc[0]) != TTCFuncContinuation) {
			continue
		}

		s.trackerMu.Lock()
		completed := s.tracker.pendingQuery != before
		isHeld := !completed && !before.heldEnd.IsZero()
		clockSince := s.statementClock.Since()
		wantSince := heldClockStart(before.startTime, before.heldEnd, replayStatementLimit)
		s.trackerMu.Unlock()

		carriesText := bytes.Contains(ttc, noDataDiagnostic)

		switch {
		case completed && carriesText:
			got.proven++
		case isHeld && carriesText:
			got.held++

			assert.Truef(t, clockSince.Equal(wantSince),
				"%s #%d: a held end of fetch suspends the statement clock, for maxFetchEndHold at most", name, i)

			held = before
		case carriesText:
			got.missed = append(got.missed, name)
		default:
			assert.Falsef(t, isHeld, "%s #%d: held without the status object", name, i)
		}
	}
}

// TestDumpReplay_EndOfFetchIsReadFromTheStatusObject is the positive control:
// across every recording in testdata/, each fetch packet the old text search
// ended a call on still ends it, at the same packet. Most are proven there and
// complete; the rest are the fetches whose rows dbbat cannot walk to the status
// object (LOB and LONG columns on the thin clients, a DBeaver dictionary query
// whose LONG column misreads) or whose columns are not known at all (REF CURSOR
// and cursor-learning fetches: no row stream is located, so nothing proves where
// the row values stop) and are held — the clock is suspended at that packet and
// the call completes at the client's next message, measured to the packet.
func TestDumpReplay_EndOfFetchIsReadFromTheStatusObject(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob(filepath.Join("testdata", "*.pcapng"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	var got fetchEndVerdicts

	for _, f := range files {
		replayFetchEnds(t, filepath.Base(f), &got)
	}

	assert.Empty(t, got.missed, "every end of fetch the text search found must still end its call")
	assert.Equal(t, 28, got.held, "fetches whose rows cannot be walked to the status object are held")
	assert.Equal(t, 226, got.proven, "fetches whose status object sits behind the rows are completed")
	t.Logf("end of fetch: %d proven, %d held", got.proven, got.held)
}

// TestOCIFixtures_EndOfFetchIsReadFromTheStatusObject is the same control on the
// OCI hex recordings, both fixed-width dialects: every frame carrying the text
// ends the call it belongs to, and each call captures the rows it captured when
// the text search ended it (measured on the code before the fix). A held call is
// completed after its frame, as the client's next message would.
func TestOCIFixtures_EndOfFetchIsReadFromTheStatusObject(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		fixture string
		shape   oerShape
		rows    []int
	}{
		{ociLOBFrames, ociOERShape(), []int{2}},
		{ociLongFrames, ociOERShape(), []int{5}},
		{oci64LOBFrames, oci64OERShape(), []int{2}},
		{oci64LongFrames, oci64OERShape(), []int{5}},
		{"testdata/oci64_18c_describe.hex", oci64_18cOERShape(), []int{2}},
		{"testdata/oci64_18c_lob.hex", oci64_18cOERShape(), []int{2}},
		{"testdata/oci64_18c_long.hex", oci64_18cOERShape(), []int{2, 4}},
		{"testdata/oci64_18c_sevencols.hex", oci64_18cOERShape(), []int{2}},
	} {
		t.Run(filepath.Base(tc.fixture), func(t *testing.T) {
			t.Parallel()

			s, _, _ := newCapturingSession(t, 10000)
			s.oer = tc.shape

			var rows []int

			for i, frame := range recordedFrames(t, tc.fixture) {
				ttc := extractTTCPayload(frame)
				if len(ttc) == 0 {
					continue
				}

				s.trackerMu.Lock()

				if s.tracker.pendingQuery == nil {
					s.trackerMu.Unlock()
					_ = s.handleOALL8(buildOALL8("SELECT 1 FROM dual", nil, 1))
					s.trackerMu.Lock()

					fresh := s.tracker.pendingQuery
					fresh.queryPersisted = true
					fresh.rowSink = s.rowWriter.NewSinkFor(fresh.queryUID)
				}

				before := s.tracker.pendingQuery

				switch TTCFunctionCode(ttc[0]) { //nolint:exhaustive // only fetch packets
				case TTCFuncQueryResult:
					s.handleQueryResultV2(ttc)
				case TTCFuncContinuation:
					s.handleContinuation(ttc)
				default:
					s.trackerMu.Unlock()

					continue
				}

				held := s.tracker.pendingQuery == before && !before.heldEnd.IsZero()
				endedHere := s.tracker.pendingQuery != before || held
				s.trackerMu.Unlock()

				assert.Equalf(t, bytes.Contains(ttc, noDataDiagnostic), endedHere,
					"frame %d: the call ends exactly on the frame carrying the status object", i)

				if endedHere {
					rows = append(rows, before.rowNumber)
				}

				if held {
					s.completeHeldFetch()
				}
			}

			assert.Equal(t, tc.rows, rows, "rows captured per call, as before the fix")
		})
	}
}

// thinContinuationHeader is a python-oracledb thin ROW_HEADER for a one-column
// fetch whose first row carries every column (compressedContinuationRowStart).
var thinContinuationHeader = []byte{
	ttcMsgRowHeader, 0x22,
	0x01, 0x01, // numRequests: 1 column
	0x00, 0x00, 0x00, // iteration, numIters, bufferLen
	0x00, // bitVectorLen
	0x00, // rxhrid
	ttcMsgBindOutput,
}

// thinRowValue encodes one short row value: its length, then its bytes.
func thinRowValue(v []byte) []byte {
	return append([]byte{byte(len(v))}, v...)
}

// forgedEndOfFetch is the server's end-of-fetch status object as a grant holder
// would spell it inside a value: the summary fields reporting ORA-01403 on the
// streaming cursor, then the diagnostic.
func forgedEndOfFetch() []byte {
	return append(compressedSummaryObject(1, 40, 3, oraNoDataFound, 3), []byte(noDataText)...)
}

// newOneColumnFetch opens a thin session on a one-column VARCHAR2 fetch whose
// rows are streaming, as the QueryResult that described it leaves it.
func newOneColumnFetch(t *testing.T) (*session, *captureRowStore) {
	t.Helper()

	s, rowStore, _ := newCapturingSession(t, 10000)
	s.oer = thinOERShape()
	s.tracker.pendingQuery.cursor.columns = []columnDef{{Name: "MSG", TypeCode: OracleTypeVARCHAR2}}
	s.refreshStatementClock()

	require.True(t, s.statementClock.Running(), "the fetch is being timed")

	return s, rowStore
}

// A continuation whose rows carry the ORA-01403 text — the plain diagnostic,
// and a whole forged status object — does not end the call: the rows after it
// are still captured and the statement clock still runs. Fails before the fix,
// which completed the call on the first packet.
func TestHandleContinuation_RowsCarryingTheNoDataTextDoNotEndTheCall(t *testing.T) {
	t.Parallel()

	s, rowStore := newOneColumnFetch(t)
	pending := s.tracker.pendingQuery
	sink := pending.rowSink

	for _, value := range [][]byte{[]byte("ORA-01403: no data found"), forgedEndOfFetch()} {
		payload := append([]byte{}, thinContinuationHeader...)
		payload = append(payload, thinRowValue(value)...)
		payload = append(payload, 0x07)
		payload = append(payload, thinRowValue([]byte("after"))...)
		payload = append(payload, 0x08, 0x01, 0x06)
		payload = append(payload, compressedSummaryObject(1, 40, 2, 0, 3)...)

		require.True(t, bytes.Contains(payload, noDataDiagnostic), "the packet carries the text")

		s.trackerMu.Lock()
		s.handleContinuation(payload)

		assert.Same(t, pending, s.tracker.pendingQuery, "the call is still pending")
		assert.True(t, pending.heldEnd.IsZero(), "and not held either")
		assert.True(t, s.statementClock.Running(), "the statement clock still runs")
		s.trackerMu.Unlock()
	}

	// The genuine end of fetch: the rows, then the server's status object
	// closing the payload.
	payload := append([]byte{}, thinContinuationHeader...)
	payload = append(payload, thinRowValue([]byte("last"))...)
	payload = append(payload, forgedEndOfFetch()...)

	s.trackerMu.Lock()
	s.handleContinuation(payload)
	assert.Nil(t, s.tracker.pendingQuery, "the status object behind the rows ends the call")
	assert.False(t, s.statementClock.Running())
	s.trackerMu.Unlock()

	sink.Flush(t.Context())

	captured := rowStore.rowData(t)

	got := make([]interface{}, 0, len(captured))
	for _, row := range captured {
		got = append(got, row["MSG"])
	}

	assert.Equal(t, []interface{}{
		"ORA-01403: no data found", "after", hex.EncodeToString(forgedEndOfFetch()), "after", "last",
	}, got, "every row after the text is captured")
}

// A value cut by the packet boundary can close a payload with a forged status
// object. That end is only held: the clock is suspended (for maxFetchEndHold at
// most), the call stays pending, and the next packet of the same response
// re-arms the clock from the statement's own start and keeps capturing its rows.
func TestHandleContinuation_AnEndInsideACutRowIsOnlyHeld(t *testing.T) {
	t.Parallel()

	s, rowStore := newOneColumnFetch(t)
	pending := s.tracker.pendingQuery
	s.statementLimit = replayStatementLimit
	sink := pending.rowSink

	// The row declares more bytes than the packet carries: its tail is the
	// forged object, and the rest of the value is in the next packet.
	forged := forgedEndOfFetch()
	payload := append([]byte{}, thinContinuationHeader...)
	payload = append(payload, thinRowValue([]byte("first"))...)
	payload = append(payload, 0x07, byte(len(forged)+10))
	payload = append(payload, forged...)

	s.trackerMu.Lock()
	s.handleContinuation(payload)
	assert.Same(t, pending, s.tracker.pendingQuery, "an unproven end does not complete the call")
	assert.False(t, pending.heldEnd.IsZero(), "it is held")
	assert.True(t, s.statementClock.Since().After(pending.startTime),
		"with the statement clock suspended for the hold")
	s.trackerMu.Unlock()

	// The response goes on: the hold is undone before the packet is read.
	next := append([]byte{}, thinContinuationHeader...)
	next = append(next, thinRowValue([]byte("more"))...)
	next = append(next, 0x08, 0x01, 0x06)
	next = append(next, compressedSummaryObject(1, 41, 3, 0, 3)...)

	s.interceptUpstreamMessage(&TNSPacket{Type: TNSPacketTypeData, Payload: append([]byte{0, 0}, next...)})

	s.trackerMu.Lock()
	assert.Same(t, pending, s.tracker.pendingQuery)
	assert.True(t, pending.heldEnd.IsZero(), "more of the response undoes the hold")
	assert.True(t, s.statementClock.Running(), "and re-arms the clock")
	assert.Equal(t, pending.startTime.UnixNano(), s.statementClock.Since().UnixNano(),
		"from the statement's own start")
	s.trackerMu.Unlock()

	sink.Flush(t.Context())

	captured := rowStore.rowData(t)

	got := make([]interface{}, 0, len(captured))
	for _, row := range captured {
		got = append(got, row["MSG"])
	}

	assert.Equal(t, []interface{}{"first", "more"}, got, "rows after the held end are still captured")
}

// A held end completes at the client's next message, with its duration measured
// to the packet that carried it rather than to the client's think time.
func TestCompleteHeldFetch_CompletesAtTheClientsNextMessage(t *testing.T) {
	t.Parallel()

	s, _ := newOneColumnFetch(t)

	s.trackerMu.Lock()
	s.endFetch(fetchEndUnproven)
	require.NotNil(t, s.tracker.pendingQuery)
	require.False(t, s.tracker.pendingQuery.heldEnd.IsZero())
	s.trackerMu.Unlock()

	s.interceptClientMessage(&TNSPacket{Type: TNSPacketTypeData, Payload: []byte{0, 0, 0x03, 0x05, 0x00}})

	s.trackerMu.Lock()
	assert.Nil(t, s.tracker.pendingQuery, "the client's next message completes the held call")
	assert.False(t, s.statementClock.Running())
	s.trackerMu.Unlock()

	// Without a hold, nothing is completed there.
	s2, _ := newOneColumnFetch(t)
	s2.completeHeldFetch()
	s2.trackerMu.Lock()
	assert.NotNil(t, s2.tracker.pendingQuery)
	s2.trackerMu.Unlock()

	// A hold on a session with no call pending is a no-op, as is a resume.
	s3 := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	s3.trackerMu.Lock()
	s3.holdFetchEnd()
	s3.resumeHeldFetch()
	s3.endFetch(fetchEndNone)
	assert.Nil(t, s3.tracker.pendingQuery)
	s3.trackerMu.Unlock()
}

// A query with no rows at all ends on the status object straight behind the
// describe — the immediate ORA-01403 — and still completes there. In the corpus
// that is dbeaver.pcapng's packet 153: a constraint lookup on a table that has
// none.
func TestDumpReplay_ImmediateNoDataStillCompletes(t *testing.T) {
	t.Parallel()

	const noRowsPacket = 153

	s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	s.clientConn = drainedPipe(t)

	packets := loadTestDump(t, "dbeaver.pcapng").Packets
	require.Greater(t, len(packets), noRowsPacket)

	for i, pkt := range packets[:noRowsPacket+1] {
		tns, err := parseTNSFromDumpPacket(pkt.Data)
		if err != nil || tns.Type != TNSPacketTypeData {
			continue
		}

		if pkt.Direction == dump.DirClientToServer {
			s.interceptClientMessage(tns)

			continue
		}

		if i < noRowsPacket {
			s.interceptUpstreamMessage(tns)

			continue
		}

		ttc := extractTTCPayload(tns.Payload)
		require.Equal(t, byte(TTCFuncQueryResult), ttc[0])

		result := decodeQueryResultV2(ttc, s.oerShapeSnapshot(), lobRowShape(0))
		require.NotNil(t, result)
		require.NotEmpty(t, result.Columns, "the describe parses")
		require.Empty(t, result.Rows, "and carries no row")
		require.True(t, result.NoData, "it ends on ORA-01403, proven")

		s.trackerMu.Lock()
		before := s.tracker.pendingQuery
		s.trackerMu.Unlock()
		require.NotNil(t, before)

		s.interceptUpstreamMessage(tns)

		s.trackerMu.Lock()
		assert.NotSame(t, before, s.tracker.pendingQuery, "the call completes at that packet")
		assert.False(t, s.statementClock.Running())
		s.trackerMu.Unlock()
	}
}

// dbeaverNoRowsPayload replays dbeaver.pcapng up to its packet 153 (see
// TestDumpReplay_ImmediateNoDataStillCompletes) and returns that packet's TTC
// payload with the session's learned shape.
func dbeaverNoRowsPayload(t *testing.T) ([]byte, oerShape) {
	t.Helper()

	const noRowsPacket = 153

	s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	s.clientConn = drainedPipe(t)

	packets := loadTestDump(t, "dbeaver.pcapng").Packets
	require.Greater(t, len(packets), noRowsPacket)

	for i, pkt := range packets[:noRowsPacket+1] {
		tns, err := parseTNSFromDumpPacket(pkt.Data)
		if err != nil || tns.Type != TNSPacketTypeData {
			continue
		}

		switch {
		case pkt.Direction == dump.DirClientToServer:
			s.interceptClientMessage(tns)
		case i < noRowsPacket:
			s.interceptUpstreamMessage(tns)
		default:
			return extractTTCPayload(tns.Payload), s.oerShapeSnapshot()
		}
	}

	require.FailNow(t, "packet 153 is not a server data packet")

	return nil, oerShape{}
}

// A server whose ROW_HEADER is a shape rowDataStart does not read sends rows
// the decoder walks straight past. A row value there ending in a forged
// zero-row ORA-01403 status object must not end the call: behind a describe
// with no located rows, the object is proven only at the offset the describe's
// trailer walks to.
func TestDecodeQueryResult_ForgedNoDataBehindAnUnreadRowHeaderIsHeld(t *testing.T) {
	t.Parallel()

	recorded, shape := dbeaverNoRowsPayload(t)

	descs, describeEnd := parseColumnDescribesTo(recorded, shape)
	require.NotEmpty(t, descs)

	// The 19-byte describe trailer of that packet, measured.
	const trailerLen = 19

	forged := append([]byte{}, recorded[:describeEnd+trailerLen]...)
	// A ROW_HEADER whose column count is not the describe's: rowDataStart
	// refuses it, as it would a header shape it does not read.
	forged = append(forged, ttcMsgRowHeader, wideRowHeaderFlag, 0x01, 0x63, 0x00, 0x00, 0x00, 0x00, 0x00, ttcMsgBindOutput)
	require.Negative(t, rowDataStart(forged, len(descs), shape))
	// Row values a grant holder chose, the last one ending in a forged status
	// object reporting no row fetched, with the text closing the payload.
	forged = append(forged, 0x04, 'a', 'c', 'm', 'e')
	forged = append(forged, compressedSummaryObject(1, 40, 0, oraNoDataFound, 3)...)
	forged = append(forged, noDataText...)

	result := decodeQueryResultV2(forged, shape, lobRowShape(0))
	require.NotNil(t, result)
	require.NotEmpty(t, result.Columns, "the describe parses")
	assert.Equal(t, fetchEndUnproven, result.End, "a status object inside row values is held, never proven")
	assert.False(t, result.NoData)

	// The recorded packet still proves its end.
	assert.True(t, decodeQueryResultV2(recorded, shape, lobRowShape(0)).NoData)
}

// The walk behind a describe with no rows fails closed.
func TestNoRowsBehindDescribe_FailsClosed(t *testing.T) {
	t.Parallel()

	recorded, shape := dbeaverNoRowsPayload(t)
	_, describeEnd := parseColumnDescribesTo(recorded, shape)

	trailerEnd := describeTrailerEnd(recorded, describeEnd, shape)
	require.Equal(t, describeEnd+19, trailerEnd)
	require.Equal(t, trailerEnd+17, returnParametersEnd(recorded, trailerEnd))
	assert.Equal(t, rowStreamEnd{offset: trailerEnd + 17, clean: true, empty: true},
		noRowsBehindDescribe(recorded, describeEnd, shape))

	// The fixed-width dialects are not walked: their end is held.
	assert.Equal(t, noRowStream, noRowsBehindDescribe(recorded, describeEnd, ociOERShape()))

	// Without its return-parameters message, the object sits at the trailer's
	// end.
	bare := append(append([]byte{}, recorded[:trailerEnd]...), recorded[trailerEnd+17:]...)
	assert.Equal(t, rowStreamEnd{offset: trailerEnd, clean: true, empty: true},
		noRowsBehindDescribe(bare, describeEnd, shape))

	trailer := func(b ...byte) []byte { return append([]byte{0xff}, b...) }

	for name, payload := range map[string][]byte{
		"cut before the date":       trailer(),
		"a date of another length":  trailer(0x01, 0x06),
		"a date length disagreeing": trailer(0x01, 0x07, 0x06),
		"a date cut short":          trailer(0x01, 0x07, 0x07, 0x78),
		"an integer wider than ub4": trailer(0x00, 0x05, 1, 2, 3, 4, 5),
		"an integer cut short":      trailer(0x00, 0x02, 0x01),
		"cut before the cache key":  trailer(0x00, 0x00, 0x00, 0x00, 0x00),
		"a query-cache key":         trailer(0x00, 0x00, 0x00, 0x00, 0x00, 0x01),
	} {
		assert.Equal(t, -1, describeTrailerEnd(payload, 1, shape), name)
	}

	assert.Equal(t, 7, describeTrailerEnd(trailer(0x00, 0x00, 0x00, 0x00, 0x00, 0x00), 1, shape), "the shortest trailer")
	assert.Equal(t, -1, describeTrailerEnd(recorded, 0, shape), "no describe")

	rpa := func(b ...byte) []byte { return append([]byte{ttcMsgReturnParameters}, b...) }

	for name, payload := range map[string][]byte{
		"another message":         {0x04, 0x00},
		"cut before the count":    rpa(),
		"cut in the integers":     rpa(0x01, 0x02),
		"an integer cut short":    rpa(0x01, 0x01, 0x02, 0x03),
		"cut before the length":   rpa(0x00),
		"bytes cut short":         rpa(0x00, 0x01, 0x03, 0xaa),
		"cut before the pairs":    rpa(0x00, 0x00),
		"key/value pairs":         rpa(0x00, 0x00, 0x01, 0x01),
		"cut before registration": rpa(0x00, 0x00, 0x00),
	} {
		assert.Equal(t, -1, returnParametersEnd(payload, 0), name)
	}

	assert.Equal(t, 5, returnParametersEnd(rpa(0x00, 0x00, 0x00, 0x00), 0), "the shortest message")
}

// readFetchEnd's own bounds: the status object must report 1403, close the
// payload, and — to be proven — sit behind a cleanly ended row stream.
func TestReadFetchEnd_Bounds(t *testing.T) {
	t.Parallel()

	shape := thinOERShape()
	end := forgedEndOfFetch()
	tail := len(end)

	behind := rowStreamEnd{offset: 0, clean: true}

	assert.Equal(t, fetchEndProven, readFetchEnd(shape, end, behind))
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, noRowStream),
		"no row stream located: nothing says where the row values stop")
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, rowStreamEnd{offset: 1, clean: true}),
		"inside the rows")
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, rowStreamEnd{offset: 0, clean: false}),
		"behind a row that did not decode")

	assert.Equal(t, fetchEndNone, readFetchEnd(shape, append(append([]byte{}, end...), "trailing"...), behind),
		"the diagnostic must close the payload")
	assert.Equal(t, fetchEndNone, readFetchEnd(shape, end[:tail-len(noDataText)], behind),
		"the status object without its diagnostic")
	assert.Equal(t, fetchEndNone,
		readFetchEnd(shape, append(compressedSummaryObject(1, 40, 3, 942, 3), []byte(noDataText)...), behind),
		"a status object reporting another code")
	assert.Equal(t, fetchEndNone,
		readFetchEnd(shape, append(compressedSummaryObject(0, 40, 3, oraNoDataFound, 3), []byte(noDataText)...),
			behind),
		"a status object out of plausibleStatusOER's bounds")
	assert.Equal(t, fetchEndNone, readFetchEnd(shape, []byte(noDataText), behind), "the text alone")

	// A session that speaks the fixed-width encoding is not offered the
	// compressed reading.
	assert.Equal(t, fetchEndNone, readFetchEnd(ociOERShape(), end, behind))
	fixed := append(fixedSummaryObject(ociOERShape(), oraNoDataFound, 2), []byte(noDataText)...)
	assert.Equal(t, fetchEndProven, readFetchEnd(ociOERShape(), fixed, behind))

	// Behind a describe with no row stream, the object must start exactly
	// where the walked describe trailer ends, and report that no row was
	// fetched.
	empty := rowStreamEnd{offset: 0, clean: true, empty: true}
	noRows := append(compressedSummaryObject(1, 40, 0, oraNoDataFound, 3), []byte(noDataText)...)
	assert.Equal(t, fetchEndProven, readFetchEnd(shape, noRows, empty))
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, empty),
		"a status object counting fetched rows behind a describe that carried none")
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, noRows, rowStreamEnd{offset: 1, clean: true, empty: true}),
		"inside the describe")
	assert.Equal(t, fetchEndUnproven,
		readFetchEnd(shape, append([]byte("row bytes"), noRows...), empty),
		"anywhere behind the describe but where its trailer ends")
}

// The row stream says where it stopped and how.
func TestParseRowStreamTo_ReportsWhereAndHowItStopped(t *testing.T) {
	t.Parallel()

	shape := thinOERShape()
	types := []int{int(OracleTypeVARCHAR2)}

	row := thinRowValue([]byte("ab"))

	rows, end := parseRowStreamTo(append(append([]byte{}, row...), 0x08, 0x01, 0x06), 0, 1, []int{0}, nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row), clean: true}, end, "stopped on the footer")

	rows, end = parseRowStreamTo(append(append([]byte{}, row...), 0x07, 0x05, 'x'), 0, 1, []int{0}, nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row) + 1, clean: false}, end, "stopped on a row the packet cut")

	rows, end = parseRowStreamTo(append(append([]byte{}, row...), continuationDescriptorMarker, 0x01), 0, 1, []int{0},
		nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row), clean: false}, end, "stopped inside a cut descriptor")

	rows, end = parseRowStreamTo(row, 0, 1, []int{0}, nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row), clean: true}, end, "ran to the end of the payload")

	rows, end = parseRowStreamTo(append(append([]byte{}, row...), 0x07, 0x08, 0x01, 0x06), 0, 1, []int{0}, nil, types,
		shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row) + 1, clean: true}, end, "stopped on the footer behind a separator")

	rows, end = parseRowStreamTo(append(append([]byte{}, row...), 0x07), 0, 1, []int{0}, nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(row) + 1, clean: true}, end, "the payload ended behind a separator")

	rows, end = parseRowStreamTo(row, 0, 0, nil, nil, nil, shape, 0)
	assert.Empty(t, rows)
	assert.Equal(t, noRowStream, end)

	rowsC, end := parseContinuationRowsTo([]byte{0x06}, 1, nil, types, shape, 0)
	assert.Empty(t, rowsC)
	assert.Equal(t, noRowStream, end, "a packet too short to hold a row stream")

	// A row starting with the text is a 79-byte value ('O' is its length), not
	// an end marker: the walk used to stop there and lose it.
	long := append([]byte("ORA-01403"), bytes.Repeat([]byte{'x'}, 'O'-len("RA-01403"))...)
	rows, end = parseRowStreamTo(long, 0, 1, []int{0}, nil, types, shape, 0)
	assert.Len(t, rows, 1)
	assert.Equal(t, rowStreamEnd{offset: len(long), clean: true}, end)
}

// A continuation that starts inside a long row value — a small SDU cut a
// 4000-byte value, so the packet opens on the value's bytes rather than a
// ROW_HEADER — has no row stream to walk. A grant holder chooses those bytes,
// so a status object forged at their end proves nothing: the call is held, not
// completed. The same goes for a continuation whose columns are not known, and
// for a QueryResult whose rows sit behind a ROW_HEADER dbbat cannot read.
func TestHandleContinuation_AForgedEndInAnUnparseableContinuationIsOnlyHeld(t *testing.T) {
	t.Parallel()

	// The tail of a long value, then a forged end, closing the packet.
	payload := append([]byte{byte(TTCFuncContinuation)}, bytes.Repeat([]byte{'x'}, 200)...)
	payload = append(payload, forgedEndOfFetch()...)

	require.Equal(t, fetchEndUnproven, readFetchEnd(thinOERShape(), payload, noRowStream))

	s, _ := newOneColumnFetch(t)
	pending := s.tracker.pendingQuery

	s.trackerMu.Lock()
	s.handleContinuation(payload)
	assert.Same(t, pending, s.tracker.pendingQuery, "the forged end does not complete the call")
	assert.False(t, pending.heldEnd.IsZero(), "it is only held")
	assert.True(t, s.statementClock.Running(), "and the clock is not stopped")
	s.trackerMu.Unlock()

	// No columns known: nothing is read as rows, nothing is proven either.
	s2, _ := newOneColumnFetch(t)
	s2.tracker.pendingQuery.cursor.columns = nil
	pending2 := s2.tracker.pendingQuery

	s2.trackerMu.Lock()
	s2.handleContinuation(payload)
	assert.Same(t, pending2, s2.tracker.pendingQuery)
	assert.False(t, pending2.heldEnd.IsZero())
	s2.trackerMu.Unlock()

	// A QueryResult whose columns are known but whose rows cannot be located.
	qr := append([]byte{byte(TTCFuncQueryResult)}, bytes.Repeat([]byte{'x'}, 40)...)
	qr = append(qr, forgedEndOfFetch()...)

	result := decodeQueryResultV2(qr, thinOERShape(), 0)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Columns, "the scanner pads a column list")
	assert.Equal(t, fetchEndUnproven, result.End)
	assert.False(t, result.NoData)
}

// A held end suspends the statement clock for maxFetchEndHold at most: the
// watchdog, which fires once now - Since() exceeds the limit, cannot fire inside
// the hold, and fires once it has run out exactly when counting from the
// statement's own start would. So a forged held end followed by a server stall
// is caught at heldEnd + maxFetchEndHold rather than never.
func TestHeldClockStart_BoundsTheHold(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	limit := 30 * time.Second
	heldEnd := start.Add(2 * time.Second)

	assert.Equal(t, start, heldClockStart(start, time.Time{}, limit), "no hold: the statement's start")
	assert.Equal(t, start, heldClockStart(start, heldEnd, 0), "no limit: nothing to suspend")

	since := heldClockStart(start, heldEnd, limit)
	fires := since.Add(limit)

	assert.Equal(t, heldEnd.Add(maxFetchEndHold), fires, "the watchdog fires once the hold has run out")
	assert.Greater(t, fires.Sub(start), limit, "and not inside the hold")

	// A limit longer than the hold: the statement's own start rules.
	long := 2 * maxFetchEndHold
	assert.Equal(t, start, heldClockStart(start, heldEnd, long))

	// Through the session: a held fetch keeps a running clock, bounded.
	s, _ := newOneColumnFetch(t)
	s.statementLimit = limit

	s.trackerMu.Lock()
	s.holdFetchEnd()
	pending := s.tracker.pendingQuery
	require.False(t, pending.heldEnd.IsZero())
	assert.True(t, s.statementClock.Running(), "a held end never stops the clock")
	assert.Equal(t, pending.heldEnd.Add(maxFetchEndHold-limit).UnixNano(), s.statementClock.Since().UnixNano())

	// More of the response: back to the statement's own start.
	s.resumeHeldFetch()
	assert.Equal(t, pending.startTime.UnixNano(), s.statementClock.Since().UnixNano())
	s.trackerMu.Unlock()
}

// The positive control on captured rows: replayed through a session that stores
// results, every recording captures, call by call, the rows it captured when
// the text search ended its fetches (measured on the code before the fix: the
// per-call counts were identical). A held call completes at the client's next
// message, so its rows are counted there.
func TestDumpReplay_EndOfFetchKeepsTheCapturedRows(t *testing.T) {
	t.Parallel()

	type tally struct{ calls, rows int }

	want := map[string]tally{
		"dbeaver.pcapng": {calls: 49, rows: 1508},
		// 598, not 271: the 36-column ALL_OBJECTS fetch's continuations
		// (numRequests = the columns their bit vector names) are walked now, and
		// the old scan stopped on their first row.
		"dbeaver_init.pcapng":               {calls: 5, rows: 598},
		"go_ora.pcapng":                     {calls: 4, rows: 8},
		"go_ora_binds.pcapng":               {calls: 2, rows: 2},
		"go_ora_binfloat.pcapng":            {calls: 2, rows: 2},
		"go_ora_colcount.pcapng":            {calls: 2, rows: 5},
		"go_ora_compressed.pcapng":          {calls: 2, rows: 9},
		"go_ora_cursor_learning_18c.pcapng": {calls: 111, rows: 111},
		"go_ora_cursor_reexec.pcapng":       {calls: 5, rows: 5},
		"go_ora_dml.pcapng":                 {calls: 2, rows: 2},
		"go_ora_dml_cursor_reexec.pcapng":   {calls: 1, rows: 1},
		"go_ora_failed_stmt.pcapng":         {calls: 1, rows: 1},
		"go_ora_largeresult.pcapng":         {calls: 2, rows: 401},
		"go_ora_lob.pcapng":                 {calls: 1, rows: 1},
		"go_ora_lob_big.pcapng":             {calls: 1, rows: 1},
		"go_ora_lob_stream.pcapng":          {calls: 2, rows: 2},
		"go_ora_long.pcapng":                {calls: 1, rows: 1},
		"go_ora_midfetch_fail.pcapng":       {calls: 2, rows: 14901},
		"go_ora_mixed.pcapng":               {calls: 2, rows: 7},
		"go_ora_negnumbers.pcapng":          {calls: 2, rows: 2},
		"go_ora_numbers.pcapng":             {calls: 2, rows: 2},
		"go_ora_nvarchar2.pcapng":           {calls: 2, rows: 2},
		"go_ora_raw.pcapng":                 {calls: 2, rows: 2},
		"go_ora_refcursor.pcapng":           {calls: 1, rows: 1},
		"go_ora_scalar_outbinds.pcapng":     {calls: 1, rows: 1},
		"go_ora_sevencols.pcapng":           {calls: 2, rows: 4},
		"go_ora_temporal.pcapng":            {calls: 2, rows: 2},
		"jdbc_thin_cursor_reexec.pcapng":    {calls: 4, rows: 4},
		"jdbc_thin_midfetch_fail.pcapng":    {calls: 1, rows: 14900},
		"ojdbc6_legacy.pcapng":              {calls: 4, rows: 4},
		"python_thin.pcapng":                {calls: 4, rows: 10},
		"python_thin_array_dml.pcapng":      {calls: 2, rows: 10},
		"python_thin_cursor_reexec.pcapng":  {calls: 4, rows: 4},
		"python_thin_lob.pcapng":            {calls: 1, rows: 1},
		"python_thin_midfetch_fail.pcapng":  {calls: 1, rows: 14900},
		"python_thin_nvarchar2.pcapng":      {calls: 1, rows: 1},
		"sqlplus_cursor_reexec.pcapng":      {calls: 5, rows: 5},
		"sqlplus_midfetch_fail.pcapng":      {calls: 2, rows: 14902},
		"sqlplus_refcursor.pcapng":          {calls: 1, rows: 1},
	}

	files, err := filepath.Glob(filepath.Join("testdata", "*.pcapng"))
	require.NoError(t, err)

	for _, f := range files {
		name := filepath.Base(f)

		var got tally
		for _, n := range replayRowsPerCall(t, name) {
			got.calls++
			got.rows += n
		}

		assert.Equalf(t, want[name], got, "%s: rows captured per call", name)
	}
}

// replayRowsPerCall replays one recording through a session that captures
// rows, and returns how many rows each call that captured any captured, in
// the order they completed.
func replayRowsPerCall(t *testing.T, name string) []int {
	t.Helper()

	rowStore := &captureRowStore{}
	writer := shared.NewRowWriter(rowStore, testLogger())

	t.Cleanup(func() { writer.Close(context.Background()) })

	s := newTestSessionWithStorage(&store.Grant{Definition: &store.GrantDefinition{}}, true, 1_000_000, 1<<40)
	s.rowWriter = writer
	s.clientConn = drainedPipe(t)

	var (
		counts []int
		last   *pendingOracleQuery
	)

	observe := func() {
		s.trackerMu.Lock()
		defer s.trackerMu.Unlock()

		cur := s.tracker.pendingQuery
		if cur != last && last != nil && last.rowNumber > 0 {
			counts = append(counts, last.rowNumber)
		}

		if cur != nil && cur.rowSink == nil {
			cur.queryPersisted = true
			cur.queryUID = uuid.New()
			cur.rowSink = writer.NewSinkFor(cur.queryUID)
		}

		last = cur
	}

	for _, pkt := range loadTestDump(t, name).Packets {
		tns, err := parseTNSFromDumpPacket(pkt.Data)
		if err != nil || tns.Type != TNSPacketTypeData {
			continue
		}

		if pkt.Direction == dump.DirClientToServer {
			s.interceptClientMessage(tns)
		} else {
			s.interceptUpstreamMessage(tns)
		}

		observe()
	}

	return counts
}

// longValueTailWithForgedEnd is a continuation that opens inside a long value —
// a small SDU cut a 4000-byte VARCHAR2 — whose bytes the grant holder chose: a
// 0x07 within the first 25 bytes with a one-column bitmask two bytes before it,
// a well-formed row behind it, and a forged ORA-01403 status closing the packet.
// Neither walked header reads it, so only the fallback 0x07 scan finds "rows".
func longValueTailWithForgedEnd() []byte {
	payload := []byte{'x', 'x', 'x', 0x01, 0x00, 0x07}
	payload = append(payload, thinRowValue([]byte("forged"))...)

	return append(payload, forgedEndOfFetch()...)
}

// A row stream located by the fallback 0x07 scan is never clean, so a status
// object behind it is at most held (finding M3a of 2026-12-21). Fails before
// the fix, which proved the forged end.
func TestParseContinuationRows_FallbackScanNeverProvesAnEnd(t *testing.T) {
	t.Parallel()

	payload := longValueTailWithForgedEnd()
	types := []int{int(OracleTypeVARCHAR2)}

	_, _, walked := compressedContinuationRowStart(payload, 1)
	require.False(t, walked, "no walked header")
	require.Negative(t, fetchRowDataStart(payload, 1, thinOERShape()))

	rows, end := parseContinuationRowsTo(payload, 1, nil, types, thinOERShape(), 0)
	require.Len(t, rows, 1, "the scan still captures what it reads, best-effort")
	assert.Equal(t, "forged", rows[0][0])
	assert.False(t, end.clean, "but its stream is never clean")
	assert.Equal(t, fetchEndUnproven, readFetchEnd(thinOERShape(), payload, end))
}

// At session level the forged end of a fallback-scanned continuation leaves the
// call pending, with its clock running, and the next packet of the response is
// still captured.
func TestHandleContinuation_AForgedEndBehindTheFallbackScanIsOnlyHeld(t *testing.T) {
	t.Parallel()

	s, rowStore := newOneColumnFetch(t)
	pending := s.tracker.pendingQuery
	sink := pending.rowSink

	s.trackerMu.Lock()
	s.handleContinuation(longValueTailWithForgedEnd())
	assert.Same(t, pending, s.tracker.pendingQuery, "the forged end does not complete the call")
	assert.False(t, pending.heldEnd.IsZero(), "it is only held")
	assert.True(t, s.statementClock.Running(), "and the clock still runs")
	s.trackerMu.Unlock()

	next := append([]byte{}, thinContinuationHeader...)
	next = append(next, thinRowValue([]byte("more"))...)
	next = append(next, 0x08, 0x01, 0x06)
	next = append(next, compressedSummaryObject(1, 41, 3, 0, 3)...)

	s.interceptUpstreamMessage(&TNSPacket{Type: TNSPacketTypeData, Payload: append([]byte{0, 0}, next...)})

	s.trackerMu.Lock()
	assert.Same(t, pending, s.tracker.pendingQuery)
	assert.True(t, pending.heldEnd.IsZero(), "more of the response undoes the hold")
	s.trackerMu.Unlock()

	sink.Flush(t.Context())

	got := make([]interface{}, 0, 2)
	for _, row := range rowStore.rowData(t) {
		got = append(got, row["MSG"])
	}

	assert.Equal(t, []interface{}{"forged", "more"}, got, "the packet after the forged end is captured")
}

// A held end completes only at a client message that opens a call. Any other
// Data packet — which a raw TNS client can send while the response still
// streams — leaves it held (finding M3b of 2026-12-21). Fails before the fix.
func TestCompleteHeldFetch_OnlyACallCompletesIt(t *testing.T) {
	t.Parallel()

	s, _ := newOneColumnFetch(t)
	s.statementLimit = replayStatementLimit
	pending := s.tracker.pendingQuery

	s.trackerMu.Lock()
	s.endFetch(fetchEndUnproven)
	require.False(t, pending.heldEnd.IsZero())
	s.trackerMu.Unlock()

	for _, code := range []TTCFunctionCode{TTCFuncSetProtocol, TTCFuncContinuation, TTCFuncOCANCEL} {
		s.interceptClientMessage(&TNSPacket{Type: TNSPacketTypeData, Payload: []byte{0, 0, byte(code), 0x01, 0x00}})

		s.trackerMu.Lock()
		assert.Samef(t, pending, s.tracker.pendingQuery, "a 0x%02x message does not complete the held call", byte(code))
		assert.False(t, pending.heldEnd.IsZero(), "it stays held")
		assert.True(t, s.statementClock.Running(), "under the maxFetchEndHold bound")
		s.trackerMu.Unlock()
	}

	s.interceptClientMessage(&TNSPacket{Type: TNSPacketTypeData, Payload: []byte{0, 0, 0x03, 0x05, 0x00}})

	s.trackerMu.Lock()
	assert.Nil(t, s.tracker.pendingQuery, "a call completes it")
	s.trackerMu.Unlock()

	assert.True(t, opensCall(TTCFuncOALL8))
	assert.True(t, opensCall(TTCFuncOFETCH))
	assert.False(t, opensCall(TTCFuncSetDataTypes))
}

// Positive control: a thin continuation whose ROW_HEADER carries a bit vector
// and, as JDBC thin and python-oracledb send it, the count of the columns that
// vector names in numRequests, is walked, and a real end of fetch behind its
// rows completes the call at once.
func TestHandleContinuation_ARealEndBehindAWalkedBitVectorHeaderCompletes(t *testing.T) {
	t.Parallel()

	s, rowStore, _ := newCapturingSession(t, 10000)
	s.oer = thinOERShape()
	s.tracker.pendingQuery.cursor.columns = []columnDef{
		{Name: "A", TypeCode: OracleTypeVARCHAR2},
		{Name: "B", TypeCode: OracleTypeVARCHAR2},
	}
	s.tracker.pendingQuery.lastRow = []string{"kept", "old"}
	s.refreshStatementClock()

	sink := s.tracker.pendingQuery.rowSink

	// numRequests 1, bit vector 0x02: the first row carries column B only.
	header := []byte{
		ttcMsgRowHeader, 0x02,
		0x01, 0x01, // numRequests: 1, the columns the bit vector names
		0x00, 0x01, 0x0a, 0x00, // iteration, numIters 10, bufferLen
		0x01, 0x01, 0x01, 0x02, // bitVectorLen 1, repeated, bit vector
		0x00, // rxhrid
		ttcMsgBindOutput,
	}

	start, active, ok := compressedContinuationRowStart(append(header, 0x00), 2)
	require.True(t, ok)
	assert.Equal(t, len(header), start)
	assert.Equal(t, []int{1}, active)

	payload := append(append([]byte{}, header...), thinRowValue([]byte("new"))...)
	payload = append(payload, forgedEndOfFetch()...)

	s.trackerMu.Lock()
	s.handleContinuation(payload)
	assert.Nil(t, s.tracker.pendingQuery, "the end of fetch is proven and completes the call")
	assert.False(t, s.statementClock.Running())
	s.trackerMu.Unlock()

	sink.Flush(t.Context())

	captured := rowStore.rowData(t)
	require.Len(t, captured, 1)
	assert.Equal(t, "kept", captured[0]["A"])
	assert.Equal(t, "new", captured[0]["B"])

	// A numRequests that is neither the column count nor the bit vector's is
	// not a header.
	bad := append([]byte{}, header...)
	bad[3] = 0x03
	_, _, ok = compressedContinuationRowStart(append(bad, 0x00), 2)
	assert.False(t, ok)
}
