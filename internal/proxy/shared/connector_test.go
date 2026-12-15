package shared

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fclairamb/dbbat/internal/store"
)

func TestRequireConnector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		user    *store.User
		wantErr error
	}{
		{name: "connector", user: &store.User{Roles: []string{store.RoleConnector}}},
		{name: "admin and connector", user: &store.User{Roles: []string{store.RoleAdmin, store.RoleConnector}}},
		{name: "admin only", user: &store.User{Roles: []string{store.RoleAdmin}}, wantErr: ErrNotConnector},
		{name: "viewer only", user: &store.User{Roles: []string{store.RoleViewer}}, wantErr: ErrNotConnector},
		{name: "no role", user: &store.User{}, wantErr: ErrNotConnector},
		{name: "nil user", user: nil, wantErr: ErrNotConnector},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := RequireConnector(tt.user)
			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}
