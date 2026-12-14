package mysql

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/fclairamb/dbbat/internal/store"
)

// maxParamValueBytes bounds how much of one prepared-statement parameter is
// recorded. A longer value keeps its first maxParamValueBytes bytes and is
// marked truncated, so a multi-megabyte blob bound to an INSERT does not land
// whole in queries.parameters.
const maxParamValueBytes = 64 * 1024

// stringifyArgs converts MySQL prepared-statement args into store.QueryParameters.
//
// go-mysql decodes fixed-width parameters (integers, floats) into Go numbers
// and hands every length-encoded one (strings, blobs, decimals, temporals) over
// as a gomysql.TypedBytes. Those are rendered per their MySQL type by
// renderTypedParam, the way the row capture renders column values.
func stringifyArgs(args []any) *store.QueryParameters {
	if len(args) == 0 {
		return nil
	}

	values := make([]string, len(args))
	for i, a := range args {
		switch typed := a.(type) {
		case nil:
			values[i] = "NULL"
		case gomysql.TypedBytes:
			values[i] = renderTypedParam(typed)
		case []byte:
			values[i] = renderTypedParam(gomysql.TypedBytes{Type: gomysql.MYSQL_TYPE_BLOB, Bytes: typed})
		default:
			values[i] = fmt.Sprintf("%v", a)
		}
	}

	return &store.QueryParameters{Values: values}
}

// renderTypedParam renders one length-encoded parameter.
//
// Temporal types arrive in the binary protocol's packed form and are rendered
// as their textual form ("2026-12-14 09:30:00"). Binary types, and any text
// value that is not valid UTF-8, use the row capture's {"$bytes": …} marker.
// Everything else (text, decimal, JSON, enum, set) is the string it is on the
// wire. A BLOB holding valid UTF-8 is recorded as text, as jsonBytesValue
// records a BLOB column.
func renderTypedParam(tb gomysql.TypedBytes) string {
	if text, ok := temporalParam(tb); ok {
		return text
	}

	b := tb.Bytes
	size := len(b)
	truncated := size > maxParamValueBytes

	if truncated {
		b = b[:maxParamValueBytes]
	}

	switch tb.Type {
	case gomysql.MYSQL_TYPE_GEOMETRY, gomysql.MYSQL_TYPE_BIT, gomysql.MYSQL_TYPE_VECTOR,
		// A temporal value temporalParam could not decode.
		gomysql.MYSQL_TYPE_DATE, gomysql.MYSQL_TYPE_NEWDATE, gomysql.MYSQL_TYPE_DATETIME,
		gomysql.MYSQL_TYPE_TIMESTAMP, gomysql.MYSQL_TYPE_TIME:
		return bytesParam(b, tb.Type, size, truncated)
	}

	text := b
	if truncated {
		text = trimPartialRune(b)
	}

	if utf8.Valid(text) {
		if truncated {
			return fmt.Sprintf("%s…[truncated, %d bytes]", text, size)
		}

		return string(text)
	}

	return bytesParam(b, tb.Type, size, truncated)
}

// temporalParam decodes a DATE, DATETIME, TIMESTAMP or TIME parameter from its
// packed binary form. ok is false for any other type, or for a value whose
// length is not one the protocol defines (it is then recorded as bytes).
func temporalParam(tb gomysql.TypedBytes) (string, bool) {
	var (
		out []byte
		err error
	)

	switch tb.Type {
	case gomysql.MYSQL_TYPE_DATE, gomysql.MYSQL_TYPE_NEWDATE:
		out, err = gomysql.FormatBinaryDate(len(tb.Bytes), tb.Bytes)
	case gomysql.MYSQL_TYPE_DATETIME, gomysql.MYSQL_TYPE_TIMESTAMP:
		out, err = gomysql.FormatBinaryDateTime(len(tb.Bytes), tb.Bytes)
	case gomysql.MYSQL_TYPE_TIME:
		out, err = gomysql.FormatBinaryTime(len(tb.Bytes), tb.Bytes)
	default:
		return "", false
	}

	if err != nil {
		return "", false
	}

	return string(out), true
}

// bytesParam renders binary data with the row capture's $bytes marker, plus
// the original size when the value was cut.
func bytesParam(b []byte, tp byte, size int, truncated bool) string {
	marker := map[string]any{
		"$bytes": base64.StdEncoding.EncodeToString(b),
		"$type":  bytesTypeName(tp),
	}

	if truncated {
		marker["$truncated"] = true
		marker["$size"] = size
	}

	out, _ := json.Marshal(marker) // a map of strings, bools and ints always marshals

	return string(out)
}

// bytesTypeName is the $type a binary parameter is recorded with.
func bytesTypeName(tp byte) string {
	switch tp {
	case gomysql.MYSQL_TYPE_GEOMETRY:
		return "geometry"
	case gomysql.MYSQL_TYPE_BIT:
		return "bit"
	case gomysql.MYSQL_TYPE_VECTOR:
		return "vector"
	case gomysql.MYSQL_TYPE_TINY_BLOB, gomysql.MYSQL_TYPE_MEDIUM_BLOB,
		gomysql.MYSQL_TYPE_LONG_BLOB, gomysql.MYSQL_TYPE_BLOB:
		return "blob"
	default:
		return "binary"
	}
}

// trimPartialRune drops an incomplete UTF-8 sequence a byte cut left at the end.
func trimPartialRune(b []byte) []byte {
	for i := 0; i < utf8.UTFMax && len(b) > 0; i++ {
		if utf8.Valid(b) {
			return b
		}

		b = b[:len(b)-1]
	}

	return b
}
