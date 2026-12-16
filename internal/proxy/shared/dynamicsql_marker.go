package shared

import "github.com/fclairamb/dbbat/internal/store"

// DynamicSQLMarker is the queries.dynamic_sql value for a statement: a pointer
// to store.DynamicSQLOpaque when any of texts carries a dynamic-SQL form whose
// payload is built at run time — the dialect's extractor read it
// (`readable == true`) and found it Opaque — and nil otherwise.
//
// It is a fact about the statement, not about what the grant decided, which is
// why it is computed from the text where the store.Query is built rather than
// threaded out of ValidateDynamicSQL: that function returns only an error, the
// validators have hundreds of call sites, and the row is built far from them.
// The extractors are the same ones the controls run, so a statement this marks
// is exactly one `block_opaque_dynamic_sql` refuses with ErrDynamicSQLOpaque
// (TestDynamicSQLMarkerAgreesWithTheControl), which is what makes the
// `dynamic_sql=opaque` listing that control's dry run.
//
// texts are the texts the controls ran against — on SQL Server the full batch
// and the RPC's statement parameter, never the 8 KB-truncated sql_text, or an
// `EXEC(@v)` behind padding would go unmarked.
//
// nil, by design, for:
//
//   - SyntaxPostgres: no extractor (and MongoDB has no SQL at all);
//   - a text the extractor could not read at all (`readable == false`): that is
//     refused under every grant, and the row's error already says why;
//   - a payload dbbat did read (`EXEC('SELECT 1')`): there is nothing opaque;
//   - a stored procedure call (`EXEC dbo.Recalc`): code dbbat cannot see is a
//     different fact, and a far noisier one.
//
// MySQL's `EXECUTE <name>` carries no text of its own; whether the PREPARE it
// runs was opaque is session state the MySQL proxy holds, so it marks that case
// itself.
func DynamicSQLMarker(syntax SQLSyntax, texts ...string) *string {
	extract := dynamicSQLExtractor(syntax)
	if extract == nil {
		return nil
	}

	for _, text := range texts {
		if text == "" {
			continue
		}

		if dyn, readable := extract(text); readable && dyn.Opaque {
			return OpaqueDynamicSQLMarker()
		}
	}

	return nil
}

// OpaqueDynamicSQLMarker returns a fresh pointer to store.DynamicSQLOpaque, for
// the callers that know the answer without reading text (MySQL's EXECUTE of an
// opaque PREPARE). Fresh, so no row can alias another's field.
func OpaqueDynamicSQLMarker() *string {
	marker := store.DynamicSQLOpaque

	return &marker
}

// dynamicSQLExtractor is the dialect's static reader of dynamic SQL, or nil for
// a dialect that has none.
func dynamicSQLExtractor(syntax SQLSyntax) func(string) (DynamicSQL, bool) {
	switch syntax {
	case SyntaxMSSQL:
		return MSSQLDynamicSQL
	case SyntaxOracle:
		return OracleDynamicSQL
	case SyntaxMySQL:
		return MySQLDynamicSQL
	case SyntaxPostgres:
		return nil
	}

	return nil
}
