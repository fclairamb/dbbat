package shared

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// The two ways of running a query held in a string that the Oracle reader did
// not know: `OPEN <cursor> FOR '<query>'` and `DBMS_XMLGEN.GETXML('<query>')`.
// Their string was matched only as a literal, so a concatenation split across
// a blocked package name walked past oracleBlockedPatterns.
const (
	oracleXMLGenSplitUTLHTTP = "SELECT DBMS_XMLGEN.GETXML('SELECT UTL_' || " +
		"'HTTP.REQUEST(''http://acme.example/'') FROM dual') FROM dual"
	oracleOpenForSplitUTLHTTP = "DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR 'SELECT UTL_' || " +
		"'HTTP.REQUEST(''http://acme.example/'') FROM dual'; END;"
	oracleOpenForParenSplitUTLHTTP = "DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR ('SELECT UTL_' || " +
		"'HTTP.REQUEST(''http://acme.example/'') FROM dual'); END;"
	oracleOpenForParenVariable = "DECLARE rc SYS_REFCURSOR; v VARCHAR2(200) := :1; BEGIN OPEN rc FOR (v); END;"
	oracleOpenForVariable      = "DECLARE rc SYS_REFCURSOR; v VARCHAR2(200) := :1; BEGIN OPEN rc FOR v; END;"
)

func TestOracleDynamicSQL_StringQueries(t *testing.T) {
	t.Parallel()

	tests := []dynamicCase{
		{
			name: "open for literal", sql: "BEGIN OPEN rc FOR 'SELECT * FROM emp'; END;",
			texts: []string{"SELECT * FROM emp"}, readable: true,
		},
		{
			name: "open for concatenation", sql: oracleOpenForSplitUTLHTTP,
			texts: []string{"SELECT UTL_HTTP.REQUEST('http://acme.example/') FROM dual"}, readable: true,
		},
		{
			name: "open for literal with using", sql: "BEGIN OPEN rc FOR 'SELECT * FROM emp WHERE id = :1' USING v; END;",
			texts: []string{"SELECT * FROM emp WHERE id = :1"}, readable: true,
		},
		{
			name: "open bind cursor", sql: "BEGIN OPEN :rc FOR 'SELECT 1 FROM dual'; END;",
			texts: []string{"SELECT 1 FROM dual"}, readable: true,
		},
		{
			name: "open qualified quoted cursor", sql: `BEGIN OPEN pkg . "Rc" FOR 'SELECT 1 FROM dual'; END;`,
			texts: []string{"SELECT 1 FROM dual"}, readable: true,
		},
		{name: "open for variable", sql: oracleOpenForVariable, opaque: true, readable: true},
		{name: "open for partial concatenation", sql: "BEGIN OPEN rc FOR 'SELECT * FROM ' || v_tab; END;", opaque: true, readable: true},
		{name: "open for static select", sql: "BEGIN OPEN rc FOR SELECT * FROM emp; END;", readable: true},
		{name: "open for static with", sql: "BEGIN OPEN rc FOR WITH x AS (SELECT 1 FROM dual) SELECT * FROM x; END;", readable: true},
		{
			name: "open for parenthesized concatenation", sql: "BEGIN OPEN rc FOR ('SELECT UTL_' || 'HTTP.REQUEST(''http://acme.example/'') FROM dual'); END;",
			texts: []string{"SELECT UTL_HTTP.REQUEST('http://acme.example/') FROM dual"}, readable: true,
		},
		{name: "open for parenthesized variable", sql: "BEGIN OPEN rc FOR (v); END;", opaque: true, readable: true},
		{name: "open for parenthesized literal then variable", sql: "BEGIN OPEN rc FOR ('SELECT 1 FROM dual') || v; END;", opaque: true, readable: true},
		{name: "open for parenthesized literal unclosed", sql: "BEGIN OPEN rc FOR ('SELECT 1 FROM dual' v); END;", opaque: true, readable: true},
		{name: "open for nested parenthesized select", sql: "BEGIN OPEN rc FOR ( ( SELECT * FROM emp)); END;", readable: true},
		{name: "open for parenthesized", sql: "BEGIN OPEN rc FOR (SELECT * FROM emp); END;", readable: true},
		{name: "open static cursor", sql: "BEGIN OPEN c; OPEN c(1); END;", readable: true},
		{name: "open as a column", sql: "SELECT open FROM t FOR UPDATE", readable: true},
		{name: "open for at end of text", sql: "OPEN rc FOR", readable: false},
		{name: "open unterminated quoted cursor", sql: `BEGIN OPEN "rc FOR v`, readable: false},
		{name: "open dangling qualifier", sql: "BEGIN OPEN pkg. FOR v; END;", readable: true},
		{
			name: "static open for scans its query", sql: "BEGIN OPEN rc FOR SELECT DBMS_XMLGEN.GETXML('SELECT 1 FROM dual') FROM dual; END;",
			texts: []string{"SELECT 1 FROM dual"}, readable: true,
		},
		{
			name: "getxml literal", sql: "SELECT DBMS_XMLGEN.GETXML('SELECT * FROM emp') FROM dual",
			texts: []string{"SELECT * FROM emp"}, readable: true,
		},
		{
			name: "getxml concatenation", sql: oracleXMLGenSplitUTLHTTP,
			texts: []string{"SELECT UTL_HTTP.REQUEST('http://acme.example/') FROM dual"}, readable: true,
		},
		{
			name: "getxmltype qualified lower case", sql: "select sys.dbms_xmlgen . getxmltype ( 'select 1 from dual' ) from dual",
			texts: []string{"select 1 from dual"}, readable: true,
		},
		{
			name: "newcontext named argument", sql: "BEGIN ctx := DBMS_XMLGEN.NEWCONTEXT(queryString => 'SELECT 1 FROM dual'); END;",
			texts: []string{"SELECT 1 FROM dual"}, readable: true,
		},
		{
			name: "xmlquery package", sql: "SELECT DBMS_XMLQUERY.GETXML('SELECT 1 FROM dual') FROM dual",
			texts: []string{"SELECT 1 FROM dual"}, readable: true,
		},
		{name: "getxml column", sql: "SELECT DBMS_XMLGEN.GETXML(q) FROM queries", opaque: true, readable: true},
		{name: "getxml cursor", sql: "SELECT DBMS_XMLGEN.GETXML(CURSOR(SELECT * FROM emp)) FROM dual", readable: true},
		{name: "xmlgen other function", sql: "BEGIN DBMS_XMLGEN.CLOSECONTEXT(ctx); END;", readable: true},
		{name: "xmlgen package alone", sql: "SELECT 1 FROM dual WHERE x = DBMS_XMLGEN", readable: true},
		{name: "getxml without call", sql: "SELECT DBMS_XMLGEN.GETXML FROM dual", readable: true},
		{name: "nested in execute immediate", sql: "BEGIN EXECUTE IMMEDIATE 'BEGIN OPEN rc FOR v; END;'; END;", readable: false},
		{
			name: "static forms inside execute immediate", sql: "BEGIN EXECUTE IMMEDIATE 'DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR SELECT 1 FROM dual; END;'; END;",
			texts: []string{"DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR SELECT 1 FROM dual; END;"}, readable: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dyn, readable := OracleDynamicSQL(tc.sql)
			tc.check(t, "OracleDynamicSQL", dyn, readable)
		})
	}
}

// TestValidateOracleQuery_StringQueriesReachBlockedPatterns is the finding: the
// concatenated query behind DBMS_XMLGEN.GETXML and OPEN … FOR is refused by
// the always-blocked list under every grant, and a query built at run time by
// the opaque control.
func TestValidateOracleQuery_StringQueriesReachBlockedPatterns(t *testing.T) {
	t.Parallel()

	readOnly := controlGrant(store.ControlReadOnly)
	fullWrite := controlGrant()
	opaqueOnly := controlGrant(store.ControlBlockOpaqueDynamicSQL)

	for _, sql := range []string{oracleXMLGenSplitUTLHTTP, oracleOpenForSplitUTLHTTP, oracleOpenForParenSplitUTLHTTP} {
		for name, grant := range map[string]*store.Grant{
			"read_only": readOnly, "full write": fullWrite, "block_opaque_dynamic_sql": opaqueOnly,
		} {
			require.ErrorIs(t, ValidateOracleQuery(sql, grant), ErrOraclePatternBlocked, "%s under %s", sql, name)
		}
	}

	require.ErrorIs(t, ValidateOracleQuery(oracleOpenForVariable, opaqueOnly), ErrDynamicSQLOpaque)
	require.ErrorIs(t, ValidateOracleQuery(oracleOpenForVariable, readOnly), ErrDynamicSQLOpaque)
	require.ErrorIs(t, ValidateOracleQuery(oracleOpenForParenVariable, opaqueOnly), ErrDynamicSQLOpaque)
	require.ErrorIs(t, ValidateOracleQuery("SELECT DBMS_XMLGEN.GETXML(q) FROM queries", opaqueOnly), ErrDynamicSQLOpaque)

	// Positive controls.
	require.NoError(t, ValidateOracleQuery(
		"DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR (SELECT * FROM emp); END;", opaqueOnly))
	require.NoError(t, ValidateOracleQuery("SELECT DBMS_XMLGEN.GETXML('SELECT * FROM emp') FROM dual", readOnly))
	require.NoError(t, ValidateOracleQuery(
		"DECLARE rc SYS_REFCURSOR; BEGIN OPEN rc FOR SELECT * FROM emp; END;", readOnly))
	require.NoError(t, ValidateOracleQuery(oracleOpenForVariable, fullWrite))
	require.NoError(t, ValidateOracleQuery("SELECT DBMS_XMLGEN.GETXML(CURSOR(SELECT * FROM emp)) FROM dual", readOnly))
}
