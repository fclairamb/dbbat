package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

func TestIsWriteQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// Write queries
		{name: "INSERT statement", sql: "INSERT INTO users (name) VALUES ('test')", expected: true},
		{name: "UPDATE statement", sql: "UPDATE users SET name = 'test' WHERE id = 1", expected: true},
		{name: "DELETE statement", sql: "DELETE FROM users WHERE id = 1", expected: true},
		{name: "DROP statement", sql: "DROP TABLE users", expected: true},
		{name: "TRUNCATE statement", sql: "TRUNCATE TABLE users", expected: true},
		{name: "CREATE statement", sql: "CREATE TABLE users (id INT)", expected: true},
		{name: "ALTER statement", sql: "ALTER TABLE users ADD COLUMN name TEXT", expected: true},
		{name: "GRANT statement", sql: "GRANT SELECT ON users TO user1", expected: true},
		{name: "REVOKE statement", sql: "REVOKE SELECT ON users FROM user1", expected: true},

		// Write queries with leading whitespace
		{name: "INSERT with whitespace", sql: "  INSERT INTO users (name) VALUES ('test')", expected: true},
		{name: "UPDATE with newline", sql: "\nUPDATE users SET name = 'test'", expected: true},
		{name: "DELETE with tab", sql: "\tDELETE FROM users", expected: true},

		// Write queries lowercase
		{name: "insert lowercase", sql: "insert into users (name) values ('test')", expected: true},
		{name: "update lowercase", sql: "update users set name = 'test'", expected: true},
		{name: "delete lowercase", sql: "delete from users", expected: true},

		// Read queries
		{name: "SELECT statement", sql: "SELECT * FROM users", expected: false},
		{name: "SELECT with WHERE", sql: "SELECT id, name FROM users WHERE id = 1", expected: false},
		{name: "WITH clause", sql: "WITH cte AS (SELECT * FROM users) SELECT * FROM cte", expected: false},
		{name: "EXPLAIN statement", sql: "EXPLAIN SELECT * FROM users", expected: false},
		{name: "SHOW statement", sql: "SHOW tables", expected: false},

		// Edge cases
		{name: "empty string", sql: "", expected: false},
		{name: "only whitespace", sql: "   ", expected: false},
		{name: "SELECT containing INSERT keyword", sql: "SELECT * FROM users WHERE action = 'INSERT'", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := isWriteQuery(tt.sql)
			if result != tt.expected {
				t.Errorf("isWriteQuery(%q) = %v, want %v", tt.sql, result, tt.expected)
			}
		})
	}
}

func TestWriteKeywords(t *testing.T) {
	t.Parallel()

	// Ensure all expected write keywords are detected by isWriteQuery
	expectedKeywords := []string{
		"INSERT", "UPDATE", "DELETE", "DROP", "TRUNCATE",
		"CREATE", "ALTER", "GRANT", "REVOKE",
	}

	for _, kw := range expectedKeywords {
		if !isWriteQuery(kw + " something") {
			t.Errorf("isWriteQuery(%q) should return true", kw+" something")
		}
	}
}

func TestIsReadOnlyBypassAttempt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// Should block - attempts to disable read-only mode
		{
			name:     "SET SESSION with off",
			sql:      "SET SESSION default_transaction_read_only = off;",
			expected: true,
		},
		{
			name:     "SET SESSION with false",
			sql:      "SET SESSION default_transaction_read_only = false;",
			expected: true,
		},
		{
			name:     "SET SESSION with 0",
			sql:      "SET SESSION default_transaction_read_only = 0;",
			expected: true,
		},
		{
			name:     "SET with TO syntax",
			sql:      "SET default_transaction_read_only TO off;",
			expected: true,
		},
		{
			name:     "SET with TO false",
			sql:      "SET default_transaction_read_only TO false;",
			expected: true,
		},
		{
			name:     "RESET command",
			sql:      "RESET default_transaction_read_only;",
			expected: true,
		},
		{
			name:     "RESET SESSION command",
			sql:      "RESET SESSION default_transaction_read_only;",
			expected: true,
		},
		{
			name:     "SET SESSION AUTHORIZATION",
			sql:      "SET SESSION AUTHORIZATION postgres;",
			expected: true,
		},
		{
			name:     "SET AUTHORIZATION",
			sql:      "SET AUTHORIZATION DEFAULT;",
			expected: true,
		},
		{
			name:     "SET ROLE",
			sql:      "SET ROLE admin;",
			expected: true,
		},
		{
			name:     "case insensitive",
			sql:      "set session default_transaction_read_only = OFF;",
			expected: true,
		},
		{
			name:     "mixed case",
			sql:      "Set Session Default_Transaction_Read_Only = Off;",
			expected: true,
		},
		{
			name:     "with whitespace",
			sql:      "  SET SESSION default_transaction_read_only = off  ;",
			expected: true,
		},

		// Should allow - safe operations
		{
			name:     "SET to on",
			sql:      "SET SESSION default_transaction_read_only = on;",
			expected: false,
		},
		{
			name:     "SET to true",
			sql:      "SET SESSION default_transaction_read_only = true;",
			expected: false,
		},
		{
			name:     "SET to 1",
			sql:      "SET SESSION default_transaction_read_only = 1;",
			expected: false,
		},
		{
			name:     "SELECT query",
			sql:      "SELECT * FROM users;",
			expected: false,
		},
		{
			name:     "SET other parameter",
			sql:      "SET statement_timeout = 30000;",
			expected: false,
		},
		{
			name:     "SET work_mem",
			sql:      "SET work_mem = '64MB';",
			expected: false,
		},
		{
			name:     "SHOW command",
			sql:      "SHOW default_transaction_read_only;",
			expected: false,
		},
		{
			name:     "SHOW ALL",
			sql:      "SHOW ALL;",
			expected: false,
		},
		{
			name:     "empty string",
			sql:      "",
			expected: false,
		},
		// Note: Regex-based detection has limitations and may produce false positives
		// when keywords appear in string literals. This is acceptable since PostgreSQL
		// enforces read-only mode at the database level as defense-in-depth.
		{
			name:     "SELECT with keyword in string (known limitation - false positive)",
			sql:      "SELECT * FROM users WHERE notes LIKE '%SET ROLE%';",
			expected: true, // False positive, but acceptable for security
		},

		// Comments: PostgreSQL ignores them wherever whitespace is allowed, so
		// every pattern here — all of them span two or more keywords — used to be
		// walked through with an inline `/**/`.
		{
			name:     "SET ROLE split by a block comment",
			sql:      "SET/**/ROLE postgres;",
			expected: true,
		},
		{
			name:     "SET SESSION AUTHORIZATION with a comment between the keywords",
			sql:      "SET /* x */ SESSION /* y */ AUTHORIZATION postgres;",
			expected: true,
		},
		{
			name:     "read_only reset split by a line comment",
			sql:      "RESET -- why not\n default_transaction_read_only;",
			expected: true,
		},
		{
			name:     "a comment mentioning the bypass is still not one",
			sql:      "SELECT 1 /* do not SET ROLE here */",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := isReadOnlyBypassAttempt(tt.sql)
			if result != tt.expected {
				t.Errorf("isReadOnlyBypassAttempt(%q) = %v, want %v", tt.sql, result, tt.expected)
			}
		})
	}
}

func TestIsDDLQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// DDL queries
		{name: "CREATE TABLE", sql: "CREATE TABLE users (id INT)", expected: true},
		{name: "CREATE INDEX", sql: "CREATE INDEX idx ON users(name)", expected: true},
		{name: "ALTER TABLE", sql: "ALTER TABLE users ADD COLUMN name TEXT", expected: true},
		{name: "DROP TABLE", sql: "DROP TABLE users", expected: true},
		{name: "DROP INDEX", sql: "DROP INDEX idx", expected: true},
		{name: "TRUNCATE", sql: "TRUNCATE TABLE users", expected: true},
		{name: "lowercase create", sql: "create table test (id int)", expected: true},
		{name: "with whitespace", sql: "  DROP TABLE users", expected: true},

		// Non-DDL queries
		{name: "SELECT", sql: "SELECT * FROM users", expected: false},
		{name: "INSERT", sql: "INSERT INTO users (name) VALUES ('test')", expected: false},
		{name: "UPDATE", sql: "UPDATE users SET name = 'test'", expected: false},
		{name: "DELETE", sql: "DELETE FROM users", expected: false},
		{name: "empty string", sql: "", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := isDDLQuery(tt.sql)
			if result != tt.expected {
				t.Errorf("isDDLQuery(%q) = %v, want %v", tt.sql, result, tt.expected)
			}
		})
	}
}

func TestIsCopyQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// COPY queries
		{name: "COPY TO", sql: "COPY users TO STDOUT", expected: true},
		{name: "COPY FROM", sql: "COPY users FROM STDIN", expected: true},
		{name: "COPY with columns", sql: "COPY users (id, name) TO STDOUT", expected: true},
		{name: "lowercase copy", sql: "copy users to stdout", expected: true},
		{name: "with whitespace", sql: "  COPY users TO STDOUT", expected: true},

		// Non-COPY queries
		{name: "SELECT", sql: "SELECT * FROM users", expected: false},
		{name: "INSERT", sql: "INSERT INTO users (name) VALUES ('test')", expected: false},
		{name: "SELECT with COPY in string", sql: "SELECT * FROM users WHERE note LIKE '%COPY%'", expected: false},
		{name: "empty string", sql: "", expected: false},
		{name: "COPY then tab", sql: "COPY\tusers TO STDOUT", expected: true},
		{name: "COPY then newline", sql: "COPY\nusers TO STDOUT", expected: true},
		{name: "COPY subquery", sql: "COPY(SELECT 1) TO STDOUT", expected: true},
		{name: "alias copy_count", sql: "SELECT 1 AS copy_count", expected: false},
		{name: "table copy_log", sql: "SELECT * FROM copy_log", expected: false},
		{name: "table named copy_log first", sql: "copy_log", expected: false},

		// A leading comment changes what the statement looks like to dbbat but not
		// to PostgreSQL.
		{name: "leading block comment", sql: "/*x*/COPY users TO STDOUT", expected: true},
		{name: "leading line comment", sql: "-- note\nCOPY users TO STDOUT", expected: true},
		{name: "comment between COPY and its table", sql: "COPY/**/users TO STDOUT", expected: true},
		{name: "COPY inside a comment is not a COPY", sql: "SELECT 1 /* COPY users TO STDOUT */", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := isCopyQuery(tt.sql)
			if result != tt.expected {
				t.Errorf("isCopyQuery(%q) = %v, want %v", tt.sql, result, tt.expected)
			}
		})
	}
}

func TestIsPasswordChangeQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// Password change queries that should be blocked
		{name: "ALTER USER with PASSWORD", sql: "ALTER USER myuser WITH PASSWORD 'newpass'", expected: true},
		{name: "ALTER USER PASSWORD only", sql: "ALTER USER myuser PASSWORD 'newpass'", expected: true},
		{name: "ALTER ROLE with PASSWORD", sql: "ALTER ROLE myrole WITH PASSWORD 'newpass'", expected: true},
		{name: "ALTER ROLE ENCRYPTED PASSWORD", sql: "ALTER ROLE myrole WITH ENCRYPTED PASSWORD 'newpass'", expected: true},
		{name: "ALTER USER lowercase", sql: "alter user myuser with password 'newpass'", expected: true},
		{name: "ALTER ROLE mixed case", sql: "Alter Role myrole Password 'newpass'", expected: true},
		{name: "ALTER USER with whitespace", sql: "  ALTER USER myuser WITH PASSWORD 'newpass'", expected: true},
		{name: "ALTER USER complex", sql: "ALTER USER myuser WITH LOGIN PASSWORD 'newpass' VALID UNTIL 'infinity'", expected: true},

		// Non-password queries that should be allowed
		{name: "ALTER USER without PASSWORD", sql: "ALTER USER myuser WITH LOGIN", expected: false},
		{name: "ALTER ROLE without PASSWORD", sql: "ALTER ROLE myrole WITH SUPERUSER", expected: false},
		{name: "ALTER TABLE", sql: "ALTER TABLE users ADD COLUMN password VARCHAR(255)", expected: false},
		{name: "UPDATE with password column", sql: "UPDATE users SET password = 'newpass' WHERE id = 1", expected: false},
		{name: "SELECT with PASSWORD in text", sql: "SELECT * FROM users WHERE notes LIKE '%PASSWORD%'", expected: false},
		{name: "CREATE USER with PASSWORD", sql: "CREATE USER myuser WITH PASSWORD 'newpass'", expected: false}, // CREATE is different from ALTER
		{name: "empty string", sql: "", expected: false},
		{name: "SELECT statement", sql: "SELECT * FROM users", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := isPasswordChangeQuery(tt.sql)
			if result != tt.expected {
				t.Errorf("isPasswordChangeQuery(%q) = %v, want %v", tt.sql, result, tt.expected)
			}
		})
	}
}

func TestHandleQuery_BlocksReadOnlyBypass(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accessLevel string
		sql         string
		expectErr   error
	}{
		{
			name:        "read access blocks SET default_transaction_read_only off",
			accessLevel: "read",
			sql:         "SET SESSION default_transaction_read_only = off;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access blocks RESET default_transaction_read_only",
			accessLevel: "read",
			sql:         "RESET default_transaction_read_only;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access blocks SET AUTHORIZATION",
			accessLevel: "read",
			sql:         "SET SESSION AUTHORIZATION postgres;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access blocks SET ROLE",
			accessLevel: "read",
			sql:         "SET ROLE admin;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access allows SET to on",
			accessLevel: "read",
			sql:         "SET SESSION default_transaction_read_only = on;",
			expectErr:   nil,
		},
		{
			name:        "write access allows SET default_transaction_read_only off",
			accessLevel: "write",
			sql:         "SET SESSION default_transaction_read_only = off;",
			expectErr:   nil,
		},
		{
			name:        "write access allows SET ROLE",
			accessLevel: "write",
			sql:         "SET ROLE admin;",
			expectErr:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(tt.accessLevel)
			err := s.handleQuery(&pgproto3.Query{String: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleQuery() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleQuery() unexpected error: %v", err)
				}
			}
		})
	}
}

func TestHandleQuery_BlocksPasswordChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accessLevel string
		sql         string
		expectErr   error
	}{
		{
			name:        "write access blocks ALTER USER PASSWORD",
			accessLevel: "write",
			sql:         "ALTER USER myuser WITH PASSWORD 'newpass'",
			expectErr:   ErrPasswordChangeNotAllowed,
		},
		{
			name:        "read access blocks ALTER USER PASSWORD",
			accessLevel: "read",
			sql:         "ALTER USER myuser WITH PASSWORD 'newpass'",
			expectErr:   ErrPasswordChangeNotAllowed,
		},
		{
			name:        "write access blocks ALTER ROLE PASSWORD",
			accessLevel: "write",
			sql:         "ALTER ROLE myrole WITH PASSWORD 'newpass'",
			expectErr:   ErrPasswordChangeNotAllowed,
		},
		{
			name:        "write access allows ALTER USER without PASSWORD",
			accessLevel: "write",
			sql:         "ALTER USER myuser WITH LOGIN",
			expectErr:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(tt.accessLevel)
			err := s.handleQuery(&pgproto3.Query{String: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleQuery() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleQuery() unexpected error: %v", err)
				}
			}
		})
	}
}

func TestHandleParse_BlocksReadOnlyBypass(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accessLevel string
		sql         string
		expectErr   error
	}{
		{
			name:        "read access blocks SET default_transaction_read_only off",
			accessLevel: "read",
			sql:         "SET SESSION default_transaction_read_only = off;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access blocks RESET default_transaction_read_only",
			accessLevel: "read",
			sql:         "RESET default_transaction_read_only;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access blocks SET ROLE",
			accessLevel: "read",
			sql:         "SET ROLE admin;",
			expectErr:   ErrReadOnlyBypassAttempt,
		},
		{
			name:        "read access allows SELECT",
			accessLevel: "read",
			sql:         "SELECT * FROM users;",
			expectErr:   nil,
		},
		{
			name:        "write access allows SET ROLE",
			accessLevel: "write",
			sql:         "SET ROLE admin;",
			expectErr:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(tt.accessLevel)
			err := s.handleParse(&pgproto3.Parse{Query: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleParse() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleParse() unexpected error: %v", err)
				}
			}
		})
	}
}

func TestHandleParse_BlocksPasswordChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accessLevel string
		sql         string
		expectErr   error
	}{
		{
			name:        "write access blocks ALTER USER PASSWORD",
			accessLevel: "write",
			sql:         "ALTER USER myuser WITH PASSWORD 'newpass'",
			expectErr:   ErrPasswordChangeNotAllowed,
		},
		{
			name:        "read access blocks ALTER ROLE PASSWORD",
			accessLevel: "read",
			sql:         "ALTER ROLE myrole WITH PASSWORD 'newpass'",
			expectErr:   ErrPasswordChangeNotAllowed,
		},
		{
			name:        "write access allows ALTER TABLE with password column",
			accessLevel: "write",
			sql:         "ALTER TABLE users ADD COLUMN password TEXT",
			expectErr:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(tt.accessLevel)
			err := s.handleParse(&pgproto3.Parse{Query: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleParse() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleParse() unexpected error: %v", err)
				}
			}
		})
	}
}

func TestParseRowsAffected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		commandTag string
		expected   *int64
	}{
		// Standard command tags
		{name: "UPDATE with count", commandTag: "UPDATE 5", expected: ptr(int64(5))},
		{name: "DELETE with count", commandTag: "DELETE 10", expected: ptr(int64(10))},
		{name: "SELECT with count", commandTag: "SELECT 100", expected: ptr(int64(100))},

		// INSERT has format "INSERT oid count"
		{name: "INSERT with oid and count", commandTag: "INSERT 0 1", expected: ptr(int64(1))},
		{name: "INSERT multiple rows", commandTag: "INSERT 0 42", expected: ptr(int64(42))},

		// Commands without counts
		{name: "BEGIN", commandTag: "BEGIN", expected: nil},
		{name: "COMMIT", commandTag: "COMMIT", expected: nil},
		{name: "ROLLBACK", commandTag: "ROLLBACK", expected: nil},
		{name: "SET", commandTag: "SET", expected: nil},

		// Edge cases
		{name: "empty string", commandTag: "", expected: nil},
		{name: "single word", commandTag: "DISCARD", expected: nil},
		{name: "zero count", commandTag: "UPDATE 0", expected: ptr(int64(0))},
		{name: "large count", commandTag: "SELECT 999999", expected: ptr(int64(999999))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := parseRowsAffected(tt.commandTag)
			if tt.expected == nil {
				if result != nil {
					t.Errorf("parseRowsAffected(%q) = %d, want nil", tt.commandTag, *result)
				}
			} else {
				if result == nil {
					t.Errorf("parseRowsAffected(%q) = nil, want %d", tt.commandTag, *tt.expected)
				} else if *result != *tt.expected {
					t.Errorf("parseRowsAffected(%q) = %d, want %d", tt.commandTag, *result, *tt.expected)
				}
			}
		})
	}
}

// ptr is a helper to create a pointer to an int64.
func ptr(i int64) *int64 {
	return &i
}

// newTestSession creates a session with the given controls for testing.
// Use "read" for read-only access or "write" for full access.
func newTestSession(accessLevel string) *Session {
	var controls []string
	if accessLevel == "read" {
		controls = []string{store.ControlReadOnly}
	} else {
		controls = []string{} // Empty = full write access
	}

	return &Session{
		grant: &store.Grant{Definition: &store.GrantDefinition{Controls: controls}},
		extendedState: &extendedQueryState{
			preparedStatements: make(map[string]*preparedStatement),
			portals:            make(map[string]*portalState),
		},
		logger: slog.Default(),
	}
}

// newTestSessionWithControls creates a session with the specified controls for testing.
func newTestSessionWithControls(controls []string) *Session {
	return &Session{
		grant: &store.Grant{Definition: &store.GrantDefinition{Controls: controls}},
		extendedState: &extendedQueryState{
			preparedStatements: make(map[string]*preparedStatement),
			portals:            make(map[string]*portalState),
		},
		logger: slog.Default(),
	}
}

func TestHandleQuery_BlocksDDL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		controls  []string
		sql       string
		expectErr error
	}{
		{
			name:      "block_ddl blocks CREATE TABLE",
			controls:  []string{store.ControlBlockDDL},
			sql:       "CREATE TABLE test (id INT)",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks DROP TABLE",
			controls:  []string{store.ControlBlockDDL},
			sql:       "DROP TABLE test",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl allows SELECT",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT * FROM test",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows INSERT",
			controls:  []string{store.ControlBlockDDL},
			sql:       "INSERT INTO test (name) VALUES ('test')",
			expectErr: nil,
		},
		{
			name:      "block_ddl blocks DDL after a harmless statement",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 1; DROP TABLE t",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks DDL after a quoted semicolon",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT ';'; CREATE TABLE t (a int)",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks EXPLAIN ANALYZE CREATE TABLE AS",
			controls:  []string{store.ControlBlockDDL},
			sql:       "EXPLAIN ANALYZE CREATE TABLE t AS SELECT 1",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks EXPLAIN ANALYZE CREATE TABLE AS in a batch",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 1; EXPLAIN ANALYZE CREATE TABLE t AS SELECT 1",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl allows EXPLAIN ANALYZE SELECT",
			controls:  []string{store.ControlBlockDDL},
			sql:       "EXPLAIN ANALYZE SELECT * FROM t",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows EXPLAIN SELECT",
			controls:  []string{store.ControlBlockDDL},
			sql:       "EXPLAIN SELECT 1",
			expectErr: nil,
		},
		{
			name:      "block_copy does not see EXPLAIN ANALYZE COPY (not valid PostgreSQL)",
			controls:  []string{store.ControlBlockCopy},
			sql:       "EXPLAIN ANALYZE COPY t TO STDOUT",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows DDL text inside a literal",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 'x; DROP TABLE t'",
			expectErr: nil,
		},
		{
			name:      "block_copy blocks COPY after a harmless statement",
			controls:  []string{store.ControlBlockCopy},
			sql:       "SELECT 1; COPY t TO STDOUT",
			expectErr: ErrCopyNotPermitted,
		},
		{
			name:      "block_ddl blocks IMPORT FOREIGN SCHEMA",
			controls:  []string{store.ControlBlockDDL},
			sql:       "IMPORT FOREIGN SCHEMA remote FROM SERVER s INTO app",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks IMPORT FOREIGN SCHEMA behind a comment",
			controls:  []string{store.ControlBlockDDL},
			sql:       "/* x */ IMPORT FOREIGN SCHEMA remote FROM SERVER s INTO app",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks IMPORT FOREIGN SCHEMA as the second statement",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 1; IMPORT FOREIGN SCHEMA remote FROM SERVER s INTO app",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "no controls allows IMPORT FOREIGN SCHEMA",
			controls:  []string{},
			sql:       "IMPORT FOREIGN SCHEMA remote FROM SERVER s INTO app",
			expectErr: nil,
		},
		{
			name:      "block_ddl blocks SECURITY LABEL",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SECURITY LABEL ON TABLE t IS 'secret'",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks SECURITY LABEL behind a comment",
			controls:  []string{store.ControlBlockDDL},
			sql:       "/* x */ SECURITY LABEL ON TABLE t IS 'secret'",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks SECURITY LABEL as the second statement",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 1; SECURITY LABEL ON TABLE t IS 'secret'",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "no controls allows SECURITY LABEL",
			controls:  []string{},
			sql:       "SECURITY LABEL ON TABLE t IS 'secret'",
			expectErr: nil,
		},
		{
			name:      "block_ddl blocks REASSIGN OWNED",
			controls:  []string{store.ControlBlockDDL},
			sql:       "REASSIGN OWNED BY a TO b",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks REASSIGN OWNED behind a comment",
			controls:  []string{store.ControlBlockDDL},
			sql:       "/* x */ REASSIGN OWNED BY a TO b",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "block_ddl blocks REASSIGN OWNED as the second statement",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 1; REASSIGN OWNED BY a TO b",
			expectErr: ErrDDLNotPermitted,
		},
		{
			name:      "no controls allows REASSIGN OWNED",
			controls:  []string{},
			sql:       "REASSIGN OWNED BY a TO b",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows security_label column",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT security_label FROM t",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows IMPORT in a literal",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT 'IMPORT FOREIGN SCHEMA' AS note",
			expectErr: nil,
		},
		{
			name:      "block_ddl allows reassign column",
			controls:  []string{store.ControlBlockDDL},
			sql:       "SELECT reassign FROM t",
			expectErr: nil,
		},
		{
			name:      "no controls allows DDL",
			controls:  []string{},
			sql:       "CREATE TABLE test (id INT)",
			expectErr: nil,
		},
		{
			name:      "read_only already blocks DDL at PG level, proxy doesn't check",
			controls:  []string{store.ControlReadOnly},
			sql:       "CREATE TABLE test (id INT)",
			expectErr: ErrWriteNotPermitted, // read_only blocks all writes
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSessionWithControls(tt.controls)
			err := s.handleQuery(&pgproto3.Query{String: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleQuery() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleQuery() unexpected error: %v", err)
				}
			}
		})
	}
}

// TestBlockDDL_RefusesDoAndCall checks that block_ddl, a keyword check on the
// statement text, does not let a DO block or a CALL through: either body can
// run any DDL. Through both the simple (handleQuery) and the extended
// (handleParse) path, so the two cannot drift.
func TestBlockDDL_RefusesDoAndCall(t *testing.T) {
	t.Parallel()

	blockDDL := []string{store.ControlBlockDDL}

	tests := []struct {
		name      string
		controls  []string
		sql       string
		expectErr error
	}{
		{"DO block with DDL", blockDDL, "DO $$ BEGIN DROP TABLE t; END $$", ErrDDLProcedureCall},
		{
			"DO block with dynamic EXECUTE", blockDDL,
			"do language plpgsql $$ begin execute format('drop table %I', 't'); end $$", ErrDDLProcedureCall,
		},
		{"CALL", blockDDL, "CALL purge_schema()", ErrDDLProcedureCall},
		{"CALL after a comment", blockDDL, "/* hi */ call purge_schema()", ErrDDLProcedureCall},
		{"SELECT INTO a table", blockDDL, "SELECT a INTO t2 FROM t", ErrDDLNotPermitted},
		{"SELECT INTO behind a comment", blockDDL, "SELECT a INTO /* x */ t2 FROM t", ErrDDLNotPermitted},
		{"COMMENT ON", blockDDL, "COMMENT ON TABLE t IS 'x'", ErrDDLNotPermitted},
		{"block_ddl allows INSERT INTO SELECT", blockDDL, "INSERT INTO t SELECT a FROM u", nil},
		{"read_only refuses SELECT INTO", []string{store.ControlReadOnly}, "SELECT a INTO t2 FROM t", ErrWriteNotPermitted},
		{"DO as second statement of a batch", blockDDL, "SELECT 1; DO $$ BEGIN DROP TABLE t; END $$", ErrDDLProcedureCall},
		{"block_ddl allows SELECT", blockDDL, "SELECT * FROM t", nil},
		{"block_ddl allows INSERT", blockDDL, "INSERT INTO t (id) VALUES (1)", nil},
		{"block_ddl allows UPDATE", blockDDL, "UPDATE t SET id = 2", nil},
		{"block_ddl allows a column named do", blockDDL, "SELECT do FROM t", nil},
		{"full write allows DO", []string{}, "DO $$ BEGIN DROP TABLE t; END $$", nil},
		{"full write allows CALL", []string{}, "CALL purge_schema()", nil},
		{"block_copy alone allows DO", []string{store.ControlBlockCopy}, "DO $$ BEGIN NULL; END $$", nil},
		{
			"read_only and block_ddl keeps the read-only error",
			[]string{store.ControlReadOnly, store.ControlBlockDDL},
			"CALL purge_schema()", shared.ErrReadOnlyProcedureCall,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			paths := map[string]func(*Session) error{
				"simple": func(s *Session) error { return s.handleQuery(&pgproto3.Query{String: tt.sql}) },
				"extended": func(s *Session) error {
					return s.handleParse(&pgproto3.Parse{Query: tt.sql})
				},
			}
			for path, run := range paths {
				err := run(newTestSessionWithControls(tt.controls))
				if tt.expectErr != nil {
					if !errors.Is(err, tt.expectErr) {
						t.Errorf("%s path: error = %v, want %v", path, err, tt.expectErr)
					}
				} else if err != nil {
					t.Errorf("%s path: unexpected error: %v", path, err)
				}
			}
		})
	}
}

func TestHandleQuery_BlocksCopy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		controls  []string
		sql       string
		expectErr error
	}{
		{
			name:      "block_copy blocks COPY TO",
			controls:  []string{store.ControlBlockCopy},
			sql:       "COPY users TO STDOUT",
			expectErr: ErrCopyNotPermitted,
		},
		{
			name:      "block_copy blocks COPY then tab",
			controls:  []string{store.ControlBlockCopy},
			sql:       "COPY\tusers TO STDOUT",
			expectErr: ErrCopyNotPermitted,
		},
		{
			name:      "block_copy blocks COPY then newline",
			controls:  []string{store.ControlBlockCopy},
			sql:       "COPY\nusers TO STDOUT",
			expectErr: ErrCopyNotPermitted,
		},
		{
			name:     "block_copy allows copy_log table",
			controls: []string{store.ControlBlockCopy},
			sql:      "SELECT 1 FROM copy_log",
		},
		{
			name:      "block_copy blocks COPY FROM",
			controls:  []string{store.ControlBlockCopy},
			sql:       "COPY users FROM STDIN",
			expectErr: ErrCopyNotPermitted,
		},
		{
			name:      "block_copy allows SELECT",
			controls:  []string{store.ControlBlockCopy},
			sql:       "SELECT * FROM users",
			expectErr: nil,
		},
		{
			name:      "no controls allows COPY",
			controls:  []string{},
			sql:       "COPY users TO STDOUT",
			expectErr: nil,
		},
		{
			name:      "read_only + block_copy blocks COPY",
			controls:  []string{store.ControlReadOnly, store.ControlBlockCopy},
			sql:       "COPY users TO STDOUT",
			expectErr: ErrCopyNotPermitted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSessionWithControls(tt.controls)
			err := s.handleQuery(&pgproto3.Query{String: tt.sql})

			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Errorf("handleQuery() error = %v, want %v", err, tt.expectErr)
				}
			} else {
				if err != nil {
					t.Errorf("handleQuery() unexpected error: %v", err)
				}
			}
		})
	}
}

func TestHandleParse_ReadOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accessLevel string
		sql         string
		expectErr   bool
	}{
		{
			name:        "read access allows SELECT",
			accessLevel: "read",
			sql:         "SELECT * FROM users",
			expectErr:   false,
		},
		{
			name:        "read access blocks INSERT",
			accessLevel: "read",
			sql:         "INSERT INTO users (name) VALUES ('test')",
			expectErr:   true,
		},
		{
			name:        "read access blocks UPDATE",
			accessLevel: "read",
			sql:         "UPDATE users SET name = 'test'",
			expectErr:   true,
		},
		{
			name:        "read access blocks DELETE",
			accessLevel: "read",
			sql:         "DELETE FROM users",
			expectErr:   true,
		},
		{
			name:        "write access allows INSERT",
			accessLevel: "write",
			sql:         "INSERT INTO users (name) VALUES ('test')",
			expectErr:   false,
		},
		{
			name:        "write access allows UPDATE",
			accessLevel: "write",
			sql:         "UPDATE users SET name = 'test'",
			expectErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession(tt.accessLevel)
			err := s.handleParse(&pgproto3.Parse{Query: tt.sql})

			if tt.expectErr && err == nil {
				t.Errorf("handleParse() expected error, got nil")
			}
			if !tt.expectErr && err != nil {
				t.Errorf("handleParse() unexpected error: %v", err)
			}
		})
	}
}

func TestHandleParse_StoresStatement(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Test unnamed statement with type OIDs
	err := s.handleParse(&pgproto3.Parse{Name: "", Query: "SELECT * FROM t1", ParameterOIDs: []uint32{23, 25}})
	if err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	stmt := s.extendedState.preparedStatements[""]
	if stmt == nil || stmt.sql != "SELECT * FROM t1" {
		t.Errorf("unnamed statement not stored correctly")
	}
	if len(stmt.typeOIDs) != 2 || stmt.typeOIDs[0] != 23 || stmt.typeOIDs[1] != 25 {
		t.Errorf("type OIDs not stored correctly: %v", stmt.typeOIDs)
	}

	// Test named statement
	err = s.handleParse(&pgproto3.Parse{Name: "stmt1", Query: "SELECT * FROM t2"})
	if err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	stmt1 := s.extendedState.preparedStatements["stmt1"]
	if stmt1 == nil || stmt1.sql != "SELECT * FROM t2" {
		t.Errorf("named statement not stored correctly")
	}
}

func TestHandleBind_MapsPortal(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// First store a prepared statement with type OIDs
	s.extendedState.preparedStatements["stmt1"] = &preparedStatement{
		sql:      "SELECT * FROM users WHERE id = $1",
		typeOIDs: []uint32{23}, // int4
	}

	// Bind portal to statement with parameters
	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "portal1",
		PreparedStatement:    "stmt1",
		ParameterFormatCodes: []int16{1}, // binary
		Parameters:           [][]byte{{0, 0, 0, 42}},
	})

	portal := s.extendedState.portals["portal1"]
	if portal == nil || portal.stmtName != "stmt1" {
		t.Errorf("portal not mapped to statement")
	}
	if portal.parameters == nil || len(portal.parameters.Values) != 1 {
		t.Errorf("parameters not captured")
	}
	if portal.parameters.Values[0] != "42" {
		t.Errorf("parameter value = %q, want %q", portal.parameters.Values[0], "42")
	}

	// Test unnamed portal without parameters
	s.extendedState.preparedStatements[""] = &preparedStatement{sql: "SELECT 1"}
	s.handleBind(&pgproto3.Bind{
		DestinationPortal: "",
		PreparedStatement: "",
	})

	portal2 := s.extendedState.portals[""]
	if portal2 == nil || portal2.stmtName != "" {
		t.Errorf("unnamed portal not mapped correctly")
	}
}

// TestHandleParameterDescription_ResolvesBindOIDs covers the pgx-style flow:
// Parse declares no parameter types, the client describes the statement, and
// the server answers with the resolved OIDs. Bind must then decode the binary
// value instead of storing an opaque base64 blob.
func TestHandleParameterDescription_ResolvesBindOIDs(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// pgx sends Parse with an empty ParameterOIDs list.
	if err := s.handleParse(&pgproto3.Parse{Name: "stmt1", Query: "SELECT * FROM users WHERE id = $1"}); err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	s.handleDescribe(&pgproto3.Describe{ObjectType: 'S', Name: "stmt1"})
	s.handleParameterDescription(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{23}})

	stmt := s.extendedState.preparedStatements["stmt1"]
	if stmt == nil || len(stmt.resolvedOIDs) != 1 || stmt.resolvedOIDs[0] != 23 {
		t.Fatalf("resolved OIDs not recorded: %+v", stmt)
	}

	if len(s.extendedState.pendingDescribes) != 0 {
		t.Errorf("pending describe not consumed: %v", s.extendedState.pendingDescribes)
	}

	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "portal1",
		PreparedStatement:    "stmt1",
		ParameterFormatCodes: []int16{1}, // binary
		Parameters:           [][]byte{{0, 0, 0, 42}},
	})

	portal := s.extendedState.portals["portal1"]
	if portal == nil || portal.parameters == nil {
		t.Fatal("portal parameters not captured")
	}

	if portal.parameters.Values[0] != "42" {
		t.Errorf("parameter value = %q, want %q", portal.parameters.Values[0], "42")
	}

	if len(portal.parameters.TypeOIDs) != 1 || portal.parameters.TypeOIDs[0] != 23 {
		t.Errorf("stored TypeOIDs = %v, want [23]", portal.parameters.TypeOIDs)
	}
}

// TestHandleParameterDescription_ClientOIDsWin verifies that a client which
// does declare parameter types keeps the pre-existing behavior: its own OIDs
// are used even if the server reports different ones.
func TestHandleParameterDescription_ClientOIDsWin(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	if err := s.handleParse(&pgproto3.Parse{
		Name:          "stmt1",
		Query:         "SELECT * FROM users WHERE id = $1",
		ParameterOIDs: []uint32{25}, // text
	}); err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	s.handleDescribe(&pgproto3.Describe{ObjectType: 'S', Name: "stmt1"})
	s.handleParameterDescription(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{23}})

	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "portal1",
		PreparedStatement:    "stmt1",
		ParameterFormatCodes: []int16{1},
		Parameters:           [][]byte{[]byte("hello")},
	})

	portal := s.extendedState.portals["portal1"]
	if portal == nil || portal.parameters == nil {
		t.Fatal("portal parameters not captured")
	}

	if portal.parameters.Values[0] != "hello" {
		t.Errorf("parameter value = %q, want %q (client-declared text OID must win)", portal.parameters.Values[0], "hello")
	}
}

// TestHandleDescribe_IgnoresPortals ensures Describe('P') is not queued: the
// server never answers a portal describe with a ParameterDescription, so
// queueing it would desynchronise the FIFO.
func TestHandleDescribe_IgnoresPortals(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	s.handleDescribe(&pgproto3.Describe{ObjectType: 'P', Name: "portal1"})

	if len(s.extendedState.pendingDescribes) != 0 {
		t.Errorf("portal describe should not be queued, got %v", s.extendedState.pendingDescribes)
	}
}

// TestHandleParameterDescription_Unmatched checks the no-op paths: an
// unsolicited ParameterDescription, and one naming a statement that has since
// been closed.
func TestHandleParameterDescription_Unmatched(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// No outstanding describe: must not panic and must not create state.
	s.handleParameterDescription(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{23}})

	if len(s.extendedState.preparedStatements) != 0 {
		t.Errorf("unsolicited ParameterDescription created state: %v", s.extendedState.preparedStatements)
	}

	// Describe for a statement that gets closed before the answer arrives.
	s.handleDescribe(&pgproto3.Describe{ObjectType: 'S', Name: "gone"})
	s.handleParameterDescription(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{23}})

	if len(s.extendedState.pendingDescribes) != 0 {
		t.Errorf("pending describe not consumed: %v", s.extendedState.pendingDescribes)
	}
}

// TestHandleParameterDescription_CopiesOIDs guards against pgproto3 buffer
// reuse: the stored OIDs must not alias the message's slice.
func TestHandleParameterDescription_CopiesOIDs(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	if err := s.handleParse(&pgproto3.Parse{Name: "stmt1", Query: "SELECT $1"}); err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	oids := []uint32{23}
	s.handleDescribe(&pgproto3.Describe{ObjectType: 'S', Name: "stmt1"})
	s.handleParameterDescription(&pgproto3.ParameterDescription{ParameterOIDs: oids})

	// Simulate pgproto3 reusing the backing array for the next message.
	oids[0] = 25

	if got := s.extendedState.preparedStatements["stmt1"].resolvedOIDs[0]; got != 23 {
		t.Errorf("resolvedOIDs aliased the message buffer: got %d, want 23", got)
	}
}

func TestHandleExecute_QueuesQuery(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Set up state with parameters
	s.extendedState.preparedStatements[""] = &preparedStatement{
		sql:      "SELECT * FROM users WHERE id = $1",
		typeOIDs: []uint32{23},
	}
	s.extendedState.portals[""] = &portalState{
		stmtName: "",
		sql:      "SELECT * FROM users WHERE id = $1",
		parameters: &store.QueryParameters{
			Values:      []string{"42"},
			Raw:         []string{"AAAAKg=="},
			FormatCodes: []int16{1},
			TypeOIDs:    []uint32{23},
		},
	}

	// Execute
	err := s.handleExecute(&pgproto3.Execute{Portal: ""})
	if err != nil {
		t.Fatalf("handleExecute() error = %v", err)
	}

	// Verify query was queued with parameters
	if len(s.extendedState.pendingQueries) != 1 {
		t.Fatalf("expected 1 pending query, got %d", len(s.extendedState.pendingQueries))
	}

	pending := s.extendedState.pendingQueries[0]
	if pending.sql != "SELECT * FROM users WHERE id = $1" {
		t.Errorf("queued query SQL = %q, want %q", pending.sql, "SELECT * FROM users WHERE id = $1")
	}
	if pending.parameters == nil || pending.parameters.Values[0] != "42" {
		t.Errorf("parameters not included in queued query")
	}
}

func TestHandleExecute_QuotaCheck(t *testing.T) {
	t.Parallel()

	maxQueries := int64(0) // Quota exhausted
	s := &Session{
		grant: &store.Grant{
			QueryCount: 0,
			Definition: &store.GrantDefinition{
				Controls:       []string{}, // Full write access
				MaxQueryCounts: &maxQueries,
			},
		},
		extendedState: &extendedQueryState{
			preparedStatements: map[string]*preparedStatement{"": {sql: "SELECT 1"}},
			portals:            map[string]*portalState{"": {stmtName: "", sql: "SELECT 1"}},
		},
		logger: slog.Default(),
	}

	err := s.handleExecute(&pgproto3.Execute{Portal: ""})
	if !errors.Is(err, ErrQueryLimitExceeded) {
		t.Errorf("handleExecute() error = %v, want %v", err, ErrQueryLimitExceeded)
	}
}

// newQuotaTestSession is a full-write session whose grant caps the query count.
func newQuotaTestSession(maxQueries int64) *Session {
	s := newTestSession("write")
	s.ctx = context.Background()
	s.grant.Definition.MaxQueryCounts = &maxQueries
	s.extendedState.preparedStatements[""] = &preparedStatement{sql: "SELECT 1"}
	s.extendedState.portals[""] = &portalState{stmtName: "", sql: "SELECT 1"}

	return s
}

// A client that pipelines Executes before one Sync must not slip past
// max_query_counts: none of them has completed when the next is checked, so the
// quota has to be charged at admission, not at ReadyForQuery.
func TestHandleExecute_PipelinedExecutesHonorQueryQuota(t *testing.T) {
	t.Parallel()

	s := newQuotaTestSession(2)

	for i := range 2 {
		if err := s.handleExecute(&pgproto3.Execute{Portal: ""}); err != nil {
			t.Fatalf("Execute #%d under the cap: error = %v, want nil", i+1, err)
		}
	}

	// Third Execute in the same batch, before any completion.
	err := s.handleExecute(&pgproto3.Execute{Portal: ""})
	if !errors.Is(err, ErrQueryLimitExceeded) {
		t.Fatalf("third pipelined Execute: error = %v, want %v", err, ErrQueryLimitExceeded)
	}

	if got := len(s.extendedState.pendingQueries); got != 2 {
		t.Errorf("pending queries = %d, want 2 (the refused Execute is not queued)", got)
	}

	// Two admitted + one refusal, which recordBlockedQuery charges.
	if s.grant.QueryCount != 3 {
		t.Errorf("grant.QueryCount = %d, want 3", s.grant.QueryCount)
	}
}

// Positive control for the sequential path: each simple Query completes before
// the next is sent. Completion must not charge the quota a second time, or the
// second query under a cap of 2 would already be refused.
func TestHandleQuery_SequentialQueriesHonorQueryQuota(t *testing.T) {
	t.Parallel()

	s := newQuotaTestSession(2)

	for i := range 2 {
		if err := s.handleQuery(&pgproto3.Query{String: "SELECT 1"}); err != nil {
			t.Fatalf("query #%d under the cap: error = %v, want nil", i+1, err)
		}

		if s.grant.QueryCount != int64(i+1) {
			t.Fatalf("after admitting query #%d: grant.QueryCount = %d, want %d", i+1, s.grant.QueryCount, i+1)
		}

		// Upstream answers: the query completes at ReadyForQuery.
		s.logQuery(nil, nil, 0)
		s.currentQuery = nil

		if s.grant.QueryCount != int64(i+1) {
			t.Fatalf("after completing query #%d: grant.QueryCount = %d, want %d", i+1, s.grant.QueryCount, i+1)
		}
	}

	err := s.handleQuery(&pgproto3.Query{String: "SELECT 1"})
	if !errors.Is(err, ErrQueryLimitExceeded) {
		t.Fatalf("third query: error = %v, want %v", err, ErrQueryLimitExceeded)
	}
}

func TestHandleExecute_UnknownStatement(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Execute without setting up statement
	err := s.handleExecute(&pgproto3.Execute{Portal: "unknown"})
	if err != nil {
		t.Errorf("handleExecute() error = %v, expected nil for unknown statement", err)
	}

	// No query should be queued
	if len(s.extendedState.pendingQueries) != 0 {
		t.Errorf("expected 0 pending queries, got %d", len(s.extendedState.pendingQueries))
	}
}

func TestHandleClose_CleansUp(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Set up state
	s.extendedState.preparedStatements["stmt1"] = &preparedStatement{sql: "SELECT * FROM users"}
	s.extendedState.portals["portal1"] = &portalState{stmtName: "stmt1"}

	// Close statement
	s.handleClose(&pgproto3.Close{ObjectType: 'S', Name: "stmt1"})

	if _, exists := s.extendedState.preparedStatements["stmt1"]; exists {
		t.Errorf("statement was not deleted")
	}

	// Close portal
	s.handleClose(&pgproto3.Close{ObjectType: 'P', Name: "portal1"})

	if _, exists := s.extendedState.portals["portal1"]; exists {
		t.Errorf("portal was not deleted")
	}
}

func TestExtendedQueryFlow(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Parse with type OIDs
	err := s.handleParse(&pgproto3.Parse{
		Name:          "",
		Query:         "SELECT * FROM users WHERE id = $1",
		ParameterOIDs: []uint32{23}, // int4
	})
	if err != nil {
		t.Fatalf("handleParse() error = %v", err)
	}

	// Bind with parameter
	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "",
		PreparedStatement:    "",
		ParameterFormatCodes: []int16{0}, // text format
		Parameters:           [][]byte{[]byte("42")},
	})

	// Execute
	err = s.handleExecute(&pgproto3.Execute{Portal: ""})
	if err != nil {
		t.Fatalf("handleExecute() error = %v", err)
	}

	// Verify query was tracked with parameters
	if len(s.extendedState.pendingQueries) != 1 {
		t.Fatalf("expected 1 pending query, got %d", len(s.extendedState.pendingQueries))
	}

	pending := s.extendedState.pendingQueries[0]
	if pending.sql != "SELECT * FROM users WHERE id = $1" {
		t.Errorf("pending query SQL = %q, want %q", pending.sql, "SELECT * FROM users WHERE id = $1")
	}

	if pending.startTime.IsZero() {
		t.Errorf("pending query startTime not set")
	}

	if pending.parameters == nil {
		t.Fatal("pending query parameters not set")
	}
	if pending.parameters.Values[0] != "42" {
		t.Errorf("parameter value = %q, want %q", pending.parameters.Values[0], "42")
	}
}

func TestMultipleExecuteBeforeSync(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Parse two statements
	if err := s.handleParse(&pgproto3.Parse{Name: "s1", Query: "SELECT * FROM t1"}); err != nil {
		t.Fatalf("handleParse(s1) error = %v", err)
	}

	if err := s.handleParse(&pgproto3.Parse{Name: "s2", Query: "SELECT * FROM t2"}); err != nil {
		t.Fatalf("handleParse(s2) error = %v", err)
	}

	// Bind both
	s.handleBind(&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "s1"})
	s.handleBind(&pgproto3.Bind{DestinationPortal: "p2", PreparedStatement: "s2"})

	// Execute both before Sync
	if err := s.handleExecute(&pgproto3.Execute{Portal: "p1"}); err != nil {
		t.Fatalf("handleExecute(p1) error = %v", err)
	}

	if err := s.handleExecute(&pgproto3.Execute{Portal: "p2"}); err != nil {
		t.Fatalf("handleExecute(p2) error = %v", err)
	}

	// Verify both queries are queued in order
	if len(s.extendedState.pendingQueries) != 2 {
		t.Fatalf("expected 2 pending queries, got %d", len(s.extendedState.pendingQueries))
	}

	if s.extendedState.pendingQueries[0].sql != "SELECT * FROM t1" {
		t.Errorf("first query = %q, want %q", s.extendedState.pendingQueries[0].sql, "SELECT * FROM t1")
	}

	if s.extendedState.pendingQueries[1].sql != "SELECT * FROM t2" {
		t.Errorf("second query = %q, want %q", s.extendedState.pendingQueries[1].sql, "SELECT * FROM t2")
	}
}

func TestDecodeBinaryParameter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		data     []byte
		oid      uint32
		expected string
	}{
		// Boolean
		{name: "bool true", data: []byte{1}, oid: 16, expected: "true"},
		{name: "bool false", data: []byte{0}, oid: 16, expected: "false"},

		// Integers
		{name: "int2 positive", data: []byte{0, 42}, oid: 21, expected: "42"},
		{name: "int2 negative", data: []byte{0xff, 0xfe}, oid: 21, expected: "-2"},
		{name: "int4 positive", data: []byte{0, 0, 0, 42}, oid: 23, expected: "42"},
		{name: "int4 negative", data: []byte{0xff, 0xff, 0xff, 0xfe}, oid: 23, expected: "-2"},
		{name: "int8 positive", data: []byte{0, 0, 0, 0, 0, 0, 0, 45}, oid: 20, expected: "45"},

		// Floats
		{name: "float4", data: []byte{0x42, 0x28, 0x00, 0x00}, oid: 700, expected: "42"},
		{name: "float8", data: []byte{0x40, 0x45, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, oid: 701, expected: "42"},

		// Text types
		{name: "text", data: []byte("hello"), oid: 25, expected: "hello"},
		{name: "varchar", data: []byte("world"), oid: 1043, expected: "world"},
		{name: "char", data: []byte("x"), oid: 1042, expected: "x"},

		// Empty and unknown
		{name: "empty data", data: []byte{}, oid: 23, expected: ""},
		{name: "unknown oid", data: []byte{1, 2, 3}, oid: 99999, expected: "(oid:99999)AQID"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := decodeBinaryParameter(tt.data, tt.oid)
			if result != tt.expected {
				t.Errorf("decodeBinaryParameter(%v, %d) = %q, want %q", tt.data, tt.oid, result, tt.expected)
			}
		})
	}
}

func TestGetTypeOID(t *testing.T) {
	t.Parallel()

	oids := []uint32{23, 25, 20}

	if got := getTypeOID(oids, 0); got != 23 {
		t.Errorf("getTypeOID(oids, 0) = %d, want 23", got)
	}
	if got := getTypeOID(oids, 2); got != 20 {
		t.Errorf("getTypeOID(oids, 2) = %d, want 20", got)
	}
	if got := getTypeOID(oids, 5); got != 0 {
		t.Errorf("getTypeOID(oids, 5) = %d, want 0 (out of bounds)", got)
	}
	if got := getTypeOID(nil, 0); got != 0 {
		t.Errorf("getTypeOID(nil, 0) = %d, want 0", got)
	}
}

func TestHandleBind_CapturesParameters(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Set up statement with type OIDs
	s.extendedState.preparedStatements[""] = &preparedStatement{
		sql:      "SELECT $1, $2",
		typeOIDs: []uint32{25, 23}, // text, int4
	}

	// Bind with mixed format parameters
	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "",
		PreparedStatement:    "",
		ParameterFormatCodes: []int16{0, 1}, // text, binary
		Parameters:           [][]byte{[]byte("hello"), {0, 0, 0, 42}},
	})

	portal := s.extendedState.portals[""]
	if portal == nil {
		t.Fatal("portal not created")
	}

	params := portal.parameters
	if params == nil {
		t.Fatal("parameters not captured")
	}

	// Check values
	if params.Values[0] != "hello" {
		t.Errorf("param 0 value = %q, want %q", params.Values[0], "hello")
	}
	if params.Values[1] != "42" {
		t.Errorf("param 1 value = %q, want %q", params.Values[1], "42")
	}

	// Check format codes
	if params.FormatCodes[0] != 0 {
		t.Errorf("param 0 format = %d, want 0 (text)", params.FormatCodes[0])
	}
	if params.FormatCodes[1] != 1 {
		t.Errorf("param 1 format = %d, want 1 (binary)", params.FormatCodes[1])
	}

	// Check raw values are base64 encoded
	if params.Raw[0] != "aGVsbG8=" { // base64("hello")
		t.Errorf("param 0 raw = %q, want %q", params.Raw[0], "aGVsbG8=")
	}

	// Check type OIDs
	if len(params.TypeOIDs) != 2 || params.TypeOIDs[0] != 25 || params.TypeOIDs[1] != 23 {
		t.Errorf("type OIDs = %v, want [25, 23]", params.TypeOIDs)
	}
}

func TestHandleBind_SingleFormatCode(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Set up statement
	s.extendedState.preparedStatements[""] = &preparedStatement{
		sql:      "SELECT $1, $2",
		typeOIDs: []uint32{25, 25},
	}

	// Bind with single format code (applies to all params)
	s.handleBind(&pgproto3.Bind{
		DestinationPortal:    "",
		PreparedStatement:    "",
		ParameterFormatCodes: []int16{0}, // text for all
		Parameters:           [][]byte{[]byte("a"), []byte("b")},
	})

	portal := s.extendedState.portals[""]
	params := portal.parameters

	if params.FormatCodes[0] != 0 || params.FormatCodes[1] != 0 {
		t.Errorf("format codes = %v, want [0, 0]", params.FormatCodes)
	}
}

func TestDecodeColumnValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		data     []byte
		oid      uint32
		expected interface{}
	}{
		// Boolean
		{name: "bool true t", data: []byte("t"), oid: 16, expected: true},
		{name: "bool true 1", data: []byte("1"), oid: 16, expected: true},
		{name: "bool true word", data: []byte("true"), oid: 16, expected: true},
		{name: "bool false f", data: []byte("f"), oid: 16, expected: false},
		{name: "bool false 0", data: []byte("0"), oid: 16, expected: false},

		// Integers (text format from DataRow)
		{name: "int2", data: []byte("42"), oid: 21, expected: int64(42)},
		{name: "int4", data: []byte("12345"), oid: 23, expected: int64(12345)},
		{name: "int8", data: []byte("9223372036854775807"), oid: 20, expected: int64(9223372036854775807)},
		{name: "int4 negative", data: []byte("-100"), oid: 23, expected: int64(-100)},

		// Floats (text format)
		{name: "float4", data: []byte("3.14"), oid: 700, expected: float64(3.14)},
		{name: "float8", data: []byte("3.14159265359"), oid: 701, expected: float64(3.14159265359)},
		{name: "numeric", data: []byte("123.456"), oid: 1700, expected: float64(123.456)},

		// Text types
		{name: "text", data: []byte("hello world"), oid: 25, expected: "hello world"},
		{name: "varchar", data: []byte("test varchar"), oid: 1043, expected: "test varchar"},
		{name: "char", data: []byte("x"), oid: 1042, expected: "x"},

		// Bytea
		{name: "bytea", data: []byte(`\x48656c6c6f`), oid: 17, expected: `\x48656c6c6f`},

		// Timestamp and other unknown types (return as string)
		{name: "timestamp", data: []byte("2024-01-01 12:00:00"), oid: 1114, expected: "2024-01-01 12:00:00"},
		{name: "unknown oid", data: []byte("some value"), oid: 99999, expected: "some value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := decodeColumnValue(tt.data, tt.oid)
			if result != tt.expected {
				t.Errorf("decodeColumnValue(%q, %d) = %v (%T), want %v (%T)",
					tt.data, tt.oid, result, result, tt.expected, tt.expected)
			}
		})
	}
}

func TestConvertDataRow(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	tests := []struct {
		name        string
		values      [][]byte
		columnNames []string
		columnOIDs  []uint32
		expectKeys  []string
	}{
		{
			name:        "basic row with column names",
			values:      [][]byte{[]byte("1"), []byte("Test Name"), []byte("100")},
			columnNames: []string{"id", "name", "value"},
			columnOIDs:  []uint32{23, 25, 23}, // int4, text, int4
			expectKeys:  []string{"id", "name", "value"},
		},
		{
			name:        "row without column names uses col_N",
			values:      [][]byte{[]byte("a"), []byte("b")},
			columnNames: nil,
			columnOIDs:  nil,
			expectKeys:  []string{"col_0", "col_1"},
		},
		{
			name:        "handles null values",
			values:      [][]byte{[]byte("1"), nil, []byte("3")},
			columnNames: []string{"a", "b", "c"},
			columnOIDs:  []uint32{23, 25, 23},
			expectKeys:  []string{"a", "b", "c"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			row := s.convertDataRow(tt.values, tt.columnNames, tt.columnOIDs)

			// Check that RowData is valid JSON
			if len(row.RowData) == 0 {
				t.Fatal("RowData is empty")
			}

			// Verify it parses as JSON
			var data map[string]interface{}
			if err := json.Unmarshal(row.RowData, &data); err != nil {
				t.Fatalf("failed to unmarshal RowData: %v", err)
			}

			// Check expected keys exist
			for _, key := range tt.expectKeys {
				if _, ok := data[key]; !ok {
					t.Errorf("missing key %q in row data: %v", key, data)
				}
			}

			// Check row size is calculated
			if row.RowSizeBytes == 0 && len(tt.values) > 0 && tt.values[0] != nil {
				t.Errorf("RowSizeBytes should be > 0")
			}
		})
	}
}

func TestConvertDataRow_TypeDecoding(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Test with various types
	values := [][]byte{
		[]byte("42"),    // int
		[]byte("3.14"),  // float
		[]byte("t"),     // bool
		[]byte("hello"), // text
	}
	columnNames := []string{"int_col", "float_col", "bool_col", "text_col"}
	columnOIDs := []uint32{23, 701, 16, 25} // int4, float8, bool, text

	row := s.convertDataRow(values, columnNames, columnOIDs)

	var data map[string]interface{}
	if err := json.Unmarshal(row.RowData, &data); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// JSON numbers are float64, so int becomes float64 when unmarshaled
	if data["int_col"] != float64(42) {
		t.Errorf("int_col = %v, want 42", data["int_col"])
	}
	if data["float_col"] != float64(3.14) {
		t.Errorf("float_col = %v, want 3.14", data["float_col"])
	}
	if data["bool_col"] != true {
		t.Errorf("bool_col = %v, want true", data["bool_col"])
	}
	if data["text_col"] != "hello" {
		t.Errorf("text_col = %v, want 'hello'", data["text_col"])
	}
}

func TestHandleQuery_StartsQueryTracking(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	err := s.handleQuery(&pgproto3.Query{String: "SELECT * FROM users"})
	if err != nil {
		t.Fatalf("handleQuery() error = %v", err)
	}

	if s.currentQuery == nil {
		t.Fatal("currentQuery not set")
	}

	// Rows stream to the shared writer as they arrive, so nothing is
	// accumulated here and the sink only appears on the first captured row.
	if s.currentQuery.rowSink != nil {
		t.Error("row sink must not be created before the first captured row")
	}

	if s.currentQuery.rowNumber != 0 {
		t.Errorf("rowNumber = %d, want 0", s.currentQuery.rowNumber)
	}
}

func TestHandleExecute_StartsQueryTracking(t *testing.T) {
	t.Parallel()

	s := newTestSession("write")

	// Set up state
	s.extendedState.preparedStatements[""] = &preparedStatement{sql: "SELECT 1"}
	s.extendedState.portals[""] = &portalState{stmtName: "", sql: "SELECT 1"}

	err := s.handleExecute(&pgproto3.Execute{Portal: ""})
	if err != nil {
		t.Fatalf("handleExecute() error = %v", err)
	}

	if len(s.extendedState.pendingQueries) != 1 {
		t.Fatalf("expected 1 pending query, got %d", len(s.extendedState.pendingQueries))
	}

	pending := s.extendedState.pendingQueries[0]
	if pending.rowSink != nil {
		t.Error("row sink must not be created before the first captured row")
	}
}

func TestResultCapture_KeepsPrefixWhenLimitsExceeded(t *testing.T) {
	t.Parallel()

	// A result set past the row limit keeps the prefix it already captured
	// (and flags it) rather than discarding everything.
	const maxRows = 5

	s := newTestSession("write")
	s.queryStorage.StoreResults = true
	s.queryStorage.MaxResultRows = maxRows
	s.queryStorage.MaxResultBytes = 1 << 20

	require.NoError(t, s.handleQuery(&pgproto3.Query{String: "SELECT id FROM big_table"}))

	s.captureRowDescription(&pgproto3.RowDescription{
		Fields: []pgproto3.FieldDescription{{Name: []byte("id"), DataTypeOID: 23}},
	})

	for i := range 10 {
		s.captureDataRow(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.Itoa(i))}})
	}

	query := s.currentQuery
	require.NotNil(t, query)
	assert.True(t, query.truncated, "truncated should be set once the limit is hit")
	assert.Equal(t, maxRows, query.rowNumber, "the captured prefix must be kept, not discarded")
}

// copyRowValues decodes the "name" column of each captured COPY row.
func copyRowValues(t *testing.T, rows []store.QueryRow) []string {
	t.Helper()

	values := make([]string, 0, len(rows))

	for _, row := range rows {
		var decoded map[string]interface{}
		require.NoError(t, json.Unmarshal(row.RowData, &decoded))
		require.Contains(t, decoded, "name")

		name, ok := decoded["name"].(string)
		require.True(t, ok, "name column should decode as a string")
		values = append(values, name)
	}

	return values
}

func TestParseCopyDataToRows_ByteLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		chunks    [][]byte
		truncated bool
		expected  []string
	}{
		{
			// The byte limit cuts the stream mid-line: the whole rows before
			// the last \n are kept, the partial tail is dropped.
			name:      "truncated mid-line keeps whole rows only",
			chunks:    [][]byte{[]byte("1\talice\n2\tbob\n"), []byte("3\tcar")},
			truncated: true,
			expected:  []string{"alice", "bob"},
		},
		{
			// Nothing complete was buffered - better zero rows than one
			// malformed one.
			name:      "truncated with no newline yields no rows",
			chunks:    [][]byte{[]byte("1\tali")},
			truncated: true,
			expected:  []string{},
		},
		{
			name:      "truncated on a row boundary keeps every row",
			chunks:    [][]byte{[]byte("1\talice\n2\tbob\n")},
			truncated: true,
			expected:  []string{"alice", "bob"},
		},
		{
			// A complete capture still parses a trailing line with no final
			// newline.
			name:      "not truncated keeps the trailing line",
			chunks:    [][]byte{[]byte("1\talice\n2\tbob")},
			truncated: false,
			expected:  []string{"alice", "bob"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newTestSession("read")
			s.queryStorage.StoreResults = true
			s.queryStorage.MaxResultRows = 100
			s.queryStorage.MaxResultBytes = 1 << 20
			s.copyState = &copyState{
				direction:   "out",
				format:      0,
				columnNames: []string{"id", "name"},
				dataChunks:  tc.chunks,
				truncated:   tc.truncated,
			}

			rows := s.parseCopyDataToRows()

			assert.Equal(t, tc.expected, copyRowValues(t, rows))
			assert.NotContains(t, copyRowValues(t, rows), "car", "partial row must not be emitted")
		})
	}
}

func TestCaptureCopyData_KeepsPrefixWhenByteLimitExceeded(t *testing.T) {
	t.Parallel()

	s := newTestSession("read")
	s.queryStorage.StoreResults = true
	s.queryStorage.MaxResultRows = 100
	s.queryStorage.MaxResultBytes = 16
	s.copyState = &copyState{
		direction:   "out",
		format:      0,
		columnNames: []string{"id", "name"},
	}

	s.captureCopyData([]byte("1\talice\n2\tbob\n"))
	s.captureCopyData([]byte("3\tcarol\n4\tdave\n"))

	require.True(t, s.copyState.truncated, "the byte limit must flag the capture as truncated")
	require.NotEmpty(t, s.copyState.dataChunks, "the captured prefix must be kept, not discarded")

	assert.Equal(t, []string{"alice", "bob"}, copyRowValues(t, s.parseCopyDataToRows()))
}

func TestParseCopyColumnNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sql      string
		expected []string
	}{
		{
			name:     "COPY TO with columns",
			sql:      "COPY public.test_data (id, name, value, created_at) TO stdout",
			expected: []string{"id", "name", "value", "created_at"},
		},
		{
			name:     "COPY TO without columns",
			sql:      "COPY public.test_data TO stdout",
			expected: nil,
		},
		{
			name:     "COPY FROM with columns",
			sql:      "COPY users (name, email) FROM stdin",
			expected: []string{"name", "email"},
		},
		{
			name:     "COPY TO with lowercase",
			sql:      "copy test (a, b, c) to stdout",
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "COPY with extra spaces",
			sql:      "COPY test ( col1 , col2 ) TO stdout",
			expected: []string{"col1", "col2"},
		},
		{
			name:     "Empty column list",
			sql:      "COPY test () TO stdout",
			expected: nil,
		},
		{
			name:     "No TO or FROM",
			sql:      "SELECT * FROM test",
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := parseCopyColumnNames(tc.sql)

			if tc.expected == nil {
				if result != nil {
					t.Errorf("expected nil, got %v", result)
				}
				return
			}

			if len(result) != len(tc.expected) {
				t.Errorf("expected %d columns, got %d: %v", len(tc.expected), len(result), result)
				return
			}

			for i, col := range tc.expected {
				if result[i] != col {
					t.Errorf("column %d: expected %q, got %q", i, col, result[i])
				}
			}
		})
	}
}

func TestUnescapeCopyText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "no escapes", input: "hello world", expected: "hello world"},
		{name: "escaped newline", input: "hello\\nworld", expected: "hello\nworld"},
		{name: "escaped tab", input: "col1\\tcol2", expected: "col1\tcol2"},
		{name: "escaped backslash", input: "path\\\\to\\\\file", expected: "path\\to\\file"},
		{name: "multiple escapes", input: "a\\nb\\tc\\\\d", expected: "a\nb\tc\\d"},
		{name: "escaped carriage return", input: "line\\r", expected: "line\r"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := unescapeCopyText(tc.input)
			if result != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, result)
			}
		})
	}
}

func TestCopyFormatToString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		format   byte
		expected string
	}{
		{0, "text"},
		{1, "binary"},
		{2, "unknown"},
		{255, "unknown"},
	}

	for _, tc := range tests {
		result := copyFormatToString(tc.format)
		if result != tc.expected {
			t.Errorf("copyFormatToString(%d) = %q, expected %q", tc.format, result, tc.expected)
		}
	}
}

// Every spelling that takes a session out of read-only mode, beyond the ones
// TestIsReadOnlyBypassAttempt has always covered. The pin only sets the
// *default*, so a transaction-level override is as much a bypass as a SET.
func TestIsReadOnlyBypassAttempt_PinEscapes(t *testing.T) {
	t.Parallel()

	bypasses := []string{
		// Transaction-level overrides of the default.
		"BEGIN READ WRITE",
		"BEGIN TRANSACTION READ WRITE",
		"BEGIN WORK ISOLATION LEVEL SERIALIZABLE, READ WRITE",
		"START TRANSACTION READ WRITE",
		"SET TRANSACTION READ WRITE",
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE",
		"begin read/**/write",
		"SET transaction_read_only = off",
		"SET LOCAL transaction_read_only TO false",
		// The session default, under spellings the original list missed.
		"SET LOCAL default_transaction_read_only = off",
		"SET default_transaction_read_only = 'off'",
		"SET default_transaction_read_only = no",
		"SET default_transaction_read_only = of",
		"SET default_transaction_read_only = f",
		"SET default_transaction_read_only TO DEFAULT",
		`SET "default_transaction_read_only" = off`,
		"SET default_transaction_read_only = on, off",
		"SET default_transaction_read_only = on; SET default_transaction_read_only = off",
		"RESET LOCAL transaction_read_only",
		"RESET transaction_read_only",
		// Everything back to its connection-time value, the pin included.
		"RESET ALL",
		"DISCARD ALL",
		// Role changes the original list only knew in one form.
		"SET LOCAL ROLE postgres",
		"SET SESSION ROLE postgres",
		"SET LOCAL SESSION AUTHORIZATION postgres",
		// SET as a function.
		"SELECT set_config('default_transaction_read_only', 'off', false)",
		"SELECT pg_catalog.set_config('role', 'postgres', false)",
		"SELECT set_config('default_transaction_' || 'read_only', 'off', false)",
	}
	for _, sql := range bypasses {
		if !isReadOnlyBypassAttempt(sql) {
			t.Errorf("isReadOnlyBypassAttempt(%q) = false, want true", sql)
		}
	}

	allowed := []string{
		"BEGIN",
		"BEGIN READ ONLY",
		"START TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY",
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY",
		"SET default_transaction_read_only = 'on'",
		"SET LOCAL transaction_read_only = on",
		"SET default_transaction_read_only TO yes;",
		"SHOW transaction_read_only",
		"RESET ROLE",
		"SELECT pg_catalog.set_config('search_path', '', false)",
		"DISCARD PLANS",
		"RESET search_path",
	}
	for _, sql := range allowed {
		if isReadOnlyBypassAttempt(sql) {
			t.Errorf("isReadOnlyBypassAttempt(%q) = true, want false", sql)
		}
	}
}

func TestReadOnlyProcedurePattern(t *testing.T) {
	t.Parallel()

	refused := []string{
		"DO $$ BEGIN EXECUTE 'DELETE FROM t'; END $$",
		"do $$begin perform 1; end$$",
		"CALL purge()",
		"SELECT 1; CALL purge()",
		"/* x */ DO $$ BEGIN NULL; END $$",
	}
	for _, sql := range refused {
		if !shared.MatchesNormalizedSQL(sql, shared.SyntaxPostgres, readOnlyProcedurePattern) {
			t.Errorf("readOnlyProcedurePattern should match %q", sql)
		}
	}

	allowed := []string{
		"SELECT * FROM docs",
		"SELECT do_something()",
		"SELECT * FROM t WHERE caller = 1",
	}
	for _, sql := range allowed {
		if shared.MatchesNormalizedSQL(sql, shared.SyntaxPostgres, readOnlyProcedurePattern) {
			t.Errorf("readOnlyProcedurePattern should not match %q", sql)
		}
	}
}

func TestValidateReadOnlyBatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sql  string
		want error
	}{
		{"SELECT 1", nil},
		{"SELECT 1; SELECT 2", nil},
		{"COMMIT", nil},
		{"SELECT 1; COMMIT", nil},
		{"SELECT 1; COMMIT;", nil},
		{"SELECT 'a;COMMIT;INSERT'", nil},
		{"SELECT f(); COMMIT; INSERT INTO t VALUES (1)", ErrReadOnlyTxEndInBatch},
		{"SELECT f(); COMMIT; SELECT 2", ErrReadOnlyTxEndInBatch},
		{"END; SELECT 2", ErrReadOnlyTxEndInBatch},
		{"ROLLBACK;/*x*/SELECT 2", ErrReadOnlyTxEndInBatch},
		{"BEGIN; SELECT 1; ROLLBACK TO SAVEPOINT a; SELECT 2", nil},
		{"SELECT 1; INSERT INTO t VALUES (1)", ErrWriteNotPermitted},
	}

	for _, tt := range tests {
		got := validateReadOnlyBatch(tt.sql)
		if tt.want == nil {
			require.NoError(t, got, tt.sql)
		} else {
			require.ErrorIs(t, got, tt.want, tt.sql)
		}
	}
}

// TestHandleExecute_ReadOnlyTxEndInPipeline checks the extended-protocol twin:
// an Execute after a COMMIT Execute, before Sync, is refused, and Sync clears it.
func TestHandleExecute_ReadOnlyTxEndInPipeline(t *testing.T) {
	t.Parallel()

	s := &Session{
		logger: slog.New(slog.DiscardHandler),
		grant: &store.Grant{
			ExpiresAt:  time.Now().Add(time.Hour),
			Definition: &store.GrantDefinition{Controls: []string{"read_only"}},
		},
		extendedState: &extendedQueryState{
			preparedStatements: map[string]*preparedStatement{
				"commit": {sql: "COMMIT"},
				"sel":    {sql: "SELECT 1"},
			},
			portals: map[string]*portalState{
				"pc": {stmtName: "commit", sql: "COMMIT"},
				"ps": {stmtName: "sel", sql: "SELECT 1"},
			},
		},
	}

	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "ps"}))
	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "pc"}))
	require.ErrorIs(t, s.handleExecute(&pgproto3.Execute{Portal: "ps"}), ErrReadOnlyTxEndInBatch)

	s.extendedState.txEnded = false // what the forwarded Sync does
	require.NoError(t, s.handleExecute(&pgproto3.Execute{Portal: "ps"}))
}

func TestIsStatementTimeoutBypassAttempt_SetConfig(t *testing.T) {
	t.Parallel()

	for _, sql := range []string{
		"SELECT set_config('statement_timeout', '0', false)",
		"select SET_CONFIG ( 'statement_timeout' , '0' , true )",
		"SELECT set_config(/**/'statement_timeout', '0', false)",
	} {
		if !isStatementTimeoutBypassAttempt(sql) {
			t.Errorf("isStatementTimeoutBypassAttempt(%q) = false, want true", sql)
		}
	}

	for _, sql := range []string{
		"SELECT set_config('work_mem', '64MB', false)",
		"SHOW statement_timeout",
	} {
		if isStatementTimeoutBypassAttempt(sql) {
			t.Errorf("isStatementTimeoutBypassAttempt(%q) = true, want false", sql)
		}
	}
}
