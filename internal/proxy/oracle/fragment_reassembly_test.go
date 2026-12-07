package oracle

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// The wire facts this file is written against, all measured on the capture of
// the 2026-08-31 incident (connection 01a0585d-3486-724d-b769-1002c52ddcf2):
//
//   - the client fills each TNS Data packet to the negotiated SDU — 8192 bytes
//     including the 8-byte TNS header and the 2-byte data flags — and the last
//     fragment of a message is whatever is left;
//   - only the first fragment carries the TTC op header (`11 69` close-cursors
//     with `03 5e <exec>` stapled behind it); the continuation is raw
//     statement bytes behind the same header and data-flags prefix;
//   - the exec header declares the statement's byte length, and that length
//     (9214 in the incident) is what says the message does not fit its packet.
const testSDU = 8192

// oracleSDUFragment is the TTC payload size of a full first fragment: the SDU
// minus the TNS header and the data-flags prefix the probe writes.
const oracleSDUFragment = testSDU - tnsHeaderSize - ttcDataFlagsSize

// encodeCompressedInt encodes n the way TTC does — a byte count followed by the
// big-endian value — which is what execSQLLength reads for a statement longer
// than 255 bytes. buildPiggybackExec's single-byte spelling cannot express one.
func encodeCompressedInt(n int) []byte {
	if n == 0 {
		return []byte{0x00}
	}

	var digits []byte

	for v := n; v > 0; v >>= 8 {
		digits = append([]byte{byte(v & 0xff)}, digits...)
	}

	return append([]byte{byte(len(digits))}, digits...)
}

// buildLongPiggybackExec is buildPiggybackExec for a statement past 255 bytes:
// same header walk, with the declared length spelled as a multi-byte compressed
// int.
func buildLongPiggybackExec(sql string) []byte {
	out := make([]byte, 0, 64+len(sql))
	out = append(out, byte(TTCFuncPiggyback), PiggybackSubExecSQL, 0x00)
	out = append(out, 0x02, 0x81, 0x21) // options
	out = append(out, 0x00)             // cursor id 0
	out = append(out, 0x01)             // the cursor-id-is-zero flag
	out = append(out, encodeCompressedInt(len(sql))...)
	out = append(out, 0x01, 0x01, 0x0d)
	out = append(out, make([]byte, 24)...)
	out = append(out, sql...)
	out = append(out, 0x00, 0x00)

	return out
}

// buildLongJDBCExec is the incident's frame shape: a close-cursors list that
// walks (so the call is nameable and a refusal can be answered with an OER),
// with the real execute stapled behind it.
func buildLongJDBCExec(sql string) []byte {
	// 11 69 <seq> 00 | 01 pointer | 01 01 count=1 | 01 02 id=2 — the same
	// walkable list buildJDBCExec uses.
	closes := []byte{byte(TTCFuncOFETCH), execSubOpJDBC, 0x07, 0x00, 0x01, 0x01, 0x01, 0x01, 0x02}
	exec := buildLongPiggybackExec(sql)

	frame := make([]byte, 0, len(closes)+len(exec))
	frame = append(frame, closes...)

	return append(frame, exec...)
}

// mergeStatementBytes is the size mergeStatement generates up to: comfortably
// past one SDU-sized fragment, so the tail row always lands in a continuation.
const mergeStatementBytes = 9000

// mergeStatement builds a statement of the shape the incident produced: a
// generated MERGE whose literal values carry French labels, so the text is
// UTF-8 with accents past the first fragment and carries no dynamic SQL at all.
// tail is appended as the last row's label, which is where a test puts the thing
// the gate must see beyond the fragment boundary.
func mergeStatement(tail string) string {
	var b strings.Builder

	b.WriteString("MERGE INTO attribut_propriete d\nUSING (\n  SELECT 1 AS num_attr, 'Surface Pièce' AS lib FROM dual\n")

	for i := 2; b.Len() < mergeStatementBytes; i++ {
		fmt.Fprintf(&b, "  UNION ALL SELECT %d AS num_attr, 'Périmètre chauffé n°%d' AS lib FROM dual\n", i, i)
	}

	fmt.Fprintf(&b, "  UNION ALL SELECT 999 AS num_attr, '%s' AS lib FROM dual\n", tail)
	b.WriteString(") s ON (d.num_attr = s.num_attr)\nWHEN MATCHED THEN UPDATE SET d.lib = s.lib\n")

	return b.String()
}

// TestStatementFragmentShortfall states the trigger: reassembly starts exactly
// when a statement-carrying op's *declared* length runs past the bytes in hand,
// and never otherwise.
func TestStatementFragmentShortfall(t *testing.T) {
	t.Parallel()

	long := mergeStatement("ordinary")

	tests := []struct {
		name string
		ttc  []byte
		want bool
	}{
		{"a complete piggyback exec needs nothing", buildLongPiggybackExec(long), false},
		{"a complete JDBC exec needs nothing", buildLongJDBCExec(long), false},
		{"a complete small exec needs nothing", buildPiggybackExec("SELECT 1 FROM DUAL"), false},
		{"a complete OALL8 needs nothing", buildOALL8("SELECT 1 FROM DUAL", nil, 3), false},
		{"a fetch is not a statement op", []byte{byte(TTCFuncOFETCH), 0x05, 0x01}, false},
		{
			"a piggyback exec cut at the SDU needs the rest",
			buildLongPiggybackExec(long)[:oracleSDUFragment],
			true,
		},
		{
			"a JDBC exec cut at the SDU needs the rest",
			buildLongJDBCExec(long)[:oracleSDUFragment],
			true,
		},
		{
			"an OALL8 cut mid-statement needs the rest",
			buildOALL8(long, nil, 3)[:oracleSDUFragment],
			true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			need, ok := statementFragmentShortfall(tc.ttc, false)
			require.Equal(t, tc.want, ok)

			if ok {
				assert.Positive(t, need, "a shortfall is a number of bytes still owed")
				assert.LessOrEqual(t, need, maxStatementReassembly)
			}
		})
	}
}

// TestFragmentedExecDecodesToTheWholeStatement is the decode half, stated
// without the relay: the first fragment on its own yields a mutilated prefix
// (which is what the gate used to enforce against), and the reassembled body
// yields the statement byte for byte — accents included.
func TestFragmentedExecDecodesToTheWholeStatement(t *testing.T) {
	t.Parallel()

	sql := mergeStatement("Fenêtre à l''étage")
	frame := buildLongJDBCExec(sql)

	require.Greater(t, len(frame), oracleSDUFragment,
		"the fixture has to be a message that does not fit one SDU-sized packet")

	// What the pre-fix gate saw: the first fragment alone.
	fragment := frame[:oracleSDUFragment]
	_, whole := decodeExecStatement(fragment, false)
	require.False(t, whole, "a fragment cannot yield the declared run — that is the bug")

	prefix, err := decodeExecSQL(fragment, false)
	require.NoError(t, err, "it degraded to the keyword scan instead of failing")
	assert.True(t, prefix.Truncated, "and the prefix now says so")
	assert.NotEqual(t, sql, prefix.SQL)

	// What the gate sees now.
	got, ok := decodeExecStatement(frame, false)
	require.True(t, ok)
	assert.Equal(t, sql, got, "the reassembled body decodes to the statement, accents intact")
}

// oracleFragmentedProbe is oracle19cProbe with the client writing one TTC
// message as several TNS Data packets, exactly as a client does past the SDU.
type oracleFragmentedProbe struct {
	*oracle19cProbe
}

// newFragmentedProbe replays the DBeaver 19c negotiation (the `11 69` client
// shape this incident happened on) and arms the session with grant.
func newFragmentedProbe(t *testing.T, grant *store.Grant) *oracleFragmentedProbe {
	t.Helper()

	return &oracleFragmentedProbe{oracle19cProbe: newOracle19cProbe(t, dbeaver19cDump, grant)}
}

// execFragmented writes ttc as SDU-sized packets, the way a client writes a
// message larger than the negotiated SDU. It returns the raw packets written,
// so a test can require the upstream to receive those very bytes back.
func (p *oracleFragmentedProbe) execFragmented(ttc []byte) [][]byte {
	p.t.Helper()

	var written [][]byte

	for start := 0; start < len(ttc); start += oracleSDUFragment {
		end := min(start+oracleSDUFragment, len(ttc))

		pkt := &TNSPacket{
			Type:    TNSPacketTypeData,
			Payload: append([]byte{0x00, 0x00}, ttc[start:end]...),
		}

		require.NoError(p.t, p.client.SetWriteDeadline(time.Now().Add(refusal19cDeadline)))
		require.NoError(p.t, writeTNSPacket(p.client, pkt))

		written = append(written, pkt.Encode())
	}

	require.Greater(p.t, len(written), 1, "the fixture must actually fragment")

	return written
}

// expectForwardedFragments requires the upstream to receive the client's own
// packets, in order and byte for byte. The reassembled buffer is a reading
// device: dbbat must never synthesize wire bytes toward the upstream.
func (p *oracleFragmentedProbe) expectForwardedFragments(written [][]byte) {
	p.t.Helper()

	for i, want := range written {
		require.NoError(p.t, p.upstream.SetReadDeadline(time.Now().Add(refusal19cDeadline)))

		pkt, err := readTNSPacket(p.upstream)
		require.NoError(p.t, err, "fragment %d never arrived upstream", i)
		assert.Equal(p.t, want, pkt.Raw, "fragment %d must travel unchanged", i)
	}
}

// TestFragmentedStatementIsGatedOnTheWholeStatement is the enforcement
// regression: a blocked pattern placed *beyond* the first fragment is refused
// post-fix. Before it, the gate only ever saw the padding and the statement
// traveled whole to the upstream.
//
// It also pins the two properties a refusal has to keep: every fragment is
// dropped (the pipe is unbuffered, so a proxy that forwarded one would be parked
// on that write and the refusal would never arrive), and the session survives to
// answer the next call.
func TestFragmentedStatementIsGatedOnTheWholeStatement(t *testing.T) {
	t.Parallel()

	// No grant controls at all: the Oracle pattern list is what refuses here,
	// which is precisely the enforcement a full-write grant still relies on.
	grant := &store.Grant{Definition: &store.GrantDefinition{}}
	p := newFragmentedProbe(t, grant)

	sql := mergeStatement("x' || UTL_HTTP.REQUEST('http://evil/') || '")
	require.Greater(t, strings.Index(sql, "UTL_HTTP"), oracleSDUFragment,
		"the blocked pattern has to sit past the first fragment or this proves nothing")

	// The bypass, stated: everything the pre-fix gate could see — the text
	// inside the first fragment — passes every control. Only the reassembled
	// statement carries the blocked pattern.
	visible := sql[:strings.LastIndex(sql[:oracleSDUFragment], "\n")]
	require.NoError(t, shared.ValidateOracleQuery(visible, grant),
		"padding a statement past the SDU used to hide its tail from every control")

	frame := buildLongJDBCExec(sql)
	p.execFragmented(frame)
	p.expectRefusal(frame, "not permitted through the proxy")

	// The session is alive: the next statement travels, unchanged.
	allowed := buildJDBCExec("SELECT 1 FROM DUAL")
	p.exec(allowed)
	p.expectForwarded(allowed)

	p.expectCleanEOF()
}

// TestFragmentedStatementIsForwardedWholeAndRecordedWhole is the allow half: a
// legitimate >8KB statement with accented literals — the incident's own traffic
// — reaches the upstream as the client's own packets, and the session records
// the whole statement rather than the fragment.
func TestFragmentedStatementIsForwardedWholeAndRecordedWhole(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}}}
	p := newFragmentedProbe(t, grant)

	sql := mergeStatement("Pièce d''eau — 3ᵉ étage")
	frame := buildLongJDBCExec("SELECT num_attr FROM (\n" + sql + ") WHERE 1 = 1")

	written := p.execFragmented(frame)
	p.expectForwardedFragments(written)

	// What /queries would hold: the pending query the gate started.
	p.session.trackerMu.Lock()
	pending := p.session.tracker.pendingQuery
	p.session.trackerMu.Unlock()

	require.NotNil(t, pending)
	require.NotNil(t, pending.cursor)
	assert.Contains(t, pending.cursor.sql, "Pièce d''eau — 3ᵉ étage",
		"the accented literal past the fragment boundary survives into the recorded text")
	assert.NotContains(t, pending.cursor.sql, partialStatementNote,
		"a statement dbbat read whole is not recorded as partial")
	assert.Greater(t, len(pending.cursor.sql), oracleSDUFragment)

	p.expectCleanEOF()
}

// buildJDBCExecOfSize builds the incident's frame shape with a TTC length of
// exactly total bytes, by padding the statement with trailing spaces. The
// declared length follows the padding, so the frame stays a frame dbbat decodes
// by its header rather than by a scan.
//
// It is what lets a test place the *end of the message* on a fragment boundary,
// which is the one alignment where the collector cannot tell "the message ended
// here" from "one more fragment is coming" by packet size alone.
func buildJDBCExecOfSize(t *testing.T, sql string, total int) []byte {
	t.Helper()

	overhead := len(buildLongJDBCExec(sql)) - len(sql)

	require.Greater(t, total-overhead, len(sql),
		"the statement can only be padded up to the requested size, never trimmed")
	require.Less(t, total-overhead, 0xFFFF,
		"padding must not widen the declared length's compressed int, which would move the overhead")

	padded := sql + strings.Repeat(" ", total-overhead-len(sql))
	frame := buildLongJDBCExec(padded)

	require.Len(t, frame, total, "the fixture has to land on the exact byte")

	return frame
}

// TestFragmentedRefusalAnswersAnOERWhenTheMessageEndsOnAFragmentBoundary is
// Goal item 2 in its hardest alignment: a refusal swallows *every* fragment and
// keeps the session alive even when the message ends exactly on a full-sized
// packet, where "the last fragment was short" cannot say the message is over.
//
// Both shapes of that alignment are covered, because they exercise the two
// answers the peek can give:
//
//   - "ends on the boundary": the message's total length is an exact multiple of
//     the fragment size, so nothing follows and the peek window closes empty;
//   - "continues past the boundary": the declared statement is covered by a
//     full-sized fragment but a short tail fragment is still on the wire, so the
//     peek picks it up and it is dropped with the rest.
//
// In both, the client must get its ORA error and the next statement must travel.
// The upstream assertion is what pins "every fragment": expectForwarded requires
// the *next* packet upstream to be the allowed statement, so a stray
// continuation forwarded on its own would fail it — that stray packet is exactly
// what desynchronized the upstream before this fix.
func TestFragmentedRefusalAnswersAnOERWhenTheMessageEndsOnAFragmentBoundary(t *testing.T) {
	t.Parallel()

	// A statement long enough to fill two fragments, carrying a blocked pattern
	// past the first one so the refusal is decided on the reassembled text.
	sql := mergeStatement("x' || UTL_HTTP.REQUEST('http://evil/') || '")

	sizes := map[string]int{
		// Exactly two full fragments: the message ends on the boundary.
		"message ends on the boundary": 2 * oracleSDUFragment,
		// Two full fragments plus a short tail. The declared statement is
		// covered at the end of fragment 2 — the frame's overhead is 49 bytes
		// and the shortfall check allows 12 of header — so the collector stops
		// there and only the peek can discover the tail.
		"message continues past the boundary": 2*oracleSDUFragment + 19,
	}

	for name, total := range sizes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			grant := &store.Grant{Definition: &store.GrantDefinition{}}
			p := newFragmentedProbe(t, grant)

			frame := buildJDBCExecOfSize(t, sql, total)
			written := p.execFragmented(frame)

			require.Len(t, written[0], testSDU, "fragment 0 must be a full SDU-sized packet")
			require.Len(t, written[1], testSDU, "and so must the one the statement ends on")

			// The alignment this test exists for: the declared statement is
			// covered at the end of fragment 1's successor and not a byte
			// later, so the collector stops on a full-sized packet and only the
			// peek can tell whether the message is over.
			_, owed := statementFragmentShortfall(frame[:2*oracleSDUFragment], false)
			require.False(t, owed,
				"the fixture must leave nothing owed at the end of a full-sized fragment")

			// The refusal comes back as an ORA error on a live session, not as
			// a dropped socket.
			p.expectRefusal(frame, "not permitted through the proxy")

			allowed := buildJDBCExec("SELECT 1 FROM DUAL")
			p.exec(allowed)
			p.expectForwarded(allowed)

			p.expectCleanEOF()
		})
	}
}

// TestRefusalWouldStrandFragmentsIsTheFailClosedBackstop pins the guard itself,
// which the collector no longer reaches: a message whose completeness was never
// established must refuse by ending the session rather than by answering an OER
// and leaving a continuation to reach the upstream alone.
//
// It is stated on the state rather than through the relay on purpose — that is
// the point of a backstop. If a future collector path forgets to establish the
// end of a message, this is what keeps the failure fail-closed instead of a
// silent upstream desync.
func TestRefusalWouldStrandFragmentsIsTheFailClosedBackstop(t *testing.T) {
	t.Parallel()

	full := &TNSPacket{Raw: make([]byte, testSDU)}

	tests := []struct {
		name string
		msg  *statementFragments
		want bool
	}{
		{"no fragmented message at all", nil, false},
		{
			"a single-packet message strands nothing",
			&statementFragments{packets: []*TNSPacket{full}},
			false,
		},
		{
			"a reassembled message known to be complete",
			&statementFragments{packets: []*TNSPacket{full, full}, complete: true},
			false,
		},
		{
			"a reassembled message whose end was never established",
			&statementFragments{packets: []*TNSPacket{full, full}},
			true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(nil)
			s.fragmentedMessage = tc.msg

			assert.Equal(t, tc.want, s.refusalWouldStrandFragments())
		})
	}
}

// TestPartialStatementIsNotGatedAsWhole covers the frames reassembly cannot fix
// — a statement dbbat holds only a prefix of. It must never go through the
// validators as if it were the statement: under a grant whose controls depend on
// reading it, it is refused, and refused with the error that names the actual
// problem rather than claiming nested dynamic SQL.
func TestPartialStatementIsNotGatedAsWhole(t *testing.T) {
	t.Parallel()

	// An OALL8 whose declared length runs past the frame: everything up to the
	// length parses, the statement text does not end. Cut outside any literal,
	// so the *only* thing refusing it can be the truncation itself.
	full := buildOALL8("SELECT lib FROM attribut WHERE num_attr = 1 AND parent = 2", nil, 4)
	partial := full[:len(full)-20]

	decoded, err := decodeOALL8(partial)
	require.NoError(t, err)
	require.True(t, decoded.Truncated, "the decoder has to say the text is a prefix")

	t.Run("refused under a grant whose controls need the statement", func(t *testing.T) {
		t.Parallel()

		s := newTestSession(&store.Grant{
			Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}},
		})

		err := s.handleOALL8(partial)
		require.ErrorIs(t, err, shared.ErrStatementNotFullyRead)
		require.NotErrorIs(t, err, shared.ErrDynamicSQLNotCheckable,
			"a truncated statement is not 'dynamic SQL built from dynamic SQL' — that misdiagnosis is the incident")
	})

	t.Run("forwarded but recorded as partial under a grant with no statement controls", func(t *testing.T) {
		t.Parallel()

		s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})

		require.NoError(t, s.handleOALL8(partial))
		require.NotNil(t, s.tracker.pendingQuery)
		assert.Contains(t, s.tracker.pendingQuery.cursor.sql, partialStatementNote,
			"the queries row says the text is partial rather than passing a prefix off as the statement")
	})

	t.Run("a prefix cut inside a literal is refused whatever the grant says", func(t *testing.T) {
		t.Parallel()

		// The incident's own shape: the cut lands inside a quoted run, which no
		// grant can vouch for. Refused for that reason, and said so — this is
		// the fail-closed policy ValidateDynamicSQL has always applied, with
		// the misleading message replaced.
		quoted := buildOALL8("SELECT lib FROM attribut WHERE lib = 'Surface Pièce'", nil, 5)

		s := newTestSession(&store.Grant{Definition: &store.GrantDefinition{}})

		err := s.handleOALL8(quoted[:len(quoted)-12])
		require.ErrorIs(t, err, shared.ErrStatementNotFullyRead)
	})
}

// TestUnterminatedStatementIsNotReportedAsNestedDynamicSQL is the error split
// itself, at the Oracle validator: the exact text shape a statement cut at a
// fragment boundary takes (an open quoted run) used to come back as
// ErrDynamicSQLNotCheckable.
func TestUnterminatedStatementIsNotReportedAsNestedDynamicSQL(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{}}

	err := shared.ValidateOracleQuery("MERGE INTO t USING (SELECT 'Surface Pi", grant)
	require.ErrorIs(t, err, shared.ErrStatementNotFullyRead)
	require.NotErrorIs(t, err, shared.ErrDynamicSQLNotCheckable)
	assert.NotContains(t, err.Error(), "built from dynamic SQL")
}

// boundaryAlignedSelect is a read the grant allows, sized so that its declared
// statement is covered exactly at the end of a full-sized fragment: the one
// alignment where the collector has to peek to learn whether the message is
// over, and so the one where a packet sent right behind it is read by the
// collector rather than by the relay.
func boundaryAlignedSelect(t *testing.T) []byte {
	t.Helper()

	frame := buildJDBCExecOfSize(t, "SELECT "+strings.Repeat("1+", 200)+"1 FROM DUAL", 2*oracleSDUFragment)

	_, owed := statementFragmentShortfall(frame[:2*oracleSDUFragment], false)
	require.False(t, owed, "the fixture must leave nothing owed at the end of a full-sized fragment")

	return frame
}

// TestPipelinedCallBehindAFragmentBoundaryIsGatedOnItsOwn is the regression: a
// call the client sends right behind a fragmented statement that ends on a
// fragment boundary used to be absorbed as that statement's continuation, and
// forwarded upstream inside its packets without ever being decoded, gated or
// recorded. It is the client's next call, and it must be refused exactly as it
// is when sent on its own.
func TestPipelinedCallBehindAFragmentBoundaryIsGatedOnItsOwn(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{
		Controls: []string{store.ControlReadOnly, store.ControlBlockDDL},
	}}
	p := newFragmentedProbe(t, grant)

	written := p.execFragmented(boundaryAlignedSelect(t))
	require.Len(t, written[1], testSDU, "the statement must end on a full-sized fragment")

	refused := buildJDBCExec("DROP TABLE payroll")
	p.exec(refused)

	// The read travels on its own: the upstream gets exactly its packets.
	p.expectForwardedFragments(written)

	// The pipelined call waits for the read's answer, then is gated like any
	// other call. Before the fix it was already upstream by now, and the pipe
	// being unbuffered, the proxy would be parked writing it.
	p.session.noteUpstreamResponse()
	p.expectRefusal(refused, "not permitted")

	p.expectCleanEOF()
}

// TestPipelinedCallBehindAFragmentBoundaryPositiveControl: an allowed call sent
// the same way still reaches the upstream, after the read is answered, and is
// recorded as its own statement rather than folded into the read.
func TestPipelinedCallBehindAFragmentBoundaryPositiveControl(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}}}
	p := newFragmentedProbe(t, grant)

	written := p.execFragmented(boundaryAlignedSelect(t))

	allowed := buildJDBCExec("SELECT 2 FROM DUAL")
	p.exec(allowed)

	p.expectForwardedFragments(written)
	p.session.noteUpstreamResponse()
	p.expectForwarded(allowed)

	p.session.trackerMu.Lock()
	pending := p.session.tracker.pendingQuery
	p.session.trackerMu.Unlock()

	require.NotNil(t, pending)
	require.NotNil(t, pending.cursor)
	assert.Equal(t, "SELECT 2 FROM DUAL", pending.cursor.sql)

	p.expectCleanEOF()
}
