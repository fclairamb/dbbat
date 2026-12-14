package mssql

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// TestBlockOpaqueDynamicSQLControl: a full-write grant forwards dynamic SQL
// built at run time, so `EXEC(@v)` can run a BACKUP the always-blocked list
// never sees. block_opaque_dynamic_sql refuses it without restricting the
// grant otherwise.
func TestBlockOpaqueDynamicSQLControl(t *testing.T) {
	t.Parallel()

	opaque := []string{
		"DECLARE @v NVARCHAR(200) = N'BACK' + N'UP DATABASE x TO DISK = ''/tmp/x'''; EXEC(@v)",
		"EXEC sp_executesql @v",
	}

	for _, sql := range opaque {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()

			full := switchSession(t)
			require.NoError(t, full.validate(statement{text: sql, enforce: []string{sql}}))

			blocked := switchSession(t)
			blocked.grant = grantWithControls(store.ControlBlockOpaqueDynamicSQL)
			require.ErrorIs(t, blocked.validate(statement{text: sql, enforce: []string{sql}}), shared.ErrDynamicSQLOpaque)
		})
	}

	t.Run("a write stays allowed", func(t *testing.T) {
		t.Parallel()

		s := switchSession(t)
		s.grant = grantWithControls(store.ControlBlockOpaqueDynamicSQL)

		sql := "EXEC('DELETE FROM t WHERE id = 1')"
		require.NoError(t, s.validate(statement{text: sql, enforce: []string{sql}}))
	})
}
