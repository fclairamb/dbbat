package mysql

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"unicode/utf8"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/fclairamb/dbbat/internal/store"
)

// rowCapture serializes the rows of one result as JSON arrays for storage in
// query_rows, one row at a time as the result is relayed, and stops at the
// storage limits (DBB_QUERY_STORAGE_MAX_RESULT_ROWS / _BYTES). Those bound what
// is stored; what is relayed is never held whole (see resultStream).
//
// Both COM_QUERY (text protocol) and COM_STMT_EXECUTE (binary protocol) rows
// arrive here as decoded FieldValue entries, so the same code captures rows
// from either path.
type rowCapture struct {
	h       *handler
	enabled bool
	maxRows int
	maxSize int64

	rows      []store.QueryRow
	seen      int
	size      int64
	truncated bool
}

// newRowCapture returns the capture for one statement, disabled when result
// storage is off or the session has no server (unit tests).
func (h *handler) newRowCapture() rowCapture {
	c := rowCapture{h: h}

	if h.session.server == nil {
		return c
	}

	q := h.session.server.queryStorage
	c.enabled = q.StoreResults
	c.maxRows = q.MaxResultRows
	c.maxSize = q.MaxResultBytes

	return c
}

// wants reports whether the next row would be stored, so a row that would
// not is never decoded for it.
func (c *rowCapture) wants() bool {
	return c.enabled && !c.truncated
}

// add stores one row, or marks the capture truncated when a limit is hit.
func (c *rowCapture) add(fields []*gomysql.Field, row []gomysql.FieldValue) {
	if !c.wants() {
		return
	}

	rowIdx := c.seen
	c.seen++

	if c.maxRows > 0 && rowIdx >= c.maxRows {
		c.truncated = true

		return
	}

	rowJSON, err := encodeRow(fields, row)
	if err != nil {
		c.h.session.logger.WarnContext(c.h.session.ctx, "row encode failed; skipping",
			slog.Int("row", rowIdx), slog.Any("error", err))

		return
	}

	size := int64(len(rowJSON))
	if c.maxSize > 0 && c.size+size > c.maxSize {
		c.truncated = true

		return
	}

	c.rows = append(c.rows, store.QueryRow{
		RowNumber:    rowIdx + 1,
		RowData:      rowJSON,
		RowSizeBytes: size,
	})
	c.size += size
}

// skip accounts for a row that could not be decoded for capture: it keeps its
// row number, as a row that fails to encode does.
func (c *rowCapture) skip(err error) {
	if c.maxRows > 0 && c.seen >= c.maxRows {
		c.truncated = true

		return
	}

	c.h.session.logger.WarnContext(c.h.session.ctx, "row decode failed; skipping",
		slog.Int("row", c.seen), slog.Any("error", err))

	c.seen++
}

// encodeRow serializes a single MySQL result row to a JSON array, applying
// type-aware coercions:
//   - NULL → null
//   - uint/int/float → number
//   - BLOB-typed []byte → base64 string when not valid UTF-8 (otherwise string)
//   - everything else (varchar/text/enum/json/dates) → string
//
// JSON column type is detected by Field.Type and parsed if valid; invalid
// JSON falls through to a plain string so the row is never lost.
func encodeRow(fields []*gomysql.Field, row []gomysql.FieldValue) (json.RawMessage, error) {
	values := make([]any, len(row))

	for i, fv := range row {
		var fieldType uint8
		if i < len(fields) && fields[i] != nil {
			fieldType = fields[i].Type
		}

		values[i] = jsonValue(&fv, fieldType)
	}

	return json.Marshal(values)
}

// jsonValue converts one FieldValue to a JSON-serializable Go value.
func jsonValue(fv *gomysql.FieldValue, fieldType uint8) any {
	v := fv.Value()
	if v == nil {
		return nil
	}

	switch typed := v.(type) {
	case []byte:
		return jsonBytesValue(typed, fieldType)
	default:
		// uint64, int64, float64 — JSON-encodes as number directly
		return v
	}
}

// jsonBytesValue interprets a []byte FieldValue per the column's MySQL type.
//
// Binary blob types are base64-encoded with a JSON marker so the stored row
// is unambiguously decoded later. JSON columns are parsed if valid (so the
// audit UI can pretty-print them). Everything else becomes a UTF-8 string.
func jsonBytesValue(b []byte, fieldType uint8) any {
	switch fieldType {
	case gomysql.MYSQL_TYPE_TINY_BLOB,
		gomysql.MYSQL_TYPE_MEDIUM_BLOB,
		gomysql.MYSQL_TYPE_LONG_BLOB,
		gomysql.MYSQL_TYPE_BLOB:
		if !utf8.Valid(b) {
			return map[string]string{
				"$bytes": base64.StdEncoding.EncodeToString(b),
				"$type":  "blob",
			}
		}

		return string(b)

	case gomysql.MYSQL_TYPE_JSON:
		var parsed any
		if err := json.Unmarshal(b, &parsed); err == nil {
			return parsed
		}

		return string(b)

	default:
		// Numeric text-protocol values arrive here as []byte; we leave them as
		// strings rather than attempting type-aware parsing. Audit display
		// pays a small cosmetic cost; correctness is preserved (lossless
		// round-trip of the upstream's wire representation).
		return string(b)
	}
}
