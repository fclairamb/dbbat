package shared

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

// A client that switches the session into NO_BACKSLASH_ESCAPES, ANSI_QUOTES or a
// mode including it (ORACLE) makes
// the server parse later statements the way dbbat does not, so the switch is
// refused on every grant. These fail against the unfixed validator (the guard
// removed), where every one returns nil.
func TestValidateMySQLQuery_RefusesUnsafeSQLModeSwitch(t *testing.T) {
	t.Parallel()

	grants := map[string]*store.Grant{
		"full":     {Definition: &store.GrantDefinition{}},
		"readonly": {Definition: &store.GrantDefinition{Controls: []string{store.ControlReadOnly}}},
	}

	refused := []struct{ sql, reason string }{
		{"SET sql_mode='NO_BACKSLASH_ESCAPES'", "no_backslash_escapes literal"},
		{"SET sql_mode='ORACLE'", "oracle literal"},
		{"SET SESSION sql_mode = 'ORACLE'", "session scope"},
		{"SET @@session.sql_mode='NO_BACKSLASH_ESCAPES'", "@@session prefix"},
		{"SET @@sql_mode = 'ANSI,NO_BACKSLASH_ESCAPES'", "token inside a list"},
		{"SET sql_mode='ansi,oracle'", "lowercase token in a list"},
		{"SET autocommit=1, sql_mode='ORACLE'", "second assignment in the SET"},
		{"SET sql_mode=CONCAT(@@sql_mode,',NO_BACKSLASH_ESCAPES')", "expression value (fail closed)"},
		{"SET `sql_mode`='NO_BACKSLASH_ESCAPES'", "backticked name"},
		{"SET @@session.`sql_mode`='NO_BACKSLASH_ESCAPES'", "backticked name after a scope"},
		{"SET @@`sql_mode`='NO_BACKSLASH_ESCAPES'", "backticked name after @@"},
		{"SET @@session . sql_mode := 'ORACLE'", "spaced scope and := operator"},
		{"SET sql_mode='NO_BACKSLASH' '_ESCAPES'", "adjacent literals"},
		{"SET sql_mode='' 'ANSI_QUOTES'", "adjacent literals, safe first half"},
		{"SET sql_mode='NO_BACK\\SLASH_ESCAPES'", "escape inside the literal"},
		{"SET sql_mode='ANSI_QUOTES'", "ansi_quotes literal"},
		{"SET sql_mode=\"ANSI\"", "ansi combination mode"},
		{"SET sql_mode='MSSQL'", "mssql combination mode"},
		{"SET sql_mode=ANSI_QUOTES", "bare word value"},
		{"SET sql_mode='SOME_FUTURE_MODE'", "unknown mode (fail closed)"},
		{"SET sql_mode=@old_mode", "user variable (fail closed)"},
		{"SET sql_mode=@@global.sql_mode", "global value (fail closed)"},
		{"SET sql_mode=?", "bound parameter (fail closed)"},
		{"SET sql_mode=CONCAT('NO_BACKSLASH','_ESCAPES')", "concat of partial names"},
		{"SET /*x*/ sql_mode /*y*/ = /*z*/ 'ORACLE'", "comments between the tokens"},
		{"SET /*!50000 sql_mode='ORACLE' */", "executable comment"},
		{"SET STATEMENT sql_mode='ANSI_QUOTES' FOR SELECT 1", "SET STATEMENT"},
		{"SET @a='sql_mode', sql_mode='ORACLE'", "after a literal naming it"},
		{"PREPARE s FROM 'SET sql_mode=\"ORACLE\"'", "prepared text"},
		{"SET sql_mode=DEFAULT", "DEFAULT value (server default may be unsafe)"},
		{"SET sql_mode = 5242880", "numeric mask (fail closed)"},
	}
	for _, tt := range refused {
		for gname, g := range grants {
			t.Run(gname+"/"+tt.reason, func(t *testing.T) {
				t.Parallel()
				assert.ErrorIs(t, ValidateMySQLQuery(tt.sql, g), ErrMySQLUnsafeSQLMode,
					"should refuse: %s", tt.sql)
			})
		}
	}
}

// Positive controls: ordinary sql_mode use, reads, and statements that merely
// mention the mode names stay allowed.
func TestValidateMySQLQuery_AllowsSafeSQLModeUse(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{}}
	allowed := []string{
		"SET sql_mode='STRICT_TRANS_TABLES'",
		"SET SESSION sql_mode = 'STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION'",
		"SET @@session.sql_mode = 'STRICT_TRANS_TABLES'",
		"SET sql_mode=''",
		"SET sql_mode=@@sql_mode",
		"SET @@SESSION.sql_mode = CONCAT(@@sql_mode, ',STRICT_ALL_TABLES'), @@SESSION.wait_timeout = 2147483",
		"SET sql_mode=CONCAT(CONCAT(@@session.sql_mode, ',STRICT_ALL_TABLES'), ',NO_AUTO_VALUE_ON_ZERO')",
		"SET STATEMENT sql_mode='' FOR SELECT 1",
		"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */",
		"SET @sql_mode = 'ORACLE'",
		"SET @note = 'sql_mode=ORACLE'",
		"SELECT routine_name FROM information_schema.routines WHERE sql_mode = @wanted",
		"SELECT @@sql_mode",
		"SELECT @@session.sql_mode",
		"SELECT 'ORACLE' AS sql_mode",
		"SELECT * FROM t WHERE note = 'SET sql_mode=ORACLE'",
	}
	for _, sql := range allowed {
		require.NoError(t, ValidateMySQLQuery(sql, grant), "should allow: %s", sql)
	}
}
