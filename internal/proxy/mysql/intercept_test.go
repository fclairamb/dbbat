package mysql

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func typed(tp byte, b []byte) gomysql.TypedBytes {
	return gomysql.TypedBytes{Type: tp, Bytes: b}
}

// packedDateTime is a DATETIME parameter in the binary protocol's 7-byte form.
func packedDateTime(year uint16, month, day, hour, minute, second byte) []byte {
	b := make([]byte, 7)
	binary.LittleEndian.PutUint16(b, year)
	b[2], b[3], b[4], b[5], b[6] = month, day, hour, minute, second

	return b
}

func decodeBytesMarker(t *testing.T, s string) map[string]any {
	t.Helper()

	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(s), &m), "not a $bytes marker: %q", s)

	return m
}

func TestStringifyArgs_TypedBytes(t *testing.T) {
	t.Parallel()

	blob := []byte{0x00, 0xff, 0xfe, 0x01}
	params := stringifyArgs([]any{
		typed(gomysql.MYSQL_TYPE_VAR_STRING, []byte("hello")),
		typed(gomysql.MYSQL_TYPE_BLOB, blob),
		typed(gomysql.MYSQL_TYPE_DATETIME, packedDateTime(2026, 12, 14, 9, 30, 5)),
		typed(gomysql.MYSQL_TYPE_NEWDECIMAL, []byte("12.50")),
		typed(gomysql.MYSQL_TYPE_BLOB, []byte("readable blob")),
	})
	require.NotNil(t, params)
	require.Len(t, params.Values, 5)

	assert.Equal(t, "hello", params.Values[0])

	m := decodeBytesMarker(t, params.Values[1])
	assert.Equal(t, "AP/+AQ==", m["$bytes"])
	assert.Equal(t, "blob", m["$type"])
	assert.NotContains(t, m, "$truncated")

	assert.Equal(t, "2026-12-14 09:30:05", params.Values[2])
	assert.Equal(t, "12.50", params.Values[3])
	assert.Equal(t, "readable blob", params.Values[4], "a UTF-8 BLOB is text, as in row capture")
}

func TestStringifyArgs_Temporal(t *testing.T) {
	t.Parallel()

	date := make([]byte, 4)
	binary.LittleEndian.PutUint16(date, 2026)
	date[2], date[3] = 1, 2

	timeVal := []byte{1, 0, 0, 0, 0, 3, 4, 5} // negative, 0 days, 03:04:05

	params := stringifyArgs([]any{
		typed(gomysql.MYSQL_TYPE_DATE, date),
		typed(gomysql.MYSQL_TYPE_TIMESTAMP, nil),
		typed(gomysql.MYSQL_TYPE_TIME, timeVal),
		typed(gomysql.MYSQL_TYPE_DATETIME, []byte{1, 2, 3}), // not a defined length
	})

	assert.Equal(t, "2026-01-02", params.Values[0])
	assert.Equal(t, "0000-00-00 00:00:00", params.Values[1])
	assert.Equal(t, "-03:04:05", params.Values[2])

	m := decodeBytesMarker(t, params.Values[3])
	assert.Equal(t, "binary", m["$type"])
}

func TestStringifyArgs_BinaryTypes(t *testing.T) {
	t.Parallel()

	params := stringifyArgs([]any{
		typed(gomysql.MYSQL_TYPE_GEOMETRY, []byte("ascii-looking")),
		typed(gomysql.MYSQL_TYPE_BIT, []byte{0x05}),
		typed(gomysql.MYSQL_TYPE_VECTOR, []byte{0, 0, 128, 63}),
		typed(gomysql.MYSQL_TYPE_STRING, []byte{0xc3, 0x28}), // VARBINARY, not UTF-8
		[]byte{0xff},
	})

	wantTypes := []string{"geometry", "bit", "vector", "binary", "blob"}
	for i, want := range wantTypes {
		m := decodeBytesMarker(t, params.Values[i])
		assert.Equal(t, want, m["$type"], "value %d", i)
	}
}

func TestStringifyArgs_Truncates(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", maxParamValueBytes-1) + "é" + "tail"
	bigBlob := make([]byte, maxParamValueBytes+10)
	bigBlob[0] = 0xff

	params := stringifyArgs([]any{
		typed(gomysql.MYSQL_TYPE_VAR_STRING, []byte(long)),
		typed(gomysql.MYSQL_TYPE_LONG_BLOB, bigBlob),
	})

	text := params.Values[0]
	assert.True(t, strings.HasPrefix(text, strings.Repeat("a", maxParamValueBytes-1)+"…[truncated, "))
	assert.Contains(t, text, "65541 bytes]")
	assert.NotContains(t, text, "tail")

	m := decodeBytesMarker(t, params.Values[1])
	assert.Equal(t, true, m["$truncated"])
	assert.InDelta(t, float64(maxParamValueBytes+10), m["$size"], 0)
	assert.Len(t, m["$bytes"], (maxParamValueBytes+2)/3*4, "only the first maxParamValueBytes are kept")
}

// Positive control: values go-mysql already decodes are recorded as before.
func TestStringifyArgs_Scalars(t *testing.T) {
	t.Parallel()

	assert.Nil(t, stringifyArgs(nil))

	params := stringifyArgs([]any{int64(-7), float64(1.5), nil, "plain", uint64(9)})
	assert.Equal(t, []string{"-7", "1.5", "NULL", "plain", "9"}, params.Values)
}
