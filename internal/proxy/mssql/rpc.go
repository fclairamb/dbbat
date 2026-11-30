package mssql

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
)

// ALL_HEADERS (MS-TDS 2.2.5.2) prefixes every SQLBatch, RPC and Transaction
// Manager request on TDS 7.2+. It is a DWORD total length (counting itself)
// followed by that many bytes of headers.
const (
	allHeadersLenSize = 4
	// A single header is at least a DWORD length, a USHORT type and one byte
	// of data.
	minHeaderLen = 7
	// The three header types MS-TDS defines. Anything else means the leading
	// DWORD was not a header block at all.
	headerQueryNotification uint16 = 1
	headerTransDescriptor   uint16 = 2
	headerTraceActivity     uint16 = 3
)

// RPC parsing errors.
var (
	// ErrRPCTruncated — an RPC request ran off the end of its message.
	ErrRPCTruncated = errors.New("mssql: truncated RPC request")
	// ErrRPCNoRequest — the RPC message carried no request at all.
	ErrRPCNoRequest = errors.New("mssql: RPC message carries no request")
)

// Well-known procedure ids (MS-TDS 2.2.6.6). A client may send these instead
// of the procedure's name, and a proxy that only understood names would miss
// every statement a driver sends this way — which is most of them.
const (
	spCursor           uint16 = 1
	spCursorOpen       uint16 = 2
	spCursorPrepare    uint16 = 3
	spCursorExecute    uint16 = 4
	spCursorPrepExec   uint16 = 5
	spCursorUnprepare  uint16 = 6
	spCursorFetch      uint16 = 7
	spCursorOption     uint16 = 8
	spCursorClose      uint16 = 9
	spExecuteSQL       uint16 = 10
	spPrepare          uint16 = 11
	spExecute          uint16 = 12
	spPrepExec         uint16 = 13
	spPrepExecRPC      uint16 = 14
	spUnprepare        uint16 = 15
	procIDByNameMarker uint16 = 0xFFFF
)

// wellKnownProcNames maps a procedure id onto the name it stands for, so the
// logged statement reads the same whichever form the client used.
var wellKnownProcNames = map[uint16]string{
	spCursor: "sp_cursor", spCursorOpen: "sp_cursoropen", spCursorPrepare: "sp_cursorprepare",
	spCursorExecute: "sp_cursorexecute", spCursorPrepExec: "sp_cursorprepexec",
	spCursorUnprepare: "sp_cursorunprepare", spCursorFetch: "sp_cursorfetch",
	spCursorOption: "sp_cursoroption", spCursorClose: "sp_cursorclose",
	spExecuteSQL: "sp_executesql", spPrepare: "sp_prepare", spExecute: "sp_execute",
	spPrepExec: "sp_prepexec", spPrepExecRPC: "sp_prepexecrpc", spUnprepare: "sp_unprepare",
}

// wellKnownProcIDs is wellKnownProcNames reversed.
var wellKnownProcIDs = func() map[string]uint16 {
	ids := make(map[string]uint16, len(wellKnownProcNames))
	for id, name := range wellKnownProcNames {
		ids[name] = id
	}

	return ids
}()

// wellKnownProcIDByName resolves a procedure name sent in full onto the
// well-known id it stands for: case-folded, with any schema or database prefix
// and identifier delimiters dropped (`[sys].[SP_EXECUTESQL]` is sp_executesql).
//
// The prefix is dropped rather than required to be `sys`: SQL Server resolves
// an sp_ name to the system procedure from any schema, and `otherdb.sys.…` runs
// the same procedure in another database's context, which is what a three-part
// name is documented to do. Either way the statement it carries is what dbbat
// has to read.
func wellKnownProcIDByName(name string) (uint16, bool) {
	name = strings.NewReplacer("[", "", "]", "", `"`, "").Replace(strings.TrimSpace(name))
	name = strings.ToLower(name[strings.LastIndexByte(name, '.')+1:])

	id, ok := wellKnownProcIDs[name]

	return id, ok
}

// rpcParam is one decoded RPC parameter.
type rpcParam struct {
	name   string
	status byte
	info   typeInfo
	raw    []byte
	isNull bool
}

// text renders the parameter's value for logging.
func (p rpcParam) text() string {
	return textValue(p.info, p.raw, p.isNull)
}

// rpcRequest is one call inside an RPC message. A single message may carry
// several, separated by a batch flag.
type rpcRequest struct {
	// name is the procedure name, filled in for the by-id form too.
	name string
	// procID is the well-known id — sent as one, or resolved from a name that
	// spells a well-known procedure — or procIDByNameMarker for any other name.
	procID uint16
	params []rpcParam
}

// parseAllHeaders returns the offset just past the ALL_HEADERS block, and
// refuses a payload that should carry one but does not.
//
// **Failing closed here is a security property, not tidiness.** If a block that
// does not validate were simply skipped, its bytes would be decoded as part of
// the statement — and every grant control dbbat applies to a statement is
// prefix-based (`shared.IsWriteQuery` and friends do `strings.HasPrefix`). A
// garbage prefix therefore turns `DELETE FROM t` into something `read_only` no
// longer matches, while the upstream may still recognize the statement. So a
// malformed block is refused rather than skipped.
//
// It costs nothing in compatibility: ALL_HEADERS is mandatory from TDS 7.2, and
// Login7.Validate already refuses anything below 7.4. A client that omits or
// mangles the block is a red flag, not an old client.
func parseAllHeaders(payload []byte) (int, error) {
	// An empty message carries no statement and no headers; there is nothing to
	// refuse.
	if len(payload) == 0 {
		return 0, nil
	}

	if len(payload) < allHeadersLenSize {
		return 0, fmt.Errorf("%w: too short to carry an ALL_HEADERS block", ErrMalformedRequest)
	}

	total := int(binary.LittleEndian.Uint32(payload[:allHeadersLenSize]))
	if total < allHeadersLenSize || total > len(payload) {
		return 0, fmt.Errorf("%w: ALL_HEADERS length %d does not fit the message", ErrMalformedRequest, total)
	}

	// An empty block (just the length) is legal.
	if total == allHeadersLenSize {
		return total, nil
	}

	if total < allHeadersLenSize+minHeaderLen {
		return 0, fmt.Errorf("%w: ALL_HEADERS block is too small to hold a header", ErrMalformedRequest)
	}

	headerLen := int(binary.LittleEndian.Uint32(payload[4:8]))
	headerType := binary.LittleEndian.Uint16(payload[8:10])

	if headerLen < minHeaderLen || headerLen > total-allHeadersLenSize {
		return 0, fmt.Errorf("%w: ALL_HEADERS header length %d is out of range", ErrMalformedRequest, headerLen)
	}

	switch headerType {
	case headerQueryNotification, headerTransDescriptor, headerTraceActivity:
		return total, nil
	default:
		return 0, fmt.Errorf("%w: unknown ALL_HEADERS header type %d", ErrMalformedRequest, headerType)
	}
}

// parseSQLBatch extracts the statement text from a SQLBatch (0x01) message.
//
// The text is UCS-2LE, not UTF-8. Reading it as bytes would mangle every
// non-ASCII identifier and — the part that matters — could let a statement
// slip past a pattern-based control that is a security control.
func parseSQLBatch(payload []byte) (string, error) {
	offset, err := parseAllHeaders(payload)
	if err != nil {
		return "", err
	}

	body := payload[offset:]
	if len(body)%2 != 0 {
		return "", fmt.Errorf("%w: SQL text is not a whole number of UCS-2 characters", ErrMalformedRequest)
	}

	return ucs2ToString(body), nil
}

// parseRPC decodes an RPC (0x03) message into its requests.
func parseRPC(payload []byte) ([]rpcRequest, error) {
	pos, err := parseAllHeaders(payload)
	if err != nil {
		return nil, err
	}

	var requests []rpcRequest

	for pos < len(payload) {
		req, next, reqErr := parseRPCRequest(payload, pos)
		if reqErr != nil {
			return nil, reqErr
		}

		requests = append(requests, req)
		pos = next
	}

	if len(requests) == 0 {
		return nil, ErrRPCNoRequest
	}

	return requests, nil
}

// batchFlag values separate consecutive requests inside one RPC message. They
// sit exactly where the next parameter's name-length byte would be, which is
// how every implementation tells the two apart: a 254- or 255-character
// parameter name does not occur.
const (
	batchFlagTransaction byte = 0xFF
	batchFlagNoExec      byte = 0xFE
)

// parseRPCRequest decodes one request, returning the position of the next.
func parseRPCRequest(payload []byte, pos int) (rpcRequest, int, error) {
	var req rpcRequest

	if pos+2 > len(payload) {
		return req, 0, ErrRPCTruncated
	}

	nameLen := binary.LittleEndian.Uint16(payload[pos : pos+2])
	pos += 2

	if nameLen == procIDByNameMarker {
		if pos+2 > len(payload) {
			return req, 0, ErrRPCTruncated
		}

		req.procID = binary.LittleEndian.Uint16(payload[pos : pos+2])
		pos += 2
		req.name = wellKnownProcNames[req.procID]
	} else {
		size := int(nameLen) * 2
		if pos+size > len(payload) {
			return req, 0, ErrRPCTruncated
		}

		req.procID = procIDByNameMarker
		req.name = ucs2ToString(payload[pos : pos+size])
		pos += size

		// `sp_executesql` by name is the same procedure as its id: classified,
		// enforced and logged the same way. Leaving it to the stored-procedure
		// path forwarded its statement unread under a full-write grant, USE
		// included. The name stays as the client sent it.
		if id, ok := wellKnownProcIDByName(req.name); ok {
			req.procID = id
		}
	}

	// OptionFlags.
	if pos+2 > len(payload) {
		return req, 0, ErrRPCTruncated
	}

	pos += 2

	for pos < len(payload) {
		if payload[pos] == batchFlagTransaction || payload[pos] == batchFlagNoExec {
			return req, pos + 1, nil
		}

		param, next, err := parseRPCParam(payload, pos)
		if err != nil {
			return req, 0, err
		}

		req.params = append(req.params, param)
		pos = next
	}

	return req, pos, nil
}

// parseRPCParam decodes one ParameterData entry: a name, a status byte, the
// TYPE_INFO and the value.
func parseRPCParam(payload []byte, pos int) (rpcParam, int, error) {
	var param rpcParam

	name, pos, err := readBVarchar(payload, pos)
	if err != nil {
		return param, 0, ErrRPCTruncated
	}

	param.name = name

	if pos >= len(payload) {
		return param, 0, ErrRPCTruncated
	}

	param.status = payload[pos]
	pos++

	info, pos, err := parseTypeInfo(payload, pos)
	if err != nil {
		return param, 0, err
	}

	param.info = info

	raw, isNull, pos, err := readValue(info, payload, pos)
	if err != nil {
		return param, 0, err
	}

	param.raw = raw
	param.isNull = isNull

	return param, pos, nil
}

// stringParam returns the text of the parameter at index i, or "" when it is
// absent, NULL, or not a character type.
func (r rpcRequest) stringParam(i int) string {
	if i >= len(r.params) {
		return ""
	}

	p := r.params[i]
	if p.isNull || p.raw == nil {
		return ""
	}

	switch {
	case isUCS2Type(p.info.id):
		return ucs2ToString(p.raw)
	case isASCIIType(p.info.id):
		// Single-byte text that is not valid UTF-8 goes through Latin-1 rather
		// than into the store as invalid bytes: sql_text has to stay insertable.
		if utf8.Valid(p.raw) {
			return string(p.raw)
		}

		return latin1ToString(p.raw)
	default:
		return ""
	}
}

// intParam returns the integer value of the parameter at index i.
func (r rpcRequest) intParam(i int) (int64, bool) {
	if i >= len(r.params) {
		return 0, false
	}

	p := r.params[i]
	if p.isNull || p.raw == nil {
		return 0, false
	}

	v, ok := integerValue(p.raw).(int64)

	return v, ok
}

// statementParamIndex is where the SQL-carrying form this request names puts its
// statement, and whether it is one of them at all.
//
// The table itself is shared.MSSQLStatementParamIndex, keyed by procedure name —
// deliberately not a second copy keyed by procedure id. **Two** paths need it:
// this one, from a decoded parameter list, and the batch-text scanner, from
// `EXEC sp_prepare @h OUT, NULL, N'DROP TABLE Foo', 1` written out in a T-SQL
// batch. For a while only this one implemented positional indexing at all, so
// that exact batch was unchecked while the RPC spelling of it was refused —
// the same drift the shared parameter-*name* list was introduced to end.
//
// Forms that carry only a handle are handled by handleParamIndex instead.
func (r rpcRequest) statementParamIndex() (int, bool) {
	name, ok := wellKnownProcNames[r.procID]
	if !ok {
		return 0, false
	}

	return shared.MSSQLStatementParamIndex(name)
}

// carriesStatement reports whether the request names a SQL-carrying system
// procedure, whether or not dbbat could read the statement it carries.
func (r rpcRequest) carriesStatement() bool {
	if !r.isWellKnown() {
		return false
	}

	_, ok := r.statementParamIndex()

	return ok
}

// handleParamIndex is where the forms that execute something prepared earlier
// put the handle they execute.
var handleParamIndex = map[uint16]int{
	spExecute:       0, // @handle, values…
	spCursorExecute: 0, // @handle, @cursor OUT, @scrollopt, …
	spUnprepare:     0, // @handle
}

// preparingProcs are the forms whose first RETURNVALUE is a prepared-statement
// handle worth remembering against the statement they prepared.
var preparingProcs = map[uint16]bool{
	spPrepare: true, spPrepExec: true, spCursorPrepare: true, spCursorPrepExec: true,
}

// harmlessProcs carry no statement and change nothing a grant control is about:
// cursor bookkeeping and releasing a handle. They are logged and forwarded even
// under a restrictive grant, because the statement they act on was already
// checked when it was prepared or opened.
//
// sp_cursor is deliberately absent: its optype can ask for a positioned
// UPDATE, DELETE or INSERT on the cursor's base table, a write the cursor's
// SELECT never revealed. It is classified by cursorWrites instead.
var harmlessProcs = map[uint16]bool{
	spCursorFetch: true, spCursorOption: true,
	spCursorClose: true, spCursorUnprepare: true, spUnprepare: true,
}

// sp_cursor optype bits (`sp_cursor (Transact-SQL)`). The low three ask for a
// positioned write; REFRESH (0x08), LOCK (0x10), SETPOSITION (0x20) and
// ABSOLUTE (0x40) only move or lock the cursor, and may be combined with them.
const (
	cursorOpUpdate int64 = 0x0001
	cursorOpDelete int64 = 0x0002
	cursorOpInsert int64 = 0x0004

	cursorOpWrites = cursorOpUpdate | cursorOpDelete | cursorOpInsert
)

// cursorOptypeParamIndex is @optype's position: sp_cursor(@cursor, @optype,
// @rownum, @table, @value…).
const cursorOptypeParamIndex = 1

// cursorWrites reports whether an sp_cursor request may write through the
// cursor: its optype asks for UPDATE, DELETE or INSERT, or cannot be read as an
// integer — absent, NULL, or sent as a type SQL Server would convert but dbbat
// would have to guess at. Both answers fail closed under a restrictive grant.
func (r rpcRequest) cursorWrites() bool {
	optype, ok := r.cursorOptype()
	if !ok {
		return true
	}

	return optype&cursorOpWrites != 0
}

// cursorOptype reads sp_cursor's @optype: by name when the client named it
// (named parameters may come in any order), otherwise at its position, but
// only when that positional parameter is unnamed or named @optype itself.
func (r rpcRequest) cursorOptype() (int64, bool) {
	for i, p := range r.params {
		if strings.EqualFold(p.name, "@optype") {
			return r.integerParam(i)
		}
	}

	if cursorOptypeParamIndex >= len(r.params) || r.params[cursorOptypeParamIndex].name != "" {
		return 0, false
	}

	return r.integerParam(cursorOptypeParamIndex)
}

// integerParam is intParam restricted to integer-typed parameters: intParam
// decodes by length alone, so a two-byte nvarchar would read as a smallint.
func (r rpcRequest) integerParam(i int) (int64, bool) {
	if i >= len(r.params) {
		return 0, false
	}

	switch r.params[i].info.id {
	case typeInt1, typeInt2, typeInt4, typeInt8, typeIntN:
		return r.intParam(i)
	default:
		return 0, false
	}
}

// isWellKnown reports whether the request names one of the well-known system
// procedures: through the procedure-id shorthand, or by its name.
func (r rpcRequest) isWellKnown() bool {
	return r.procID != procIDByNameMarker
}

// isStatementParamName reports whether a parameter name could be the statement.
//
// The list itself lives in shared (shared.IsMSSQLStatementParamName), because
// the batch-text scanner there asks the same question of `@stmt = N'…'` written
// out in a T-SQL batch. It used to be duplicated, and the copy that did not know
// the names was a read_only bypass — every named spelling of sp_executesql
// walked past the batch path unchecked.
func isStatementParamName(name string) bool {
	return shared.IsMSSQLStatementParamName(name)
}

// statementTexts returns *every* parameter of this request that could be the
// statement SQL Server ends up running.
//
// Usually that is exactly one: the documented positional slot, sent unnamed.
// The set exists because SQL Server accepts these system procedures both
// positionally and by name, and dbbat must not be able to disagree with the
// server about which parameter is the statement — a client that could engineer
// such a disagreement would have dbbat validate one string while the server ran
// another, which is a read_only bypass. So when a request is anything other
// than the plain positional form, every candidate is enforced.
func (r rpcRequest) statementTexts() []string {
	if !r.isWellKnown() {
		return nil
	}

	idx, ok := r.statementParamIndex()
	if !ok {
		return nil
	}

	var candidates []string

	// Anything explicitly named as a statement parameter.
	for i, p := range r.params {
		if p.name == "" || !isStatementParamName(p.name) {
			continue
		}

		if text := r.stringParam(i); text != "" {
			candidates = append(candidates, text)
		}
	}

	// And the positional slot, which is what the server reads for a call sent
	// the way every driver sends one.
	if text := r.stringParam(idx); text != "" {
		candidates = append(candidates, text)
	}

	return candidates
}

// statementText returns the statement this request is logged as: the positional
// one when it is there, otherwise the first named candidate. Enforcement uses
// statementTexts, not this.
func (r rpcRequest) statementText() (string, bool) {
	candidates := r.statementTexts()
	if len(candidates) == 0 {
		return "", false
	}

	return candidates[len(candidates)-1], true
}

// handle returns the prepared-statement handle this request executes, if any.
func (r rpcRequest) handle() (int64, bool) {
	if !r.isWellKnown() {
		return 0, false
	}

	idx, ok := handleParamIndex[r.procID]
	if !ok {
		return 0, false
	}

	return r.intParam(idx)
}

// logText renders the request the way it is stored and shown: the inline
// statement when there is one, otherwise an EXEC of the procedure.
func (r rpcRequest) logText() string {
	if stmt, ok := r.statementText(); ok {
		return stmt
	}

	name := r.name
	if name == "" {
		name = fmt.Sprintf("procedure #%d", r.procID)
	}

	var args []string

	for _, p := range r.params {
		if p.name != "" {
			args = append(args, p.name+" = "+p.text())

			continue
		}

		args = append(args, p.text())
	}

	if len(args) == 0 {
		return "EXEC " + name
	}

	return "EXEC " + name + " " + strings.Join(args, ", ")
}

// parameterValues renders the request's parameters for the query row.
func (r rpcRequest) parameterValues() []string {
	if len(r.params) == 0 {
		return nil
	}

	values := make([]string, 0, len(r.params))

	for _, p := range r.params {
		if p.name != "" {
			values = append(values, p.name+"="+p.text())

			continue
		}

		values = append(values, p.text())
	}

	return values
}
