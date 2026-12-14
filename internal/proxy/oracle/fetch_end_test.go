package oracle

import (
	"bytes"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/dump"
	"github.com/fclairamb/dbbat/internal/store"
)

// End of fetch is read off the server's ORA-01403 status object, behind the
// rows, never off the text "ORA-01403" alone (readFetchEnd). The text used to be
// searched for anywhere in a QueryResult or continuation payload, so a grant
// holder ending a value with it — `SELECT 'ORA-01403' FROM dual`, or a stored
// row carrying it — completed their own call while the server was still
// streaming: the statement clock stopped, row capture stopped with
// results_truncated unset, and the mid-stream limit check was skipped.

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
// held call completes at the client's next message.
func replayFetchEnds(t *testing.T, name string, got *fetchEndVerdicts) {
	t.Helper()

	s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})
	s.clientConn = drainedPipe(t)

	var held *pendingOracleQuery

	for i, pkt := range loadTestDump(t, name).Packets {
		tns, err := parseTNSFromDumpPacket(pkt.Data)
		if err != nil || tns.Type != TNSPacketTypeData {
			continue
		}

		if pkt.Direction == dump.DirClientToServer {
			s.interceptClientMessage(tns)

			if held != nil {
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
		clockRunning := s.statementClock.Running()
		s.trackerMu.Unlock()

		carriesText := bytes.Contains(ttc, noDataDiagnostic)

		switch {
		case completed && carriesText:
			got.proven++
		case isHeld && carriesText:
			got.held++

			assert.Falsef(t, clockRunning, "%s #%d: a held end of fetch stops the statement clock", name, i)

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
// whose LONG column misreads) and are held — the clock stops at that packet and
// the row completes at the client's next message, measured to the packet.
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
	assert.Equal(t, 12, got.held, "fetches whose rows cannot be walked to the status object are held")
	assert.Positive(t, got.proven)
	t.Logf("end of fetch: %d proven, %d held", got.proven, got.held)
}

// TestOCIFixtures_EndOfFetchIsReadFromTheStatusObject is the same control on the
// OCI hex recordings, both fixed-width dialects: every frame carrying the text
// ends the call it belongs to.
func TestOCIFixtures_EndOfFetchIsReadFromTheStatusObject(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		fixture string
		shape   oerShape
	}{
		{ociLOBFrames, ociOERShape()},
		{ociLongFrames, ociOERShape()},
		{oci64LOBFrames, oci64OERShape()},
		{oci64LongFrames, oci64OERShape()},
		{"testdata/oci64_18c_describe.hex", oci64_18cOERShape()},
		{"testdata/oci64_18c_lob.hex", oci64_18cOERShape()},
		{"testdata/oci64_18c_long.hex", oci64_18cOERShape()},
		{"testdata/oci64_18c_sevencols.hex", oci64_18cOERShape()},
	} {
		t.Run(filepath.Base(tc.fixture), func(t *testing.T) {
			t.Parallel()

			s, _, _ := newCapturingSession(t, 10000)
			s.oer = tc.shape

			ended := 0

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

				endedHere := s.tracker.pendingQuery != before || !before.heldEnd.IsZero()
				s.trackerMu.Unlock()

				assert.Equalf(t, bytes.Contains(ttc, noDataDiagnostic), endedHere,
					"frame %d: the call ends exactly on the frame carrying the status object", i)

				if endedHere {
					ended++
				}
			}

			assert.Positive(t, ended)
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
// object. That end is only held: the clock stops, the call stays pending, and
// the next packet of the same response re-arms the clock from the statement's
// own start and keeps capturing its rows.
func TestHandleContinuation_AnEndInsideACutRowIsOnlyHeld(t *testing.T) {
	t.Parallel()

	s, rowStore := newOneColumnFetch(t)
	pending := s.tracker.pendingQuery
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
	assert.False(t, s.statementClock.Running(), "with the statement clock stopped")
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

// readFetchEnd's own bounds: the status object must report 1403, close the
// payload, and — to be proven — sit behind a cleanly ended row stream.
func TestReadFetchEnd_Bounds(t *testing.T) {
	t.Parallel()

	shape := thinOERShape()
	end := forgedEndOfFetch()
	tail := len(end)

	assert.Equal(t, fetchEndProven, readFetchEnd(shape, end, noRowStream))
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, rowStreamEnd{offset: 1, clean: true}),
		"inside the rows")
	assert.Equal(t, fetchEndUnproven, readFetchEnd(shape, end, rowStreamEnd{offset: 0, clean: false}),
		"behind a row that did not decode")

	assert.Equal(t, fetchEndNone, readFetchEnd(shape, append(append([]byte{}, end...), "trailing"...), noRowStream),
		"the diagnostic must close the payload")
	assert.Equal(t, fetchEndNone, readFetchEnd(shape, end[:tail-len(noDataText)], noRowStream),
		"the status object without its diagnostic")
	assert.Equal(t, fetchEndNone,
		readFetchEnd(shape, append(compressedSummaryObject(1, 40, 3, 942, 3), []byte(noDataText)...), noRowStream),
		"a status object reporting another code")
	assert.Equal(t, fetchEndNone,
		readFetchEnd(shape, append(compressedSummaryObject(0, 40, 3, oraNoDataFound, 3), []byte(noDataText)...),
			noRowStream),
		"a status object out of plausibleStatusOER's bounds")
	assert.Equal(t, fetchEndNone, readFetchEnd(shape, []byte(noDataText), noRowStream), "the text alone")

	// A session that speaks the fixed-width encoding is not offered the
	// compressed reading.
	assert.Equal(t, fetchEndNone, readFetchEnd(ociOERShape(), end, noRowStream))
	fixed := append(fixedSummaryObject(ociOERShape(), oraNoDataFound, 2), []byte(noDataText)...)
	assert.Equal(t, fetchEndProven, readFetchEnd(ociOERShape(), fixed, noRowStream))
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
