package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// TestMySQLLiteralDecodesServerEscapes pins the payload dbbat reads out of a
// prepared literal to the text MySQL decodes from it.
func TestMySQLLiteralDecodesServerEscapes(t *testing.T) {
	t.Parallel()

	for sql, want := range map[string]string{
		`PREPARE s FROM 'a\tb\nc\rd'`:      "a\tb\nc\rd",
		`PREPARE s FROM 'a\0b\Zc\bd'`:      "a\x00b\x1ac\bd",
		`PREPARE s FROM 'LIKE ''\%\_'''`:   `LIKE '\%\_'`,
		`PREPARE s FROM 'a\qb\\c'`:         `aqb\c`,
		`PREPARE s FROM 'SELECT \'é\''`:    "SELECT 'é'",
		`PREPARE s FROM 'SELECT ''\é'''`:   "SELECT 'é'",
		`EXECUTE IMMEDIATE '\tSELECT 1'`:   "\tSELECT 1",
		`PREPARE s FROM "SELECT \"x\" t"`:  `SELECT "x" t`,
		`PREPARE s FROM 'SELECT ''a\nb'''`: "SELECT 'a\nb'",
	} {
		dyn, readable := MySQLDynamicSQL(sql)
		require.True(t, readable, sql)
		require.Len(t, dyn.Payloads, 1, sql)
		assert.Equal(t, want, dyn.Payloads[0], sql)
	}
}

// TestMySQLEscapedPayloadIsChecked: a statement whose first keyword follows an
// escaped tab, newline or carriage return is the statement itself to the
// server, so it is refused exactly like the unescaped spelling.
func TestMySQLEscapedPayloadIsChecked(t *testing.T) {
	t.Parallel()

	blockDDL := controlGrant(store.ControlBlockDDL)
	readOnly := controlGrant(store.ControlReadOnly)
	fullWrite := controlGrant()

	for _, tc := range []struct {
		sql   string
		grant *store.Grant
	}{
		{`PREPARE s FROM '\tDROP TABLE t'`, blockDDL},
		{`PREPARE s FROM '\nCREATE TABLE t (a int)'`, blockDDL},
		{`PREPARE s FROM '\r\tALTER TABLE t ADD b int'`, blockDDL},
		{`EXECUTE IMMEDIATE '\tDROP TABLE t'`, blockDDL},
		{`PREPARE s FROM '\tDELETE FROM t'`, readOnly},
		{`PREPARE s FROM '\tCALL p()'`, readOnly},
		{`PREPARE s FROM '\tSHUTDOWN'`, fullWrite},
		{`PREPARE s FROM '\tALTER USER u IDENTIFIED BY ''x'''`, fullWrite},
	} {
		plain := ValidateMySQLQuery(unescapedTwin(tc.sql), tc.grant)
		require.Error(t, plain, "control: the unescaped twin of %s must be refused", tc.sql)
		assert.ErrorIs(t, ValidateMySQLQuery(tc.sql, tc.grant), plain, tc.sql)
	}
}

// unescapedTwin drops the leading escaped whitespace from the literal, which is
// the statement the server prepares in both spellings.
func unescapedTwin(sql string) string {
	out := []byte{}

	for i := 0; i < len(sql); i++ {
		if sql[i] == '\\' && i+1 < len(sql) && (sql[i+1] == 't' || sql[i+1] == 'n' || sql[i+1] == 'r') {
			i++

			continue
		}

		out = append(out, sql[i])
	}

	return string(out)
}

// TestMySQLEscapedPayloadPositiveControl: reads stay allowed whatever escapes
// their literal carries.
func TestMySQLEscapedPayloadPositiveControl(t *testing.T) {
	t.Parallel()

	grant := controlGrant(store.ControlReadOnly, store.ControlBlockDDL)

	for _, sql := range []string{
		`PREPARE s FROM '\tSELECT 1'`,
		`PREPARE s FROM 'SELECT ''a\tb'', ''\%'' FROM t'`,
		`PREPARE s FROM 'SELECT \'DROP TABLE t\''`,
		`EXECUTE IMMEDIATE '\nSELECT 1'`,
	} {
		assert.NoError(t, ValidateMySQLQuery(sql, grant), sql)
	}
}
