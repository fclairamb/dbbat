package shared

import (
	"testing"

	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/store"
)

// TestApprovalPatternsSeeDynamicPayloads is the 2026-12-21 scan's M1: the SQL
// inside a dynamic-SQL literal or a DO body runs, so a comment or a literal
// concatenation there must not carry it past its hold.
func TestApprovalPatternsSeeDynamicPayloads(t *testing.T) {
	t.Parallel()

	compiled := CompileApprovalPatterns([]string{wordBoundaryDeletePattern})

	cases := []struct {
		name    string
		sql     string
		dialect ApprovalDialect
		want    bool
	}{
		{"mssql exec", "EXEC('DELETE/**/FROM t')", ApprovalDialectMSSQL, true},
		{"mssql exec concatenation", "EXEC('DEL' + 'ETE FROM t')", ApprovalDialectMSSQL, true},
		{"mssql sp_executesql", "EXEC sp_executesql N'DELETE/**/FROM t'", ApprovalDialectMSSQL, true},
		{"oracle execute immediate", "BEGIN EXECUTE IMMEDIATE 'DELETE/**/FROM t'; END;", ApprovalDialectOracle, true},
		{"mysql prepare", "PREPARE s FROM 'DELETE/**/FROM t'", ApprovalDialectMySQL, true},
		{"mysql prepare escaped", `PREPARE s FROM 'DEL\ETE/**/FROM t'`, ApprovalDialectMySQL, true},
		{"postgres do", "DO $$BEGIN DELETE/**/FROM t; END$$", ApprovalDialectPostgres, true},
		{"postgres do tagged", "DO $body$BEGIN DELETE -- x\nFROM t; END$body$", ApprovalDialectPostgres, true},
		{"postgres do language", "DO LANGUAGE plpgsql $$BEGIN DELETE/**/FROM t; END$$", ApprovalDialectPostgres, true},
		{"postgres do quoted language", `DO LANGUAGE "plpgsql" $$BEGIN DELETE/**/FROM t; END$$`, ApprovalDialectPostgres, true},
		{"postgres do literal", "DO 'BEGIN DELETE/**/FROM t; END'", ApprovalDialectPostgres, true},
		{"postgres do e literal", "do E'BEGIN DELETE/**/FROM t; RAISE NOTICE ''x''; END'", ApprovalDialectPostgres, true},
		{"postgres do second statement", "SELECT 1; DO $$BEGIN DELETE/**/FROM t; END$$", ApprovalDialectPostgres, true},
		// Positive controls.
		{"plain delete", "DELETE/**/FROM t", ApprovalDialectPostgres, true},
		{"mssql exec select", "EXEC('SELECT 1')", ApprovalDialectMSSQL, false},
		{"mssql opaque", "EXEC(@v)", ApprovalDialectMSSQL, false},
		{"mysql prepare select", "PREPARE s FROM 'SELECT 1'", ApprovalDialectMySQL, false},
		{"oracle select", "BEGIN EXECUTE IMMEDIATE 'SELECT 1 FROM dual'; END;", ApprovalDialectOracle, false},
		{"postgres do perform", "DO $$BEGIN PERFORM 1; END$$", ApprovalDialectPostgres, false},
		{"postgres do literal perform", "DO 'BEGIN PERFORM 1; END'", ApprovalDialectPostgres, false},
		{"postgres not a do", "SELECT 'DO $$x$$'", ApprovalDialectPostgres, false},
		{"postgres domain", "SELECT domain_name FROM t WHERE x = '$'", ApprovalDialectPostgres, false},
		{"mongo", `{"find": "t", "filter": {"$x": "DO"}}`, ApprovalDialectMongoDB, false},
		{"mssql unreadable exec", "EXEC('SELECT 1' + )", ApprovalDialectMSSQL, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pattern, got := compiled.MatchDialect(tc.sql, tc.dialect)
			if got != tc.want {
				t.Fatalf("MatchDialect(%q) = %v, want %v", tc.sql, got, tc.want)
			}

			if got && pattern != wordBoundaryDeletePattern {
				t.Fatalf("wrong pattern reported: %q", pattern)
			}
		})
	}
}

// TestUnreadableDOBodyIsHeld: a DO whose code dbbat cannot decode or lex is
// held, whatever the patterns, since what it runs is unknown.
func TestUnreadableDOBodyIsHeld(t *testing.T) {
	t.Parallel()

	compiled := CompileApprovalPatterns([]string{wordBoundaryDeletePattern})

	for _, sql := range []string{
		"DO $$BEGIN /* /* */ PERFORM 1; END$$",
		`DO E'BEGIN PERFORM \'x\'; END'`,
		`DO U&'BEGIN PERFORM 1; END'`,
		"DO 'BEGIN PERFORM 1;'\n' END'",
		"DO; SELECT '1'",
		"DO LANGUAGE plpgsql; SELECT '1'",
		"DO $ x",
		"DO $$BEGIN PERFORM 1; END",
		`DO LANGUAGE 'plpgsql`,
	} {
		pattern, got := compiled.MatchDialect(sql, ApprovalDialectPostgres)
		if !got || pattern != ApprovalUnreadablePayload {
			t.Errorf("MatchDialect(%q) = %q, %v, want a fail-closed hold", sql, pattern, got)
		}
	}

	if _, got := CompileApprovalPatterns(nil).MatchDialect("DO $$/*$$", ApprovalDialectPostgres); got {
		t.Error("a gate without patterns held a statement")
	}
}

// TestGateMatchSeesDynamicPayloads checks the live gate goes through the same
// path, for each dialect with dynamic SQL.
func TestGateMatchSeesDynamicPayloads(t *testing.T) {
	t.Parallel()

	grant := &store.Grant{Definition: &store.GrantDefinition{ApprovalPatterns: []string{wordBoundaryDeletePattern}}}

	for dialect, sql := range map[ApprovalDialect]string{
		ApprovalDialectMSSQL:    "EXEC('DELETE/**/FROM t')",
		ApprovalDialectOracle:   "BEGIN EXECUTE IMMEDIATE 'DELETE/**/FROM t'; END;",
		ApprovalDialectMySQL:    "PREPARE s FROM 'DELETE/**/FROM t'",
		ApprovalDialectPostgres: "DO $$BEGIN DELETE/**/FROM t; END$$",
	} {
		gate := NewApprovalGate(ApprovalDeps{Enabled: true}, dialect, grant, uuid.New(), nil, "")
		if _, ok := gate.Match(sql); !ok {
			t.Errorf("gate (dialect %d) did not hold %q", dialect, sql)
		}
	}
}
