package decode

import (
	"bytes"
	"strings"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/dump"
)

const hostile = "SELECT '\x1b[2J\x1b]0;pwn\x07 \u009b31m \x7f é \u65e5\u672c' \xff"

func assertNoControl(t *testing.T, s string) {
	t.Helper()

	for _, r := range s {
		assert.False(t, r < 0x20 || (r >= 0x7f && r <= 0x9f), "control rune %U in %q", r, s)
	}
}

func TestSanitize(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "é \u65e5\u672c plain", sanitize("é \u65e5\u672c plain"))
	assert.Equal(t, `\x1b[2J\x7f\u009b\xff`, sanitize("\x1b[2J\x7f\u009b\xff"))
	assert.Equal(t, `"a \\ \" é"`, quote(`a \ " é`))
}

func TestPostgres_ControlBytesEscaped(t *testing.T) {
	t.Parallel()

	query := encodeFrontend(t,
		&pgproto3.StartupMessage{
			ProtocolVersion: pgproto3.ProtocolVersion30,
			Parameters:      map[string]string{"user": "alice"},
		},
		&pgproto3.Query{String: hostile},
	)
	rows := encodeBackend(t,
		&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("c")}}},
		&pgproto3.DataRow{Values: [][]byte{[]byte("\x1b[31mred")}},
	)

	split := newPostgresSplitter(Options{ShowRows: true})
	lines := feed(t, split, 0, dump.DirClientToServer, query)
	lines = append(lines, feed(t, split, ms, dump.DirServerToClient, rows)...)

	joined := strings.Join(lines, " ")
	assertNoControl(t, joined)
	assert.Contains(t, joined, `\x1b[2J`)
	assert.Contains(t, joined, `\u009b`)
	assert.Contains(t, joined, `\x1b[31mred`)
	assert.Contains(t, joined, "é \u65e5\u672c")
}

func TestMySQL_ControlBytesEscaped(t *testing.T) {
	t.Parallel()

	query := mysqlPacket(0, mysqlCommandPayload(gomysql.COM_QUERY, hostile))
	lines := feedSplitter(t, newMySQLSplitter(Options{}), 0, dump.DirClientToServer, query)

	joined := strings.Join(lines, " ")
	assertNoControl(t, joined)
	assert.Contains(t, joined, `\x1b[2J`)
}

func TestWriteMessages_Sanitizes(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	require.NoError(t, writeMessages(&out, []Message{{Text: "a\x1bb"}}))
	assert.Equal(t, "0s C> a\\x1bb\n", out.String())
}
